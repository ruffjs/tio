package nats

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	hist "ruff.io/tio/pkg/monitor"
)

type fakeBridgeStats struct{ st BridgeStats }

func (f fakeBridgeStats) BridgeStats() BridgeStats { return f.st }

func TestBuildBridgeSeries(t *testing.T) {
	now := time.Now()
	out := buildBridgeSeries([]BridgeStats{
		{Time: now.Add(-15 * time.Second), Sent: 10, Dropped: 1},
		{Time: now, Sent: 25, Dropped: 4, QueueMessages: 2, Inflight: 1},
	})
	require.Len(t, out, 1)
	require.NotNil(t, out[0].SentRate)
	require.NotNil(t, out[0].DroppedRate)
	assert.InDelta(t, 1.0, *out[0].SentRate, 0.001)
	assert.InDelta(t, 0.2, *out[0].DroppedRate, 0.001)
	assert.Equal(t, 2, out[0].QueueMessages)
	assert.Equal(t, int64(1), out[0].Inflight)
}

func TestBridgeMonitorOverviewAndPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bridge.jsonl")
	fake := fakeBridgeStats{st: BridgeStats{
		Mode: "embedded", JetStream: true, QueueMessages: 5, Sent: 100, Dropped: 2,
	}}
	m := NewBridgeMonitor(fake, hist.Options{HistoryFile: path})
	m.sample()
	require.Len(t, m.samples, 1)
	ov := m.Overview(time.Hour)
	require.NotNil(t, ov.Current)
	assert.Equal(t, 5, ov.Current.QueueMessages)
	assert.True(t, ov.Current.JetStream)
	m.Close()

	st := hist.NewStore(path, func(s BridgeStats) time.Time { return s.Time }, 24*time.Hour, 4)
	got := st.Load()
	st.Close()
	require.Len(t, got, 1)
	assert.Equal(t, uint64(100), got[0].Sent)
}
