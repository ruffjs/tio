package nats

import (
	"bytes"
	"context"
	"log/slog"
	"time"

	"ruff.io/tio/connector"
	"ruff.io/tio/metrics"
)

const (
	bridgeName       = "nats"
	dropWarnInterval = 10 * time.Second
)

// Forward publishes a device uplink to NATS. QoS 0 goes straight to core NATS;
// QoS >= 1 is queued for JetStream when enabled. Conversion or publish failures
// are counted and dropped.
// shortcut: a stalled NATS socket can still block the QoS 0/core path and the
// MQTT read loop for up to FlusherTimeout (5s); queue that path if unacceptable.
func (b *Bridge) Forward(topic string, payload []byte, qos byte) {
	if b.core == nil {
		return
	}
	if b.stopping.Load() {
		b.drop("stopped", topic, nil)
		return
	}
	subject, err := subjectOf(topic)
	if err != nil {
		b.drop("invalid_topic", topic, err)
		return
	}
	if qos == 0 || b.reliable == nil {
		if err := b.core.Publish(context.Background(), subject, payload); err != nil {
			b.drop("publish", topic, err)
			return
		}
		metrics.BridgeSent.WithLabelValues(bridgeName).Inc()
		b.sent.Add(1)
		return
	}
	b.queue.push(queuedMsg{subject: subject, topic: topic, payload: bytes.Clone(payload)})
}

// ForwardPresence publishes a single presence message for a thing.
func (b *Bridge) ForwardPresence(evt connector.PresenceEvent, payload []byte) {
	if b.core == nil {
		return
	}
	subject := presenceSubject(evt.ThingId)
	if err := b.core.Publish(context.Background(), subject, payload); err != nil {
		b.drop("publish", connector.TopicPresenceEvent(evt.ThingId), err)
	}
}

func (b *Bridge) drop(reason, topic string, err error) {
	metrics.BridgeDropped.WithLabelValues(bridgeName, reason).Inc()
	b.dropMu.Lock()
	if b.dropped == nil {
		b.dropped = map[string]uint64{}
	}
	b.dropped[reason]++
	b.dropMu.Unlock()

	now := time.Now().UnixNano()
	last := b.lastDropWarn.Load()
	if now-last >= int64(dropWarnInterval) && b.lastDropWarn.CompareAndSwap(last, now) {
		slog.Warn("nats bridge dropped message", "reason", reason, "topic", topic, "error", err)
	}
}

func subjectOf(topic string) (string, error) {
	return MqttPublishTopicToNatsSubject(topic)
}

func presenceSubject(thingId string) string {
	return "tio." + thingId + ".presence"
}
