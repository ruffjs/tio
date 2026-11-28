package shadow

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"
	"ruff.io/tio/connector"
	"ruff.io/tio/pkg/codec"
	"ruff.io/tio/pkg/model"
)

const (
	TopicMethodPrefix = TopicThingsPrefix + "{thingId}/methods/{methodName}"
	TopicMethodReq    = "/req"
	TopicMethodResp   = "/resp"
)

type MethodReqMsg struct {
	ThingId     string `json:"thingId"`
	Method      string `json:"method"`
	RespTimeout int    `json:"responseTimeout"` // seconds
	Req         MethodReq
}

type MethodReq struct {
	ClientToken string `json:"clientToken,omitzero"`
	Data        any    `json:"data,omitzero"`
}

type MethodResp struct {
	ClientToken string `json:"clientToken,omitzero"`
	Data        any    `json:"data,omitzero"`
	Code        int    `json:"code"`
	Message     string `json:"message"`
}

type MethodRespMsg struct {
	ThingId string `json:"thingId"`
	Resp    MethodResp
}

type MethodHandler interface {
	InvokeMethod(ctx context.Context, req MethodReqMsg) (MethodResp, error)
	InitMethodHandler(ctx context.Context) error
}

func TopicMethodRequest(thingId, methodName string) string {
	return topicMethodPrefix(thingId, methodName) + TopicMethodReq
}

func TopicMethodResponse(thingId, methodName string) string {
	return topicMethodPrefix(thingId, methodName) + TopicMethodResp
}

func TopicMethodAllResponse() string {
	s := strings.Replace(TopicMethodPrefix, "{thingId}", "+", -1) + TopicMethodResp
	s = strings.Replace(s, "{methodName}", "+", -1)
	return s
}

// NewClientToken returns the opaque 16-character Base64URL token used to match
// a method request with its response.
func NewClientToken() string {
	var b [12]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func topicMethodPrefix(thingId, methodName string) string {
	s := strings.Replace(TopicMethodPrefix, "{thingId}", thingId, -1)
	s = strings.Replace(s, "{methodName}", methodName, -1)
	return s
}

// implement

type mqttMethod struct {
	connector connector.Connector
	codec     codec.Codec
	profiles  connector.DeviceProfileGetter
	pending   sync.Map
}

type pendingResp struct {
	respChan chan MethodResp
	done     chan struct{}
	codec    codec.Codec
}

var _ MethodHandler = (*mqttMethod)(nil)

func NewMethodHandler(conn connector.Connector, c codec.Codec, profiles connector.DeviceProfileGetter) MethodHandler {
	return &mqttMethod{connector: conn, codec: c, profiles: profiles}
}

func (h *mqttMethod) InitMethodHandler(ctx context.Context) error {
	err := h.subscribeMethodResp(ctx)
	if err != nil {
		return errors.Wrap(err, "start method handler")
	} else {
		slog.Info("Method response subscribe started")
	}
	return nil
}

func (h *mqttMethod) InvokeMethod(
	ctx context.Context,
	msg MethodReqMsg,
) (MethodResp, error) {
	online, err := h.connector.IsConnected(msg.ThingId)
	if err != nil {
		return MethodResp{}, errors.WithMessage(err, "could not get online status")
	}
	if !online {
		return MethodResp{}, model.ErrDirectMethodThingOffline
	}
	return h.doInvokeMethod(ctx, msg)
}

func (h *mqttMethod) doInvokeMethod(ctx context.Context,
	msg MethodReqMsg,
) (MethodResp, error) {
	c, err := codec.ForDevice(ctx, h.codec, h.profiles, msg.ThingId, "legacy")
	if err != nil {
		return MethodResp{}, err
	}
	topic := TopicMethodRequest(msg.ThingId, msg.Method)
	j, err := c.Marshal(msg.Req)
	if err != nil {
		return MethodResp{}, errors.WithMessage(err, "request json marshal")
	}

	outCh, added := h.addPending(msg.ThingId, msg.Req.ClientToken, c)
	if !added {
		return MethodResp{}, errors.Errorf("duplicate client token %q", msg.Req.ClientToken)
	}
	defer h.removePending(msg.ThingId, msg.Req.ClientToken)

	if err = h.connector.PublishReliable(topic, j); err != nil {
		return MethodResp{}, errors.WithMessage(err, "send method request")
	}
	//ok := token.WaitTimeout(time.Second * time.Duration(msg.RespTimeout))
	//if !ok {
	//	return MethodResp{}, errors.Errorf("send request timeout in %d seconds", msg.RespTimeout)
	//}

	select {
	case <-time.After(time.Second * time.Duration(msg.RespTimeout)):
		return MethodResp{},
			errors.Wrapf(model.ErrDirectMethodTimeout, "wait %d seconds for response", msg.RespTimeout)
	case <-ctx.Done():
		return MethodResp{}, errors.Errorf("interrupted by context done")
	case res, ok := <-outCh:
		if !ok {
			return MethodResp{}, errors.Errorf("out channel closed")
		}
		return res, nil
	}
}

func (h *mqttMethod) removePending(thingId, clientToken string) {
	if pResp, ok := h.pending.Load(thingId); ok {
		if tkResp, ok := pResp.(*sync.Map).Load(clientToken); ok {
			close(tkResp.(pendingResp).done)
			pResp.(*sync.Map).Delete(clientToken)
		}
	}
}

// addPending registers a call unless the token is already in flight. Returning
// false keeps a duplicate from overwriting another call's waiter.
func (h *mqttMethod) addPending(thingId, clientToken string, c codec.Codec) (<-chan MethodResp, bool) {
	outCh := make(chan MethodResp)
	tokenMap, _ := h.pending.LoadOrStore(thingId, new(sync.Map))
	if _, loaded := tokenMap.(*sync.Map).LoadOrStore(clientToken,
		pendingResp{respChan: outCh, done: make(chan struct{}), codec: c}); loaded {
		return nil, false
	}
	return outCh, true
}

func (h *mqttMethod) subscribeMethodResp(ctx context.Context) error {
	topic := TopicMethodAllResponse()
	err := h.connector.Subscribe(ctx, topic, func(msg connector.Message) {
		go func() {
			thingId, err := model.GetThingIdFromTopic(msg.Topic())
			if err != nil {
				slog.Error("Got wrong topic msg topic for method response")
				return
			}
			tokenMap, ok := h.pending.Load(thingId)
			if !ok {
				slog.Debug("Method response got no request", "thingId", thingId)
				return
			}
			// A thing may have calls in flight with different encodings while its
			// profile changes, so try each pending call's codec.
			tokenMap.(*sync.Map).Range(func(key, value any) bool {
				resp := value.(pendingResp)
				var r MethodResp
				if err := resp.codec.Unmarshal(msg.Payload(), &r); err != nil || r.ClientToken != key.(string) {
					return true
				}
				h.sendResp(ctx, MethodRespMsg{ThingId: thingId, Resp: r})
				return false
			})
		}()
	})

	return err
}

func (h *mqttMethod) sendResp(ctx context.Context, msg MethodRespMsg) {
	if tokenMap, ok := h.pending.Load(msg.ThingId); ok {
		resp, ok := tokenMap.(*sync.Map).Load(msg.Resp.ClientToken)
		if !ok {
			slog.Warn("Method response got no request", "thingId", msg.ThingId, "clientToken", msg.Resp.ClientToken)
			return
		}
		pResp := resp.(pendingResp)
		select {
		case <-pResp.done:
		case pResp.respChan <- msg.Resp:
		case <-ctx.Done():
		}
	} else {
		slog.Warn("Method response got no request", "thingId", msg.ThingId, "clientToken", msg.Resp.ClientToken)
	}
}
