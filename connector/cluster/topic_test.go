package cluster

import (
	"testing"

	"github.com/stretchr/testify/require"

	"ruff.io/tio/pkg/codec"
	"ruff.io/tio/pkg/protocol"
	"ruff.io/tio/shadow"
)

func TestParseTargetThingID(t *testing.T) {
	cases := []struct {
		topic string
		want  string
		ok    bool
	}{
		{"$iothub/things/lamp-01/shadows/name/default/update/delta", "lamp-01", true},
		{"$iothub/things/lamp-01/methods/reboot/req", "lamp-01", true},
		{"$iothub/things/lamp-01/ntp/resp", "lamp-01", true},
		{"$iothub/things/lamp-01/presence", "lamp-01", true},
		{"$iothub/user/things/lamp-01/cmd", "lamp-01", true},
		{"$iothub/events/things/lamp-01/presence", "lamp-01", true},
		{"$iothub/user/gateways/gw-01/status", "gw-01", true},
		{"tio/lamp-01/down/shadow_desired", "lamp-01", true},
		{"tio/lamp-01/down/method_req", "lamp-01", true},
		{"tio/lamp-01/custom/ota/task", "lamp-01", true},
		{"tio/lamp-01/data", "lamp-01", true},
		{"$iothub/things/+/shadows/name/default/get", "", false},
		{"tio/+/down/#", "", false},
		{"custom/broadcast/alerts", "", false},
		{"$iothub/things/lamp-01", "", false},
		{"", "", false},
	}
	for _, tc := range cases {
		got, ok := ParseTargetThingID(tc.topic)
		require.Equal(t, tc.ok, ok, "topic=%q", tc.topic)
		require.Equal(t, tc.want, got, "topic=%q", tc.topic)
	}
}

func TestParseMethodRequestAndResponse_JSONAndCBOR(t *testing.T) {
	jsonCodec, err := codec.New("json")
	require.NoError(t, err)
	cborCodec, err := codec.New("cbor")
	require.NoError(t, err)

	for _, enc := range []struct {
		name string
		c    codec.Codec
	}{
		{"json", jsonCodec},
		{"cbor", cborCodec},
	} {
		t.Run(enc.name, func(t *testing.T) {
			legacyReqBytes, err := enc.c.Marshal(shadow.MethodReq{ClientToken: "tok-leg-1", Data: map[string]any{"x": 1}})
			require.NoError(t, err)
			tid, tok, ok := ParseMethodRequest(shadow.TopicMethodRequest("dev-1", "reboot"), legacyReqBytes)
			require.True(t, ok)
			require.Equal(t, "dev-1", tid)
			require.Equal(t, "tok-leg-1", tok)

			legacyRespBytes, err := enc.c.Marshal(shadow.MethodResp{ClientToken: "tok-leg-1", Code: 200})
			require.NoError(t, err)
			tid, tok, isLegacy, ok := ParseMethodResponse(shadow.TopicMethodResponse("dev-1", "reboot"), legacyRespBytes)
			require.True(t, ok)
			require.True(t, isLegacy)
			require.Equal(t, "dev-1", tid)
			require.Equal(t, "tok-leg-1", tok)

			simpleReqBytes, err := enc.c.Marshal(protocol.MethodReq{ID: "tok-sim-1", Method: "unlock", Data: map[string]any{"door": 1}})
			require.NoError(t, err)
			tid, tok, ok = ParseMethodRequest(protocol.TopicDown("dev-2", protocol.TypeMethodReq), simpleReqBytes)
			require.True(t, ok)
			require.Equal(t, "dev-2", tid)
			require.Equal(t, "tok-sim-1", tok)

			simpleRespBytes, err := enc.c.Marshal(protocol.MethodResp{ID: "tok-sim-1", Code: 200})
			require.NoError(t, err)
			tid, tok, isLegacy, ok = ParseMethodResponse(protocol.TopicUp("dev-2", protocol.TypeMethodResp), simpleRespBytes)
			require.True(t, ok)
			require.False(t, isLegacy)
			require.Equal(t, "dev-2", tid)
			require.Equal(t, "tok-sim-1", tok)
		})
	}
}

func TestRetainedKeyRoundTrip(t *testing.T) {
	topics := []string{
		"$iothub/things/lamp-01/presence",
		"tio/lamp-01/custom/cfg",
		"alerts/floor-1/temp",
	}
	for _, topic := range topics {
		key := EncodeRetainedKey(topic)
		require.True(t, validKVKey(key), "key=%q", key)
		got, err := DecodeRetainedKey(key)
		require.NoError(t, err)
		require.Equal(t, topic, got)
	}
}
