package rabbitmq

import (
	"log/slog"
	"net/http"

	"ruff.io/tio/connector"
)

// AclFn is auth.TopicAcl's signature. RabbitMQ topic permissions map onto it:
// permission "read" is a subscribe, "write" is a publish.
type AclFn = func(clientId, username string, topic string, write bool) bool

// AuthHandler serves RabbitMQ's HTTP auth backend endpoints.
type AuthHandler struct {
	authz connector.AuthzFn
	acl   AclFn
	vhost string
}

func NewAuthHandler(authz connector.AuthzFn, acl AclFn, vhost string) *AuthHandler {
	return &AuthHandler{authz: authz, acl: acl, vhost: vhost}
}

func (h *AuthHandler) Register(mux *http.ServeMux, prefix string) {
	mux.HandleFunc(prefix+"/user", h.user)
	mux.HandleFunc(prefix+"/vhost", h.vhostCheck)
	mux.HandleFunc(prefix+"/resource", h.resource)
	mux.HandleFunc(prefix+"/topic", h.topic)
}

func (h *AuthHandler) user(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	username := r.Form.Get("username")
	clientId := r.Form.Get("client_id")
	password := r.Form.Get("password")
	if username == "" {
		replyDeny(w)
		return
	}
	if clientId == "" {
		clientId = username
	}
	result, ok := h.authz(connector.AuthContext{
		ClientIdentifier: clientId,
		Username:         username,
		Password:         password,
	})
	if !ok || result.Principal != username {
		slog.Info("RabbitMQ auth denied", "user", username, "clientId", clientId)
		replyDeny(w)
		return
	}
	slog.Debug("RabbitMQ auth allowed", "user", username, "clientId", clientId, "method", result.AuthMethod)
	replyAllow(w)
}

func (h *AuthHandler) vhostCheck(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	if r.Form.Get("username") == "" || r.Form.Get("vhost") != h.vhost {
		replyDeny(w)
		return
	}
	replyAllow(w)
}

func (h *AuthHandler) resource(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	username := r.Form.Get("username")
	clientId := r.Form.Get("client_id")
	if clientId == "" {
		clientId = username
	}
	kind := r.Form.Get("resource")
	name := r.Form.Get("name")

	if kind == "exchange" && name == exchangeName {
		replyAllow(w)
		return
	}
	if kind == "queue" && isOwnMqttQueue(name, username, clientId) {
		replyAllow(w)
		return
	}
	slog.Warn("RabbitMQ resource denied", "user", username, "clientId", clientId, "resource", kind, "name", name)
	replyDeny(w)
}

func (h *AuthHandler) topic(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	username := r.Form.Get("username")
	clientId := r.Form.Get("client_id")
	if clientId == "" {
		clientId = username
	}
	key := r.Form.Get("routing_key")
	if username == "" || r.Form.Get("name") != exchangeName || key == "" {
		replyDeny(w)
		return
	}
	topic, err := RoutingKeyToMqttTopic(key)
	if err != nil {
		replyDeny(w)
		return
	}
	write := r.Form.Get("permission") == "write"
	if !h.acl(clientId, username, topic, write) {
		replyDeny(w)
		return
	}
	replyAllow(w)
}

func isOwnMqttQueue(name, username, clientId string) bool {
	if name == "" {
		return false
	}
	for _, id := range []string{username, clientId} {
		if id == "" {
			continue
		}
		if name == "mqtt-subscription-"+id+"qos0" || name == "mqtt-subscription-"+id+"qos1" {
			return true
		}
	}
	return false
}

func replyAllow(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain")
	_, _ = w.Write([]byte("allow"))
}

func replyDeny(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain")
	_, _ = w.Write([]byte("deny"))
}
