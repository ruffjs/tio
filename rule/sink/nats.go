package sink

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-viper/mapstructure/v2"
	"ruff.io/tio/connector"
	"ruff.io/tio/metrics"
	ruleconnector "ruff.io/tio/rule/connector"
	"ruff.io/tio/rule/model"
)

const (
	TypeMqtt = "mqtt"

	natsSinkQueueCap     = 10000
	natsSinkDrainTimeout = 5 * time.Second
	natsSinkMaxRetries   = 2
	natsSinkRetryBase    = 50 * time.Millisecond
)

func init() {
	Register(TypeMqtt, NewNats)
}

type NatsConfig struct {
	Topic    string `json:"topic"`
	Qos      byte   `json:"qos"`
	Retained bool   `json:"retained"`
}

type NatsMetric struct {
	Published int64 `json:"published"`
	Retried   int64 `json:"retried"`
	Failed    int64 `json:"failed"`
	Dropped   int64 `json:"dropped"`
	QueueLen  int   `json:"queueLen"`
}

func NewNats(_ context.Context, name string, cfg map[string]any, _ ruleconnector.Conn, mainConn connector.Connector) (Sink, error) {
	var ac NatsConfig
	if err := mapstructure.Decode(cfg, &ac); err != nil {
		return nil, fmt.Errorf("decode config: %w", err)
	}

	a := &natsImpl{
		name:         name,
		cfg:          ac,
		conn:         mainConn,
		drainTimeout: natsSinkDrainTimeout,
		retryBase:    natsSinkRetryBase,
	}
	return a, nil
}

type natsImpl struct {
	name         string
	cfg          NatsConfig
	conn         connector.Connector
	ch           chan *Msg
	done         chan struct{}
	drainTimeout time.Duration
	retryBase    time.Duration

	published atomic.Int64
	retried   atomic.Int64
	failed    atomic.Int64
	dropped   atomic.Int64

	started     atomic.Bool
	lifecycleMu sync.Mutex
	mu          sync.Mutex
	wg          sync.WaitGroup
}

func (s *natsImpl) Start() error {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()

	s.mu.Lock()
	if s.started.Load() {
		s.mu.Unlock()
		return nil
	}
	// Rebuild both channels: a new loop over the old queue would replay
	// messages that were queued before Stop.
	ch := make(chan *Msg, natsSinkQueueCap)
	done := make(chan struct{})
	s.ch = ch
	s.done = done
	s.started.Store(true)
	metrics.RuleSinkQueueLength.WithLabelValues(s.name).Set(0)
	s.mu.Unlock()

	s.wg.Go(func() {
		s.publishLoop(ch, done)
	})
	slog.Info("Rule started sink", "type", s.Type(), "name", s.name)
	return nil
}

func (s *natsImpl) Stop() error {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()

	s.mu.Lock()
	if !s.started.Load() {
		s.mu.Unlock()
		return nil
	}
	ch := s.ch
	done := s.done
	s.started.Store(false)
	close(done)
	s.mu.Unlock()

	s.wg.Wait()

	// Drain any straggler that snapshotted ch before Stop closed done.
	s.drain(ch)

	s.mu.Lock()
	s.ch = nil
	metrics.RuleSinkQueueLength.WithLabelValues(s.name).Set(0)
	s.mu.Unlock()

	slog.Info("Rule stopped sink", "type", s.Type(), "name", s.name)
	return nil
}

func (s *natsImpl) Status() model.StatusInfo {
	var queueLen int
	if s.started.Load() {
		s.mu.Lock()
		if s.started.Load() && s.ch != nil {
			queueLen = len(s.ch)
		}
		s.mu.Unlock()
	}
	metric := NatsMetric{
		Published: s.published.Load(),
		Retried:   s.retried.Load(),
		Failed:    s.failed.Load(),
		Dropped:   s.dropped.Load(),
		QueueLen:  queueLen,
	}
	if !s.started.Load() {
		st := model.StatusNotStarted()
		st.Metric = metric
		return st
	}
	st := model.StatusConnected()
	st.Metric = metric
	return st
}

func (s *natsImpl) Name() string {
	return s.name
}

func (*natsImpl) Type() string {
	return TypeMqtt
}

func (s *natsImpl) Publish(msg Msg) {
	if !s.started.Load() {
		return
	}
	// Snapshot under the lock: Start/Stop replace these fields.
	s.mu.Lock()
	if !s.started.Load() {
		s.mu.Unlock()
		return
	}
	ch, done := s.ch, s.done
	s.mu.Unlock()
	select {
	case <-done:
		return
	default:
	}
	select {
	case ch <- &msg:
		metrics.RuleSinkQueueLength.WithLabelValues(s.name).Set(float64(len(ch)))
	case <-done:
	}
}

func (s *natsImpl) publishLoop(ch chan *Msg, done chan struct{}) {
	for {
		// Always prioritize Stop so drainTimeout is respected even when ch is non-empty.
		select {
		case <-done:
			s.drain(ch)
			return
		default:
		}
		select {
		case <-done:
			s.drain(ch)
			return
		case msg := <-ch:
			metrics.RuleSinkQueueLength.WithLabelValues(s.name).Set(float64(len(ch)))
			s.publish(msg, done, time.Time{})
		}
	}
}

func (s *natsImpl) drain(ch chan *Msg) {
	if ch == nil {
		return
	}
	deadline := time.Now().Add(s.drainTimeout)
	for {
		select {
		case msg := <-ch:
			metrics.RuleSinkQueueLength.WithLabelValues(s.name).Set(float64(len(ch)))
			if time.Now().After(deadline) {
				dropped := int64(1)
				for {
					select {
					case <-ch:
						dropped++
					default:
						s.dropped.Add(dropped)
						metrics.RuleSinkMessages.WithLabelValues(s.name, "dropped").Add(float64(dropped))
						metrics.RuleSinkQueueLength.WithLabelValues(s.name).Set(0)
						slog.Warn("NATS sink drain timeout reached, dropping queued messages", "name", s.name, "dropped", dropped)
						return
					}
				}
			}
			s.publish(msg, nil, deadline)
		default:
			return
		}
	}
}

func (s *natsImpl) publish(msg *Msg, done <-chan struct{}, deadline time.Time) {
	topic := s.cfg.Topic
	if strings.Contains(topic, "${thingId}") {
		if msg.ThingId == "" {
			s.failed.Add(1)
			metrics.RuleSinkMessages.WithLabelValues(s.name, "failed").Inc()
			slog.Error("NATS sink topic contains ${thingId} but msg.ThingId is empty", "name", s.name, "topic", topic)
			return
		}
		topic = strings.ReplaceAll(topic, "${thingId}", msg.ThingId)
	}

	payload := []byte(msg.Payload)
	var err error
	for attempt := range natsSinkMaxRetries + 1 {
		if !deadline.IsZero() && time.Now().After(deadline) {
			break
		}
		switch {
		case s.cfg.Retained:
			err = s.conn.PublishRetained(topic, payload)
		case s.cfg.Qos >= 1:
			err = s.conn.PublishReliable(topic, payload)
		default:
			err = s.conn.Publish(topic, payload)
		}
		if err == nil {
			s.published.Add(1)
			metrics.RuleSinkMessages.WithLabelValues(s.name, "published").Inc()
			slog.Debug("NATS sink published", "name", s.name, "topic", topic)
			return
		}
		if attempt == natsSinkMaxRetries {
			break
		}
		backoff := s.retryBase << attempt
		if !deadline.IsZero() && time.Now().Add(backoff).After(deadline) {
			break
		}
		s.retried.Add(1)
		metrics.RuleSinkMessages.WithLabelValues(s.name, "retried").Inc()
		timer := time.NewTimer(backoff)
		if done != nil {
			select {
			case <-timer.C:
			case <-done:
				timer.Stop()
				if deadline.IsZero() {
					deadline = time.Now().Add(s.drainTimeout)
				}
				if time.Now().After(deadline) {
					s.failed.Add(1)
					metrics.RuleSinkMessages.WithLabelValues(s.name, "failed").Inc()
					slog.Error("NATS sink publish failed", "name", s.name, "topic", topic, "error", err)
					return
				}
			}
		} else {
			<-timer.C
		}
	}
	s.failed.Add(1)
	metrics.RuleSinkMessages.WithLabelValues(s.name, "failed").Inc()
	slog.Error("NATS sink publish failed", "name", s.name, "topic", topic, "error", err)
}
