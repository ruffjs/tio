package shadow

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"ruff.io/tio/connector"
)

const (
	defaultPresenceFlushInterval = 50 * time.Millisecond
	defaultPresenceBatchSize     = 100
	presenceFlushTimeout         = 10 * time.Second
)

// presenceBatcher coalesces presence events by thing id and writes the latest
// state in batches. The broker calls Submit from its presence hook, so Submit
// must stay non-blocking even when the database is slow.
type presenceBatcher struct {
	repo      Repo
	cache     Cache
	interval  time.Duration
	batchSize int
	ctx       context.Context

	mu      sync.Mutex
	pending map[string]connector.ClientInfo
	closed  bool

	wake chan struct{}
	wg   sync.WaitGroup
}

func newPresenceBatcher(ctx context.Context, repo Repo, cache Cache, interval time.Duration, batchSize int) *presenceBatcher {
	if ctx == nil {
		ctx = context.Background()
	}
	if interval <= 0 {
		interval = defaultPresenceFlushInterval
	}
	if batchSize <= 0 {
		batchSize = defaultPresenceBatchSize
	}
	b := &presenceBatcher{
		repo:      repo,
		cache:     cache,
		interval:  interval,
		batchSize: batchSize,
		ctx:       ctx,
		pending:   make(map[string]connector.ClientInfo),
		wake:      make(chan struct{}, 1),
	}
	b.wg.Add(1)
	go b.loop()
	return b
}

func (b *presenceBatcher) Submit(ci connector.ClientInfo) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	// The latest event for a thing wins. A batch is bounded by the number of
	// things, not by the number of connect/disconnect events.
	b.pending[ci.ClientId] = ci
	n := len(b.pending)
	b.mu.Unlock()
	if n >= b.batchSize {
		b.signal()
	}
}

func (b *presenceBatcher) signal() {
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

func (b *presenceBatcher) loop() {
	defer b.wg.Done()
	t := time.NewTicker(b.interval)
	defer t.Stop()
	for {
		select {
		case <-b.ctx.Done():
			for b.hasPending() {
				b.flush(true)
			}
			b.mu.Lock()
			b.closed = true
			b.mu.Unlock()
			return
		case <-t.C:
			b.flush(false)
		case <-b.wake:
			b.flush(false)
		}
	}
}

func (b *presenceBatcher) flush(final bool) {
	b.mu.Lock()
	if len(b.pending) == 0 {
		b.mu.Unlock()
		return
	}
	// Take only one bounded slice per flush. A slow database must not turn the
	// whole pending map into a single multi-second transaction.
	n := min(b.batchSize, len(b.pending))
	batch := make([]connector.ClientInfo, 0, n)
	for key, ci := range b.pending {
		batch = append(batch, ci)
		delete(b.pending, key)
		if len(batch) >= n {
			break
		}
	}
	remaining := len(b.pending)
	b.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), presenceFlushTimeout)
	defer cancel()
	if err := b.repo.UpdateConnStatus(ctx, batch, false); err != nil {
		slog.Error("batch update conn error", "count", len(batch), "error", err)
		if !final {
			b.requeue(batch)
			time.Sleep(time.Second)
		}
		return
	}
	for _, ci := range batch {
		b.cache.Del(ci.ClientId)
	}
	if remaining >= b.batchSize {
		b.signal()
	}
}

func (b *presenceBatcher) hasPending() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.pending) > 0
}

func (b *presenceBatcher) requeue(batch []connector.ClientInfo) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	for _, ci := range batch {
		if _, ok := b.pending[ci.ClientId]; !ok {
			b.pending[ci.ClientId] = ci
		}
	}
}

func (b *presenceBatcher) Wait() {
	b.wg.Wait()
}
