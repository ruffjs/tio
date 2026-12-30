package connector

import (
	"context"
	"errors"
	"strings"
	"time"
)

var ErrConnectionNotFound = errors.New("no connection found")
var ErrPublishTimeout = errors.New("mqtt publish timeout")

const (
	TopicEventPresenceTmpl = "$iothub/events/things/{thingId}/presence"
	TopicEventPresenceAll  = "$iothub/events/things/+/presence"

	// Deprecated: retained presence snapshots on $iothub/things/{thingId}/presence
	// are disabled by default and scheduled for removal. Use TopicEventPresenceTmpl
	// / TopicEventPresenceAll for presence events and ConnectChecker / HTTP API for
	// current online status snapshots.
	TopicPresenceTmpl = "$iothub/things/{thingId}/presence"
	// Deprecated: see TopicPresenceTmpl.
	TopicPresenceAll = "$iothub/things/+/presence"
)

const (
	EventConnected    = "connected"
	EventDisconnected = "disconnected"
)

type ClientInfo struct {
	ClientId         string     `json:"clientId"`
	Username         string     `json:"username"`
	Connected        bool       `json:"connected"`
	ConnectedAt      *time.Time `json:"connectedAt"`
	DisconnectedAt   *time.Time `json:"disconnectedAt"`
	DisconnectReason string     `json:"disconnectReason"`
	RemoteAddr       string     `json:"remoteAddr"`
	PresenceEpoch    int64      `json:"-"`
	PresenceRevision uint64     `json:"-"`
}

type Connector interface {
	Connectivity
	PubSub
}

type Message interface {
	Topic() string
	Payload() []byte
}

type PubSub interface {
	Subscriber
	Publisher
}

type Publisher interface {
	Publish(topic string, payload []byte) error
	PublishReliable(topic string, payload []byte) error
	PublishRetained(topic string, payload []byte) error
}

type Subscriber interface {
	Subscribe(ctx context.Context, topic string, callback func(msg Message)) error
	QueueSubscribe(ctx context.Context, topic, queue string, callback func(msg Message)) error
}

type PresenceHandler func(ci ClientInfo)

type Connectivity interface {
	ConnectChecker

	Start(ctx context.Context) error
	Close(thingId string) error
	Remove(thingId string) error
	OnLocalPresence(handler PresenceHandler)
}

type ConnectChecker interface {
	IsConnected(thingId string) (bool, error)
	ClientInfo(thingId string) (ClientInfo, error)
	AllClientInfo() ([]ClientInfo, error)
}

type PresenceEvent struct {
	Timestamp        int64  `json:"timestamp"`
	TimestampUs      int64  `json:"timestampUs,omitempty"`
	EventType        string `json:"eventType"`
	ThingId          string `json:"thingId"`
	ClientId         string `json:"clientId"`
	RemoteAddr       string `json:"remoteAddr"`
	DisconnectReason string `json:"disconnectReason,omitzero"`
}

// Deprecated: retained presence snapshots on $iothub/things/{thingId}/presence
// are disabled by default and scheduled for removal. Use TopicPresenceEvent for
// presence events and ConnectChecker / HTTP API for current online status snapshots.
func TopicPresence(thingId string) string {
	return strings.ReplaceAll(TopicPresenceTmpl, "{thingId}", thingId)
}

func TopicPresenceEvent(thingId string) string {
	return strings.ReplaceAll(TopicEventPresenceTmpl, "{thingId}", thingId)
}
