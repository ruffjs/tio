package ntp

import (
	"context"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"ruff.io/tio/connector"
	"ruff.io/tio/metrics"
	"ruff.io/tio/pkg/codec"
	"ruff.io/tio/pkg/model"
)

const (
	TopicThingsPrefix = "$iothub/things/"
	TopicReqTmpl      = TopicThingsPrefix + "{thingId}/ntp/req"
	TopicReqAll       = TopicThingsPrefix + "+/ntp/req"
	TopicRespTmpl     = TopicThingsPrefix + "{thingId}/ntp/resp"

	ntpWorkerCount = 32
	ntpQueueCap    = 4096
)

type ntpJob struct {
	msg            connector.Message
	serverRecvTime int64
}

type Resp struct {
	ClientSendTime int64 `json:"clientSendTime"`
	ServerRecvTime int64 `json:"serverRecvTime"`
	ServerSendTime int64 `json:"serverSendTime"`
}

type Req struct {
	ClientSendTime int64 `json:"clientSendTime"`
}

type Handler interface {
	InitNtpHandler(ctx context.Context) error
}

func TopicResp(thingId string) string {
	return strings.Replace(TopicRespTmpl, "{thingId}", thingId, -1)
}

func TopicReq(thingId string) string {
	return strings.Replace(TopicReqTmpl, "{thingId}", thingId, -1)
}

func NewNtpHandler(cl connector.PubSub, c codec.Codec, profiles connector.DeviceProfileGetter) Handler {
	return &ntpHandler{client: cl, codec: c, profiles: profiles}
}

type ntpHandler struct {
	client   connector.PubSub
	codec    codec.Codec
	profiles connector.DeviceProfileGetter
	drops    atomic.Int64
}

func (h *ntpHandler) InitNtpHandler(ctx context.Context) error {
	topic := TopicReqAll
	inCh := make(chan ntpJob, ntpQueueCap)
	err := h.client.QueueSubscribe(ctx, topic, "tio-ntp", func(msg connector.Message) {
		job := ntpJob{
			msg:            msg,
			serverRecvTime: time.Now().UnixMilli(),
		}
		select {
		case inCh <- job:
		case <-ctx.Done():
		default:
			metrics.InternalQueueDropped.WithLabelValues("ntp").Inc()
			if n := h.drops.Add(1); n == 1 || n%100 == 0 {
				slog.Warn("Ntp request queue full, dropping message", "topic", msg.Topic(), "dropped", n)
			}
		}
	})
	if err != nil {
		return err
	}

	for range ntpWorkerCount {
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case job := <-inCh:
					h.handleRequest(ctx, job.msg, job.serverRecvTime)
				}
			}
		}()
	}
	return nil
}

func (h *ntpHandler) handleRequest(ctx context.Context, msg connector.Message, serverRecvTime int64) {
	thingId, err := model.GetThingIdFromTopic(msg.Topic())
	if err != nil {
		slog.Error("Got wrong topic msg topic for ntp request", "error", err, "topic", msg.Topic())
		return
	}
	c, err := codec.ForDevice(ctx, h.codec, h.profiles, thingId, "legacy")
	if err != nil {
		slog.Debug("Skip ntp request for other protocol", "thingId", thingId, "error", err)
		return
	}
	var r Req
	if err := c.Unmarshal(msg.Payload(), &r); err != nil {
		slog.Error("Invalid message payload for ntp request", "payload", msg.Payload(), "topic", msg.Topic())
		return
	}
	serverSendTime := time.Now().UnixMilli()
	res := Resp{
		ClientSendTime: r.ClientSendTime,
		ServerRecvTime: serverRecvTime,
		ServerSendTime: serverSendTime,
	}
	j, err := c.Marshal(res)
	if err != nil {
		slog.Error("Marshal ntp response", "response", res, "error", err, "topic", msg.Topic())
		return
	}
	if err := h.client.Publish(TopicResp(thingId), j); err != nil {
		slog.Error("Ntp handler publish result error", "error", err, "topic", msg.Topic())
	}
}
