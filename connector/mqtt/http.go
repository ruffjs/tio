package mqtt

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"time"

	restfulspec "github.com/emicklei/go-restful-openapi/v2"
	"github.com/emicklei/go-restful/v3"
	"github.com/wind-c/comqtt/v2/mqtt/system"

	"ruff.io/tio/connector/mqtt/embed"
	mqttmon "ruff.io/tio/connector/mqtt/monitor"
	rest "ruff.io/tio/pkg/restapi"
)

// OverviewProvider is the read-only view of the embedded MQTT broker monitor.
type OverviewProvider interface {
	Overview(time.Duration) mqttmon.MQTTOverview
}

// Service exposes the embedded comqtt broker's stats and clients for debugging.
// The client-kick endpoint lives in api.MQTTBrokerService; these routes only
// report the embedded broker's runtime state.
func Service(ctx context.Context, brk *embed.Broker, mon OverviewProvider) *restful.WebService {
	ws := new(restful.WebService)
	ws.
		Path("/api/v1/mqttBroker/embed").
		Consumes(restful.MIME_JSON).
		Produces(restful.MIME_JSON)

	tags := []string{"mqttBroker"}

	ws.Route(ws.GET("/stats").
		To(getEmbedBrokerStats(brk)).
		Operation("embed-stats").
		Doc("Get embedded mqtt broker stats info").
		Notes("Stats for tio's embedded comqtt MQTT broker.").
		Metadata(restfulspec.KeyOpenAPITags, tags).
		Returns(200, "OK", rest.RespOK(system.Info{})))

	ws.Route(ws.GET("/overview").
		To(getEmbedBrokerOverview(mon)).
		Operation("embed-overview").
		Doc("Get embedded mqtt broker current stats and message/byte rates").
		Notes("The series follows the monitor's sampling interval and history.").
		Metadata(restfulspec.KeyOpenAPITags, tags).
		Param(ws.QueryParameter("range", "3h, 6h, 12h or 24h; defaults to 6h").DataType("string")).
		Returns(200, "OK", rest.RespOK(mqttmon.MQTTOverview{})))

	ws.Route(ws.GET("/clients").
		To(getEmbedBrokerClients(brk)).
		Operation("embed-mqtt-clients").
		Doc("List live embedded mqtt clients").
		Notes("Filtered by client ID or thing ID and paged in memory.").
		Metadata(restfulspec.KeyOpenAPITags, tags).
		Param(ws.QueryParameter("q", "Client ID or thing ID substring").DataType("string")).
		Param(ws.QueryParameter("page", "Page number, starting at 1").DataType("integer")).
		Param(ws.QueryParameter("pageSize", "Page size, at most 200").DataType("integer")).
		Returns(200, "OK", rest.RespOK(embed.ClientPage{})))

	ws.Route(ws.GET("/clients/{id}").
		To(getEmbedBrokerClient(brk)).
		Operation("embed-mqtt-client").
		Doc("Get one live embedded mqtt client with its subscriptions").
		Metadata(restfulspec.KeyOpenAPITags, tags).
		Param(ws.PathParameter("id", "MQTT client ID").DataType("string")).
		Returns(200, "OK", rest.RespOK(embed.ClientDetail{})))

	return ws
}

func getEmbedBrokerStats(brk *embed.Broker) restful.RouteFunction {
	return func(req *restful.Request, resp *restful.Response) {
		if brk == nil || brk.StatsInfo() == nil {
			rest.SendResp(resp, 200, rest.Resp[any]{Code: 400, Message: "broker is not running"})
			return
		}
		rest.SendResp(resp, 200, rest.RespOK(*brk.StatsInfo().Clone()))
	}
}

func getEmbedBrokerClients(brk *embed.Broker) restful.RouteFunction {
	return func(req *restful.Request, resp *restful.Response) {
		if brk == nil {
			rest.SendResp(resp, http.StatusServiceUnavailable, rest.Resp[any]{Code: http.StatusServiceUnavailable, Message: "broker is not running"})
			return
		}
		page := 1
		if v := req.QueryParameter("page"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				rest.SendResp(resp, http.StatusBadRequest, rest.Resp[any]{Code: http.StatusBadRequest, Message: "invalid page"})
				return
			}
			page = n
		}
		pageSize := 20
		if v := req.QueryParameter("pageSize"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > 200 {
				rest.SendResp(resp, http.StatusBadRequest, rest.Resp[any]{Code: http.StatusBadRequest, Message: "invalid page size"})
				return
			}
			pageSize = n
		}
		rest.SendRespOK(resp, brk.ClientsPage(page, pageSize, req.QueryParameter("q")))
	}
}

func getEmbedBrokerClient(brk *embed.Broker) restful.RouteFunction {
	return func(req *restful.Request, resp *restful.Response) {
		if brk == nil {
			rest.SendResp(resp, http.StatusServiceUnavailable, rest.Resp[any]{Code: http.StatusServiceUnavailable, Message: "broker is not running"})
			return
		}
		detail, ok := brk.ClientDetail(req.PathParameter("id"))
		if !ok {
			rest.SendResp(resp, http.StatusNotFound, rest.Resp[any]{Code: http.StatusNotFound, Message: "client not found"})
			return
		}
		rest.SendRespOK(resp, detail)
	}
}

func getEmbedBrokerOverview(mon OverviewProvider) restful.RouteFunction {
	return func(req *restful.Request, resp *restful.Response) {
		if mon == nil {
			rest.SendResp(resp, http.StatusServiceUnavailable, rest.Resp[any]{Code: http.StatusServiceUnavailable, Message: "mqtt broker monitoring is not available"})
			return
		}
		d, err := parseRange(req.QueryParameter("range"))
		if err != nil {
			rest.SendResp(resp, http.StatusBadRequest, rest.Resp[any]{Code: http.StatusBadRequest, Message: err.Error()})
			return
		}
		rest.SendRespOK(resp, mon.Overview(d))
	}
}

func parseRange(v string) (time.Duration, error) {
	switch v {
	case "", "6h":
		return 6 * time.Hour, nil
	case "3h":
		return 3 * time.Hour, nil
	case "12h":
		return 12 * time.Hour, nil
	case "24h":
		return 24 * time.Hour, nil
	default:
		return 0, fmt.Errorf("range must be 3h, 6h, 12h or 24h")
	}
}
