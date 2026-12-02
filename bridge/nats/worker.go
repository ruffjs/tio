package nats

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"ruff.io/tio/metrics"
)

const (
	workerPublishTimeout   = 5 * time.Second
	workerRetryDelay       = time.Second
	workerMaxUnknownErrors = 5
)

type publisher interface {
	Publish(ctx context.Context, subject string, payload []byte) error
}

type publishFuture interface {
	Wait(ctx context.Context) error
}

type asyncPublisher interface {
	publisher
	PublishAsync(subject string, payload []byte) (publishFuture, error)
}

type corePublisher struct {
	conn *nats.Conn
}

func (p corePublisher) Publish(ctx context.Context, subject string, payload []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return p.conn.Publish(subject, payload)
}

type jetStreamPublisher struct {
	js nats.JetStreamContext
}

func (p jetStreamPublisher) Publish(ctx context.Context, subject string, payload []byte) error {
	_, err := p.js.Publish(subject, payload, nats.Context(ctx))
	return err
}

type jsPubAckFuture struct {
	paf nats.PubAckFuture
}

func (f jsPubAckFuture) Wait(ctx context.Context) error {
	select {
	case <-f.paf.Ok():
		return nil
	case err := <-f.paf.Err():
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p jetStreamPublisher) PublishAsync(subject string, payload []byte) (publishFuture, error) {
	paf, err := p.js.PublishAsync(subject, payload)
	if err != nil {
		return nil, err
	}
	return jsPubAckFuture{paf: paf}, nil
}

type pendingPublish struct {
	msg queuedMsg
	fut publishFuture
}

type queueWorker struct {
	queue         *memQueue
	pub           publisher
	drop          func(reason, topic string, err error)
	retryDelay    time.Duration
	singleAttempt bool
	maxInflight   int

	onSent          func()
	onRetry         func()
	onInflightDelta func(int64)
}

func newQueueWorker(q *memQueue, p publisher, drop func(reason, topic string, err error)) *queueWorker {
	return &queueWorker{
		queue:       q,
		pub:         p,
		drop:        drop,
		retryDelay:  workerRetryDelay,
		maxInflight: 1,
	}
}

func (w *queueWorker) addInflight(delta int64) {
	if w.singleAttempt {
		return
	}
	metrics.BridgeInflight.WithLabelValues(bridgeName).Add(float64(delta))
	if w.onInflightDelta != nil {
		w.onInflightDelta(delta)
	}
}

func (w *queueWorker) markSent() {
	metrics.BridgeSent.WithLabelValues(bridgeName).Inc()
	if w.onSent != nil {
		w.onSent()
	}
}

func (w *queueWorker) run(ctx context.Context) {
	if !w.singleAttempt && w.maxInflight > 1 {
		if ap, ok := w.pub.(asyncPublisher); ok {
			w.runAsync(ctx, ap)
			return
		}
	}
	for {
		msg, ok := w.queue.pop(ctx)
		if !ok {
			return
		}
		if ctx.Err() != nil {
			w.drop("stopped", msg.topic, nil)
			return
		}
		w.publish(ctx, msg)
	}
}

func (w *queueWorker) runAsync(ctx context.Context, ap asyncPublisher) {
	sem := make(chan struct{}, w.maxInflight)
	pending := make(chan pendingPublish, w.maxInflight)
	var ackWG sync.WaitGroup
	ackWG.Add(1)
	go func() {
		defer ackWG.Done()
		for item := range pending {
			w.awaitAsync(ctx, item, sem)
		}
	}()
	defer func() {
		close(pending)
		ackWG.Wait()
	}()

	for {
		msg, ok := w.queue.pop(ctx)
		if !ok {
			return
		}
		if ctx.Err() != nil {
			w.drop("stopped", msg.topic, nil)
			return
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			w.drop("stopped", msg.topic, nil)
			return
		}
		fut, err := ap.PublishAsync(msg.subject, msg.payload)
		if err != nil {
			<-sem
			if ctx.Err() != nil {
				w.drop("stopped", msg.topic, nil)
				return
			}
			if isPermanentPublishError(err) {
				w.drop("publish", msg.topic, err)
				continue
			}
			w.retryFromError(ctx, msg, err)
			continue
		}
		w.addInflight(1)
		pending <- pendingPublish{msg: msg, fut: fut}
	}
}

func (w *queueWorker) awaitAsync(ctx context.Context, item pendingPublish, sem <-chan struct{}) {
	if ctx.Err() != nil {
		w.addInflight(-1)
		<-sem
		w.drop("stopped", item.msg.topic, nil)
		return
	}
	attemptCtx, cancel := context.WithTimeout(ctx, workerPublishTimeout)
	err := item.fut.Wait(attemptCtx)
	cancel()

	w.addInflight(-1)
	<-sem

	if err == nil {
		w.markSent()
		return
	}
	if ctx.Err() != nil {
		w.drop("stopped", item.msg.topic, nil)
		return
	}
	if isPermanentPublishError(err) {
		w.drop("publish", item.msg.topic, err)
		return
	}
	w.retryFromError(ctx, item.msg, err)
}

func (w *queueWorker) publish(ctx context.Context, msg queuedMsg) {
	w.publishWithUnknownErrors(ctx, msg, 0)
}

func (w *queueWorker) retryFromError(ctx context.Context, msg queuedMsg, firstErr error) {
	unknownErrors := 0
	if !isRetriablePublishError(firstErr) {
		unknownErrors++
		if unknownErrors >= workerMaxUnknownErrors {
			w.drop("publish", msg.topic, firstErr)
			return
		}
	}
	metrics.BridgeRetried.WithLabelValues(bridgeName).Inc()
	if w.onRetry != nil {
		w.onRetry()
	}
	select {
	case <-time.After(w.retryDelay):
	case <-ctx.Done():
		w.drop("stopped", msg.topic, nil)
		return
	}
	w.publishWithUnknownErrors(ctx, msg, unknownErrors)
}

func (w *queueWorker) publishWithUnknownErrors(ctx context.Context, msg queuedMsg, unknownErrors int) {
	for {
		if ctx.Err() != nil {
			w.drop("stopped", msg.topic, nil)
			return
		}

		attemptCtx, cancel := context.WithTimeout(ctx, workerPublishTimeout)
		w.addInflight(1)
		err := w.pub.Publish(attemptCtx, msg.subject, msg.payload)
		w.addInflight(-1)
		cancel()

		if err == nil {
			w.markSent()
			return
		}
		if ctx.Err() != nil {
			w.drop("stopped", msg.topic, nil)
			return
		}
		if w.singleAttempt {
			w.drop("publish", msg.topic, err)
			return
		}
		if isPermanentPublishError(err) {
			w.drop("publish", msg.topic, err)
			return
		}
		if !isRetriablePublishError(err) {
			unknownErrors++
			if unknownErrors >= workerMaxUnknownErrors {
				w.drop("publish", msg.topic, err)
				return
			}
		}

		metrics.BridgeRetried.WithLabelValues(bridgeName).Inc()
		if w.onRetry != nil {
			w.onRetry()
		}
		select {
		case <-time.After(w.retryDelay):
		case <-ctx.Done():
			w.drop("stopped", msg.topic, nil)
			return
		}
	}
}

func isPermanentPublishError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, nats.ErrMaxPayload) ||
		errors.Is(err, nats.ErrBadSubject) ||
		errors.Is(err, nats.ErrNoStreamResponse) ||
		errors.Is(err, nats.ErrJetStreamNotEnabled) ||
		errors.Is(err, nats.ErrJetStreamNotEnabledForAccount) ||
		errors.Is(err, nats.ErrInvalidJSAck) {
		return true
	}
	var apiErr *nats.APIError
	if errors.As(err, &apiErr) {
		// JetStream is not on for the account (503) is a configuration problem.
		if apiErr.ErrorCode == nats.JSErrCodeJetStreamNotEnabled ||
			apiErr.ErrorCode == nats.JSErrCodeJetStreamNotEnabledForAccount {
			return true
		}
		// Other 5xx-class API errors (storage pressure, leader unavailable)
		// are transient; 4xx-class errors are message/configuration problems.
		return apiErr.Code < 500
	}
	return false
}

func isRetriablePublishError(err error) bool {
	var apiErr *nats.APIError
	if errors.As(err, &apiErr) && apiErr.Code >= 500 {
		return true
	}
	return errors.Is(err, nats.ErrTimeout) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, nats.ErrConnectionClosed) ||
		errors.Is(err, nats.ErrDisconnected) ||
		errors.Is(err, nats.ErrReconnectBufExceeded) ||
		errors.Is(err, nats.ErrNoResponders)
}
