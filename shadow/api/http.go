package api

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/pkg/errors"
	"ruff.io/tio/connector"
	"ruff.io/tio/pkg/model"
	"ruff.io/tio/shadow"
	"ruff.io/tio/thing"

	restfulspec "github.com/emicklei/go-restful-openapi/v2"
	"github.com/emicklei/go-restful/v3"
	rest "ruff.io/tio/pkg/restapi"
)

const (
	defaultMethodReqTimeout = 30
)

type ShadowQuery struct {
	Query string `json:"query" description:"SQL-like query string" default:"select * from shadow"`
}

func Service(
	ctx context.Context,
	thingWs *restful.WebService,
	svc shadow.Service,
	thingSvc thing.Service,
	method shadow.MethodHandler,
) *restful.WebService {
	ws := thingWs

	tags := []string{"shadows"}

	ws.Route(ws.POST("/shadows/query").
		To(QueryHandler(ctx, svc)).
		Operation("query").
		Notes(
			"SQL query string like : select * from shadow where \\`tags.zone\\` = 'Shanghai'.\n"+
				"\nJSON path (eg: tags.Shanghai) must be surrounded with `` .\n"+
				"\nThese fields are queryable: \n"+
				"  - `thingId, createdAt, updatedAt, version`\n"+
				"  - filed about connection: `connected, connectedAt, disconnectedAt, remoteAddr` \n"+
				"  - field under `tags, state.reported, state.desired` , eg: tags.zone, state.reported.loc.lat, sate.desired.x.y\n"+
				"\nThese fields can be used as sorting fields:\n"+
				"  - `thingId, createdAt, updatedAt`\n",
		).
		Metadata(restfulspec.KeyOpenAPITags, tags).
		Param(ws.QueryParameter("pageIndex", "").DefaultValue("1")).
		Param(ws.QueryParameter("pageSize", "").DefaultValue("10")).
		Reads(ShadowQuery{}).
		Returns(200, "OK", rest.RespOK(shadow.Page{})))

	ws.Route(ws.PUT("/{id}/shadows/default/state/desired").
		To(PatchDesiredStateHandler(ctx, svc)).
		Operation("set-state-desired").
		Doc("set shadow desired state").
		Metadata(restfulspec.KeyOpenAPITags, tags).
		Param(ws.PathParameter("id", "thing id")).
		Reads(shadow.StateReq{}).
		Returns(200, "OK", rest.RespOK("")))

	ws.Route(ws.GET("/{id}/shadows/default").
		To(GetDesiredStateHandler(ctx, svc)).
		Operation("get-one").
		Doc("get shadow").
		Metadata(restfulspec.KeyOpenAPITags, tags).
		Param(ws.PathParameter("id", "thing id")).
		Returns(200, "OK", rest.RespOK(shadow.ShadowWithStatus{})))

	if method != nil {
		ws.Route(ws.POST("/{id}/methods/{name}").
			To(InvokeMethodHandler(ctx, method, thingSvc)).
			Operation("invoke-direct-method").
			Doc("invoke thing direct method").
			Metadata(restfulspec.KeyOpenAPITags, tags).
			Param(ws.PathParameter("id", "thing id")).
			Param(ws.PathParameter("name", "method name")).
			Reads(MethodInvokeReq{}).
			Returns(200, "OK", rest.RespOK(MethodInvokeResp{Data: struct{}{}})))
	}

	ws.Route(ws.PUT("/{id}/shadows/tags").
		To(SetTagsHandler(ctx, svc)).
		Operation("set-tags").
		Doc("set shadow tags property").
		Metadata(restfulspec.KeyOpenAPITags, tags).
		Param(ws.PathParameter("id", "thing id")).
		Reads(shadow.TagsReq{}).
		Returns(200, "OK", rest.RespOK("")))

	return ws
}

func GetDesiredStateHandler(ctx context.Context, svc shadow.Service) restful.RouteFunction {
	return func(r *restful.Request, w *restful.Response) {
		thingId := r.PathParameter("id")
		s, err := svc.Get(ctx, thingId)
		if err != nil {
			if errors.Is(err, model.ErrNotFound) {
				rest.SendResp(w, 404, rest.Resp[any]{Code: 404, Message: err.Error()})
			} else {
				slog.Error("Error getting shadow", "error", err)
				rest.SendResp(w, 500, rest.Resp[any]{Code: 500, Message: err.Error()})
			}
		} else {
			rest.SendResp(w, 200, rest.RespOK(s))
		}
	}
}

func QueryHandler(ctx context.Context, svc shadow.Service) restful.RouteFunction {
	return func(r *restful.Request, w *restful.Response) {
		pq := getPageQuery(r)

		var shadowQuery ShadowQuery
		err := r.ReadEntity(&shadowQuery)
		if err != nil {
			rest.SendResp(w, 400, rest.Resp[any]{Code: 400, Message: err.Error()})
			return
		}
		res, err := svc.Query(ctx, pq, shadowQuery.Query)

		if err != nil {
			if !checkHttpErrAndSend(err, w) {
				slog.Error("Error querying shadows", "error", err)
				rest.SendResp(w, 500, rest.Resp[any]{Code: 500, Message: err.Error()})
			}
		} else {
			rest.SendResp(w, 200, rest.RespOK(res))
		}
	}
}

func getPageQuery(r *restful.Request) model.PageQuery {
	var err error
	q := model.PageQuery{}
	q.PageIndex, err = strconv.Atoi(r.QueryParameter("pageIndex"))
	if err != nil {
		q.PageIndex = 1
		slog.Info("No valid query param withAuthValue use default value", "pageIndex", q.PageIndex)
	}
	q.PageSize, err = strconv.Atoi(r.QueryParameter("pageSize"))
	if err != nil {
		q.PageSize = 10
		slog.Info("No valid query param withAuthValue use default value", "pageSize", q.PageSize)
	}

	return q
}

func PatchDesiredStateHandler(ctx context.Context, svc shadow.Service) restful.RouteFunction {
	return func(r *restful.Request, w *restful.Response) {
		thingId := r.PathParameter("id")
		var stateReq shadow.StateReq
		err := r.ReadEntity(&stateReq)
		if err != nil {
			slog.Info("Bad request to set desired", "error", err)
			rest.SendResp(w, 400, rest.Resp[any]{Code: 400, Message: err.Error()})
			return
		}
		if stateReq.ClientToken == "" || stateReq.State.Desired == nil || stateReq.State.Reported != nil {
			slog.Info("Bad request to set desired", "error", err, "body", stateReq)
			rest.SendResp(w, 400, rest.Resp[any]{Code: 400, Message: "Invalid request body"})
			return
		}
		_, err = svc.SetDesired(ctx, thingId, stateReq)
		if err != nil {
			slog.Error("Error setting desired", "error", err, "body", stateReq)
			if !checkHttpErrAndSend(err, w) {
				rest.SendResp(w, 500, rest.Resp[any]{Code: 500, Message: err.Error()})
			}
			return
		}
		rest.SendResp(w, 200, rest.RespOK(""))
	}
}

func SetTagsHandler(ctx context.Context, svc shadow.Service) restful.RouteFunction {
	return func(r *restful.Request, w *restful.Response) {
		thingId := r.PathParameter("id")
		var tagsReq shadow.TagsReq
		err := r.ReadEntity(&tagsReq)
		if err != nil {
			slog.Info("Bad request to set tags", "error", err)
			rest.SendResp(w, 400, rest.Resp[any]{Code: 400, Message: err.Error()})
			return
		}
		if tagsReq.Tags == nil {
			slog.Info("Bad request to set tags", "error", err, "body", tagsReq)
			rest.SendResp(w, 400, rest.Resp[any]{Code: 400, Message: "Invalid request body"})
			return
		}
		err = svc.SetTag(ctx, thingId, tagsReq)
		if err != nil {
			slog.Error("Error setting tags", "error", err, "body", tagsReq)
			if !checkHttpErrAndSend(err, w) {
				rest.SendResp(w, 500, rest.Resp[any]{Code: 500, Message: err.Error()})
			}
			return
		}
		rest.SendResp(w, 200, rest.RespOK(""))
	}
}

type MethodInvokeReq struct {
	ConnTimeout int `json:"connTimeout" description:"waiting time for the thing to come online, in seconds"`
	RespTimeout int `json:"respTimeout" description:"waiting time for the thing to response, in seconds"`
	Data        any `json:"data" description:"Any legal json data, including basic types, array, object, etc."`
}

type MethodInvokeResp struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data"`
}

func InvokeMethodHandler(
	ctx context.Context,
	method shadow.MethodHandler,
	thingSvc thing.Service,
) restful.RouteFunction {
	return func(r *restful.Request, w *restful.Response) {
		thingId := r.PathParameter("id")
		name := r.PathParameter("name")
		var req MethodInvokeReq
		err := r.ReadEntity(&req)
		if err != nil {
			slog.Info("Bad request for invoking thing", "thingId", thingId, "name", name, "error", err)
			rest.SendResp(w, 400, rest.Resp[any]{Code: 400, Message: err.Error()})
			return
		}
		if req.ConnTimeout > 300 {
			rest.SendResp(w, 400, rest.Resp[any]{Code: 400, Message: "connTimeout should between 0 and 300 second"})
			return
		}
		if req.RespTimeout < 0 || req.RespTimeout > 300 {
			rest.SendResp(w, 400, rest.Resp[any]{Code: 400, Message: "respTimeout should between 0 and 300 second"})
			return
		}

		reqMsg := shadow.MethodReqMsg{
			ThingId:     thingId,
			Method:      name,
			ConnTimeout: req.ConnTimeout,
			RespTimeout: req.RespTimeout,
			Req: shadow.MethodReq{
				ClientToken: fmt.Sprintf("tk-sys-%d", time.Now().UnixNano()),
				Data:        req.Data,
			},
		}

		start := time.Now()
		timing := &connector.MethodTiming{Attrs: make([]slog.Attr, 0, 14)}
		reqCtx := connector.WithMethodTiming(r.Request.Context(), timing)
		logRequest := func(level slog.Level, result slog.Attr) {
			elapsed := time.Since(start)
			if level == slog.LevelDebug && elapsed > 2*time.Second {
				level = slog.LevelWarn
			}
			attrs := append(timing.Attrs, slog.String("thing_id", thingId), slog.String("method", name),
				slog.String("client_token", reqMsg.Req.ClientToken), slog.Int64("total_ms", elapsed.Milliseconds()), result)
			slog.LogAttrs(reqCtx, level, "Direct method request", attrs...)
		}
		logError := func(err error) {
			level := slog.LevelError
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				level = slog.LevelWarn
			}
			logRequest(level, slog.Any("error", err))
		}

		exist, err := thingSvc.Exist(ctx, thingId)
		timing.Record("exists_ms", start)
		if err != nil {
			logError(err)
			rest.SendResp(w, 500, rest.Resp[any]{Code: 500, Message: err.Error(), Data: nil})
			return
		}
		if !exist {
			logRequest(slog.LevelWarn, slog.String("error", "thing not found"))
			rest.SendResp(w, 404, rest.Resp[any]{Code: 404, Message: "thing not found"})
			return
		}

		if reqMsg.RespTimeout == 0 {
			reqMsg.RespTimeout = defaultMethodReqTimeout
		}

		resp, err := method.InvokeMethod(reqCtx, reqMsg)
		if err != nil {
			logError(err)
			if !checkHttpErrAndSend(err, w) {
				rest.SendResp(w, 500, rest.Resp[any]{Code: 500, Message: err.Error(), Data: nil})
			}
		} else {
			level := slog.LevelDebug
			if !resp.Successful() {
				level = slog.LevelWarn
			}
			logRequest(level, slog.Int("code", resp.Code))
			res := MethodInvokeResp{
				Code:    resp.Code,
				Message: resp.Message,
				Data:    resp.Data,
			}
			rest.SendResp(w, 200, rest.RespOK(res))
		}
	}
}

func checkHttpErrAndSend(err error, w http.ResponseWriter) bool {
	if err != nil {
		var he model.HttpErr
		if ok := errors.As(err, &he); ok {
			rest.SendResp(w, he.HttpCode, rest.Resp[any]{Code: he.Code, Message: err.Error()})
			return true
		}
	}
	return false
}
