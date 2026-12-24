package shadow_test

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"
	"time"

	"ruff.io/tio/connector"
	"ruff.io/tio/connector/mock"
	"ruff.io/tio/pkg/codec"
	"ruff.io/tio/pkg/model"
	"ruff.io/tio/shadow"

	"github.com/stretchr/testify/require"
)

type staticProfiles map[string]connector.DeviceProfile

func (p staticProfiles) GetDeviceProfile(_ context.Context, thingId string) (connector.DeviceProfile, error) {
	if v, ok := p[thingId]; ok {
		return v, nil
	}
	return connector.DeviceProfile{}, model.ErrNotFound
}

func TestHandler_GetReq(t *testing.T) {
	t.Parallel()

	thingId := fmt.Sprintf("thing-%d", time.Now().UnixNano())
	topic := strings.Replace(shadow.TopicAllGet(), "+", thingId, -1)
	mc := mock.NewMockConnector()
	_ = mc.Start(ctx)

	h := shadow.NewShadowHandler(mc, mustCodec(t), nil)
	ch, err := h.ShadowGetReq(ctx)
	require.NoError(t, err)

	getReq := shadow.GetReq{ClientToken: "tk-123", NoMetadata: true}
	getReqJson := []byte(`{"clientToken":"tk-123","noMetadata":true}`)
	mc.SimulateMessage(topic, getReqJson)

	select {
	case msg := <-ch:
		require.Equal(t, getReq, msg.Req)
		require.Equal(t, thingId, msg.ThingId)
	case <-time.After(time.Millisecond * 100):
		t.Errorf("should have response for get request")
	}
}

func TestHandler_GetReqUsesThingProfileCodec(t *testing.T) {
	t.Parallel()

	thingId := fmt.Sprintf("thing-%d", time.Now().UnixNano())
	topic := strings.Replace(shadow.TopicAllGet(), "+", thingId, -1)
	mc := mock.NewMockConnector()
	_ = mc.Start(ctx)

	cbor, err := codec.New("cbor")
	require.NoError(t, err)
	h := shadow.NewShadowHandler(mc, mustCodec(t), staticProfiles{
		thingId: {MessageProtocol: "legacy", PayloadEncoding: "cbor"},
	})
	ch, err := h.ShadowGetReq(ctx)
	require.NoError(t, err)

	getReq := shadow.GetReq{ClientToken: fmt.Sprintf("tk-%d", time.Now().UnixNano())}
	payload, err := cbor.Marshal(getReq)
	require.NoError(t, err)
	mc.SimulateMessage(topic, payload)

	select {
	case msg := <-ch:
		require.Equal(t, getReq.ClientToken, msg.Req.ClientToken)
		require.Equal(t, thingId, msg.ThingId)
	case <-time.After(time.Millisecond * 100):
		t.Errorf("should have response for cbor get request")
	}
}

func TestHandler_GetReqIgnoresOtherProtocol(t *testing.T) {
	t.Parallel()

	thingId := fmt.Sprintf("thing-%d", time.Now().UnixNano())
	topic := strings.Replace(shadow.TopicAllGet(), "+", thingId, -1)
	mc := mock.NewMockConnector()
	_ = mc.Start(ctx)

	h := shadow.NewShadowHandler(mc, mustCodec(t), staticProfiles{
		thingId: {MessageProtocol: "simple", PayloadEncoding: "json"},
	})
	ch, err := h.ShadowGetReq(ctx)
	require.NoError(t, err)

	payload, _ := json.Marshal(shadow.GetReq{ClientToken: "tk-simple"}, json.Deterministic(true), json.FormatNilMapAsNull(true), json.FormatNilSliceAsNull(true))
	mc.SimulateMessage(topic, payload)

	select {
	case <-ch:
		t.Errorf("simple thing message must not reach the legacy handler")
	case <-time.After(time.Millisecond * 100):
	}
}

func TestHandler_StateReq(t *testing.T) {
	t.Parallel()

	thingId := fmt.Sprintf("thing-%d", time.Now().UnixNano())
	reqUpdateTopic := shadow.TopicUpdateOf(thingId)
	mc := mock.NewMockConnector()
	_ = mc.Start(ctx)

	h := shadow.NewShadowHandler(mc, mustCodec(t), nil)
	ch, err := h.StateUpdateReq(ctx)
	require.NoError(t, err)

	r := shadow.StateReq{Version: 222,
		ClientToken: fmt.Sprintf("tk-%d", time.Now().UnixNano()),
		State:       shadow.StateDR{Desired: shadow.StateValue{"color": "red"}},
	}
	reqJson, _ := json.Marshal(r, json.Deterministic(true), json.FormatNilMapAsNull(true), json.FormatNilSliceAsNull(true))
	mc.SimulateMessage(reqUpdateTopic, reqJson)

	select {
	case msg := <-ch:
		require.Equal(t, r.ClientToken, msg.Req.ClientToken)
		require.Equal(t, thingId, msg.ThingId)
		require.Equal(t, r, msg.Req)
	case <-time.After(time.Millisecond * 100):
		t.Errorf("should have response for get request")
		t.FailNow()
	}
}

func TestHandler_Accepted(t *testing.T) {
	t.Parallel()

	thingId := fmt.Sprintf("thing-%d", time.Now().UnixNano())

	cases := []struct {
		topic string
		msg   shadow.StateAcceptedRespMsg
	}{
		{
			topic: shadow.TopicUpdateAcceptedOf(thingId),
			msg: shadow.StateAcceptedRespMsg{ThingId: thingId, Op: shadow.OpUpdate, Resp: shadow.StateAcceptedResp{
				Version:     3232,
				ClientToken: fmt.Sprintf("tk-%d", time.Now().UnixNano()),
				State: shadow.StateDRD{
					Desired: shadow.StateValue{"color": "green"},
				},
			}},
		},
		{
			topic: shadow.TopicGetAcceptedOf(thingId),
			msg: shadow.StateAcceptedRespMsg{ThingId: thingId, Op: shadow.OpGet, Resp: shadow.StateAcceptedResp{
				Version:     3244,
				ClientToken: fmt.Sprintf("tk-%d", time.Now().UnixNano()),
				State: shadow.StateDRD{
					Desired: shadow.StateValue{"color": "red"},
				},
			}},
		},
	}

	for _, c := range cases {
		mc := mock.NewMockConnector()
		_ = mc.Start(ctx)
		h := shadow.NewShadowHandler(mc, mustCodec(t), nil)

		err := h.AcceptedResp(ctx, c.msg)
		require.NoError(t, err)

		msgs := mc.PublishedMessages()
		require.GreaterOrEqual(t, len(msgs), 1)
		found := false
		for _, pub := range msgs {
			if pub.Topic == c.topic {
				var resp shadow.StateAcceptedResp
				err := json.Unmarshal(pub.Payload, &resp)
				require.NoError(t, err)
				require.Equal(t, c.msg.Resp, resp)
				found = true
				break
			}
		}
		require.True(t, found, "should have published to topic %s", c.topic)
	}
}

func Benchmark_GetReq(b *testing.B) {
	mc := mock.NewMockConnector()
	_ = mc.Start(ctx)

	c, _ := codec.New("json")
	h := shadow.NewShadowHandler(mc, c, nil)
	ch, _ := h.ShadowGetReq(ctx)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		thingId := fmt.Sprintf("thing-%d", time.Now().UnixNano())
		topic := strings.Replace(shadow.TopicAllGet(), "+", thingId, -1)

		getReq := shadow.GetReq{ClientToken: fmt.Sprintf("tk-%d", time.Now().UnixNano())}
		getReqJson, _ := json.Marshal(getReq, json.Deterministic(true), json.FormatNilMapAsNull(true), json.FormatNilSliceAsNull(true))

		mc.SimulateMessage(topic, getReqJson)
		<-ch
	}
}

func mustCodec(t *testing.T) codec.Codec {
	t.Helper()
	c, err := codec.New("json")
	require.NoError(t, err)
	return c
}

func TestHandler_RetryDeltaNotify(t *testing.T) {
	mc := mock.NewMockConnector()
	require.NoError(t, mc.Start(ctx))
	h := shadow.NewShadowHandler(mc, mustCodec(t), staticProfiles{
		"legacy-retry-thing": {MessageProtocol: "legacy", PayloadEncoding: "json"},
		"simple-thing":       {MessageProtocol: "simple", PayloadEncoding: "json"},
	})
	retryHandler, ok := h.(interface {
		RetryDeltaNotify(context.Context, string, shadow.DeltaRetryMsg) shadow.RetryPublishResult
	})
	require.True(t, ok)

	const thingId = "legacy-retry-thing"
	res := retryHandler.RetryDeltaNotify(ctx, thingId, shadow.DeltaRetryMsg{
		Version: 7,
		Delta:   shadow.StateValue{"color": "red"},
		Desired: shadow.StateValue{"color": "red"},
	})
	require.Equal(t, shadow.RetryResultSent, res)
	msgs := mc.PublishedMessages()
	require.Len(t, msgs, 1)
	require.Equal(t, shadow.TopicDeltaStateOf(thingId), msgs[0].Topic)
	require.Equal(t, "PublishReliable", msgs[0].Method)
	var notice shadow.DeltaStateNotice
	require.NoError(t, mustCodec(t).Unmarshal(msgs[0].Payload, &notice))
	require.Equal(t, int64(7), notice.Version)
	require.Equal(t, shadow.StateValue{"color": "red"}, notice.State)
	require.Empty(t, notice.ClientToken)

	before := len(msgs)
	res = retryHandler.RetryDeltaNotify(ctx, "simple-thing", shadow.DeltaRetryMsg{
		Version: 8, Delta: shadow.StateValue{"color": "blue"},
	})
	require.Equal(t, shadow.RetryResultSkipped, res)
	require.Len(t, mc.PublishedMessages(), before)

	// A transient profile lookup error must be retryable, not treated as protocol mismatch.
	errHandler := shadow.NewShadowHandler(mc, mustCodec(t), staticProfiles{})
	errRetry, ok := errHandler.(interface {
		RetryDeltaNotify(context.Context, string, shadow.DeltaRetryMsg) shadow.RetryPublishResult
	})
	require.True(t, ok)
	res = errRetry.RetryDeltaNotify(ctx, "profile-lookup-error", shadow.DeltaRetryMsg{
		Version: 9, Delta: shadow.StateValue{"color": "green"},
	})
	require.Equal(t, shadow.RetryResultError, res)
	require.Len(t, mc.PublishedMessages(), before)
}
