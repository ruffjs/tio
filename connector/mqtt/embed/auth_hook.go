package embed

import (
	"crypto/tls"
	"log/slog"
	"net"
	"reflect"

	"ruff.io/tio/connector"

	mqtt "github.com/wind-c/comqtt/v2/mqtt"
	"github.com/wind-c/comqtt/v2/mqtt/packets"
)

// principalExtKey stores the authenticated principal on the client for
// presence/forwarding, mirroring cl.Properties.Username.
const principalExtKey = "tio.principal"

// authHook authenticates connections and enforces the strict topic ACL.
type authHook struct {
	mqtt.HookBase
	authzFn AuthzFn
	aclFn   AclFn
}

func (a *authHook) ID() string {
	return "auth"
}

func (a *authHook) Provides(b byte) bool {
	return b == mqtt.OnConnectAuthenticate || b == mqtt.OnACLCheck
}

func (a *authHook) OnConnectAuthenticate(cl *mqtt.Client, pk packets.Packet) bool {
	authCtx := connector.AuthContext{
		ClientIdentifier: pk.Connect.ClientIdentifier,
		Username:         string(pk.Connect.Username),
		Password:         string(pk.Connect.Password),
	}
	if tlsConn, ok := unwrapTLSConn(cl.Net.Conn); ok {
		if state := tlsConn.ConnectionState(); len(state.PeerCertificates) > 0 {
			authCtx.HasClientCert = true
			authCtx.CertCN = state.PeerCertificates[0].Subject.CommonName
		}
	}

	result, ok := a.authzFn(authCtx)
	if !ok {
		return false
	}

	// sendLWT publishes the will without OnACLCheck, so the will topic must be
	// authorized at CONNECT time or a device could impersonate another thing.
	if pk.Connect.WillFlag && !a.aclFn(cl.ID, result.Principal, pk.Connect.WillTopic, true) {
		slog.Warn("MQTT ACL denied CONNECT will topic", "clientId", cl.ID, "username", result.Principal, "topic", pk.Connect.WillTopic)
		return false
	}

	// The authenticated principal is the client's identity for ACL, presence
	// and forwarding, regardless of the CONNECT username.
	cl.Properties.Username = []byte(result.Principal)
	cl.Ext[principalExtKey] = result.Principal
	return true
}

func (a *authHook) OnACLCheck(cl *mqtt.Client, topic string, write bool) bool {
	return a.aclFn(cl.ID, string(cl.Properties.Username), topic, write)
}

var netConnType = reflect.TypeOf((*net.Conn)(nil)).Elem()

// WebSocket listeners wrap the TLS connection in their own net.Conn type, so
// unwrap embedded/pointer connections until the *tls.Conn is found.
func unwrapTLSConn(conn net.Conn) (*tls.Conn, bool) {
	if conn == nil {
		return nil, false
	}
	if tlsConn, ok := conn.(*tls.Conn); ok {
		return tlsConn, tlsConn != nil
	}
	return unwrapTLSConnValue(reflect.ValueOf(conn), map[uintptr]struct{}{}, 0)
}

func unwrapTLSConnValue(v reflect.Value, seen map[uintptr]struct{}, depth int) (*tls.Conn, bool) {
	const maxDepth = 8
	if !v.IsValid() || depth > maxDepth {
		return nil, false
	}
	for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		if depth > maxDepth || !v.IsValid() || v.IsNil() {
			return nil, false
		}
		depth++
		if tlsConn, ok := v.Interface().(*tls.Conn); ok {
			return tlsConn, tlsConn != nil
		}
		if v.Kind() == reflect.Pointer {
			ptr := v.Pointer()
			if _, ok := seen[ptr]; ok {
				return nil, false
			}
			seen[ptr] = struct{}{}
		}
		v = v.Elem()
	}
	if !v.IsValid() || v.Kind() != reflect.Struct {
		return nil, false
	}
	for i := 0; i < v.NumField(); i++ {
		field := v.Field(i)
		if !field.IsValid() || !field.CanInterface() || !field.Type().Implements(netConnType) {
			continue
		}
		if tlsConn, ok := unwrapTLSConnValue(field, seen, depth+1); ok {
			return tlsConn, true
		}
	}
	return nil, false
}
