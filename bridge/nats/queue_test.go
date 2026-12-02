package nats

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type queueDrop struct {
	reason string
	topic  string
}

type dropRecorder struct {
	mu    sync.Mutex
	drops []queueDrop
}

func (r *dropRecorder) drop(reason, topic string) {
	r.dropErr(reason, topic, nil)
}

func (r *dropRecorder) dropErr(reason, topic string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.drops = append(r.drops, queueDrop{reason: reason, topic: topic})
}

func (r *dropRecorder) all() []queueDrop {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]queueDrop(nil), r.drops...)
}

func newTestQueue(maxMessages int, maxBytes int64) (*memQueue, *dropRecorder) {
	rec := &dropRecorder{}
	return newMemQueue(maxMessages, maxBytes, rec.drop, func(int) {}), rec
}

func qmsg(topic, payload string) queuedMsg {
	return queuedMsg{subject: "s." + topic, topic: topic, payload: []byte(payload)}
}

func popAll(t *testing.T, q *memQueue) []queuedMsg {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	var out []queuedMsg
	for {
		msg, ok := q.pop(ctx)
		if !ok {
			return out
		}
		out = append(out, msg)
	}
}

func TestQueueFIFO(t *testing.T) {
	q, _ := newTestQueue(10, 1<<20)
	require.True(t, q.push(qmsg("1", "a")))
	require.True(t, q.push(qmsg("2", "b")))
	require.True(t, q.push(qmsg("3", "c")))
	q.close()

	got := popAll(t, q)
	require.Len(t, got, 3)
	require.Equal(t, []string{"1", "2", "3"}, []string{got[0].topic, got[1].topic, got[2].topic})
}

func TestQueueDropsOldestOnMaxMessages(t *testing.T) {
	q, rec := newTestQueue(2, 1<<20)
	require.True(t, q.push(qmsg("1", "a")))
	require.True(t, q.push(qmsg("2", "b")))
	require.True(t, q.push(qmsg("3", "c")))
	q.close()

	drops := rec.all()
	require.Len(t, drops, 1)
	require.Equal(t, "queue_full", drops[0].reason)
	require.Equal(t, "1", drops[0].topic)
	got := popAll(t, q)
	require.Len(t, got, 2)
	require.Equal(t, "2", got[0].topic)
	require.Equal(t, "3", got[1].topic)
}

func TestQueueDropsOldestOnMaxBytes(t *testing.T) {
	q, rec := newTestQueue(10, 10)
	require.True(t, q.push(qmsg("1", "12345"))) // 6 bytes
	require.True(t, q.push(qmsg("2", "12345"))) // 12 > 10, drop first
	q.close()

	require.Len(t, rec.all(), 1)
	require.Equal(t, "queue_full", rec.all()[0].reason)
	got := popAll(t, q)
	require.Len(t, got, 1)
	require.Equal(t, "2", got[0].topic)
}

func TestQueueRejectsTooLarge(t *testing.T) {
	q, rec := newTestQueue(10, 5)
	require.False(t, q.push(qmsg("big", "12345"))) // subject + payload > 5
	require.Len(t, rec.all(), 1)
	require.Equal(t, "too_large", rec.all()[0].reason)
	require.Zero(t, q.len())
}

func TestQueuePushAfterClose(t *testing.T) {
	q, rec := newTestQueue(10, 1<<20)
	q.close()
	require.False(t, q.push(qmsg("1", "a")))
	require.Equal(t, "stopped", rec.all()[0].reason)
}

func TestQueuePopAfterCloseDrains(t *testing.T) {
	q, _ := newTestQueue(10, 1<<20)
	require.True(t, q.push(qmsg("1", "a")))
	require.True(t, q.push(qmsg("2", "b")))
	q.close()

	require.Len(t, popAll(t, q), 2)
}

func TestQueuePopCancels(t *testing.T) {
	q, _ := newTestQueue(10, 1<<20)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, ok := q.pop(ctx)
	require.False(t, ok)
}

func TestQueueDiscard(t *testing.T) {
	q, rec := newTestQueue(10, 1<<20)
	require.True(t, q.push(qmsg("1", "a")))
	require.True(t, q.push(qmsg("2", "b")))
	q.discard("stopped")

	require.Zero(t, q.len())
	require.Equal(t, []string{"1", "2"}, []string{rec.all()[0].topic, rec.all()[1].topic})
	require.Equal(t, "stopped", rec.all()[0].reason)
}

func TestQueueConcurrentPushPop(t *testing.T) {
	q, _ := newTestQueue(1000, 1<<20)
	ctx, cancel := context.WithCancel(t.Context())

	var pushers sync.WaitGroup
	for i := 0; i < 8; i++ {
		pushers.Go(func() {
			for j := 0; j < 100; j++ {
				q.push(qmsg("t", "payload"))
			}
		})
	}

	popDone := make(chan struct{})
	go func() {
		defer close(popDone)
		for ctx.Err() == nil {
			if _, ok := q.pop(ctx); !ok {
				return
			}
		}
	}()

	pushers.Wait()
	cancel()
	<-popDone
	q.discard("stopped")
}

func TestQueueRingWrapAroundAndZeroesSlots(t *testing.T) {
	q, rec := newTestQueue(4, 1<<20)
	ctx := t.Context()

	require.True(t, q.push(qmsg("1", "a")))
	require.True(t, q.push(qmsg("2", "b")))
	require.True(t, q.push(qmsg("3", "c")))

	m, ok := q.pop(ctx)
	require.True(t, ok)
	require.Equal(t, "1", m.topic)
	m, ok = q.pop(ctx)
	require.True(t, ok)
	require.Equal(t, "2", m.topic)

	// Wrap tail past end of backing slice without growing beyond capacity 4.
	require.True(t, q.push(qmsg("4", "d")))
	require.True(t, q.push(qmsg("5", "e")))
	require.True(t, q.push(qmsg("6", "f")))
	// Adding a 5th live element drops oldest ("3").
	require.True(t, q.push(qmsg("7", "g")))
	require.Len(t, rec.all(), 1)
	require.Equal(t, "3", rec.all()[0].topic)

	// Pop two items, then verify freed slots were zeroed and remaining order holds.
	m, ok = q.pop(ctx)
	require.True(t, ok)
	require.Equal(t, "4", m.topic)
	m, ok = q.pop(ctx)
	require.True(t, ok)
	require.Equal(t, "5", m.topic)

	q.mu.Lock()
	var liveSlots, zeroSlots int
	for _, slot := range q.buf {
		if slot.topic == "" && slot.subject == "" && slot.payload == nil {
			zeroSlots++
		} else {
			liveSlots++
		}
	}
	q.mu.Unlock()
	require.Equal(t, 2, liveSlots)
	require.Equal(t, 2, zeroSlots)

	q.close()
	rest := popAll(t, q)
	require.Len(t, rest, 2)
	require.Equal(t, []string{"6", "7"}, []string{rest[0].topic, rest[1].topic})
}
