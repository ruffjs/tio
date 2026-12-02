package nats

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

type fakePublisher struct {
	mu       sync.Mutex
	calls    int
	subjects []string
	fn       func(ctx context.Context, attempt int, subject string, payload []byte) error
}

func (f *fakePublisher) Publish(ctx context.Context, subject string, payload []byte) error {
	f.mu.Lock()
	f.calls++
	attempt := f.calls
	f.subjects = append(f.subjects, subject)
	fn := f.fn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, attempt, subject, payload)
	}
	return nil
}

func (f *fakePublisher) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func runWorker(t *testing.T, w *queueWorker, ctx context.Context) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.run(ctx)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not stop")
	}
}

func newTestWorker(q *memQueue, p publisher, rec *dropRecorder) *queueWorker {
	w := newQueueWorker(q, p, rec.dropErr)
	w.retryDelay = time.Millisecond
	return w
}

func bridgeMetricValue(t *testing.T, family, bridge string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, mf := range families {
		if mf.GetName() != family {
			continue
		}
		for _, metric := range mf.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "bridge" && label.GetValue() == bridge {
					if c := metric.GetCounter(); c != nil {
						return c.GetValue()
					}
					if g := metric.GetGauge(); g != nil {
						return g.GetValue()
					}
				}
			}
		}
	}
	return 0
}

func TestWorkerPublishesInOrder(t *testing.T) {
	q, _ := newTestQueue(10, 1<<20)
	for _, topic := range []string{"1", "2", "3"} {
		require.True(t, q.push(qmsg(topic, "payload")))
	}
	q.close()

	pub := &fakePublisher{}
	sentBefore := bridgeMetricValue(t, "bridge_sent_total", bridgeName)
	runWorker(t, newTestWorker(q, pub, &dropRecorder{}), t.Context())

	require.Equal(t, 3, pub.callCount())
	require.Equal(t, []string{"s.1", "s.2", "s.3"}, pub.subjects)
	require.Equal(t, sentBefore+3, bridgeMetricValue(t, "bridge_sent_total", bridgeName))
}

func TestWorkerRetriesTransientError(t *testing.T) {
	q, _ := newTestQueue(10, 1<<20)
	require.True(t, q.push(qmsg("retry", "payload")))
	q.close()

	pub := &fakePublisher{fn: func(ctx context.Context, attempt int, subject string, payload []byte) error {
		if attempt == 1 {
			return nats.ErrTimeout
		}
		return nil
	}}
	retriedBefore := bridgeMetricValue(t, "bridge_retried_total", bridgeName)
	runWorker(t, newTestWorker(q, pub, &dropRecorder{}), t.Context())

	require.Equal(t, 2, pub.callCount())
	require.Equal(t, retriedBefore+1, bridgeMetricValue(t, "bridge_retried_total", bridgeName))
}

func TestWorkerDropsPermanentError(t *testing.T) {
	q, _ := newTestQueue(10, 1<<20)
	require.True(t, q.push(qmsg("bad", "payload")))
	require.True(t, q.push(qmsg("good", "payload")))
	q.close()

	pub := &fakePublisher{fn: func(ctx context.Context, attempt int, subject string, payload []byte) error {
		if subject == "s.bad" {
			return nats.ErrMaxPayload
		}
		return nil
	}}
	rec := &dropRecorder{}
	runWorker(t, newTestWorker(q, pub, rec), t.Context())

	require.Equal(t, 2, pub.callCount())
	require.Len(t, rec.all(), 1)
	require.Equal(t, "publish", rec.all()[0].reason)
	require.Equal(t, "bad", rec.all()[0].topic)
}

func TestWorkerDropsUnknownErrorAfterFiveAttempts(t *testing.T) {
	q, _ := newTestQueue(10, 1<<20)
	require.True(t, q.push(qmsg("weird", "payload")))
	q.close()

	pub := &fakePublisher{fn: func(ctx context.Context, attempt int, subject string, payload []byte) error {
		return errors.New("unexpected")
	}}
	rec := &dropRecorder{}
	runWorker(t, newTestWorker(q, pub, rec), t.Context())

	require.Equal(t, 5, pub.callCount())
	require.Len(t, rec.all(), 1)
	require.Equal(t, "publish", rec.all()[0].reason)
}

func TestWorkerCancelsOnContext(t *testing.T) {
	q, _ := newTestQueue(10, 1<<20)
	require.True(t, q.push(qmsg("slow", "payload")))

	ctx, cancel := context.WithCancel(t.Context())
	started := make(chan struct{}, 1)
	pub := &fakePublisher{fn: func(ctx context.Context, attempt int, subject string, payload []byte) error {
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return ctx.Err()
	}}
	rec := &dropRecorder{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		newTestWorker(q, pub, rec).run(ctx)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("worker did not start publishing")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not stop after context cancel")
	}

	require.Len(t, rec.all(), 1)
	require.Equal(t, "stopped", rec.all()[0].reason)
}

func TestIsPermanentPublishError(t *testing.T) {
	for _, err := range []error{
		nats.ErrMaxPayload,
		nats.ErrBadSubject,
		nats.ErrNoStreamResponse,
		nats.ErrJetStreamNotEnabled,
		nats.ErrInvalidJSAck,
		&nats.APIError{Code: 400, ErrorCode: 10059, Description: "no stream"},
	} {
		require.True(t, isPermanentPublishError(err), "%v", err)
	}
	require.False(t, isPermanentPublishError(nats.ErrTimeout))
	require.False(t, isPermanentPublishError(errors.New("transient")))
	require.False(t, isPermanentPublishError(&nats.APIError{Code: 503, ErrorCode: 10023, Description: "storage pressure"}))
}

func TestWorkerRetriesTransientAPIError(t *testing.T) {
	q, _ := newTestQueue(10, 1<<20)
	require.True(t, q.push(qmsg("api", "payload")))
	q.close()

	pub := &fakePublisher{fn: func(ctx context.Context, attempt int, subject string, payload []byte) error {
		if attempt == 1 {
			return &nats.APIError{Code: 503, ErrorCode: 10023, Description: "storage pressure"}
		}
		return nil
	}}
	runWorker(t, newTestWorker(q, pub, &dropRecorder{}), t.Context())

	require.Equal(t, 2, pub.callCount())
}

type fakeFuture struct {
	waitFn func(ctx context.Context) error
}

func (f fakeFuture) Wait(ctx context.Context) error {
	return f.waitFn(ctx)
}

type fakeAsyncPublisher struct {
	mu           sync.Mutex
	asyncCalls   int
	syncCalls    int
	asyncSubjects []string
	syncSubjects []string
	asyncFn      func(call int, subject string, payload []byte) (publishFuture, error)
	syncFn       func(ctx context.Context, call int, subject string, payload []byte) error
}

func (f *fakeAsyncPublisher) Publish(ctx context.Context, subject string, payload []byte) error {
	f.mu.Lock()
	f.syncCalls++
	call := f.syncCalls
	f.syncSubjects = append(f.syncSubjects, subject)
	fn := f.syncFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, call, subject, payload)
	}
	return nil
}

func (f *fakeAsyncPublisher) PublishAsync(subject string, payload []byte) (publishFuture, error) {
	f.mu.Lock()
	f.asyncCalls++
	call := f.asyncCalls
	f.asyncSubjects = append(f.asyncSubjects, subject)
	fn := f.asyncFn
	f.mu.Unlock()
	if fn != nil {
		return fn(call, subject, payload)
	}
	return fakeFuture{waitFn: func(context.Context) error { return nil }}, nil
}

func (f *fakeAsyncPublisher) counts() (asyncCalls, syncCalls int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.asyncCalls, f.syncCalls
}

func TestWorkerAsyncPipelining(t *testing.T) {
	q, _ := newTestQueue(32, 1<<20)
	for _, topic := range []string{"1", "2", "3", "4", "5", "6"} {
		require.True(t, q.push(qmsg(topic, "payload")))
	}
	q.close()

	var curInflight, maxSeen atomic.Int64
	gate := make(chan struct{})
	allThreeStarted := make(chan struct{})
	var threeOnce sync.Once
	pub := &fakeAsyncPublisher{
		asyncFn: func(call int, subject string, payload []byte) (publishFuture, error) {
			if curInflight.Add(1) == 3 {
				threeOnce.Do(func() { close(allThreeStarted) })
			}
			for {
				prev := maxSeen.Load()
				cur := curInflight.Load()
				if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
					break
				}
			}
			return fakeFuture{waitFn: func(ctx context.Context) error {
				select {
				case <-gate:
				case <-ctx.Done():
					return ctx.Err()
				}
				curInflight.Add(-1)
				return nil
			}}, nil
		},
	}

	w := newTestWorker(q, pub, &dropRecorder{})
	w.maxInflight = 3
	var inflightMetric atomic.Int64
	var sent atomic.Int64
	w.onInflightDelta = func(d int64) { inflightMetric.Add(d) }
	w.onSent = func() { sent.Add(1) }

	done := make(chan struct{})
	go func() {
		defer close(done)
		w.run(t.Context())
	}()

	select {
	case <-allThreeStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("expected async pipelining of 3 inflight publishes")
	}
	require.Equal(t, int64(3), inflightMetric.Load())
	close(gate)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not finish")
	}

	ac, sc := pub.counts()
	require.Equal(t, 6, ac)
	require.Equal(t, 0, sc)
	require.Equal(t, int64(6), sent.Load())
	require.Equal(t, int64(0), inflightMetric.Load())
	require.LessOrEqual(t, maxSeen.Load(), int64(3))
	require.Greater(t, maxSeen.Load(), int64(1))
	require.Equal(t, []string{"s.1", "s.2", "s.3", "s.4", "s.5", "s.6"}, pub.asyncSubjects)
}

func TestWorkerAsyncRetriesTransientAndAPIError(t *testing.T) {
	q, _ := newTestQueue(8, 1<<20)
	require.True(t, q.push(qmsg("timeout", "p1")))
	require.True(t, q.push(qmsg("api503", "p2")))
	q.close()

	pub := &fakeAsyncPublisher{
		asyncFn: func(call int, subject string, payload []byte) (publishFuture, error) {
			return fakeFuture{waitFn: func(context.Context) error {
				if subject == "s.timeout" {
					return nats.ErrTimeout
				}
				return &nats.APIError{Code: 503, ErrorCode: 10023, Description: "storage pressure"}
			}}, nil
		},
	}

	w := newTestWorker(q, pub, &dropRecorder{})
	w.maxInflight = 4
	var sent, retried atomic.Int64
	w.onSent = func() { sent.Add(1) }
	w.onRetry = func() { retried.Add(1) }
	runWorker(t, w, t.Context())

	ac, sc := pub.counts()
	require.Equal(t, 2, ac)
	require.Equal(t, 2, sc)
	require.Equal(t, int64(2), sent.Load())
	require.Equal(t, int64(2), retried.Load())
}

func TestWorkerAsyncDropsPermanentError(t *testing.T) {
	q, _ := newTestQueue(8, 1<<20)
	require.True(t, q.push(qmsg("bad", "p1")))
	require.True(t, q.push(qmsg("good", "p2")))
	q.close()

	pub := &fakeAsyncPublisher{
		asyncFn: func(call int, subject string, payload []byte) (publishFuture, error) {
			if subject == "s.bad" {
				return fakeFuture{waitFn: func(context.Context) error { return nats.ErrMaxPayload }}, nil
			}
			return fakeFuture{waitFn: func(context.Context) error { return nil }}, nil
		},
	}

	rec := &dropRecorder{}
	w := newTestWorker(q, pub, rec)
	w.maxInflight = 4
	var sent atomic.Int64
	w.onSent = func() { sent.Add(1) }
	runWorker(t, w, t.Context())

	require.Equal(t, int64(1), sent.Load())
	require.Len(t, rec.all(), 1)
	require.Equal(t, "publish", rec.all()[0].reason)
	require.Equal(t, "bad", rec.all()[0].topic)
}

func TestWorkerAsyncDropsUnknownErrorAfterFiveAttempts(t *testing.T) {
	q, _ := newTestQueue(8, 1<<20)
	require.True(t, q.push(qmsg("weird", "p")))
	q.close()

	pub := &fakeAsyncPublisher{
		asyncFn: func(call int, subject string, payload []byte) (publishFuture, error) {
			return fakeFuture{waitFn: func(context.Context) error { return errors.New("weird async") }}, nil
		},
		syncFn: func(ctx context.Context, call int, subject string, payload []byte) error {
			return errors.New("weird sync")
		},
	}

	rec := &dropRecorder{}
	w := newTestWorker(q, pub, rec)
	w.maxInflight = 4
	runWorker(t, w, t.Context())

	ac, sc := pub.counts()
	require.Equal(t, 1, ac)
	require.Equal(t, 4, sc) // 1 async + 4 sync = 5 total attempts
	require.Len(t, rec.all(), 1)
	require.Equal(t, "publish", rec.all()[0].reason)
}

func TestWorkerAsyncHandlesImmediatePublishAsyncError(t *testing.T) {
	q, _ := newTestQueue(8, 1<<20)
	require.True(t, q.push(qmsg("perm", "p1")))
	require.True(t, q.push(qmsg("trans", "p2")))
	q.close()

	pub := &fakeAsyncPublisher{
		asyncFn: func(call int, subject string, payload []byte) (publishFuture, error) {
			if subject == "s.perm" {
				return nil, nats.ErrBadSubject
			}
			return nil, nats.ErrTimeout
		},
	}

	rec := &dropRecorder{}
	w := newTestWorker(q, pub, rec)
	w.maxInflight = 4
	var sent, retried atomic.Int64
	w.onSent = func() { sent.Add(1) }
	w.onRetry = func() { retried.Add(1) }
	runWorker(t, w, t.Context())

	ac, sc := pub.counts()
	require.Equal(t, 2, ac)
	require.Equal(t, 1, sc)
	require.Equal(t, int64(1), sent.Load())
	require.Equal(t, int64(1), retried.Load())
	require.Len(t, rec.all(), 1)
	require.Equal(t, "publish", rec.all()[0].reason)
	require.Equal(t, "perm", rec.all()[0].topic)
}

func TestWorkerAsyncCancelsWithInflightMessages(t *testing.T) {
	q, _ := newTestQueue(8, 1<<20)
	require.True(t, q.push(qmsg("slow1", "p1")))
	require.True(t, q.push(qmsg("slow2", "p2")))
	q.close()

	ctx, cancel := context.WithCancel(t.Context())
	started := make(chan struct{})
	var startedCount atomic.Int32
	pub := &fakeAsyncPublisher{
		asyncFn: func(call int, subject string, payload []byte) (publishFuture, error) {
			if startedCount.Add(1) == 2 {
				close(started)
			}
			return fakeFuture{waitFn: func(wctx context.Context) error {
				<-wctx.Done()
				return wctx.Err()
			}}, nil
		},
	}

	rec := &dropRecorder{}
	w := newTestWorker(q, pub, rec)
	w.maxInflight = 4
	var inflight atomic.Int64
	w.onInflightDelta = func(d int64) { inflight.Add(d) }

	done := make(chan struct{})
	go func() {
		defer close(done)
		w.run(ctx)
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("inflight publishes did not start")
	}
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not exit after cancel")
	}

	require.Equal(t, int64(0), inflight.Load())
	require.Len(t, rec.all(), 2)
	for _, d := range rec.all() {
		require.Equal(t, "stopped", d.reason)
	}
}
