package monitor

import (
	"context"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/wind-c/comqtt/v2/mqtt/system"

	"ruff.io/tio/metrics"
	hist "ruff.io/tio/pkg/monitor"
)

// MQTTStats is one sample of the embedded MQTT broker.
type MQTTStats struct {
	Time            time.Time `json:"time"`
	Version         string    `json:"version"`
	Uptime          int64     `json:"uptime"`
	Connected       int64     `json:"connected"`
	Subscriptions   int64     `json:"subscriptions"`
	MsgIn           int64     `json:"msgIn"`
	MsgOut          int64     `json:"msgOut"`
	Dropped         int64     `json:"dropped"`
	Retained        int64     `json:"retained"`
	Inflight        int64     `json:"inflight"`
	InflightDropped int64     `json:"inflightDropped"`
	BytesIn         int64     `json:"bytesIn"`
	BytesOut        int64     `json:"bytesOut"`
	Memory          int64     `json:"memory"`
	Threads         int64     `json:"threads"`
}

type MQTTSeriesPoint struct {
	Time         time.Time `json:"time"`
	MsgInRate    *float64  `json:"msgInRate"`
	MsgOutRate   *float64  `json:"msgOutRate"`
	DroppedRate  *float64  `json:"droppedRate"`
	BytesInRate  *float64  `json:"bytesInRate"`
	BytesOutRate *float64  `json:"bytesOutRate"`
}

type MQTTOverview struct {
	Current *MQTTStats        `json:"current"`
	Series  []MQTTSeriesPoint `json:"series"`
}

// MQTTMonitor samples the embedded MQTT broker and keeps a bounded history.
// Sampling is a single atomic snapshot per interval; it does not touch the
// broker's publish path or iterate clients.
type MQTTMonitor struct {
	provider func() *system.Info
	opt      hist.Options
	store    *hist.Store[MQTTStats]

	mu          sync.Mutex
	samples     []MQTTStats
	prevSnap    *system.Info
	closed      bool
	lastRewrite time.Time
}

func New(provider func() *system.Info, opt hist.Options) *MQTTMonitor {
	if opt.Interval <= 0 {
		opt.Interval = hist.DefaultInterval
	}
	if opt.History <= 0 {
		opt.History = hist.DefaultHistory
	}
	return &MQTTMonitor{
		provider: provider,
		opt:      opt,
		store: hist.NewStore(opt.HistoryFile, func(s MQTTStats) time.Time { return s.Time },
			opt.History, int(time.Minute/opt.Interval)),
	}
}

func (m *MQTTMonitor) maxSamples() int {
	return int(m.opt.History/m.opt.Interval) + 1
}

// Start loads persisted history, samples once, and then samples on every interval.
func (m *MQTTMonitor) Start(ctx context.Context) {
	m.mu.Lock()
	m.samples = trimMQTTSamples(m.store.Load(), m.maxSamples())
	m.lastRewrite = time.Now()
	m.mu.Unlock()

	m.sample()
	go func() {
		ticker := time.NewTicker(m.opt.Interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				m.sample()
			}
		}
	}()
}

func (m *MQTTMonitor) sample() {
	info := m.provider()
	if info == nil {
		return
	}
	snap := info.Clone()
	if snap == nil {
		return
	}
	s := MQTTStats{
		Time:            time.Now(),
		Version:         snap.Version,
		Uptime:          snap.Uptime,
		Connected:       snap.ClientsConnected,
		Subscriptions:   snap.Subscriptions,
		MsgIn:           snap.MessagesReceived,
		MsgOut:          snap.MessagesSent,
		Dropped:         snap.MessagesDropped,
		Retained:        snap.Retained,
		Inflight:        snap.Inflight,
		InflightDropped: snap.InflightDropped,
		BytesIn:         snap.BytesReceived,
		BytesOut:        snap.BytesSent,
		Memory:          snap.MemoryAlloc,
		Threads:         snap.Threads,
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	prevSnap := m.prevSnap
	m.prevSnap = snap
	m.samples = append(m.samples, s)
	if over := len(m.samples) - m.maxSamples(); over > 0 {
		m.samples = m.samples[over:]
	}
	var rewrite []MQTTStats
	if time.Since(m.lastRewrite) >= time.Hour {
		m.lastRewrite = time.Now()
		rewrite = append([]MQTTStats(nil), m.samples...)
	}
	m.mu.Unlock()

	syncPrometheusMetrics(prevSnap, snap)
	m.store.Append(s)
	if rewrite != nil {
		m.store.Rewrite(rewrite)
	}
}

func syncPrometheusMetrics(prev, cur *system.Info) {
	if cur.Version != "" {
		metrics.MQTTBrokerVersion.WithLabelValues(cur.Version).Set(1)
	}
	metrics.MQTTBrokerStarted.Set(float64(cur.Started))
	metrics.MQTTBrokerUptime.Set(float64(cur.Uptime))
	metrics.MQTTBrokerClientsConnected.Set(float64(cur.ClientsConnected))
	metrics.MQTTBrokerClientsDisconnected.Set(float64(cur.ClientsDisconnected))
	metrics.MQTTBrokerClientsMaximum.Set(float64(cur.ClientsMaximum))
	metrics.MQTTBrokerClientsTotal.Set(float64(cur.ClientsTotal))
	metrics.MQTTBrokerRetained.Set(float64(cur.Retained))
	metrics.MQTTBrokerInflight.Set(float64(cur.Inflight))
	metrics.MQTTBrokerSubscriptions.Set(float64(cur.Subscriptions))

	var prevBytesRecv, prevBytesSent, prevMsgsRecv, prevMsgsSent, prevMsgsDrop, prevInflightDrop, prevPktsRecv, prevPktsSent int64
	if prev != nil {
		prevBytesRecv = prev.BytesReceived
		prevBytesSent = prev.BytesSent
		prevMsgsRecv = prev.MessagesReceived
		prevMsgsSent = prev.MessagesSent
		prevMsgsDrop = prev.MessagesDropped
		prevInflightDrop = prev.InflightDropped
		prevPktsRecv = prev.PacketsReceived
		prevPktsSent = prev.PacketsSent
	}
	addCounterDelta(metrics.MQTTBrokerBytesReceived, prevBytesRecv, cur.BytesReceived)
	addCounterDelta(metrics.MQTTBrokerBytesSent, prevBytesSent, cur.BytesSent)
	addCounterDelta(metrics.MQTTBrokerMessagesReceived, prevMsgsRecv, cur.MessagesReceived)
	addCounterDelta(metrics.MQTTBrokerMessagesSent, prevMsgsSent, cur.MessagesSent)
	addCounterDelta(metrics.MQTTBrokerMessagesDropped, prevMsgsDrop, cur.MessagesDropped)
	addCounterDelta(metrics.MQTTBrokerInflightDropped, prevInflightDrop, cur.InflightDropped)
	addCounterDelta(metrics.MQTTBrokerPacketsReceived, prevPktsRecv, cur.PacketsReceived)
	addCounterDelta(metrics.MQTTBrokerPacketsSent, prevPktsSent, cur.PacketsSent)
}

func addCounterDelta(c prometheus.Counter, prevVal, curVal int64) {
	if curVal > prevVal {
		c.Add(float64(curVal - prevVal))
	}
}

// Close flushes buffered samples and closes the history file. Call it before
// the MQTT broker shuts down.
func (m *MQTTMonitor) Close() {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	m.store.Close()
}

// Overview returns the latest sample and the series for the requested range.
// 12h and 24h are thinned to 30s and 60s points.
func (m *MQTTMonitor) Overview(d time.Duration) MQTTOverview {
	if d <= 0 {
		d = 6 * time.Hour
	}
	m.mu.Lock()
	var current *MQTTStats
	if n := len(m.samples); n > 0 {
		last := m.samples[n-1]
		current = &last
	}
	cutoff := time.Now().Add(-d)
	start := len(m.samples)
	for i := len(m.samples) - 1; i >= 0; i-- {
		if m.samples[i].Time.Before(cutoff) {
			break
		}
		start = i
	}
	window := append([]MQTTStats(nil), m.samples[start:]...)
	m.mu.Unlock()

	window = hist.Thin(window, hist.Step(d))
	return MQTTOverview{Current: current, Series: buildMQTTSeries(window)}
}

func trimMQTTSamples(s []MQTTStats, max int) []MQTTStats {
	if len(s) > max {
		return s[len(s)-max:]
	}
	return s
}

func buildMQTTSeries(samples []MQTTStats) []MQTTSeriesPoint {
	out := make([]MQTTSeriesPoint, 0, len(samples))
	for i := 1; i < len(samples); i++ {
		prev, cur := samples[i-1], samples[i]
		p := MQTTSeriesPoint{Time: cur.Time}
		dt := cur.Time.Sub(prev.Time).Seconds()
		if dt > 0 && cur.Time.Sub(prev.Time) <= hist.SeriesGap {
			setRate := func(delta int64) *float64 {
				if delta < 0 {
					return nil
				}
				v := float64(delta) / dt
				return &v
			}
			p.MsgInRate = setRate(cur.MsgIn - prev.MsgIn)
			p.MsgOutRate = setRate(cur.MsgOut - prev.MsgOut)
			p.DroppedRate = setRate(cur.Dropped - prev.Dropped)
			p.BytesInRate = setRate(cur.BytesIn - prev.BytesIn)
			p.BytesOutRate = setRate(cur.BytesOut - prev.BytesOut)
		}
		out = append(out, p)
	}
	return out
}
