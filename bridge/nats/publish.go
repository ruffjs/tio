package nats

import (
	"log/slog"
	"time"

	"ruff.io/tio/connector"
	"ruff.io/tio/metrics"
)

const (
	bridgeName       = "nats"
	dropWarnInterval = 10 * time.Second
)

// Forward publishes a device uplink to NATS. It is egress-only and never
// blocks on a NATS ack: conversion or publish failures are counted and dropped.
// shortcut: a stalled NATS socket can still block this call and the MQTT read
// loop; queue the forward if that latency is unacceptable.
func (b *Bridge) Forward(topic string, payload []byte) {
	if b.appConn == nil {
		return
	}
	subject, err := subjectOf(topic)
	if err != nil {
		b.drop("invalid_topic", topic, err)
		return
	}
	if err := b.appConn.Publish(subject, payload); err != nil {
		b.drop("publish", topic, err)
	}
}

// ForwardPresence publishes a single presence message for a thing.
func (b *Bridge) ForwardPresence(evt connector.PresenceEvent, payload []byte) {
	if b.appConn == nil {
		return
	}
	subject := presenceSubject(evt.ThingId)
	if err := b.appConn.Publish(subject, payload); err != nil {
		b.drop("publish", connector.TopicPresenceEvent(evt.ThingId), err)
	}
}

func (b *Bridge) drop(reason, topic string, err error) {
	metrics.BridgeDropped.WithLabelValues(bridgeName, reason).Inc()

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
