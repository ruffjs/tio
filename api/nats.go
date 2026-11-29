package api

import (
	"errors"
	"net/http"
	"time"

	restfulspec "github.com/emicklei/go-restful-openapi/v2"
	"github.com/emicklei/go-restful/v3"
	nats "ruff.io/tio/bridge/nats"
	rest "ruff.io/tio/pkg/restapi"
)

// NATSServerMonitor is the read-only view of the embedded NATS server.
type NATSServerMonitor interface {
	OverviewRange(time.Duration) nats.Overview
	Connections(nats.ConnQuery) (nats.ConnPage, error)
	Connection(cid uint64) (nats.ConnDetail, error)
}

// NATSBridgeMonitor is the read-only view of the NATS egress bridge.
type NATSBridgeMonitor interface {
	Overview(time.Duration) nats.BridgeOverview
}

// NATSOverview combines the optional embedded server view with the bridge.
// External NATS has no server view, so serverAvailable is false but the bridge
// cards and series are still present.
type NATSOverview struct {
	ServerAvailable bool                 `json:"serverAvailable"`
	Mode            string               `json:"mode"`
	JetStream       bool                 `json:"jetStream"`
	Server          *nats.Overview       `json:"server,omitempty"`
	Bridge          *nats.BridgeOverview `json:"bridge,omitempty"`
}

func NATSService(server NATSServerMonitor, bridge NATSBridgeMonitor) *restful.WebService {
	ws := new(restful.WebService)
	ws.Path("/api/v1/nats").Consumes(restful.MIME_JSON).Produces(restful.MIME_JSON)

	ws.Route(ws.GET("/overview").
		To(func(req *restful.Request, resp *restful.Response) {
			if server == nil && bridge == nil {
				sendBrokerErr(resp, http.StatusServiceUnavailable, "nats monitoring is not available")
				return
			}
			d, err := parseNATSRange(req.QueryParameter("range"))
			if err != nil {
				sendBrokerErr(resp, http.StatusBadRequest, err.Error())
				return
			}
			out := NATSOverview{ServerAvailable: server != nil}
			if server != nil {
				ov := server.OverviewRange(d)
				out.Server = &ov
			}
			if bridge != nil {
				ov := bridge.Overview(d)
				out.Bridge = &ov
				if ov.Current != nil {
					out.Mode = ov.Current.Mode
					out.JetStream = ov.Current.JetStream
				}
			}
			rest.SendRespOK(resp, out)
		}).
		Operation("nats-overview").
		Doc("NATS server and bridge overview with the selected range").
		Metadata(restfulspec.KeyOpenAPITags, []string{"nats"}).
		Param(ws.QueryParameter("range", "3h, 6h, 12h or 24h; defaults to 6h").DataType("string")).
		Returns(http.StatusOK, "OK", rest.RespOK(NATSOverview{})))

	return ws
}

func parseNATSRange(v string) (time.Duration, error) {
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
		return 0, errors.New("range must be 3h, 6h, 12h or 24h")
	}
}
