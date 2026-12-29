package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/emicklei/go-restful/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"ruff.io/tio/broker"
)

type fakeBrokerMonitor struct {
	overview         broker.Overview
	page             broker.ConnPage
	detail           broker.ConnDetail
	err              error
	lastOverviewNode string
	lastQuery        broker.ConnQuery
	lastCID          uint64
	lastNode         string
}

func (f *fakeBrokerMonitor) Overview(node string) broker.Overview {
	f.lastOverviewNode = node
	return f.overview
}

func (f *fakeBrokerMonitor) Connections(q broker.ConnQuery) (broker.ConnPage, error) {
	f.lastQuery = q
	return f.page, f.err
}

func (f *fakeBrokerMonitor) Connection(cid uint64, node string) (broker.ConnDetail, error) {
	f.lastCID = cid
	f.lastNode = node
	return f.detail, f.err
}

func newMonitorContainer(m BrokerMonitor) *restful.Container {
	c := restful.NewContainer()
	c.Add(MQTTBrokerService(nil, nil, m))
	return c
}

func doGet(t *testing.T, c *restful.Container, url string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, url, nil)
	rec := httptest.NewRecorder()
	c.ServeHTTP(rec, req)
	return rec
}

func TestMonitorOverview(t *testing.T) {
	m := &fakeBrokerMonitor{overview: broker.Overview{
		Mode: broker.ModeEmbeddedCluster, Scope: "cluster",
		Node: "node-1", Connections: 8,
		Cluster: &broker.ClusterSummary{
			NodeCount:   2,
			Connections: 8,
			Nodes: []broker.NodeSummary{
				{Node: "node-1", Version: "2.15.3", Connections: 3, Local: true},
				{Node: "node-2", Version: "2.15.3", Connections: 5},
			},
		},
		Consumer: broker.ConsumerUsage{Stream: broker.StreamName, State: "ok", Usage: 1, Limit: 10, LimitState: "limited"},
	}}
	c := newMonitorContainer(m)

	rec := doGet(t, c, "/api/v1/mqttBroker/monitor/overview")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "", m.lastOverviewNode)
	var body struct {
		Code int             `json:"code"`
		Data broker.Overview `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, 200, body.Code)
	assert.Equal(t, broker.ModeEmbeddedCluster, body.Data.Mode)
	assert.Equal(t, "cluster", body.Data.Scope)
	assert.Equal(t, "node-1", body.Data.Node)
	assert.Equal(t, 8, body.Data.Connections)
	require.NotNil(t, body.Data.Cluster)
	assert.Equal(t, 2, body.Data.Cluster.NodeCount)
	assert.Equal(t, 8, body.Data.Cluster.Connections)
	require.Len(t, body.Data.Cluster.Nodes, 2)
	assert.True(t, body.Data.Cluster.Nodes[0].Local)
	assert.Equal(t, "node-2", body.Data.Cluster.Nodes[1].Node)

	rec = doGet(t, c, "/api/v1/mqttBroker/monitor/overview?node=node-2")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "node-2", m.lastOverviewNode)
}

func TestMonitorConnectionsValidatesQuery(t *testing.T) {
	m := &fakeBrokerMonitor{page: broker.ConnPage{Total: 2, Items: []broker.ConnItem{}}}
	c := newMonitorContainer(m)

	rec := doGet(t, c, "/api/v1/mqttBroker/monitor/connections?node=nats-0&type=mqtt&sort=msgs_to&page=1&pageSize=20")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "nats-0", m.lastQuery.Node)
	assert.Equal(t, "mqtt", m.lastQuery.Type)
	assert.Equal(t, "msgs_to", m.lastQuery.Sort)

	rec = doGet(t, c, "/api/v1/mqttBroker/monitor/connections?type=nats")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "nats", m.lastQuery.Type)

	rec = doGet(t, c, "/api/v1/mqttBroker/monitor/connections?type=invalid")
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = doGet(t, c, "/api/v1/mqttBroker/monitor/connections?sort=bogus")
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = doGet(t, c, "/api/v1/mqttBroker/monitor/connections?sort=stop")
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = doGet(t, c, "/api/v1/mqttBroker/monitor/connections?page=0")
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	rec = doGet(t, c, "/api/v1/mqttBroker/monitor/connections?pageSize=201")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestMonitorConnection(t *testing.T) {
	m := &fakeBrokerMonitor{
		detail: broker.ConnDetail{CID: 7, Node: "nats-1", ClientID: "dev-7", Subscriptions: []string{"a"}},
	}
	c := newMonitorContainer(m)
	rec := doGet(t, c, "/api/v1/mqttBroker/monitor/connections/7?node=nats-1")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, uint64(7), m.lastCID)
	assert.Equal(t, "nats-1", m.lastNode)

	rec = doGet(t, c, "/api/v1/mqttBroker/monitor/connections/abc")
	assert.Equal(t, http.StatusBadRequest, rec.Code)

	c = newMonitorContainer(&fakeBrokerMonitor{err: broker.ErrConnectionNotFound})
	rec = doGet(t, c, "/api/v1/mqttBroker/monitor/connections/8")
	assert.Equal(t, http.StatusNotFound, rec.Code)
}
