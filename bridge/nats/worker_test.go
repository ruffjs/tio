package nats

import (
	"context"
	"errors"
	"sync"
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
