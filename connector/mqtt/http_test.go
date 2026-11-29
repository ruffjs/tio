package mqtt

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/emicklei/go-restful/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	mqttmon "ruff.io/tio/connector/mqtt/monitor"
)

type fakeOverview struct{ ov mqttmon.MQTTOverview }

func (f fakeOverview) Overview(time.Duration) mqttmon.MQTTOverview { return f.ov }

func newTestContainer(mon OverviewProvider) *restful.Container {
	c := restful.NewContainer()
	c.Add(Service(context.Background(), nil, mon))
	return c
}

func TestOverviewRoute(t *testing.T) {
	c := newTestContainer(fakeOverview{ov: mqttmon.MQTTOverview{
		Current: &mqttmon.MQTTStats{Connected: 12},
	}})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/mqttBroker/embed/overview?range=6h", nil)
	rec := httptest.NewRecorder()
	c.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	var body struct {
		Data mqttmon.MQTTOverview `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, int64(12), body.Data.Current.Connected)
}

func TestOverviewRouteRejectsBadRange(t *testing.T) {
	c := newTestContainer(fakeOverview{})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/mqttBroker/embed/overview?range=7h", nil)
	rec := httptest.NewRecorder()
	c.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}

func TestOverviewRouteUnavailable(t *testing.T) {
	c := newTestContainer(nil)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/mqttBroker/embed/overview", nil)
	rec := httptest.NewRecorder()
	c.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
}
