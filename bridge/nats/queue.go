package nats

import (
	"context"
	"sync"
)

type queuedMsg struct {
	subject string
	topic   string
	payload []byte
}

// memQueue is a bounded FIFO. Push never blocks: when a limit is reached the
// oldest message is dropped. Callbacks run without the lock held.
type memQueue struct {
	mu          sync.Mutex
	items       []queuedMsg
	byteCount   int64
	maxMessages int
	maxBytes    int64
	closed      bool

	notify  chan struct{}
	onDrop  func(reason, topic string)
	onDepth func(int)
}

func newMemQueue(maxMessages int, maxBytes int64,
	onDrop func(reason, topic string), onDepth func(int)) *memQueue {
	q := &memQueue{
		maxMessages: maxMessages,
		maxBytes:    maxBytes,
		notify:      make(chan struct{}, 1),
		onDrop:      onDrop,
		onDepth:     onDepth,
	}
	if q.maxMessages < 1 {
		q.maxMessages = 1
	}
	if q.maxBytes < 1 {
		q.maxBytes = 1
	}
	return q
}

func (q *memQueue) msgSize(msg queuedMsg) int64 {
	return int64(len(msg.payload) + len(msg.subject))
}

func (q *memQueue) push(msg queuedMsg) bool {
	size := q.msgSize(msg)

	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		q.onDrop("stopped", msg.topic)
		return false
	}
	if size > q.maxBytes {
		q.mu.Unlock()
		q.onDrop("too_large", msg.topic)
		return false
	}

	var dropped []queuedMsg
	for len(q.items) >= q.maxMessages || q.byteCount+size > q.maxBytes {
		old := q.items[0]
		dropped = append(dropped, old)
		q.byteCount -= q.msgSize(old)
		q.items = q.items[1:]
	}
	q.items = append(q.items, msg)
	q.byteCount += size
	depth := len(q.items)
	q.mu.Unlock()

	for _, old := range dropped {
		q.onDrop("queue_full", old.topic)
	}
	q.onDepth(depth)
	select {
	case q.notify <- struct{}{}:
	default:
	}
	return true
}

func (q *memQueue) pop(ctx context.Context) (queuedMsg, bool) {
	for {
		if ctx.Err() != nil {
			return queuedMsg{}, false
		}

		q.mu.Lock()
		if len(q.items) > 0 {
			msg := q.items[0]
			q.items = q.items[1:]
			q.byteCount -= q.msgSize(msg)
			depth := len(q.items)
			q.mu.Unlock()
			q.onDepth(depth)
			return msg, true
		}
		if q.closed {
			q.mu.Unlock()
			return queuedMsg{}, false
		}
		q.mu.Unlock()

		select {
		case <-q.notify:
		case <-ctx.Done():
			return queuedMsg{}, false
		}
	}
}

func (q *memQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

func (q *memQueue) discard(reason string) {
	q.mu.Lock()
	remaining := q.items
	q.items = nil
	q.byteCount = 0
	q.mu.Unlock()

	for _, msg := range remaining {
		q.onDrop(reason, msg.topic)
	}
	q.onDepth(0)
}

func (q *memQueue) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items)
}

func (q *memQueue) stats() (int, int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items), q.byteCount
}
