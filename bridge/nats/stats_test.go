package nats

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBridgeStats(t *testing.T) {
	b, err := New(Config{
		Enabled:   true,
		Mode:      "embedded",
		Queue:     QueueOptions{MaxMessages: 2, MaxBytes: 4},
		JetStream: JetStreamOptions{Enabled: true},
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
	assert.Equal(t, 4, st.QueueMaxMessages)
	assert.Equal(t, int64(8), st.QueueMaxBytes)
	assert.Equal(t, "embedded", st.Mode)
	assert.True(t, st.JetStream)

	for range 2 {
		require.True(t, b.coreQueue.push(queuedMsg{subject: "a", payload: []byte("x")}))
		require.True(t, b.queue.push(queuedMsg{subject: "b", payload: []byte("y")}))
	}
	st = b.BridgeStats()
	assert.Equal(t, st.QueueMaxMessages, st.QueueMessages)
	assert.Equal(t, st.QueueMaxBytes, st.QueueBytes)
}

func TestBridgeStatsCoreOnly(t *testing.T) {
	b, err := New(Config{Queue: QueueOptions{MaxMessages: 2, MaxBytes: 4}}, nil)
	require.NoError(t, err)

	st := b.BridgeStats()
	assert.False(t, st.JetStream)
	assert.Equal(t, 2, st.QueueMaxMessages)
	assert.Equal(t, int64(4), st.QueueMaxBytes)
}
