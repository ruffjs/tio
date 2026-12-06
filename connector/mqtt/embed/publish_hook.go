package embed

import (
	"bytes"
	"time"

	mqtt "github.com/wind-c/comqtt/v2/mqtt"
	"github.com/wind-c/comqtt/v2/mqtt/packets"
)

// publishHook forwards whitelisted device publishes to the bridge (NATS).
// Inline publishes (server downlink, presence) are never forwarded.
type publishHook struct {
	mqtt.HookBase
	b *Broker
}

func (h *publishHook) ID() string {
	return "publish"
}

func (h *publishHook) Provides(b byte) bool {
	return bytes.Contains([]byte{mqtt.OnPublish, mqtt.OnPublished}, []byte{b})
}

func extractRetainedMeta(pk packets.Packet) RetainedMeta {
	created := pk.Created
	if created <= 0 {
		created = time.Now().Unix()
	}
	meta := RetainedMeta{
		Qos:               pk.FixedHeader.Qos,
		PayloadFormatFlag: pk.Properties.PayloadFormatFlag,
		PayloadFormat:     pk.Properties.PayloadFormat,
		ContentType:       pk.Properties.ContentType,
		ResponseTopic:     pk.Properties.ResponseTopic,
		CreatedUnix:       created,
	}
	if len(pk.Properties.CorrelationData) > 0 {
		meta.CorrelationData = bytes.Clone(pk.Properties.CorrelationData)
	}
	if len(pk.Properties.User) > 0 {
		meta.UserProperties = make([]UserProperty, len(pk.Properties.User))
		for i, u := range pk.Properties.User {
			meta.UserProperties[i] = UserProperty{Key: u.Key, Val: u.Val}
		}
	}
	if pk.Properties.MessageExpiryInterval > 0 {
		meta.ExpiresAtUnix = created + int64(pk.Properties.MessageExpiryInterval)
	}
	return meta
}

func (h *publishHook) OnPublish(cl *mqtt.Client, pk packets.Packet) (packets.Packet, error) {
	if !cl.Net.Inline {
		var interceptedRetain bool
		if pk.FixedHeader.Retain {
			if intercept := h.b.getRetainedInterceptor(); intercept != nil {
				meta := extractRetainedMeta(pk)
				if err := intercept(pk.TopicName, bytes.Clone(pk.Payload), meta); err != nil {
					if cl.Properties.ProtocolVersion == 5 && pk.FixedHeader.Qos > 0 {
						return pk, packets.ErrUnspecifiedError
					}
					return pk, packets.ErrRejectPacket
				}
				interceptedRetain = true
			}
		}
		if h.b.bridge != nil && forwardable(h.b.opt.ProtocolMode, pk.TopicName) {
			h.b.bridge.Forward(pk.TopicName, pk.Payload, pk.FixedHeader.Qos)
		}
		if interceptedRetain {
			// Setting pk.Ignore=true with err=nil tells comqtt to:
			// - skip s.retainMessage (cluster watcher is sole index writer)
			// - still execute standard QoS 1/2 PUBACK/PUBREC handling
			// - avoid logging a hook error
			// - invoke OnPublished with the original packet (RETAIN=1, original QoS,
			//   origin, MQTT 5 properties) for single live subscriber delivery.
			pk.Ignore = true
			return pk, nil
		}
	}
	return pk, nil
}

func (h *publishHook) OnPublished(cl *mqtt.Client, pk packets.Packet) {
	if !cl.Net.Inline && pk.Ignore && pk.FixedHeader.Retain && h.b.getRetainedInterceptor() != nil {
		if svr := h.b.server(); svr != nil {
			pk.Ignore = false
			svr.PublishToSubscribers(pk, true)
		}
	}
}
