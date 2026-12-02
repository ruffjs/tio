package monitor

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wind-c/comqtt/v2/mqtt/system"

	hist "ruff.io/tio/pkg/monitor"
)

func TestHistoryStoreRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mqtt.jsonl")
	timeOf := func(s MQTTStats) time.Time { return s.Time }
	now := time.Now()

	st := hist.NewStore(path, timeOf, 24*time.Hour, 4)
	for i := 0; i < 3; i++ {
		st.Append(MQTTStats{Time: now.Add(time.Duration(i) * time.Second), Connected: int64(i)})
	}
	st.Append(MQTTStats{Time: now.Add(3 * time.Second), Connected: 3}) // triggers flush
	st.Close()

	st2 := hist.NewStore(path, timeOf, 24*time.Hour, 4)
	got := st2.Load()
	st2.Close()
	require.Len(t, got, 4)
	assert.Equal(t, int64(3), got[3].Connected)
}

func TestHistoryStoreDropsExpired(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mqtt.jsonl")
	timeOf := func(s MQTTStats) time.Time { return s.Time }
	st := hist.NewStore(path, timeOf, time.Hour, 1)
	st.Append(MQTTStats{Time: time.Now().Add(-2 * time.Hour)})
	st.Append(MQTTStats{Time: time.Now()})
	st.Close()

	st2 := hist.NewStore(path, timeOf, time.Hour, 1)
	got := st2.Load()
	st2.Close()
	require.Len(t, got, 1)
}

func TestMQTTOverviewRates(t *testing.T) {
	now := time.Now()
	m := &MQTTMonitor{samples: []MQTTStats{
		{Time: now.Add(-15 * time.Second), MsgIn: 10, MsgOut: 20, BytesIn: 100, BytesOut: 200},
		{Time: now, MsgIn: 25, MsgOut: 50, BytesIn: 250, BytesOut: 500},
	}}
	ov := m.Overview(time.Hour)
	require.NotNil(t, ov.Current)
	require.Len(t, ov.Series, 1)
	p := ov.Series[0]
	require.NotNil(t, p.MsgInRate)
	require.NotNil(t, p.MsgOutRate)
	assert.InDelta(t, 1.0, *p.MsgInRate, 0.001) // 15 msgs / 15s
	assert.InDelta(t, 2.0, *p.MsgOutRate, 0.001)
}

func TestMQTTOverviewLeavesGapAfterRestart(t *testing.T) {
	now := time.Now()
	m := &MQTTMonitor{samples: []MQTTStats{
		{Time: now.Add(-10 * time.Minute), MsgIn: 10},
		{Time: now, MsgIn: 20},
	}}
	ov := m.Overview(24 * time.Hour)
	require.Len(t, ov.Series, 1)
	assert.Nil(t, ov.Series[0].MsgInRate)
}

func TestThinSamplesKeepsLast(t *testing.T) {
	in := []int{1, 2, 3, 4, 5, 6, 7}
	out := hist.Thin(in, 3)
	assert.Equal(t, []int{1, 4, 7}, out)
}

func TestMQTTMonitorSampleAndClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mqtt.jsonl")
	info := &system.Info{Version: "test", ClientsConnected: 7, MessagesReceived: 10}
	m := New(func() *system.Info { return info }, hist.Options{HistoryFile: path})
	m.sample()
	require.Len(t, m.samples, 1)
	assert.Equal(t, int64(7), m.samples[0].Connected)
	m.Close()

	st := hist.NewStore(path, func(s MQTTStats) time.Time { return s.Time }, 24*time.Hour, 4)
	got := st.Load()
	st.Close()
	require.Len(t, got, 1)
	assert.Equal(t, int64(10), got[0].MsgIn)
}

func gatherMetricValue(t *testing.T, name string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, mf := range families {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			if c := m.GetCounter(); c != nil {
				return c.GetValue()
			}
			if g := m.GetGauge(); g != nil {
				return g.GetValue()
			}
		}
	}
	return 0
}

func TestMQTTMonitorUpdatesPrometheusMetrics(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mqtt-prom.jsonl")
	info := &system.Info{
		Version:          "v2.6.7",
		Started:          1000,
		Uptime:           10,
		ClientsConnected: 42,
		Subscriptions:    120,
		Inflight:         7,
		MessagesReceived: 50,
		MessagesDropped:  2,
	}
	m := New(func() *system.Info { return info }, hist.Options{HistoryFile: path})
	defer m.Close()

	baseRecv := gatherMetricValue(t, "mqtt_broker_messages_received_total")
	baseDrop := gatherMetricValue(t, "mqtt_broker_messages_dropped_total")

	m.sample()
	assert.Equal(t, float64(42), gatherMetricValue(t, "mqtt_broker_clients_connected"))
	assert.Equal(t, float64(7), gatherMetricValue(t, "mqtt_broker_inflight_messages"))
	assert.Equal(t, float64(120), gatherMetricValue(t, "mqtt_broker_subscriptions"))
	assert.Equal(t, baseRecv+50, gatherMetricValue(t, "mqtt_broker_messages_received_total"))
	assert.Equal(t, baseDrop+2, gatherMetricValue(t, "mqtt_broker_messages_dropped_total"))

	info.ClientsConnected = 30
	info.Inflight = 3
	info.Subscriptions = 90
	info.MessagesReceived = 75
	info.MessagesDropped = 5
	m.sample()

	assert.Equal(t, float64(30), gatherMetricValue(t, "mqtt_broker_clients_connected"))
	assert.Equal(t, float64(3), gatherMetricValue(t, "mqtt_broker_inflight_messages"))
	assert.Equal(t, float64(90), gatherMetricValue(t, "mqtt_broker_subscriptions"))
	assert.Equal(t, baseRecv+75, gatherMetricValue(t, "mqtt_broker_messages_received_total"))
	assert.Equal(t, baseDrop+5, gatherMetricValue(t, "mqtt_broker_messages_dropped_total"))

	// Simulated counter reset/drop should not panic.
	info.MessagesReceived = 10
	m.sample()
	assert.Equal(t, baseRecv+75, gatherMetricValue(t, "mqtt_broker_messages_received_total"))
}
