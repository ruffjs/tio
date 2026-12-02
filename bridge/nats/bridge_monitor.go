package nats

import (
	"context"
	"sync"
	"time"

	hist "ruff.io/tio/pkg/monitor"
)

// BridgeStats is one snapshot of the NATS egress bridge.
type BridgeStats struct {
	Time             time.Time         `json:"time"`
	Mode             string            `json:"mode"`
	JetStream        bool              `json:"jetStream"`
	QueueMessages    int               `json:"queueMessages"`
	QueueBytes       int64             `json:"queueBytes"`
	QueueMaxMessages int               `json:"queueMaxMessages"`
	QueueMaxBytes    int64             `json:"queueMaxBytes"`
	Inflight         int64             `json:"inflight"`
	Sent             uint64            `json:"sent"`
	Retried          uint64            `json:"retried"`
	Dropped          uint64            `json:"dropped"`
	DroppedByReason  map[string]uint64 `json:"droppedByReason,omitempty"`
}

type BridgeStatser interface {
	BridgeStats() BridgeStats
}

type BridgeSeriesPoint struct {
	Time          time.Time `json:"time"`
	SentRate      *float64  `json:"sentRate"`
	DroppedRate   *float64  `json:"droppedRate"`
	QueueMessages int       `json:"queueMessages"`
	QueueBytes    int64     `json:"queueBytes"`
	Inflight      int64     `json:"inflight"`
}

type BridgeOverview struct {
	Current *BridgeStats        `json:"current"`
	Series  []BridgeSeriesPoint `json:"series"`
}

// BridgeMonitor samples the outbound bridge and keeps a bounded history.
// Each sample reads atomic counters and the active queues.
type BridgeMonitor struct {
	provider BridgeStatser
	opt      hist.Options
	store    *hist.Store[BridgeStats]

	mu          sync.Mutex
	samples     []BridgeStats
	closed      bool
	lastRewrite time.Time
}

func NewBridgeMonitor(provider BridgeStatser, opt hist.Options) *BridgeMonitor {
	if opt.Interval <= 0 {
		opt.Interval = hist.DefaultInterval
	}
	if opt.History <= 0 {
		opt.History = hist.DefaultHistory
	}
	return &BridgeMonitor{
		provider: provider,
		opt:      opt,
		store: hist.NewStore(opt.HistoryFile, func(s BridgeStats) time.Time { return s.Time },
			opt.History, int(time.Minute/opt.Interval)),
	}
}

func (m *BridgeMonitor) maxSamples() int {
	return int(m.opt.History/m.opt.Interval) + 1
}

func (m *BridgeMonitor) Start(ctx context.Context) {
	m.mu.Lock()
	m.samples = trimBridgeSamples(m.store.Load(), m.maxSamples())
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

func (m *BridgeMonitor) sample() {
	st := m.provider.BridgeStats()
	st.Time = time.Now()

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.samples = append(m.samples, st)
	if over := len(m.samples) - m.maxSamples(); over > 0 {
		m.samples = m.samples[over:]
	}
	var rewrite []BridgeStats
	if time.Since(m.lastRewrite) >= time.Hour {
		m.lastRewrite = time.Now()
		rewrite = append([]BridgeStats(nil), m.samples...)
	}
	m.mu.Unlock()

	m.store.Append(st)
	if rewrite != nil {
		m.store.Rewrite(rewrite)
	}
}

func (m *BridgeMonitor) Close() {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	m.store.Close()
}

func (m *BridgeMonitor) Overview(d time.Duration) BridgeOverview {
	if d <= 0 {
		d = 6 * time.Hour
	}
	m.mu.Lock()
	var current *BridgeStats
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
	window := append([]BridgeStats(nil), m.samples[start:]...)
	m.mu.Unlock()

	window = hist.Thin(window, hist.Step(d))
	return BridgeOverview{Current: current, Series: buildBridgeSeries(window)}
}

func trimBridgeSamples(s []BridgeStats, max int) []BridgeStats {
	if len(s) > max {
		return s[len(s)-max:]
	}
	return s
}

func buildBridgeSeries(samples []BridgeStats) []BridgeSeriesPoint {
	out := make([]BridgeSeriesPoint, 0, len(samples))
	for i := 1; i < len(samples); i++ {
		prev, cur := samples[i-1], samples[i]
		p := BridgeSeriesPoint{
			Time:          cur.Time,
			QueueMessages: cur.QueueMessages,
			QueueBytes:    cur.QueueBytes,
			Inflight:      cur.Inflight,
		}
		dt := cur.Time.Sub(prev.Time).Seconds()
		if dt > 0 && cur.Time.Sub(prev.Time) <= hist.SeriesGap {
			if cur.Sent >= prev.Sent {
				v := float64(cur.Sent-prev.Sent) / dt
				p.SentRate = &v
			}
			if cur.Dropped >= prev.Dropped {
				v := float64(cur.Dropped-prev.Dropped) / dt
				p.DroppedRate = &v
			}
		}
		out = append(out, p)
	}
	return out
}
