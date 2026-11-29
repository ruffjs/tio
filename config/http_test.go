package config

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/emicklei/go-restful/v3"
	"github.com/stretchr/testify/require"
)

func TestConfigAPIOmitsSensitiveFields(t *testing.T) {
	var cfg Config
	cfg.DB.Typ = "mysql"
	cfg.DB.Mysql.Host = "db.internal"
	cfg.DB.Mysql.User = "tio"
	cfg.DB.Mysql.DB = "tio"
	cfg.DB.Sqlite.FilePath = "/var/lib/tio/tio.sqlite"
	cfg.Connector.MqttBroker.Storage = InnerMqttStorage{
		Type:     "redis",
		FilePath: "/var/lib/tio/comqtt.db",
		Redis:    Redis{Addr: "redis.internal:6379"},
	}
	cfg.Nats.URL = "nats://user:password@nats.internal:4222"
	cfg.Nats.Enabled = true

	c := restful.NewContainer()
	c.Add(Service(context.Background(), cfg))
	req := httptest.NewRequest(http.MethodGet, "/private/api/config", nil)
	rec := httptest.NewRecorder()
	c.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	body := rec.Body.String()
	for _, leaked := range []string{
		`"db"`, `"mysql"`, `"sqlite"`, "db.internal", "tio.sqlite",
		`"storage"`, "redis.internal", "comqtt.db",
		`"url"`, "nats://user:password",
	} {
		require.NotContains(t, body, leaked, "sensitive field leaked: %s", leaked)
	}
	require.Contains(t, body, `"nats"`)
	require.Contains(t, body, `"enabled":true`)
}
