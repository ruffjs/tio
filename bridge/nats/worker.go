package nats

import (
	"context"
	"errors"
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

type queueWorker struct {
	queue         *memQueue
	pub           publisher
	drop          func(reason, topic string, err error)
	retryDelay    time.Duration
	singleAttempt bool

	onSent     func()
	onRetry    func()
	onInflight func(int64)
}

func newQueueWorker(q *memQueue, p publisher, drop func(reason, topic string, err error)) *queueWorker {
	return &queueWorker{
		queue:      q,
		pub:        p,
		drop:       drop,
		retryDelay: workerRetryDelay,
	}
}

func (w *queueWorker) run(ctx context.Context) {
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

func (w *queueWorker) publish(ctx context.Context, msg queuedMsg) {
	unknownErrors := 0
	for {
		if ctx.Err() != nil {
			w.drop("stopped", msg.topic, nil)
			return
		}

		attemptCtx, cancel := context.WithTimeout(ctx, workerPublishTimeout)
		if !w.singleAttempt {
			metrics.BridgeInflight.WithLabelValues(bridgeName).Set(1)
			if w.onInflight != nil {
				w.onInflight(1)
			}
		}
		err := w.pub.Publish(attemptCtx, msg.subject, msg.payload)
		if !w.singleAttempt {
			metrics.BridgeInflight.WithLabelValues(bridgeName).Set(0)
			if w.onInflight != nil {
				w.onInflight(0)
			}
		}
		cancel()

		if err == nil {
			metrics.BridgeSent.WithLabelValues(bridgeName).Inc()
			if w.onSent != nil {
				w.onSent()
			}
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
