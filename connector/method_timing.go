package connector

import (
	"context"
	"log/slog"
	"time"
)

type methodTimingKey struct{}

// MethodTiming belongs to the invoking goroutine, including the synchronous publish.
type MethodTiming struct {
	Attrs []slog.Attr
}

func WithMethodTiming(ctx context.Context, timing *MethodTiming) context.Context {
	return context.WithValue(ctx, methodTimingKey{}, timing)
}

func MethodTimingFrom(ctx context.Context) *MethodTiming {
	timing, _ := ctx.Value(methodTimingKey{}).(*MethodTiming)
	return timing
}

func (t *MethodTiming) Record(name string, start time.Time) {
	if t != nil {
		t.Attrs = append(t.Attrs, slog.Int64(name, time.Since(start).Milliseconds()))
	}
}

func (t *MethodTiming) Publish(p Publisher, topic string, payload []byte) error {
	start := time.Now()
	defer t.Record("publish_ms", start)
	if timed, ok := p.(interface {
		PublishReliableTimed(string, []byte, *MethodTiming) error
	}); ok && t != nil {
		return timed.PublishReliableTimed(topic, payload, t)
	}
	return p.PublishReliable(topic, payload)
}
