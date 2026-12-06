package cluster

import (
	"bytes"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"strings"
	"unicode"

	"ruff.io/tio/pkg/codec"
	"ruff.io/tio/pkg/protocol"
	"ruff.io/tio/shadow"
)

const (
	BucketPresence     = "TIO_PRESENCE"
	BucketRetained     = "TIO_RETAINED"
	BucketNodes        = "TIO_NODES"
	BucketLocks        = "TIO_LOCKS"
	LockKeyReconciler  = "reconciler"
	ConsumerNodeLost   = "tio_node_lost_delivery"
	StreamPresenceSeq  = "TIO_PRESENCE_SEQ"
	SubjectPresenceSeq = "$tio.internal.presence.seq"

	DisconnectReasonNodeLost = "node-lost"

	SubjectClusterBroadcastDown   = "$tio.cluster.broadcast.down"
	SubjectClusterCacheInvalidate = "$tio.cluster.cache.invalidate"
)

func subjectNodeDown(nodeID string) string {
	return "$tio.node." + nodeID + ".down"
}

func subjectNodeCtrl(nodeID string) string {
	return "$tio.node." + nodeID + ".ctrl"
}

func subjectNodeMethodResp(nodeID string) string {
	return "$tio.node." + nodeID + ".mresp"
}

// ParseTargetThingID extracts the target thingId from any supported concrete
// legacy or simple MQTT topic. Wildcards and non-thing topics return ("", false).
func ParseTargetThingID(topic string) (string, bool) {
	if topic == "" || strings.ContainsAny(topic, "+#") {
		return "", false
	}

	// Simple protocol: tio/{thingId}/...
	if strings.HasPrefix(topic, protocol.TopicSimplePrefix) {
		thingID, _, err := protocol.ParseTopicDir(topic)
		if err != nil || thingID == "" {
			return "", false
		}
		return thingID, true
	}

	// Legacy protocol:
	//   $iothub/things/{thingId}/...
	//   $iothub/user/things/{thingId}/...
	//   $iothub/events/things/{thingId}/...
	//   $iothub/user/gateways/{thingId}/...
	for _, prefix := range []string{
		shadow.TopicThingsPrefix,
		shadow.TopicUserThingsPrefix,
		"$iothub/events/things/",
		"$iothub/user/gateways/",
	} {
		rest, ok := strings.CutPrefix(topic, prefix)
		if !ok {
			continue
		}
		thingID, tail, hasSlash := strings.Cut(rest, "/")
		if !hasSlash || thingID == "" || tail == "" {
			return "", false
		}
		return thingID, true
	}

	return "", false
}

// ParseMethodRequest identifies legacy ($iothub/things/{id}/methods/{name}/req)
// and simple (tio/{id}/down/method_req) method requests and extracts the
// correlation token (clientToken or id) from JSON or CBOR payloads.
func ParseMethodRequest(topic string, payload []byte) (thingID, token string, ok bool) {
	if tid, isLegacy := parseLegacyMethodTopic(topic, shadow.TopicMethodReq); isLegacy {
		tok := extractMethodToken(payload, true)
		if tok == "" {
			return "", "", false
		}
		return tid, tok, true
	}
	if tid, dir, typ, err := protocol.ParseTopic(topic); err == nil &&
		dir == protocol.LevelDown && typ == protocol.TypeMethodReq {
		tok := extractMethodToken(payload, false)
		if tok == "" {
			return "", "", false
		}
		return tid, tok, true
	}
	return "", "", false
}

// ParseMethodResponse identifies legacy ($iothub/things/{id}/methods/{name}/resp)
// and simple (tio/{id}/up/method_resp) method responses and extracts the
// correlation token (clientToken or id) from JSON or CBOR payloads.
func ParseMethodResponse(topic string, payload []byte) (thingID, token string, isLegacy, ok bool) {
	if tid, matched := parseLegacyMethodTopic(topic, shadow.TopicMethodResp); matched {
		tok := extractMethodToken(payload, true)
		if tok == "" {
			return "", "", false, false
		}
		return tid, tok, true, true
	}
	if tid, dir, typ, err := protocol.ParseTopic(topic); err == nil &&
		dir == protocol.LevelUp && typ == protocol.TypeMethodResp {
		tok := extractMethodToken(payload, false)
		if tok == "" {
			return "", "", false, false
		}
		return tid, tok, false, true
	}
	return "", "", false, false
}

func parseLegacyMethodTopic(topic, suffix string) (string, bool) {
	rest, ok := strings.CutPrefix(topic, shadow.TopicThingsPrefix)
	if !ok {
		return "", false
	}
	body, ok := strings.CutSuffix(rest, suffix)
	if !ok {
		return "", false
	}
	thingID, methodPath, ok := strings.Cut(body, "/")
	if !ok || thingID == "" || strings.ContainsAny(thingID, "+#") {
		return "", false
	}
	methodName, ok := strings.CutPrefix(methodPath, "methods/")
	if !ok || methodName == "" || strings.ContainsAny(methodName, "/+#") {
		return "", false
	}
	return thingID, true
}

type tokenProbe struct {
	ClientToken string `json:"clientToken" cbor:"clientToken"`
	ID          string `json:"id" cbor:"id"`
}

func extractMethodToken(payload []byte, legacy bool) string {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 {
		return ""
	}
	var p tokenProbe
	if trimmed[0] == '{' {
		if err := json.Unmarshal(trimmed, &p); err != nil {
			return ""
		}
	} else {
		c, err := codec.New("cbor")
		if err != nil {
			return ""
		}
		if err := c.Unmarshal(payload, &p); err != nil {
			return ""
		}
	}
	if legacy {
		return p.ClientToken
	}
	return p.ID
}

func IsLegacyMethodRespFilter(topic string) bool {
	return topic == shadow.TopicMethodAllResponse()
}

func IsSimpleMethodRespFilter(topic string) bool {
	return topic == protocol.TopicAllUpOf(protocol.TypeMethodResp)
}

func isPresenceRetainedTopic(topic string) (string, bool) {
	rest, ok := strings.CutPrefix(topic, shadow.TopicThingsPrefix)
	if !ok {
		return "", false
	}
	thingID, ok := strings.CutSuffix(rest, "/presence")
	if !ok || thingID == "" || strings.ContainsAny(thingID, "/+#") {
		return "", false
	}
	return thingID, true
}

func EncodeRetainedKey(topic string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(topic))
}

func DecodeRetainedKey(key string) (string, error) {
	b, err := base64.RawURLEncoding.DecodeString(key)
	if err != nil {
		return "", fmt.Errorf("decode retained key %q: %w", key, err)
	}
	return string(b), nil
}

func validKVKey(key string) bool {
	if key == "" || strings.HasPrefix(key, ".") || strings.HasSuffix(key, ".") || strings.Contains(key, "..") {
		return false
	}
	for _, r := range key {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-', r == '_', r == '/', r == '=', r == '.':
		default:
			return false
		}
	}
	return true
}

func validNodeID(id string) bool {
	if id == "" || strings.ContainsAny(id, ".*>/") {
		return false
	}
	for _, r := range id {
		if unicode.IsSpace(r) {
			return false
		}
	}
	return true
}
