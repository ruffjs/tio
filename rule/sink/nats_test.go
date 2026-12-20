package sink

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"ruff.io/tio/connector/mock"
)

func TestNatsSinkRestartKeepsPublishing(t *testing.T) {
	mc := mock.NewMockConnector()
	require.NoError(t, mc.Start(t.Context()))
	s, err := NewNats(t.Context(), "s1", map[string]any{"topic": "out/${thingId}"}, nil, mc)
	require.NoError(t, err)

	delivered := func() []mock.PublishedMessage {
		return mc.PublishedMessages()
	}

	require.NoError(t, s.Start())
	s.Publish(Msg{ThingId: "t1", Payload: "one"})
	require.Eventually(t, func() bool { return len(delivered()) == 1 }, time.Second, 10*time.Millisecond)

	require.NoError(t, s.Stop())
	s.Publish(Msg{ThingId: "t1", Payload: "dropped"})
	time.Sleep(50 * time.Millisecond)
	require.Len(t, delivered(), 1)

	require.NoError(t, s.Start())
	s.Publish(Msg{ThingId: "t1", Payload: "two"})
	require.Eventually(t, func() bool {
		msgs := delivered()
		return len(msgs) == 2 && string(msgs[1].Payload) == "two"
	}, time.Second, 10*time.Millisecond)
	require.NoError(t, s.Stop())
}

func TestNatsSinkDrainsQueuedMessagesOnStop(t *testing.T) {
	mc := mock.NewMockConnector()
	require.NoError(t, mc.Start(t.Context()))
	s, err := NewNats(t.Context(), "s-drain", map[string]any{"topic": "out/${thingId}"}, nil, mc)
	require.NoError(t, err)

	require.NoError(t, s.Start())
	const count = 200
	for range count {
		s.Publish(Msg{ThingId: "t1", Payload: "msg"})
	}
	require.NoError(t, s.Stop())
	require.Len(t, mc.PublishedMessages(), count)
	metric := s.Status().Metric.(NatsMetric)
	require.Equal(t, int64(count), metric.Published)
	require.Zero(t, metric.Failed)
	require.Zero(t, metric.Dropped)
}

type flakyConnector struct {
	*mock.MockConnector
	failUntil int32
	attempts  atomic.Int32
}

func (f *flakyConnector) PublishReliable(topic string, payload []byte) error {
	if f.attempts.Add(1) <= f.failUntil {
		return errors.New("transient broker error")
	}
	return f.MockConnector.PublishReliable(topic, payload)
}

func TestNatsSinkRetriesTransientPublishErrors(t *testing.T) {
	mc := mock.NewMockConnector()
	require.NoError(t, mc.Start(t.Context()))
	fc := &flakyConnector{MockConnector: mc, failUntil: 2}

	s, err := NewNats(t.Context(), "s-retry", map[string]any{"topic": "out/${thingId}", "qos": 1}, nil, fc)
	require.NoError(t, err)
	s.(*natsImpl).retryBase = 5 * time.Millisecond

	require.NoError(t, s.Start())
	s.Publish(Msg{ThingId: "t1", Payload: "ok"})
	require.NoError(t, s.Stop())

	require.Len(t, mc.PublishedMessages(), 1)
	metric := s.Status().Metric.(NatsMetric)
	require.Equal(t, int64(1), metric.Published)
	require.Equal(t, int64(2), metric.Retried)
	require.Zero(t, metric.Failed)
}

func TestNatsSinkCountsTerminalFailures(t *testing.T) {
	mc := mock.NewMockConnector()
	require.NoError(t, mc.Start(t.Context()))
	fc := &flakyConnector{MockConnector: mc, failUntil: 10}

	s, err := NewNats(t.Context(), "s-fail", map[string]any{"topic": "out/${thingId}", "qos": 1}, nil, fc)
	require.NoError(t, err)
	s.(*natsImpl).retryBase = 5 * time.Millisecond

	require.NoError(t, s.Start())
	s.Publish(Msg{ThingId: "t1", Payload: "fail"})
	require.NoError(t, s.Stop())

	require.Empty(t, mc.PublishedMessages())
	metric := s.Status().Metric.(NatsMetric)
	require.Zero(t, metric.Published)
	require.Equal(t, int64(natsSinkMaxRetries), metric.Retried)
	require.Equal(t, int64(1), metric.Failed)
}

type slowConnector struct {
	*mock.MockConnector
	delay time.Duration
}

func (s *slowConnector) Publish(topic string, payload []byte) error {
	time.Sleep(s.delay)
	return s.MockConnector.Publish(topic, payload)
}

func TestNatsSinkDrainTimeoutDropsAndClearsQueueLen(t *testing.T) {
	mc := mock.NewMockConnector()
	require.NoError(t, mc.Start(t.Context()))
	sc := &slowConnector{MockConnector: mc, delay: 30 * time.Millisecond}

	s, err := NewNats(t.Context(), "s-timeout", map[string]any{"topic": "out/${thingId}"}, nil, sc)
	require.NoError(t, err)
	s.(*natsImpl).drainTimeout = 50 * time.Millisecond

	// Status before Start must be safe and report zero queue length.
	require.Equal(t, 0, s.Status().Metric.(NatsMetric).QueueLen)

	require.NoError(t, s.Start())
	for range 20 {
		s.Publish(Msg{ThingId: "t1", Payload: "slow"})
	}
	start := time.Now()
	require.NoError(t, s.Stop())
	require.Less(t, time.Since(start), 500*time.Millisecond)

	metric := s.Status().Metric.(NatsMetric)
	require.Greater(t, metric.Dropped, int64(0))
	require.Equal(t, 0, metric.QueueLen)
}

func TestNatsSinkConcurrentStartStopPublish(t *testing.T) {
	mc := mock.NewMockConnector()
	require.NoError(t, mc.Start(t.Context()))
	s, err := NewNats(t.Context(), "s-race", map[string]any{"topic": "out/${thingId}"}, nil, mc)
	require.NoError(t, err)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 100 {
			s.Publish(Msg{ThingId: "t1", Payload: "m"})
		}
	}()
	for range 20 {
		require.NoError(t, s.Start())
		s.Publish(Msg{ThingId: "t1", Payload: "m"})
		require.NoError(t, s.Stop())
	}
	<-done
	require.NoError(t, s.Stop())
}
