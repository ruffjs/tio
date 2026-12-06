package embed

import (
	"bytes"
	"crypto/tls"
	"log/slog"
	"time"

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
	b       *Broker
	authzFn AuthzFn
	aclFn   AclFn
}

func (a *authHook) ID() string {
	return "auth"
}

func (a *authHook) Provides(b byte) bool {
	return bytes.Contains([]byte{
		mqtt.OnConnectAuthenticate,
		mqtt.OnACLCheck,
	}, []byte{b})
}

func (a *authHook) OnConnectAuthenticate(cl *mqtt.Client, pk packets.Packet) bool {
	authCtx := connector.AuthContext{
		ClientIdentifier: pk.Connect.ClientIdentifier,
		Username:         string(pk.Connect.Username),
		Password:         string(pk.Connect.Password),
	}
	if tc, ok := cl.Net.Conn.(*tls.Conn); ok {
		if state := tc.ConnectionState(); len(state.PeerCertificates) > 0 {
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

	// Cluster ownership arbitration runs here — after auth/ACL pass and BEFORE
	// comqtt's inheritClientSession replaces any existing same-clientId session.
	// Holding the per-clientId admission lock across [OnPreConnect ..
	// OnSessionEstablished] ensures an older candidate paused after OnPreConnect
	// cannot be overtaken on this broker and later close a newer same-clientId
	// winner inside comqtt's inheritClientSession.
	if a.b != nil {
		if coord := a.b.sessionCoordinator(); coord != nil {
			a.b.acquireClientAdmission(cl)
			info := a.b.registerCandidate(cl, result.Principal)
			if !coord.OnPreConnect(info) {
				a.b.cancelCandidate(cl)
				if svr := a.b.server(); svr != nil {
					_ = svr.SendConnack(cl, packets.ErrServerUnavailable, false, nil)
				}
				cl.Stop(packets.ErrServerUnavailable)
				a.b.releaseClientAdmission(cl)
				return false
			}
			if hook := a.b.getPostPreConnectHook(); hook != nil {
				hook(info)
			}
			// Bound handshake write stalls (SendConnack / ResendInflightMessages)
			// while the per-clientId admission lock is held; cleared in
			// OnSessionEstablished.
			if cl.Net.Conn != nil {
				_ = cl.Net.Conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			}
		}
	}
	return true
}

func (a *authHook) OnACLCheck(cl *mqtt.Client, topic string, write bool) bool {
	return a.aclFn(cl.ID, string(cl.Properties.Username), topic, write)
}
