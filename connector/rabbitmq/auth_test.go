package rabbitmq

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"ruff.io/tio/connector"
)

func testAuthHandler() *AuthHandler {
	authz := func(ctx connector.AuthContext) (connector.AuthResult, bool) {
		if ctx.Username == "d1" && ctx.Password == "pw" {
			return connector.AuthResult{Principal: "d1", AuthMethod: "password"}, true
		}
		return connector.AuthResult{}, false
	}
	acl := func(clientId, username, topic string, write bool) bool {
		return strings.HasPrefix(topic, "$iothub/things/"+username+"/")
	}
	return NewAuthHandler(authz, acl, "/")
}

func postForm(t *testing.T, h *AuthHandler, path string, values url.Values) string {
	t.Helper()
	mux := http.NewServeMux()
	h.Register(mux, "/auth")
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(values.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return strings.TrimSpace(rec.Body.String())
}

func TestAuthUser(t *testing.T) {
	h := testAuthHandler()
	if got := postForm(t, h, "/auth/user", url.Values{"username": {"d1"}, "password": {"pw"}, "client_id": {"c1"}}); got != "allow" {
		t.Fatalf("valid password: %s", got)
	}
	if got := postForm(t, h, "/auth/user", url.Values{"username": {"d1"}, "password": {"bad"}, "client_id": {"c1"}}); got != "deny" {
		t.Fatalf("bad password: %s", got)
	}
}

func TestAuthTopic(t *testing.T) {
	h := testAuthHandler()
	own := url.Values{"username": {"d1"}, "client_id": {"d1"}, "name": {"amq.topic"}, "permission": {"read"}, "routing_key": {"$iothub.things.d1.#"}}
	if got := postForm(t, h, "/auth/topic", own); got != "allow" {
		t.Fatalf("own topic: %s", got)
	}
	other := url.Values{"username": {"d1"}, "client_id": {"d1"}, "name": {"amq.topic"}, "permission": {"write"}, "routing_key": {"$iothub.things.d2.methods/x"}}
	if got := postForm(t, h, "/auth/topic", other); got != "deny" {
		t.Fatalf("other topic: %s", got)
	}
	wildcard := url.Values{"username": {"d1"}, "client_id": {"d1"}, "name": {"amq.topic"}, "permission": {"read"}, "routing_key": {"$iothub.things.#"}}
	if got := postForm(t, h, "/auth/topic", wildcard); got != "deny" {
		t.Fatalf("global wildcard: %s", got)
	}
}

func TestAuthResource(t *testing.T) {
	h := testAuthHandler()
	own := url.Values{"username": {"d1"}, "client_id": {"d1"}, "resource": {"queue"}, "permission": {"read"}, "name": {"mqtt-subscription-d1qos1"}}
	if got := postForm(t, h, "/auth/resource", own); got != "allow" {
		t.Fatalf("own queue: %s", got)
	}
	other := url.Values{"username": {"d1"}, "client_id": {"d1"}, "resource": {"queue"}, "permission": {"read"}, "name": {"mqtt-subscription-d2qos1"}}
	if got := postForm(t, h, "/auth/resource", other); got != "deny" {
		t.Fatalf("other queue: %s", got)
	}
}
