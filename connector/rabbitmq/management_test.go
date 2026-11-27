package rabbitmq

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestManagementConnectionsIncludesWebMQTT(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[
			{"name":"tcp","user":"d1","vhost":"/","protocol":"MQTT 3-1-1"},
			{"name":"ws","user":"d2","vhost":"/","protocol":"Web MQTT 3-1-1"},
			{"name":"amqp","user":"tio","vhost":"/","protocol":"AMQP 0-9-1"},
			{"name":"other-vhost","user":"d3","vhost":"/other","protocol":"MQTT 3-1-1"}
		]`))
	}))
	defer srv.Close()

	m := NewManagement(srv.URL, "u", "p", "/")
	conns, err := m.Connections(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, c := range conns {
		names[c.Name] = true
	}
	if !names["tcp"] || !names["ws"] {
		t.Fatalf("expected TCP and Web MQTT connections, got %+v", names)
	}
	if names["amqp"] || names["other-vhost"] {
		t.Fatalf("unexpected connection included: %+v", names)
	}
}
