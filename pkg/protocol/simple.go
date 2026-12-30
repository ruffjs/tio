package protocol

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"log/slog"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/panjf2000/ants/v2"
	"github.com/pkg/errors"
	"ruff.io/tio/connector"
	"ruff.io/tio/metrics"
	"ruff.io/tio/pkg/codec"
	"ruff.io/tio/pkg/model"
	"ruff.io/tio/shadow"
)

const (
	maxSimpleWorkerCount = 500
	simpleShadowQueueCap = 10000
	simpleNtpWorkerCount = 32
	simpleNtpQueueCap    = 4096
)

type simpleNtpRequest struct {
	ctx            context.Context
	thingId        string
	payload        []byte
	serverRecvTime int64
}

type SimpleHandler struct {
	connector    connector.Connector
	codec        codec.Codec
	profiles     connector.DeviceProfileGetter
	shadowSvc    shadow.Service
	ctx          context.Context
	cancel       context.CancelFunc
	pool         *ants.PoolWithFunc
	wg           sync.WaitGroup
	stopOnce     sync.Once
	pendingMu    sync.Mutex
	pendingCalls map[string]map[string]pendingCall
	ntpDrops     atomic.Int64
	shadowDrops  atomic.Int64
}

type pendingCall struct {
	codec codec.Codec
	ch    chan MethodResp
}

func NewSimpleHandler(conn connector.Connector, c codec.Codec, shadowSvc shadow.Service, profiles connector.DeviceProfileGetter) (*SimpleHandler, error) {
	h := &SimpleHandler{
		connector:    conn,
		codec:        c,
		profiles:     profiles,
		shadowSvc:    shadowSvc,
		pendingCalls: make(map[string]map[string]pendingCall),
	}

	pool, err := ants.NewPoolWithFunc(maxSimpleWorkerCount, func(req any) {
		r := req.(simpleRequest)
		h.handlePoolRequest(r.ctx, r.thingId, r.typ, r.payload)
	})
	if err != nil {
		return nil, errors.Wrap(err, "create worker pool")
	}
	h.pool = pool

	return h, nil
}

type simpleRequest struct {
	ctx     context.Context
	thingId string
	typ     string
	payload []byte
}

func (h *SimpleHandler) Start(ctx context.Context) error {
	upCtx, upCancel := context.WithCancel(ctx)
	workerCtx, workerCancel := context.WithCancel(ctx)
	h.ctx = ctx
	h.cancel = workerCancel

	ntpCh := make(chan simpleNtpRequest, simpleNtpQueueCap)
	shadowCh := make(chan simpleRequest, simpleShadowQueueCap)
	err := h.connector.QueueSubscribe(upCtx, TopicAllUp(), "tio-simple", func(msg connector.Message) {
		thingId, direction, typ, err := ParseTopic(msg.Topic())
		if err != nil {
			slog.Error("parse simple topic", "error", err, "topic", msg.Topic())
			return
		}
		if direction != LevelUp {
			slog.Error("unexpected topic direction", "direction", direction, "topic", msg.Topic())
			return
		}

		switch typ {
		case TypeMethodResp:
			// Handled by the broadcast subscription below: pending calls are node-local.
		case TypeNtpReq:
			req := simpleNtpRequest{
				ctx:            workerCtx,
				thingId:        thingId,
				payload:        msg.Payload(),
				serverRecvTime: time.Now().UnixMilli(),
			}
			select {
			case ntpCh <- req:
			case <-workerCtx.Done():
			default:
				metrics.InternalQueueDropped.WithLabelValues("simple_ntp").Inc()
				if n := h.ntpDrops.Add(1); n == 1 || n%100 == 0 {
					slog.Warn("simple ntp queue full, dropping request", "thingId", thingId, "dropped", n)
				}
			}
		case TypeShadowGet, TypeShadowUpdate:
			req := simpleRequest{ctx: workerCtx, thingId: thingId, typ: typ, payload: msg.Payload()}
			select {
			case shadowCh <- req:
			case <-workerCtx.Done():
			default:
				metrics.InternalQueueDropped.WithLabelValues("simple_shadow").Inc()
				if n := h.shadowDrops.Add(1); n == 1 || n%100 == 0 {
					slog.Warn("simple shadow queue full, dropping request", "thingId", thingId, "type", typ, "dropped", n)
				}
			}
		default:
			slog.Warn("unknown up type", "type", typ, "thingId", thingId)
		}
	})
	if err != nil {
		upCancel()
		workerCancel()
		return errors.Wrap(err, "subscribe to simple up topic")
	}

	// Method responses must reach every node because pending calls are node-local.
	err = h.connector.Subscribe(ctx, TopicAllUpOf(TypeMethodResp), func(msg connector.Message) {
		thingId, _, _, err := ParseTopic(msg.Topic())
		if err != nil {
			slog.Error("parse simple method response topic", "error", err, "topic", msg.Topic())
			return
		}
		h.handleMethodResp(thingId, msg.Payload())
	})
	if err != nil {
		upCancel()
		workerCancel()
		return errors.Wrap(err, "subscribe to simple method response")
	}

	h.wg.Go(func() {
		for {
			select {
			case <-workerCtx.Done():
				return
			case req := <-shadowCh:
				if err := h.pool.Invoke(req); err != nil {
					slog.Error("invoke worker", "error", err, "thingId", req.thingId)
				}
			}
		}
	})

	for range simpleNtpWorkerCount {
		h.wg.Go(func() {
			for {
				select {
				case <-workerCtx.Done():
					return
				case req := <-ntpCh:
					h.handleNtpReq(req.ctx, req.thingId, req.payload, req.serverRecvTime)
				}
			}
		})
	}

	h.shadowSvc.SubscribeUpdate(h.handleShadowDesired)
	h.shadowSvc.SubscribeDeltaRetry(h.retryShadowDesired)
	go func() {
		<-ctx.Done()
		upCancel()
		h.Stop()
	}()

	slog.Info("Simple protocol handler started")
	return nil
}

func (h *SimpleHandler) handlePoolRequest(ctx context.Context, thingId, typ string, payload []byte) {
	switch typ {
	case TypeShadowGet:
		h.handleShadowGet(ctx, thingId, payload)
	case TypeShadowUpdate:
		h.handleShadowUpdate(ctx, thingId, payload)
	default:
		slog.Warn("unknown pool request type", "type", typ, "thingId", thingId)
	}
}

func (h *SimpleHandler) resolveCodec(ctx context.Context, thingId string) (codec.Codec, bool) {
	if ctx == nil {
		ctx = h.ctx
	}
	c, err := codec.ForDevice(ctx, h.codec, h.profiles, thingId, "simple")
	if err != nil {
		if !errors.Is(err, codec.ErrProtocolMismatch) {
			slog.Error("Resolve device codec", "thingId", thingId, "error", err)
		}
		return nil, false
	}
	return c, true
}

func (h *SimpleHandler) handleShadowGet(ctx context.Context, thingId string, payload []byte) {
	c, ok := h.resolveCodec(ctx, thingId)
	if !ok {
		return
	}
	var req ShadowGetReq
	if len(payload) > 0 {
		if err := c.Unmarshal(payload, &req); err != nil {
			h.publish(c, TopicDown(thingId, TypeShadowGetReply), ShadowGetReply{
				Code: 400, Message: "Invalid shadow get",
			})
			return
		}
	}
	switch req.Type {
	case "", "all", "desired", "reported":
	default:
		h.publish(c, TopicDown(thingId, TypeShadowGetReply), ShadowGetReply{
			Code: 400, Message: "type must be desired, reported or all",
		})
		return
	}
	ss, err := h.shadowSvc.Get(ctx, thingId)
	if err != nil {
		h.publish(c, TopicDown(thingId, TypeShadowGetReply), ShadowGetReply{
			Code:    500,
			Message: "Failed to read shadow",
		})
		return
	}

	desired := ss.State.Desired
	if desired == nil {
		desired = map[string]any{}
	}
	reported := ss.State.Reported
	if reported == nil {
		reported = map[string]any{}
	}

	if req.Type == "desired" {
		reported = nil
	} else if req.Type == "reported" {
		desired = nil
	}

	h.publish(c, TopicDown(thingId, TypeShadowGetReply), ShadowGetReply{
		Code:    200,
		Version: ss.Version,
		State: &ShadowState{
			Desired:  desired,
			Reported: reported,
		},
	})
}

func (h *SimpleHandler) handleShadowUpdate(ctx context.Context, thingId string, payload []byte) {
	c, ok := h.resolveCodec(ctx, thingId)
	if !ok {
		return
	}
	var req ShadowUpdateReq
	if err := c.Unmarshal(payload, &req); err != nil {
		h.publish(c, TopicDown(thingId, TypeShadowUpdateReply), ShadowUpdateReply{
			Code:    400,
			Message: "Invalid shadow update",
		})
		return
	}
	if err := validateShadowUpdate(req); err != nil {
		h.publish(c, TopicDown(thingId, TypeShadowUpdateReply), ShadowUpdateReply{
			Code:    400,
			Message: err.Error(),
		})
		return
	}

	sr := shadow.StateReq{
		State:   shadow.StateDR{Reported: req.State},
		Version: req.Version,
	}
	ss, err := h.shadowSvc.SetReported(ctx, thingId, sr)
	if err != nil {
		code := 500
		var version int64
		if errors.Is(err, model.ErrVersionConflict) {
			code = 409
			if cur, gErr := h.shadowSvc.Get(ctx, thingId); gErr == nil {
				version = cur.Version
			}
		} else if errors.Is(err, model.ErrNotFound) {
			code = 404
		} else if errors.Is(err, model.ErrShadowFormat) || errors.Is(err, model.ErrInvalidParams) {
			code = 400
		}
		reply := ShadowUpdateReply{
			Code:    code,
			Message: err.Error(),
		}
		if code == 409 {
			reply.Version = version
		}
		h.publish(c, TopicDown(thingId, TypeShadowUpdateReply), reply)
		return
	}

	h.publish(c, TopicDown(thingId, TypeShadowUpdateReply), ShadowUpdateReply{
		Code:    200,
		Version: ss.Version,
	})
}

func validateShadowUpdate(req ShadowUpdateReq) error {
	if req.State == nil {
		return errors.New("state must be object")
	}
	return nil
}

func (h *SimpleHandler) handleNtpReq(ctx context.Context, thingId string, payload []byte, serverRecvTime int64) {
	c, ok := h.resolveCodec(ctx, thingId)
	if !ok {
		return
	}
	var req NtpReq
	if err := c.Unmarshal(payload, &req); err != nil {
		h.publish(c, TopicDown(thingId, TypeNtpResp), NtpResp{
			Code:    400,
			Message: "Invalid ntp request",
		})
		return
	}
	if req.ClientSendTime <= 0 {
		h.publish(c, TopicDown(thingId, TypeNtpResp), NtpResp{
			Code:    400,
			Message: "Invalid clientSendTime",
		})
		return
	}

	serverSendTime := time.Now().UnixMilli()

	h.publish(c, TopicDown(thingId, TypeNtpResp), NtpResp{
		Code:           200,
		ClientSendTime: req.ClientSendTime,
		ServerRecvTime: serverRecvTime,
		ServerSendTime: serverSendTime,
	})
}

func (h *SimpleHandler) handleMethodResp(thingId string, payload []byte) {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()

	thingPending, ok := h.pendingCalls[thingId]
	if !ok {
		slog.Debug("method resp for unknown thing", "thingId", thingId)
		return
	}

	for id, call := range thingPending {
		var resp MethodResp
		if err := call.codec.Unmarshal(payload, &resp); err != nil || resp.ID != id {
			continue
		}
		select {
		case call.ch <- resp:
		default:
		}
		return
	}
	slog.Debug("method resp for unknown call", "thingId", thingId)
}

func (h *SimpleHandler) handleShadowDesired(thingId string, notice shadow.StateUpdatedNotice) {
	previous, current := notice.Previous.State.Desired, notice.Current.State.Desired
	if reflect.DeepEqual(previous, current) {
		return
	}
	c, ok := h.resolveCodec(h.ctx, thingId)
	if !ok {
		return
	}
	for name, value := range current {
		if old, exists := previous[name]; exists && reflect.DeepEqual(old, value) {
			continue
		}
		h.publish(c, TopicDown(thingId, TypeShadowDesired), ShadowDesired{
			Version: notice.Current.Version, Name: name, Value: value,
		})
	}
	for name := range previous {
		if _, exists := current[name]; !exists {
			h.publish(c, TopicDown(thingId, TypeShadowDesired), ShadowDesired{
				Version: notice.Current.Version, Name: name, Value: nil,
			})
		}
	}
}

func (h *SimpleHandler) retryShadowDesired(ctx context.Context, thingId string, msg shadow.DeltaRetryMsg) shadow.RetryPublishResult {
	if ctx == nil {
		ctx = h.ctx
	}
	c, err := codec.ForDevice(ctx, h.codec, h.profiles, thingId, "simple")
	if err != nil {
		if errors.Is(err, codec.ErrProtocolMismatch) {
			return shadow.RetryResultSkipped
		}
		slog.Error("resolve device codec for shadow desired retry", "thingId", thingId, "error", err)
		return shadow.RetryResultError
	}
	for name := range msg.Delta {
		if err := h.publishErr(c, TopicDown(thingId, TypeShadowDesired), ShadowDesired{
			Version: msg.Version, Name: name, Value: msg.Desired[name],
		}); err != nil {
			slog.Error("retry shadow desired", "thingId", thingId, "name", name, "error", err)
			return shadow.RetryResultError
		}
	}
	return shadow.RetryResultSent
}

func (h *SimpleHandler) Invoke(ctx context.Context, thingId string, method string, params any, timeout time.Duration) (SimpleInvokeResult, error) {
	timing := connector.MethodTimingFrom(ctx)
	start := time.Now()
	online, err := h.connector.IsConnected(thingId)
	timing.Record("online_ms", start)
	if err != nil {
		return SimpleInvokeResult{}, errors.Wrap(err, "check connection")
	}
	if !online {
		return SimpleInvokeResult{}, model.ErrDirectMethodThingOffline
	}

	c, err := codec.ForDevice(ctx, h.codec, h.profiles, thingId, "simple")
	if err != nil {
		return SimpleInvokeResult{}, err
	}

	replyCh := make(chan MethodResp, 1)
	var callIDStr string
	for {
		var id [12]byte
		rand.Read(id[:])
		callIDStr = base64.RawURLEncoding.EncodeToString(id[:])
		if h.addPendingCall(thingId, callIDStr, c, replyCh) {
			break
		}
	}
	defer h.removePendingCall(thingId, callIDStr)

	req := MethodReq{ID: callIDStr, Method: method, Data: params}

	if timing != nil {
		timing.Attrs = append(timing.Attrs, slog.String("call_id", callIDStr))
	}
	if err := h.publishReq(timing, c, TopicDown(thingId, TypeMethodReq), req); err != nil {
		return SimpleInvokeResult{}, errors.Wrap(err, "publish method request")
	}

	defer timing.Record("reply_wait_ms", time.Now())
	select {
	case <-time.After(timeout):
		return SimpleInvokeResult{}, model.ErrDirectMethodTimeout
	case <-ctx.Done():
		return SimpleInvokeResult{}, ctx.Err()
	case resp := <-replyCh:
		return SimpleInvokeResult{
			Code:    resp.Code,
			Data:    resp.Data,
			Message: resp.Message,
		}, nil
	}
}

func (h *SimpleHandler) publish(c codec.Codec, topic string, msg any) {
	if err := h.publishErr(c, topic, msg); err != nil {
		slog.Error("publish message", "error", err, "topic", topic)
	}
}

func (h *SimpleHandler) publishErr(c codec.Codec, topic string, msg any) error {
	payload, err := c.Marshal(msg)
	if err != nil {
		slog.Error("marshal message", "error", err, "topic", topic)
		return err
	}
	if err := h.connector.PublishReliable(topic, payload); err != nil {
		return errors.Wrap(err, "publish message")
	}
	return nil
}

func (h *SimpleHandler) publishReq(timing *connector.MethodTiming, c codec.Codec, topic string, msg any) error {
	start := time.Now()
	payload, err := c.Marshal(msg)
	timing.Record("encode_ms", start)
	if err != nil {
		return errors.Wrap(err, "marshal message")
	}
	if err := timing.Publish(h.connector, topic, payload); err != nil {
		return errors.Wrap(err, "publish message")
	}
	return nil
}

func (h *SimpleHandler) addPendingCall(thingId, callID string, c codec.Codec, ch chan MethodResp) bool {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()

	if h.pendingCalls[thingId] == nil {
		h.pendingCalls[thingId] = make(map[string]pendingCall)
	}
	if _, exists := h.pendingCalls[thingId][callID]; exists {
		return false
	}
	h.pendingCalls[thingId][callID] = pendingCall{codec: c, ch: ch}
	return true
}

func (h *SimpleHandler) removePendingCall(thingId, callID string) {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()

	if thingPending, ok := h.pendingCalls[thingId]; ok {
		delete(thingPending, callID)
		if len(thingPending) == 0 {
			delete(h.pendingCalls, thingId)
		}
	}
}

func (h *SimpleHandler) Stop() {
	h.stopOnce.Do(func() {
		if h.cancel != nil {
			h.cancel()
		}
		h.wg.Wait()
		if h.pool != nil {
			h.pool.Release()
		}
	})
}
