package embed

// embedded comqtt broker: tio's single MQTT entry point.

import (
	"sync/atomic"
	"time"

	"ruff.io/tio/auth"
	"ruff.io/tio/config"
	"ruff.io/tio/connector"
	"ruff.io/tio/pkg/codec"
)

// AuthzFn authenticates an incoming MQTT connection and returns the
// authenticated principal. See connector.AuthzFn.
type AuthzFn = connector.AuthzFn

// AclFn decides whether a client may read/write a topic. See auth.AclFn.
type AclFn = auth.AclFn

// Bridge is the optional outbound bridge (NATS). Inline publishes (server
// downlink, presence) are forwarded by the publish hook in a later task.
type Bridge interface {
	Forward(topic string, payload []byte, qos byte)
	ForwardPresence(evt connector.PresenceEvent, payload []byte)
}

// SessionInfo identifies a specific physical MQTT session inside Broker.
type SessionInfo struct {
	Seq        uint64
	ClientID   string
	Username   string
	RemoteAddr string
	EventTime  time.Time
}

// SessionCoordinator intercepts session lifecycle events so a cluster layer
// can arbitrate global ownership before comqtt replaces an existing local
// session with the same clientId, commit ownership once established, clean up
// aborted handshakes, and handle disconnects.
type SessionCoordinator interface {
	OnPreConnect(s SessionInfo) bool
	OnSessionEstablished(s SessionInfo)
	OnCandidateAborted(s SessionInfo)
	OnSessionDisconnected(s SessionInfo, err error, takenOver bool)
}

// ClusterExtension integrates a cluster coordinator with Broker's session
// lifecycle and retained publish path. Register it via SetClusterExtension
// before Prepare; when unset (single-node default), Broker installs only its
// lightweight single-node hooks with zero cluster overhead.
type ClusterExtension interface {
	SessionCoordinator
	// OnRetainedPublish synchronously intercepts non-inline MQTT retained
	// publishes (empty payload means delete) BEFORE comqtt updates its local
	// retained index, preserving the publisher's original QoS and transferable
	// MQTT 5 properties. Returning nil causes the cluster publish hook to skip
	// comqtt's local retainMessage (avoiding any race with the cluster watcher)
	// while still sending standard QoS 1/2 ACKs and delivering the original
	// RETAIN=1 packet once to live subscribers (preserving MQTT 5 Retain As
	// Published, QoS, and properties). Returning an error rejects the publish
	// without mutating the local index.
	OnRetainedPublish(topic string, payload []byte, meta RetainedMeta) error
}

// UserProperty is a single MQTT 5 user property key/value pair.
type UserProperty struct {
	Key string `json:"k"`
	Val string `json:"v"`
}

// RetainedMeta carries cross-node transferable MQTT 5 PUBLISH metadata for
// retained synchronization, replay, and restart recovery. Per-connection or
// per-forwarding properties (TopicAlias, SubscriptionIdentifier) are excluded.
type RetainedMeta struct {
	Qos               byte           `json:"qos"`
	PayloadFormatFlag bool           `json:"payloadFormatFlag,omitzero"`
	PayloadFormat     byte           `json:"payloadFormat,omitzero"`
	ContentType       string         `json:"contentType,omitempty"`
	ResponseTopic     string         `json:"responseTopic,omitempty"`
	CorrelationData   []byte         `json:"correlationData,omitempty"`
	UserProperties    []UserProperty `json:"userProperties,omitempty"`
	CreatedUnix       int64          `json:"createdUnix,omitzero"`
	ExpiresAtUnix     int64          `json:"expiresAtUnix,omitzero"`
}

// Options configures the embedded comqtt broker.
type Options struct {
	TcpPort           int
	TcpSslPort        int
	WsPort            int
	WssPort           int
	CertFile          string
	KeyFile           string
	ClientCAFile      string
	RequireClientCert bool
	Storage           config.InnerMqttStorage
	Codec             codec.Codec
	ProtocolMode      string
	PresenceTopics    string
	Bridge            Bridge
}

var brokerInstance atomic.Pointer[Broker]

// BrokerInstance returns the Broker created by the most recent InitBroker call.
func BrokerInstance() *Broker {
	return brokerInstance.Load()
}

// InitBroker creates a new Broker and records it as the package singleton.
// Each call returns a fresh instance (no sync.Once) so tests can create many.
func InitBroker(opt Options) *Broker {
	b := &Broker{opt: opt, codec: opt.Codec, bridge: opt.Bridge, clientsSnapTTL: time.Second}
	brokerInstance.Store(b)
	return b
}
