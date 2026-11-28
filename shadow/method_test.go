package shadow_test

import (
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/pkg/errors"
	"ruff.io/tio/connector/mock"
	"ruff.io/tio/pkg/model"

	"github.com/stretchr/testify/require"
	"ruff.io/tio/shadow"
)

func TestTopicMethodRequest(t *testing.T) {
	cases := []struct {
		thingId string
		method  string
		expect  string
	}{
		{thingId: "abcd", method: "mmm1", expect: "$iothub/things/abcd/methods/mmm1/req"},
		{thingId: "xxqk", method: "m0sd5", expect: "$iothub/things/xxqk/methods/m0sd5/req"},
	}

	for _, c := range cases {
		topic := shadow.TopicMethodRequest(c.thingId, c.method)
		require.Equal(t, topic, c.expect)
	}
}

func TestTopicMethodAllResponse(t *testing.T) {
	expect := "$iothub/things/+/methods/+/resp"
	topic := shadow.TopicMethodAllResponse()
	require.Equal(t, expect, topic)
}

func TestDirectMethodHandler_Invoke(t *testing.T) {
	t.Parallel()

	cases := []struct {
		timeoutMs int
		offline   bool
		req       shadow.MethodReqMsg
		resp      shadow.MethodResp
		err       error
	}{
		{
			timeoutMs: 50,
			req: shadow.MethodReqMsg{
				ThingId: "111111", Method: "mmmm1", RespTimeout: 1,
				Req: shadow.MethodReq{
					ClientToken: "111111",
					Data: struct {
						Color string `json:"color"`
					}{Color: "red"},
				},
			},
			resp: shadow.MethodResp{
				ClientToken: "111111",
				Data:        "xkl",
				Code:        200,
				Message:     "OK",
			},
			err: nil,
		},
		{
			timeoutMs: 1001,
			req: shadow.MethodReqMsg{
				ThingId: "222222", Method: "mmmm1", RespTimeout: 1,
				Req: shadow.MethodReq{
					ClientToken: "222222",
					Data: struct {
						Conf string `json:"conf"`
					}{Conf: "xxkkk"},
				},
			},
			err: model.ErrDirectMethodTimeout,
		},
		{
			timeoutMs: 1001,
			offline:   true,
			req: shadow.MethodReqMsg{
				ThingId: "3333333", Method: "mmmm1",
				RespTimeout: 1,
				Req: shadow.MethodReq{
					ClientToken: "3333333",
					Data: struct {
						Color string `json:"color"`
					}{Color: "red"},
				},
			},
			err: model.ErrDirectMethodThingOffline,
		},
	}

	for _, c := range cases {
		mc := mock.NewMockConnector()
		_ = mc.Start(ctx)

		mc.SetConnected(c.req.ThingId, !c.offline)

		handler := shadow.NewMethodHandler(mc, mustCodec(t), nil)
		err := handler.InitMethodHandler(ctx)
		require.NoError(t, err)

		go func() {
			respJson, _ := json.Marshal(c.resp, json.Deterministic(true), json.FormatNilMapAsNull(true), json.FormatNilSliceAsNull(true))
			cCopy := c
			time.Sleep(time.Millisecond * time.Duration(cCopy.timeoutMs))
			respTopic := shadow.TopicMethodResponse(cCopy.req.ThingId, cCopy.req.Method)
			mc.SimulateMessage(respTopic, respJson)
		}()

		resp, err := handler.InvokeMethod(ctx, c.req)
		if c.err != nil {
			require.Truef(t, errors.Is(err, c.err), "should throw error %v", c.err)
		} else {
			require.NoError(t, err, "should no error for %s", c.req.ThingId)
			require.Equal(t, c.resp, resp, "response should be")
		}
	}
}

func TestDirectMethodDuplicateClientTokenRejected(t *testing.T) {
	t.Parallel()

	const thingId = "duplicate-token-thing"
	const token = "same-token"

	mc := mock.NewMockConnector()
	require.NoError(t, mc.Start(ctx))
	mc.SetConnected(thingId, true)

	handler := shadow.NewMethodHandler(mc, mustCodec(t), nil)
	require.NoError(t, handler.InitMethodHandler(ctx))

	req := func() shadow.MethodReqMsg {
		return shadow.MethodReqMsg{
			ThingId: thingId, Method: "echo", RespTimeout: 1,
			Req: shadow.MethodReq{ClientToken: token, Data: "first"},
		}
	}

	type result struct {
		resp shadow.MethodResp
		err  error
	}
	firstCh := make(chan result, 1)
	go func() {
		resp, err := handler.InvokeMethod(ctx, req())
		firstCh <- result{resp, err}
	}()
	require.Eventually(t, func() bool { return len(mc.PublishedMessages()) == 1 },
		time.Second, 5*time.Millisecond, "first request was not published")

	secondCh := make(chan error, 1)
	go func() {
		_, err := handler.InvokeMethod(ctx, req())
		secondCh <- err
	}()

	// A duplicate in-flight token must be rejected before any response is sent.
	// On overwrite behavior the second call would swallow the response below.
	select {
	case err := <-secondCh:
		require.Error(t, err)
	case <-time.After(100 * time.Millisecond):
		t.Fatal("duplicate client token was not rejected")
	}

	payload, err := mustCodec(t).Marshal(shadow.MethodResp{ClientToken: token, Code: 200, Data: "first"})
	require.NoError(t, err)
	mc.SimulateMessage(shadow.TopicMethodResponse(thingId, "echo"), payload)

	select {
	case got := <-firstCh:
		require.NoError(t, got.err)
		require.Equal(t, "first", got.resp.Data)
	case <-time.After(time.Second):
		t.Fatal("first call did not receive its response")
	}
}
