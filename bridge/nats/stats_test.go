package nats

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBridgeStats(t *testing.T) {
	b, err := New(Config{
		Enabled: true,
		Mode:    "embedded",
		Queue:   QueueOptions{MaxMessages: 10, MaxBytes: 1000},
	}, nil)
	require.NoError(t, err)
	b.drop("queue_full", "tio/dev1/data", nil)
	b.sent.Add(3)
	b.retried.Add(1)

	st := b.BridgeStats()
	assert.Equal(t, uint64(3), st.Sent)
	assert.Equal(t, uint64(1), st.Retried)
	assert.Equal(t, uint64(1), st.Dropped)
	assert.Equal(t, uint64(1), st.DroppedByReason["queue_full"])
	assert.Equal(t, 10, st.QueueMaxMessages)
	assert.Equal(t, int64(1000), st.QueueMaxBytes)
	assert.Equal(t, "embedded", st.Mode)
	assert.False(t, st.JetStream)
}
