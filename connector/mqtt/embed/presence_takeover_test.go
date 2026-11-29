package embed

import (
	"fmt"
	"net"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/eclipse/paho.mqtt.golang"
	"github.com/stretchr/testify/require"

	"ruff.io/tio/connector"
)

// gateConn lets a test freeze an established MQTT connection: writes are
// discarded without closing the socket. This simulates a device that lost
// power and left a half-open TCP connection: the broker stops receiving pings
// and only notices after its keepalive deadline.
type gateConn struct {
	net.Conn

	mu     sync.Mutex
	frozen bool
}

func newGateConn(c net.Conn) *gateConn {
	return &gateConn{Conn: c}
}

func (c *gateConn) freeze() {
	c.mu.Lock()
	c.frozen = true
	c.mu.Unlock()
}

func (c *gateConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	frozen := c.frozen
	c.mu.Unlock()
	if frozen {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func connectPahoGated(t *testing.T, port int, clientID, username string, keepalive time.Duration) (mqtt.Client, *gateConn) {
	t.Helper()
	var gate *gateConn
	opts := mqtt.NewClientOptions().
		AddBroker(fmt.Sprintf("tcp://127.0.0.1:%d", port)).
		SetClientID(clientID).
		SetUsername(username).
		SetCleanSession(true).
		SetAutoReconnect(false).
		SetKeepAlive(keepalive).
		SetCustomOpenConnectionFn(func(uri *url.URL, _ mqtt.ClientOptions) (net.Conn, error) {
			conn, err := net.Dial("tcp", uri.Host)
			if err != nil {
				return nil, err
			}
			gate = newGateConn(conn)
			return gate, nil
		})
	c := mqtt.NewClient(opts)
	tok := c.Connect()
	require.True(t, tok.WaitTimeout(5*time.Second), "connect %q: timeout", clientID)
	require.NoError(t, tok.Error(), "connect %q", clientID)
	require.NotNil(t, gate)
	t.Cleanup(func() { c.Disconnect(250) })
	return c, gate
}

func TestBrokerPresenceHalfOpenSameClientIDReconnect(t *testing.T) {
	b := newPresenceBroker(t)
	events := make(chan connector.ClientInfo, 16)
	b.OnLocalPresence(func(ci connector.ClientInfo) { events <- ci })

	c1, gate := connectPahoGated(t, b.opt.TcpPort, "dev-half-same", "dev-half-same", time.Second)
	waitClientInfo(t, b, "dev-half-same", true)
	require.True(t, waitPresenceEvent(t, events).Connected)

	// Old connection is half-open; reconnect with the same id before keepalive
	// would have noticed the loss.
	gate.freeze()
	_ = connectPaho(t, b.opt.TcpPort, "dev-half-same")
	waitClientInfo(t, b, "dev-half-same", true)
	require.True(t, waitPresenceEvent(t, events).Connected)
	waitDisconnected(t, c1)

	for _, ci := range collectEvents(t, events, 300*time.Millisecond) {
		require.True(t, ci.Connected, "spurious disconnect during half-open takeover: %+v", ci)
	}
	ci := waitClientInfo(t, b, "dev-half-same", true)
	require.True(t, ci.Connected)
}

func TestBrokerPresenceHalfOpenLateDisconnectKeepsThingOnline(t *testing.T) {
	b := newPresenceBroker(t)
	events := make(chan connector.ClientInfo, 16)
	b.OnLocalPresence(func(ci connector.ClientInfo) { events <- ci })

	_, gate := connectPahoGated(t, b.opt.TcpPort, "dev-late-old", "dev-late", time.Second)
	waitClientInfo(t, b, "dev-late", true)
	require.True(t, waitPresenceEvent(t, events).Connected)

	// A new session with a different client id comes online first.
	_ = connectPahoAs(t, b.opt.TcpPort, "dev-late-new", "dev-late")
	waitClientInfo(t, b, "dev-late", true)
	require.True(t, waitPresenceEvent(t, events).Connected)

	// The old half-open session times out later. It must not mark the thing offline.
	gate.freeze()
	waitBrokerDisconnected(t, b, "dev-late-old")
	for _, ci := range collectEvents(t, events, 300*time.Millisecond) {
		require.True(t, ci.Connected, "late disconnect marked thing offline: %+v", ci)
	}
	ci := waitClientInfo(t, b, "dev-late", true)
	require.True(t, ci.Connected)
}
