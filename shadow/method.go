package shadow

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pkg/errors"
	"ruff.io/tio/connector"
	"ruff.io/tio/metrics"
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
	ConnTimeout int    `json:"connTimeout"`     // seconds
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

// Successful accepts zero for compatibility with existing devices.
func (r MethodResp) Successful() bool {
	return r.Code == 200 || r.Code == 0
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
	pendingMu sync.Mutex
	pending   map[string]map[string]pendingResp
	respDrops atomic.Int64
}

type pendingResp struct {
	respChan chan MethodResp
	done     chan struct{}
	codec    codec.Codec
}

type methodRespJob struct {
	thingId string
	payload []byte
}

var _ MethodHandler = (*mqttMethod)(nil)

func NewMethodHandler(conn connector.Connector, c codec.Codec, profiles connector.DeviceProfileGetter) MethodHandler {
	return &mqttMethod{
		connector: conn,
		codec:     c,
		profiles:  profiles,
		pending:   make(map[string]map[string]pendingResp),
	}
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
	start := time.Now()
	online, err := h.connector.IsConnected(msg.ThingId)
	connector.MethodTimingFrom(ctx).Record("online_ms", start)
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
	timing := connector.MethodTimingFrom(ctx)
	start := time.Now()
	j, err := c.Marshal(msg.Req)
	timing.Record("encode_ms", start)
	if err != nil {
		return MethodResp{}, errors.WithMessage(err, "request json marshal")
	}

	outCh := h.addPending(msg.ThingId, msg.Req.ClientToken, c)
	defer h.removePending(msg.ThingId, msg.Req.ClientToken)

	if err = timing.Publish(h.connector, topic, j); err != nil {
		return MethodResp{}, errors.WithMessage(err, "send method request")
	}
	//ok := token.WaitTimeout(time.Second * time.Duration(msg.RespTimeout))
	//if !ok {
	//	return MethodResp{}, errors.Errorf("send request timeout in %d seconds", msg.RespTimeout)
	//}

	defer timing.Record("reply_wait_ms", time.Now())
	select {
	case <-time.After(time.Second * time.Duration(msg.RespTimeout)):
		return MethodResp{},
			errors.Wrapf(model.ErrDirectMethodTimeout, "wait %d seconds for response", msg.RespTimeout)
	case <-ctx.Done():
		return MethodResp{}, ctx.Err()
	case res, ok := <-outCh:
		if !ok {
			return MethodResp{}, errors.Errorf("out channel closed")
		}
		return res, nil
	}
}

func (h *mqttMethod) removePending(thingId, clientToken string) {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	if tokenMap, ok := h.pending[thingId]; ok {
		if tkResp, ok := tokenMap[clientToken]; ok {
			close(tkResp.done)
			delete(tokenMap, clientToken)
		}
		if len(tokenMap) == 0 {
			delete(h.pending, thingId)
		}
	}
}

func (h *mqttMethod) addPending(thingId, clientToken string, c codec.Codec) <-chan MethodResp {
	outCh := make(chan MethodResp, 1)
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	tokenMap := h.pending[thingId]
	if tokenMap == nil {
		tokenMap = make(map[string]pendingResp, 1)
		h.pending[thingId] = tokenMap
	}
	tokenMap[clientToken] = pendingResp{respChan: outCh, done: make(chan struct{}), codec: c}
	return outCh
}

func (h *mqttMethod) hasPending(thingId string) bool {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	return len(h.pending[thingId]) > 0
}

const (
	methodRespWorkerCount = 32
	methodRespQueueCap    = 4096
)

func (h *mqttMethod) subscribeMethodResp(ctx context.Context) error {
	topic := TopicMethodAllResponse()
	inCh := make(chan methodRespJob, methodRespQueueCap)
	err := h.connector.Subscribe(ctx, topic, func(msg connector.Message) {
		thingId, err := model.GetThingIdFromTopic(msg.Topic())
		if err != nil {
			slog.Error("Got wrong topic msg topic for method response")
			return
		}
		if !h.hasPending(thingId) {
			slog.Debug("Method response got no request", "thingId", thingId)
			return
		}
		job := methodRespJob{thingId: thingId, payload: msg.Payload()}
		select {
		case inCh <- job:
		case <-ctx.Done():
		default:
			metrics.InternalQueueDropped.WithLabelValues("method_resp").Inc()
			if n := h.respDrops.Add(1); n == 1 || n%100 == 0 {
				slog.Warn("Method response queue full, dropping message", "thingId", thingId, "dropped", n)
			}
		}
	})
	if err != nil {
		return err
	}

	for range methodRespWorkerCount {
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case job := <-inCh:
					h.handleMethodResp(ctx, job.thingId, job.payload)
				}
			}
		}()
	}

	return nil
}

func (h *mqttMethod) handleMethodResp(ctx context.Context, thingId string, payload []byte) {
	h.pendingMu.Lock()
	tokenMap := h.pending[thingId]
	if len(tokenMap) == 0 {
		h.pendingMu.Unlock()
		return
	}
	// Snapshot pending entries so unmarshaling runs without holding pendingMu.
	type candidate struct {
		token string
		resp  pendingResp
	}
	candidates := make([]candidate, 0, len(tokenMap))
	for k, v := range tokenMap {
		candidates = append(candidates, candidate{token: k, resp: v})
	}
	h.pendingMu.Unlock()

	// A thing may have calls in flight with different encodings while its
	// profile changes, so try each pending call's codec.
	for _, c := range candidates {
		var r MethodResp
		if err := c.resp.codec.Unmarshal(payload, &r); err != nil || r.ClientToken != c.token {
			continue
		}
		select {
		case <-c.resp.done:
		case c.resp.respChan <- r:
		case <-ctx.Done():
		}
		return
	}
}
