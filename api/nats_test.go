package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/emicklei/go-restful/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	nats "ruff.io/tio/bridge/nats"
)

type fakeNATSServer struct{ ov nats.Overview }

func (f fakeNATSServer) OverviewRange(time.Duration) nats.Overview { return f.ov }
func (f fakeNATSServer) Connections(nats.ConnQuery) (nats.ConnPage, error) {
	return nats.ConnPage{}, nil
}
func (f fakeNATSServer) Connection(uint64) (nats.ConnDetail, error) {
	return nats.ConnDetail{}, nil
}

type fakeNATSBridge struct{ ov nats.BridgeOverview }

func (f fakeNATSBridge) Overview(time.Duration) nats.BridgeOverview { return f.ov }

func natsContainer(server NATSServerMonitor, bridge NATSBridgeMonitor) *restful.Container {
	c := restful.NewContainer()
	c.Add(NATSService(server, bridge))
	return c
}

func TestNATSOverview(t *testing.T) {
	c := natsContainer(
		fakeNATSServer{ov: nats.Overview{Node: "node-1", Connections: 3}},
		fakeNATSBridge{ov: nats.BridgeOverview{Current: &nats.BridgeStats{
			Mode: "embedded", JetStream: true, Sent: 100, Dropped: 2,
		}}},
	)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/nats/overview?range=24h", nil)
	rec := httptest.NewRecorder()
	c.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	var body struct {
		Data NATSOverview `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.True(t, body.Data.ServerAvailable)
	assert.Equal(t, "node-1", body.Data.Server.Node)
	assert.Equal(t, "embedded", body.Data.Mode)
	assert.True(t, body.Data.JetStream)
	require.NotNil(t, body.Data.Bridge)
	assert.Equal(t, uint64(100), body.Data.Bridge.Current.Sent)
}

func TestNATSOverviewExternal(t *testing.T) {
	c := natsContainer(nil, fakeNATSBridge{ov: nats.BridgeOverview{Current: &nats.BridgeStats{
		Mode: "external",
	}}})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/nats/overview", nil)
	rec := httptest.NewRecorder()
	c.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	var body struct {
		Data NATSOverview `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.False(t, body.Data.ServerAvailable)
	assert.Nil(t, body.Data.Server)
	assert.Equal(t, "external", body.Data.Mode)
}

func TestNATSOverviewRejectsBadRange(t *testing.T) {
	c := natsContainer(fakeNATSServer{}, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/nats/overview?range=2h", nil)
	rec := httptest.NewRecorder()
	c.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestNATSOverviewUnavailable(t *testing.T) {
	c := natsContainer(nil, nil)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/nats/overview", nil)
	rec := httptest.NewRecorder()
	c.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
}
