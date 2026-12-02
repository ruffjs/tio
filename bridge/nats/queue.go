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

// memQueue is a bounded ring-buffer FIFO. Push never blocks: when a limit is
// reached the oldest message is dropped. Callbacks run without the lock held.
type memQueue struct {
	mu          sync.Mutex
	buf         []queuedMsg
	head        int
	count       int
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

func (q *memQueue) growLocked() {
	newCap := len(q.buf) * 2
	if newCap == 0 {
		newCap = min(q.maxMessages, 64)
	}
	if newCap > q.maxMessages {
		newCap = q.maxMessages
	}
	next := make([]queuedMsg, newCap)
	if q.count > 0 {
		n := copy(next, q.buf[q.head:])
		if n < q.count {
			copy(next[n:], q.buf[:q.count-n])
		}
	}
	q.buf = next
	q.head = 0
}

func (q *memQueue) popOldestLocked() queuedMsg {
	msg := q.buf[q.head]
	q.buf[q.head] = queuedMsg{} // zero slot so payload bytes can be collected immediately
	q.head = (q.head + 1) % len(q.buf)
	q.count--
	q.byteCount -= q.msgSize(msg)
	return msg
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
	for q.count > 0 && (q.count >= q.maxMessages || q.byteCount+size > q.maxBytes) {
		dropped = append(dropped, q.popOldestLocked())
	}
	if q.count == len(q.buf) {
		q.growLocked()
	}
	tail := (q.head + q.count) % len(q.buf)
	q.buf[tail] = msg
	q.count++
	q.byteCount += size
	depth := q.count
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
		if q.count > 0 {
			msg := q.popOldestLocked()
			depth := q.count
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
	remaining := make([]queuedMsg, 0, q.count)
	for q.count > 0 {
		remaining = append(remaining, q.popOldestLocked())
	}
	q.head = 0
	q.mu.Unlock()

	for _, msg := range remaining {
		q.onDrop(reason, msg.topic)
	}
	q.onDepth(0)
}

func (q *memQueue) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.count
}

func (q *memQueue) stats() (int, int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.count, q.byteCount
}
