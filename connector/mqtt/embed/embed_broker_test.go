package embed

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ruff.io/tio/config"
	"ruff.io/tio/connector"
	"ruff.io/tio/pkg/codec"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("freePort: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	if err := l.Close(); err != nil {
		t.Fatalf("freePort close: %v", err)
	}
	return port
}

func allowAllAuthzFn(ctx connector.AuthContext) (connector.AuthResult, bool) {
	return connector.AuthResult{Principal: ctx.Username}, true
}

func allowAllAclFn(clientId, username, topic string, write bool) bool {
	return true
}

func newTestBroker(t *testing.T) *Broker {
	t.Helper()
	return newTestBrokerWithStorage(t, config.InnerMqttStorage{})
}

func startBroker(t *testing.T, storage config.InnerMqttStorage) *Broker {
	t.Helper()
	b := InitBroker(Options{
		TcpPort: freePort(t),
		Storage: storage,
	})
	if err := b.ConfigureAuth(allowAllAuthzFn, allowAllAclFn); err != nil {
		t.Fatalf("ConfigureAuth: %v", err)
	}
	if err := b.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	return b
}

func newTestBrokerWithStorage(t *testing.T, storage config.InnerMqttStorage) *Broker {
	t.Helper()
	b := startBroker(t, storage)
	t.Cleanup(func() {
		if b.svr != nil {
			_ = b.svr.Close()
		}
	})
	return b
}

func connectPaho(t *testing.T, port int, clientID string) mqtt.Client {
	return connectPahoAs(t, port, clientID, clientID)
}

func connectPahoAs(t *testing.T, port int, clientID, username string) mqtt.Client {
	return connectPahoClean(t, port, clientID, username, true)
}

func connectPahoClean(t *testing.T, port int, clientID, username string, clean bool) mqtt.Client {
	t.Helper()
	opts := mqtt.NewClientOptions().
		AddBroker(fmt.Sprintf("tcp://127.0.0.1:%d", port)).
		SetClientID(clientID).
		SetUsername(username).
		SetCleanSession(clean).
		SetAutoReconnect(false)
	c := mqtt.NewClient(opts)
	tok := c.Connect()
	if !tok.WaitTimeout(5 * time.Second) {
		t.Fatalf("connect %q: timeout", clientID)
	}
	if err := tok.Error(); err != nil {
		t.Fatalf("connect %q: %v", clientID, err)
	}
	t.Cleanup(func() { c.Disconnect(250) })
	return c
}

func subscribePaho(t *testing.T, c mqtt.Client, topic string) <-chan string {
	t.Helper()
	ch := make(chan string, 8)
	tok := c.Subscribe(topic, 0, func(_ mqtt.Client, m mqtt.Message) {
		ch <- string(m.Payload())
	})
	if !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatalf("subscribe %q: %v", topic, tok.Error())
	}
	return ch
}

func waitConnected(t *testing.T, b *Broker, thingId string) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		if ok, err := b.IsConnected(thingId); err == nil && ok {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("timeout waiting for %q to connect", thingId)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func waitDisconnected(t *testing.T, c mqtt.Client) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for c.IsConnected() {
		select {
		case <-deadline:
			t.Fatal("timeout waiting for client to disconnect")
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func waitBrokerDisconnected(t *testing.T, b *Broker, thingId string) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		// Poll the raw Clients map, not IsConnected: the client is removed only
		// after its OnDisconnect hook (storage delete) has completed, whereas
		// Closed() flips true earlier in processDisconnect.
		if _, ok := b.svr.Clients.Get(thingId); !ok {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("timeout waiting for broker to drop %q", thingId)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func waitClientClosed(t *testing.T, b *Broker, clientID string) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		if cl, ok := b.svr.Clients.Get(clientID); ok && cl.Closed() {
			return
		}
		select {
		case <-deadline:
			t.Fatalf("timeout waiting for client %q to close", clientID)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func TestBrokerPublishSubscribeRoundTrip(t *testing.T) {
	b := newTestBroker(t)

	c := connectPaho(t, b.opt.TcpPort, "dev-rt")

	// broker -> client
	ch := subscribePaho(t, c, "t/x")
	if err := b.Publish("t/x", []byte("hi")); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	select {
	case got := <-ch:
		if got != "hi" {
			t.Fatalf("payload = %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for broker Publish")
	}

	// client -> broker inline subscription
	received := make(chan connector.Message, 4)
	if err := b.Subscribe(context.Background(), "t/y", func(m connector.Message) {
		received <- m
	}); err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	pubTok := c.Publish("t/y", 0, false, "hello")
	if !pubTok.WaitTimeout(5*time.Second) || pubTok.Error() != nil {
		t.Fatalf("paho publish: %v", pubTok.Error())
	}
	select {
	case m := <-received:
		if m.Topic() != "t/y" || string(m.Payload()) != "hello" {
			t.Fatalf("topic=%q payload=%q", m.Topic(), m.Payload())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for inline Subscribe")
	}
}

func TestBrokerRetainedAndQoS(t *testing.T) {
	b := newTestBroker(t)

	// retained published before any subscriber
	if err := b.PublishRetained("t/retained", []byte("persisted")); err != nil {
		t.Fatalf("PublishRetained: %v", err)
	}

	c := connectPaho(t, b.opt.TcpPort, "dev-ret")
	chRet := subscribePaho(t, c, "t/retained")
	chRel := subscribePaho(t, c, "t/reliable")

	// retained delivered to a new subscriber
	select {
	case got := <-chRet:
		if got != "persisted" {
			t.Fatalf("retained payload = %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for retained message")
	}

	// reliable publish delivered
	if err := b.PublishReliable("t/reliable", []byte("qos1")); err != nil {
		t.Fatalf("PublishReliable: %v", err)
	}
	select {
	case got := <-chRel:
		if got != "qos1" {
			t.Fatalf("reliable payload = %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for reliable message")
	}
}

func TestBrokerConnectivity(t *testing.T) {
	b := newTestBroker(t)

	// unknown thing
	if ok, err := b.IsConnected("unknown"); err != nil || ok {
		t.Fatalf("IsConnected(unknown) = %v, %v", ok, err)
	}
	// ClientInfo cache is not populated until presence (Task 3)
	if _, err := b.ClientInfo("unknown"); err == nil {
		t.Fatal("expected ClientInfo error before presence cache is populated")
	}
	if infos, err := b.AllClientInfo(); err != nil || len(infos) != 0 {
		t.Fatalf("AllClientInfo = %v, %v", infos, err)
	}

	c := connectPaho(t, b.opt.TcpPort, "dev-conn")
	waitConnected(t, b, "dev-conn")

	if ok, err := b.IsConnected("dev-conn"); err != nil || !ok {
		t.Fatalf("IsConnected(dev-conn) = %v, %v", ok, err)
	}

	// Close disconnects the matching connection (matched by username)
	if err := b.Close("dev-conn"); err != nil {
		t.Fatalf("Close: %v", err)
	}
	waitDisconnected(t, c)

	if ok, _ := b.IsConnected("dev-conn"); ok {
		t.Fatal("expected disconnected after Close")
	}

	// Close with no match returns ErrConnectionNotFound
	if err := b.Close("dev-conn"); !errors.Is(err, connector.ErrConnectionNotFound) {
		t.Fatalf("Close(unknown) err = %v, want ErrConnectionNotFound", err)
	}

	// CloseAll is idempotent (no error when nothing matches)
	if err := b.CloseAll("dev-conn"); err != nil {
		t.Fatalf("CloseAll: %v", err)
	}
}

func TestIsConnectedMatchesUsername(t *testing.T) {
	b := newTestBroker(t)

	// client ID differs from username: thingId is the authenticated principal
	// (username), so connectivity must key on it, not the MQTT client ID.
	c := connectPahoAs(t, b.opt.TcpPort, "client-id-x", "thing-user")
	waitConnected(t, b, "thing-user")

	if ok, err := b.IsConnected("thing-user"); err != nil || !ok {
		t.Fatalf("IsConnected(thing-user) = %v, %v", ok, err)
	}
	if ok, err := b.IsConnected("client-id-x"); err != nil || ok {
		t.Fatalf("IsConnected(client-id-x) = %v, %v, want false (matched by username)", ok, err)
	}

	if err := b.Close("thing-user"); err != nil {
		t.Fatalf("Close: %v", err)
	}
	waitDisconnected(t, c)
}

func TestIsConnectedAnyLiveSession(t *testing.T) {
	b := newTestBroker(t)

	// Two clients share one username but have different client IDs. c1 keeps a
	// persistent session, so after it disconnects it stays in svr.Clients with
	// Closed()==true: IsConnected must still find c2's live session.
	c1 := connectPahoClean(t, b.opt.TcpPort, "cid-1", "shared-user", false)
	c2 := connectPahoClean(t, b.opt.TcpPort, "cid-2", "shared-user", true)
	waitConnected(t, b, "shared-user")

	c1.Disconnect(250)
	waitDisconnected(t, c1)
	waitClientClosed(t, b, "cid-1")

	if ok, err := b.IsConnected("shared-user"); err != nil || !ok {
		t.Fatalf("IsConnected(shared-user) after closing one = %v, %v; want true (c2 live)", ok, err)
	}

	c2.Disconnect(250)
	waitDisconnected(t, c2)
	waitBrokerDisconnected(t, b, "cid-2")

	if ok, _ := b.IsConnected("shared-user"); ok {
		t.Fatal("IsConnected(shared-user) after closing both = true; want false")
	}
}

func TestBrokerAuthUsesPrincipal(t *testing.T) {
	t.Run("password principal becomes username", func(t *testing.T) {
		b := InitBroker(Options{TcpPort: freePort(t)})
		if err := b.ConfigureAuth(
			func(connector.AuthContext) (connector.AuthResult, bool) {
				return connector.AuthResult{Principal: "thing-cn"}, true
			},
			allowAllAclFn,
		); err != nil {
			t.Fatalf("ConfigureAuth: %v", err)
		}
		if err := b.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(func() { _ = b.svr.Close() })

		connectPahoAs(t, b.opt.TcpPort, "cid-wrong-user", "wrong")
		waitConnected(t, b, "thing-cn")

		raw, ok := b.svr.Clients.Get("cid-wrong-user")
		if !ok {
			t.Fatalf("client %q not in broker clients", "cid-wrong-user")
		}
		if got := string(raw.Properties.Username); got != "thing-cn" {
			t.Fatalf("client username = %q, want %q", got, "thing-cn")
		}
		if got, _ := raw.Ext["tio.principal"].(string); got != "thing-cn" {
			t.Fatalf("tio.principal = %q, want %q", got, "thing-cn")
		}
	})

	t.Run("certificate principal via mTLS", func(t *testing.T) {
		const certDir = "../../../demos/mtls/certs"
		b := InitBroker(Options{
			TcpSslPort:        freePort(t),
			CertFile:          certDir + "/server-cert.pem",
			KeyFile:           certDir + "/server-key.pem",
			ClientCAFile:      certDir + "/ca.pem",
			RequireClientCert: true,
		})
		if err := b.ConfigureAuth(
			func(ctx connector.AuthContext) (connector.AuthResult, bool) {
				if !ctx.HasClientCert || ctx.CertCN == "" {
					return connector.AuthResult{}, false
				}
				return connector.AuthResult{Principal: ctx.CertCN}, true
			},
			allowAllAclFn,
		); err != nil {
			t.Fatalf("ConfigureAuth: %v", err)
		}
		if err := b.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(func() { _ = b.svr.Close() })

		connectPahoMTLS(t, b.opt.TcpSslPort, "cid-mtls", certDir)
		waitConnected(t, b, "mtls-client")

		raw, ok := b.svr.Clients.Get("cid-mtls")
		if !ok {
			t.Fatalf("client %q not in broker clients", "cid-mtls")
		}
		if got := string(raw.Properties.Username); got != "mtls-client" {
			t.Fatalf("client username = %q, want %q", got, "mtls-client")
		}
		if got, _ := raw.Ext["tio.principal"].(string); got != "mtls-client" {
			t.Fatalf("tio.principal = %q, want %q", got, "mtls-client")
		}
	})

	t.Run("certificate principal via WSS mTLS", func(t *testing.T) {
		const certDir = "../../../demos/mtls/certs"
		b := InitBroker(Options{
			WssPort:           freePort(t),
			CertFile:          certDir + "/server-cert.pem",
			KeyFile:           certDir + "/server-key.pem",
			ClientCAFile:      certDir + "/ca.pem",
			RequireClientCert: true,
		})
		if err := b.ConfigureAuth(
			func(ctx connector.AuthContext) (connector.AuthResult, bool) {
				if !ctx.HasClientCert || ctx.CertCN == "" {
					return connector.AuthResult{}, false
				}
				return connector.AuthResult{Principal: ctx.CertCN}, true
			},
			allowAllAclFn,
		); err != nil {
			t.Fatalf("ConfigureAuth: %v", err)
		}
		if err := b.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(func() { _ = b.svr.Close() })

		connectPahoWSSMTLS(t, b.opt.WssPort, "cid-wss-mtls", certDir)
		waitConnected(t, b, "mtls-client")

		raw, ok := b.svr.Clients.Get("cid-wss-mtls")
		if !ok {
			t.Fatalf("client %q not in broker clients", "cid-wss-mtls")
		}
		if got := string(raw.Properties.Username); got != "mtls-client" {
			t.Fatalf("client username = %q, want %q", got, "mtls-client")
		}
		if got, _ := raw.Ext["tio.principal"].(string); got != "mtls-client" {
			t.Fatalf("tio.principal = %q, want %q", got, "mtls-client")
		}
	})

	t.Run("WSS requires client certificate when configured", func(t *testing.T) {
		const certDir = "../../../demos/mtls/certs"
		b := InitBroker(Options{
			WssPort:           freePort(t),
			CertFile:          certDir + "/server-cert.pem",
			KeyFile:           certDir + "/server-key.pem",
			ClientCAFile:      certDir + "/ca.pem",
			RequireClientCert: true,
		})
		if err := b.ConfigureAuth(
			func(connector.AuthContext) (connector.AuthResult, bool) {
				return connector.AuthResult{Principal: "unexpected"}, true
			},
			allowAllAclFn,
		); err != nil {
			t.Fatalf("ConfigureAuth: %v", err)
		}
		if err := b.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(func() { _ = b.svr.Close() })

		if _, err := tryConnectPahoTLS(t,
			fmt.Sprintf("wss://127.0.0.1:%d/mqtt", b.opt.WssPort),
			"cid-wss-no-cert", "", "", pahoWSSConfig(t, certDir, false),
		); err == nil {
			t.Fatal("expected WSS connect without client certificate to fail")
		}
	})

	t.Run("WSS optional client certificate keeps password auth", func(t *testing.T) {
		const certDir = "../../../demos/mtls/certs"
		b := InitBroker(Options{
			WssPort:           freePort(t),
			CertFile:          certDir + "/server-cert.pem",
			KeyFile:           certDir + "/server-key.pem",
			ClientCAFile:      certDir + "/ca.pem",
			RequireClientCert: false,
		})
		if err := b.ConfigureAuth(
			func(ctx connector.AuthContext) (connector.AuthResult, bool) {
				if ctx.HasClientCert {
					if ctx.CertCN == "" {
						return connector.AuthResult{}, false
					}
					return connector.AuthResult{Principal: ctx.CertCN}, true
				}
				if ctx.Username == "pw-dev" && ctx.Password == "pw" {
					return connector.AuthResult{Principal: ctx.Username}, true
				}
				return connector.AuthResult{}, false
			},
			allowAllAclFn,
		); err != nil {
			t.Fatalf("ConfigureAuth: %v", err)
		}
		if err := b.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(func() { _ = b.svr.Close() })

		url := fmt.Sprintf("wss://127.0.0.1:%d/mqtt", b.opt.WssPort)
		if _, err := tryConnectPahoTLS(t, url, "cid-wss-opt-cert", "", "", pahoWSSConfig(t, certDir, true)); err != nil {
			t.Fatalf("cert WSS connect: %v", err)
		}
		if _, err := tryConnectPahoTLS(t, url, "cid-wss-pw", "pw-dev", "pw", pahoWSSConfig(t, certDir, false)); err != nil {
			t.Fatalf("password WSS connect: %v", err)
		}
		waitConnected(t, b, "mtls-client")
		waitConnected(t, b, "pw-dev")
	})

	t.Run("WSS password auth without client CA", func(t *testing.T) {
		const certDir = "../../../demos/mtls/certs"
		b := InitBroker(Options{
			WssPort:  freePort(t),
			CertFile: certDir + "/server-cert.pem",
			KeyFile:  certDir + "/server-key.pem",
		})
		if err := b.ConfigureAuth(
			func(ctx connector.AuthContext) (connector.AuthResult, bool) {
				if ctx.HasClientCert || ctx.Username != "pw-dev" || ctx.Password != "pw" {
					return connector.AuthResult{}, false
				}
				return connector.AuthResult{Principal: ctx.Username}, true
			},
			allowAllAclFn,
		); err != nil {
			t.Fatalf("ConfigureAuth: %v", err)
		}
		if err := b.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		t.Cleanup(func() { _ = b.svr.Close() })

		if _, err := tryConnectPahoTLS(t,
			fmt.Sprintf("wss://127.0.0.1:%d/mqtt", b.opt.WssPort),
			"cid-wss-pw-plain", "pw-dev", "pw", pahoWSSConfig(t, certDir, false),
		); err != nil {
			t.Fatalf("password WSS connect: %v", err)
		}
		waitConnected(t, b, "pw-dev")
	})
}

func TestBrokerConnectWillTopicEnforced(t *testing.T) {
	b := InitBroker(Options{TcpPort: freePort(t)})
	ownTopicAcl := func(_, username, topic string, _ bool) bool {
		return strings.HasPrefix(topic, "tio/"+username+"/") ||
			strings.HasPrefix(topic, "$iothub/things/"+username+"/")
	}
	if err := b.ConfigureAuth(allowAllAuthzFn, ownTopicAcl); err != nil {
		t.Fatalf("ConfigureAuth: %v", err)
	}
	if err := b.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = b.svr.Close() })

	connectWill := func(clientID, username, willTopic string) error {
		opts := mqtt.NewClientOptions().
			AddBroker(fmt.Sprintf("tcp://127.0.0.1:%d", b.opt.TcpPort)).
			SetClientID(clientID).
			SetUsername(username).
			SetCleanSession(true).
			SetAutoReconnect(false).
			SetWill(willTopic, "forged", 0, false)
		c := mqtt.NewClient(opts)
		tok := c.Connect()
		if !tok.WaitTimeout(5 * time.Second) {
			t.Fatal("connect will: timeout")
		}
		err := tok.Error()
		if err == nil {
			c.Disconnect(250)
		}
		return err
	}

	if err := connectWill("cid-forged", "thing-a", "tio/thing-b/up/shadow_update"); err == nil {
		t.Fatal("CONNECT with another thing's will topic was accepted")
	}
	if err := connectWill("cid-own", "thing-a", "tio/thing-a/up/shadow_update"); err != nil {
		t.Fatalf("CONNECT with own will topic rejected: %v", err)
	}
}

func TestPresenceHandlerKeysByThingId(t *testing.T) {
	fwd := make(chan connector.PresenceEvent, 8)
	b := InitBroker(Options{TcpPort: freePort(t), Codec: mustJSONCodec(t), Bridge: testBridge{presence: fwd}})
	if err := b.ConfigureAuth(allowAllAuthzFn, allowAllAclFn); err != nil {
		t.Fatalf("ConfigureAuth: %v", err)
	}
	if err := b.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = b.svr.Close() })

	events := make(chan connector.ClientInfo, 8)
	b.OnLocalPresence(func(ci connector.ClientInfo) { events <- ci })

	connectPahoAs(t, b.opt.TcpPort, "client-id-x", "thing-y")
	waitClientInfo(t, b, "thing-y", true)

	ci := waitPresenceEvent(t, events)
	if ci.ClientId != "thing-y" || ci.Username != "thing-y" {
		t.Fatalf("local presence = %+v, want ClientId/Username thing-y", ci)
	}

	select {
	case evt := <-fwd:
		if evt.ClientId != "client-id-x" || evt.ThingId != "thing-y" {
			t.Fatalf("forwarded presence = %+v, want MQTT client id on PresenceEvent", evt)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for forwarded presence")
	}
}

func TestPresenceKeepsThingOnlineWhileSecondSessionLives(t *testing.T) {
	b := newPresenceBroker(t)
	events := make(chan connector.ClientInfo, 16)
	b.OnLocalPresence(func(ci connector.ClientInfo) { events <- ci })

	c1 := connectPahoAs(t, b.opt.TcpPort, "cid-1", "shared-thing")
	c2 := connectPahoAs(t, b.opt.TcpPort, "cid-2", "shared-thing")
	waitConnected(t, b, "shared-thing")
	for i := 0; i < 2; i++ {
		if e := waitPresenceEvent(t, events); !e.Connected {
			t.Fatalf("connect event %d = %+v, want connected", i, e)
		}
	}

	c1.Disconnect(250)
	waitDisconnected(t, c1)
	waitBrokerDisconnected(t, b, "cid-1")
	if got := collectEvents(t, events, 300*time.Millisecond); len(got) != 0 {
		t.Fatalf("closing one of two sessions emitted %+v, want no disconnected event", got)
	}

	c2.Disconnect(250)
	waitDisconnected(t, c2)
	waitBrokerDisconnected(t, b, "cid-2")
	if off := waitPresenceEvent(t, events); off.Connected {
		t.Fatalf("final event = %+v, want disconnected", off)
	}
	if got := collectEvents(t, events, 300*time.Millisecond); len(got) != 0 {
		t.Fatalf("unexpected extra presence events: %+v", got)
	}
}

func connectPahoMTLS(t *testing.T, port int, clientID, certDir string) mqtt.Client {
	t.Helper()
	return connectPahoMTLSURL(t, fmt.Sprintf("ssl://127.0.0.1:%d", port), clientID, certDir)
}

func connectPahoWSSMTLS(t *testing.T, port int, clientID, certDir string) mqtt.Client {
	t.Helper()
	return connectPahoMTLSURL(t, fmt.Sprintf("wss://127.0.0.1:%d/mqtt", port), clientID, certDir)
}

func connectPahoMTLSURL(t *testing.T, brokerURL, clientID, certDir string) mqtt.Client {
	t.Helper()
	c, err := tryConnectPahoTLS(t, brokerURL, clientID, "", "", pahoWSSConfig(t, certDir, true))
	if err != nil {
		t.Fatalf("mtls connect %q: %v", clientID, err)
	}
	return c
}

func pahoWSSConfig(t *testing.T, certDir string, withClientCert bool) *tls.Config {
	t.Helper()
	caBytes, err := os.ReadFile(certDir + "/ca.pem")
	if err != nil {
		t.Fatalf("read ca: %v", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caBytes) {
		t.Fatalf("parse ca: %v", err)
	}
	cfg := &tls.Config{
		RootCAs:    pool,
		ServerName: "localhost",
	}
	if withClientCert {
		cert, err := tls.LoadX509KeyPair(certDir+"/client-cert.pem", certDir+"/client-key.pem")
		if err != nil {
			t.Fatalf("load client cert: %v", err)
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	return cfg
}

func tryConnectPahoTLS(t *testing.T, brokerURL, clientID, username, password string, tlsCfg *tls.Config) (mqtt.Client, error) {
	t.Helper()
	opts := mqtt.NewClientOptions().
		AddBroker(brokerURL).
		SetClientID(clientID).
		SetCleanSession(true).
		SetAutoReconnect(false).
		SetTLSConfig(tlsCfg)
	if username != "" {
		opts.SetUsername(username)
	}
	if password != "" {
		opts.SetPassword(password)
	}
	c := mqtt.NewClient(opts)
	tok := c.Connect()
	if !tok.WaitTimeout(5 * time.Second) {
		return c, fmt.Errorf("connect %q: timeout", clientID)
	}
	if err := tok.Error(); err != nil {
		return c, err
	}
	t.Cleanup(func() { c.Disconnect(250) })
	return c, nil
}

func TestBrokerFileStorageSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	storage := config.InnerMqttStorage{Type: "file", FilePath: dir}

	b1 := startBroker(t, storage)
	if err := b1.PublishRetained("persist/x", []byte("survived")); err != nil {
		t.Fatalf("PublishRetained: %v", err)
	}
	time.Sleep(100 * time.Millisecond) // let badger flush the retained message
	if err := b1.svr.Close(); err != nil {
		t.Fatalf("close first server: %v", err)
	}

	b2 := newTestBrokerWithStorage(t, storage)
	c := connectPaho(t, b2.opt.TcpPort, "dev-persist")
	ch := subscribePaho(t, c, "persist/x")

	select {
	case got := <-ch:
		if got != "survived" {
			t.Fatalf("retained after restart = %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for retained message after restart")
	}

	// Disconnect cleanly and wait for the broker to finish its OnDisconnect
	// hook, so the cleanup's server Close does not race badger shutdown.
	c.Disconnect(250)
	waitDisconnected(t, c)
	waitBrokerDisconnected(t, b2, "dev-persist")
}

func newPresenceBroker(t *testing.T) *Broker {
	t.Helper()
	b := InitBroker(Options{TcpPort: freePort(t), Codec: mustJSONCodec(t)})
	if err := b.ConfigureAuth(allowAllAuthzFn, allowAllAclFn); err != nil {
		t.Fatalf("ConfigureAuth: %v", err)
	}
	if err := b.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = b.svr.Close() })
	return b
}

func waitClientInfo(t *testing.T, b *Broker, id string, wantConnected bool) connector.ClientInfo {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		ci, err := b.ClientInfo(id)
		if err == nil && ci.Connected == wantConnected {
			return ci
		}
		select {
		case <-deadline:
			t.Fatalf("timeout waiting for ClientInfo(%q).Connected=%v", id, wantConnected)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func waitPresenceEvent(t *testing.T, ch <-chan connector.ClientInfo) connector.ClientInfo {
	t.Helper()
	select {
	case ci := <-ch:
		return ci
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for presence event")
		return connector.ClientInfo{}
	}
}

func waitMessage(t *testing.T, ch <-chan string) string {
	t.Helper()
	select {
	case m := <-ch:
		return m
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for MQTT message")
		return ""
	}
}

func parsePresence(t *testing.T, c codec.Codec, payload string) connector.PresenceEvent {
	t.Helper()
	var evt connector.PresenceEvent
	if err := c.Unmarshal([]byte(payload), &evt); err != nil {
		t.Fatalf("unmarshal presence payload %q: %v", payload, err)
	}
	return evt
}

// collectEvents drains events until a settle window passes with no new event,
// returning everything received.
func collectEvents(t *testing.T, ch <-chan connector.ClientInfo, settle time.Duration) []connector.ClientInfo {
	t.Helper()
	var events []connector.ClientInfo
	timeout := time.After(settle)
	for {
		select {
		case e := <-ch:
			events = append(events, e)
		case <-timeout:
			return events
		}
	}
}

type testBridge struct {
	presence chan connector.PresenceEvent
}

func (tb testBridge) Forward(topic string, payload []byte, qos byte) {}

func (tb testBridge) ForwardPresence(evt connector.PresenceEvent, payload []byte) {
	tb.presence <- evt
}

func TestBrokerPresenceLifecycle(t *testing.T) {
	jc := mustJSONCodec(t)
	fwd := make(chan connector.PresenceEvent, 8)
	b := InitBroker(Options{TcpPort: freePort(t), Codec: jc, Bridge: testBridge{presence: fwd}})
	if err := b.ConfigureAuth(allowAllAuthzFn, allowAllAclFn); err != nil {
		t.Fatalf("ConfigureAuth: %v", err)
	}
	if err := b.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = b.svr.Close() })

	// inline subscribers observe the two presence topics before the device connects
	presenceCh := make(chan string, 8)
	if err := b.Subscribe(context.Background(), connector.TopicPresence("dev-presence"), func(m connector.Message) {
		presenceCh <- string(m.Payload())
	}); err != nil {
		t.Fatalf("subscribe presence: %v", err)
	}
	eventCh := make(chan string, 8)
	if err := b.Subscribe(context.Background(), connector.TopicPresenceEvent("dev-presence"), func(m connector.Message) {
		eventCh <- string(m.Payload())
	}); err != nil {
		t.Fatalf("subscribe presence event: %v", err)
	}

	// two local presence handlers
	eventsA := make(chan connector.ClientInfo, 8)
	b.OnLocalPresence(func(ci connector.ClientInfo) { eventsA <- ci })
	eventsB := make(chan connector.ClientInfo, 8)
	b.OnLocalPresence(func(ci connector.ClientInfo) { eventsB <- ci })

	// device connects
	dev := connectPaho(t, b.opt.TcpPort, "dev-presence")
	waitClientInfo(t, b, "dev-presence", true)

	// retained snapshot and event are both parseable PresenceEvents
	snap := parsePresence(t, jc, waitMessage(t, presenceCh))
	evt := parsePresence(t, jc, waitMessage(t, eventCh))
	if snap.EventType != connector.EventConnected || evt.EventType != connector.EventConnected {
		t.Fatalf("connect presence types = %q/%q, want connected", snap.EventType, evt.EventType)
	}
	if snap.ThingId != "dev-presence" || snap.TimestampUs == 0 {
		t.Fatalf("presence snapshot = %+v, want thingId and non-zero TimestampUs", snap)
	}

	// device disconnects
	dev.Disconnect(250)
	waitDisconnected(t, dev)
	waitClientInfo(t, b, "dev-presence", false)

	// each handler saw connect then disconnect, with a shared epoch and
	// increasing revision
	for _, ch := range []<-chan connector.ClientInfo{eventsA, eventsB} {
		on := waitPresenceEvent(t, ch)
		off := waitPresenceEvent(t, ch)
		if !on.Connected || off.Connected {
			t.Fatalf("handler events = %+v then %+v, want connect then disconnect", on, off)
		}
		if on.PresenceEpoch == 0 || on.PresenceEpoch != off.PresenceEpoch {
			t.Fatalf("presence epoch = connect %d / disconnect %d, want equal non-zero", on.PresenceEpoch, off.PresenceEpoch)
		}
		if on.PresenceEpoch <= time.Now().Add(-10*time.Minute).UnixNano() {
			t.Fatalf("presence epoch = %d, want nanosecond scale newer than legacy rows", on.PresenceEpoch)
		}
		if off.PresenceRevision <= on.PresenceRevision {
			t.Fatalf("presence revision = connect %d / disconnect %d, want increasing", on.PresenceRevision, off.PresenceRevision)
		}
	}

	// the bridge received both presence events
	for i := 0; i < 2; i++ {
		f := <-fwd
		if f.ThingId != "dev-presence" {
			t.Fatalf("forwarded presence = %+v, want dev-presence", f)
		}
	}
}

func TestBrokerPresenceTakeover(t *testing.T) {
	b := newPresenceBroker(t)

	events := make(chan connector.ClientInfo, 16)
	b.OnLocalPresence(func(ci connector.ClientInfo) { events <- ci })

	c1 := connectPaho(t, b.opt.TcpPort, "dev-takeover")
	waitClientInfo(t, b, "dev-takeover", true)
	if e := waitPresenceEvent(t, events); !e.Connected {
		t.Fatalf("first presence event = %+v, want connected", e)
	}

	// a second connection with the same client id takes over the first
	c2 := connectPaho(t, b.opt.TcpPort, "dev-takeover")
	waitClientInfo(t, b, "dev-takeover", true)
	waitDisconnected(t, c1)

	// the reconnected session emits a connected event and no spurious
	// disconnect from the taken-over session while the new one is live.
	reconnected := waitPresenceEvent(t, events)
	if !reconnected.Connected {
		t.Fatalf("reconnect presence event = %+v, want connected", reconnected)
	}
	for _, ci := range collectEvents(t, events, 300*time.Millisecond) {
		if !ci.Connected {
			t.Fatalf("spurious disconnect during takeover: %+v", ci)
		}
	}
	if ci, err := b.ClientInfo("dev-takeover"); err != nil || !ci.Connected {
		t.Fatalf("ClientInfo after takeover = %+v, %v; want connected", ci, err)
	}

	// disconnecting the live session emits exactly one disconnect, then offline
	c2.Disconnect(250)
	waitDisconnected(t, c2)
	waitBrokerDisconnected(t, b, "dev-takeover")
	if off := waitPresenceEvent(t, events); off.Connected {
		t.Fatalf("final presence event = %+v, want disconnected", off)
	}
	if ci, err := b.ClientInfo("dev-takeover"); err != nil || ci.Connected {
		t.Fatalf("ClientInfo after final disconnect = %+v, %v; want offline", ci, err)
	}
}

func mustJSONCodec(t *testing.T) codec.Codec {
	t.Helper()
	c, err := codec.New("json")
	if err != nil {
		t.Fatalf("codec.New: %v", err)
	}
	return c
}

// TestBrokerShutdownWithInlineSubscriptions races context cancellation against
// shutdown. Inline cleanup goroutines must not call Unsubscribe on storage
// hooks after svr.Close has torn them down (badger panics with a nil deref).
func TestBrokerShutdownWithInlineSubscriptions(t *testing.T) {
	for i := 0; i < 10; i++ {
		b := startBroker(t, config.InnerMqttStorage{
			Type:     "file",
			FilePath: filepath.Join(t.TempDir(), "broker.db"),
		})
		ctx, cancel := context.WithCancel(context.Background())
		for j := 0; j < 16; j++ {
			if err := b.Subscribe(ctx, fmt.Sprintf("race/%d", j), func(connector.Message) {}); err != nil {
				t.Fatalf("Subscribe: %v", err)
			}
		}
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			cancel()
		}()
		if err := b.Shutdown(); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
		wg.Wait()
	}
}

func TestBrokerPrepareSubscribesBeforeListen(t *testing.T) {
	port := freePort(t)
	b := InitBroker(Options{TcpPort: port})
	if err := b.ConfigureAuth(allowAllAuthzFn, allowAllAclFn); err != nil {
		t.Fatalf("ConfigureAuth: %v", err)
	}
	if err := b.Prepare(context.Background()); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	t.Cleanup(func() { _ = b.Shutdown() })

	if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 100*time.Millisecond); err == nil {
		_ = c.Close()
		t.Fatal("broker accepted TCP connection before Start")
	}

	got := make(chan string, 1)
	if err := b.Subscribe(context.Background(), "pre/+/ping", func(m connector.Message) {
		got <- string(m.Payload())
	}); err != nil {
		t.Fatalf("Subscribe after Prepare: %v", err)
	}

	if err := b.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	dev := connectPaho(t, port, "pre-dev")
	tok := dev.Publish("pre/pre-dev/ping", 1, false, "hello")
	if !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatalf("Publish: %v", tok.Error())
	}
	select {
	case msg := <-got:
		if msg != "hello" {
			t.Fatalf("got %q, want hello", msg)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for pre-registered inline subscription message")
	}
}

func TestBrokerCloseAndCloseAll(t *testing.T) {
	b := newTestBroker(t)

	if err := b.Close("absent"); !errors.Is(err, connector.ErrConnectionNotFound) {
		t.Fatalf("Close(absent) = %v, want ErrConnectionNotFound", err)
	}

	c1 := connectPahoAs(t, b.opt.TcpPort, "cid-a1", "thing-a")
	c2 := connectPahoAs(t, b.opt.TcpPort, "cid-a2", "thing-a")
	cb := connectPahoAs(t, b.opt.TcpPort, "cid-b", "thing-b")
	waitConnected(t, b, "thing-b")
	deadline := time.Now().Add(5 * time.Second)
	for len(b.liveClientIDs("thing-a")) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := len(b.liveClientIDs("thing-a")); got != 2 {
		t.Fatalf("thing-a live sessions = %d, want 2", got)
	}

	if err := b.Close("thing-a"); err != nil {
		t.Fatalf("Close(thing-a): %v", err)
	}
	waitDisconnected(t, c1)
	waitDisconnected(t, c2)
	waitBrokerDisconnected(t, b, "thing-a")

	if ok, err := b.IsConnected("thing-b"); err != nil || !ok {
		t.Fatalf("thing-b IsConnected = %v, %v; want true", ok, err)
	}
	if err := b.CloseAll("thing-a"); err != nil {
		t.Fatalf("CloseAll(thing-a) repeat = %v, want nil", err)
	}
	if err := b.CloseAll("thing-b"); err != nil {
		t.Fatalf("CloseAll(thing-b): %v", err)
	}
	waitDisconnected(t, cb)
	waitBrokerDisconnected(t, b, "thing-b")
}

func TestBrokerClientsPageFiltersAndCaches(t *testing.T) {
	b := newTestBroker(t)
	b.clientsSnapMu.Lock()
	b.clientsSnapTTL = 10 * time.Second
	b.clientsSnapMu.Unlock()

	connectPahoAs(t, b.opt.TcpPort, "dev-c", "thing-c")
	connectPahoAs(t, b.opt.TcpPort, "dev-a", "thing-a")
	connectPahoAs(t, b.opt.TcpPort, "dev-b", "thing-b")
	waitConnected(t, b, "thing-c")
	waitConnected(t, b, "thing-a")
	waitConnected(t, b, "thing-b")

	page1 := b.ClientsPage(1, 2, "")
	if page1.Total != 3 || len(page1.Items) != 2 {
		t.Fatalf("page1 = %+v, want Total=3 len=2", page1)
	}
	if page1.Items[0].ClientID != "dev-a" || page1.Items[1].ClientID != "dev-b" {
		t.Fatalf("page1 order = [%s, %s], want [dev-a, dev-b]", page1.Items[0].ClientID, page1.Items[1].ClientID)
	}

	filtered := b.ClientsPage(1, 10, "THING-B")
	if filtered.Total != 1 || len(filtered.Items) != 1 || filtered.Items[0].ClientID != "dev-b" {
		t.Fatalf("filtered = %+v, want single dev-b", filtered)
	}

	// Within the 1s snapshot TTL, a newly connected client reuses the cached snapshot.
	connectPahoAs(t, b.opt.TcpPort, "dev-d", "thing-d")
	waitConnected(t, b, "thing-d")
	cached := b.ClientsPage(1, 10, "")
	if cached.Total != 3 {
		t.Fatalf("cached Total = %d, want 3 within snapshot TTL", cached.Total)
	}

	b.clientsSnapMu.Lock()
	b.clientsSnapAt = time.Now().Add(-20 * time.Second)
	b.clientsSnapMu.Unlock()

	refreshed := b.ClientsPage(1, 10, "")
	if refreshed.Total != 4 {
		t.Fatalf("refreshed Total = %d, want 4 after snapshot TTL expiry", refreshed.Total)
	}
}

func TestBrokerPrepareRestoresRetainedBeforeSubscribe(t *testing.T) {
	cfg := config.InnerMqttStorage{Type: "file", FilePath: filepath.Join(t.TempDir(), "mqtt")}
	first := startBroker(t, cfg)
	if err := first.PublishRetained("check/retained", []byte("persisted")); err != nil {
		t.Fatal(err)
	}
	if err := first.Shutdown(); err != nil {
		t.Fatal(err)
	}

	next := InitBroker(Options{TcpPort: freePort(t), Storage: cfg})
	if err := next.ConfigureAuth(allowAllAuthzFn, allowAllAclFn); err != nil {
		t.Fatal(err)
	}
	if err := next.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = next.Shutdown() })
	early := make(chan string, 1)
	if err := next.Subscribe(t.Context(), "check/retained", func(m connector.Message) { early <- string(m.Payload()) }); err != nil {
		t.Fatal(err)
	}
	if err := next.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	late := make(chan string, 1)
	if err := next.Subscribe(t.Context(), "check/retained", func(m connector.Message) { late <- string(m.Payload()) }); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-late:
		if got != "persisted" {
			t.Fatalf("late subscription got %q", got)
		}
	case <-time.After(time.Second):
		t.Fatal("control failed: late subscription did not get retained message")
	}
	select {
	case got := <-early:
		if got != "persisted" {
			t.Fatalf("early subscription got %q", got)
		}
	case <-time.After(time.Second):
		t.Fatal("subscription registered in Prepare did not get persisted retained message")
	}
}

func TestBrokerShutdownPersistsOfflinePresence(t *testing.T) {
	cfg := config.InnerMqttStorage{Type: "file", FilePath: filepath.Join(t.TempDir(), "mqtt")}
	first := InitBroker(Options{TcpPort: freePort(t), Storage: cfg, Codec: mustJSONCodec(t)})
	if err := first.ConfigureAuth(allowAllAuthzFn, allowAllAclFn); err != nil {
		t.Fatal(err)
	}
	if err := first.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	online := make(chan connector.ClientInfo, 1)
	first.OnLocalPresence(func(info connector.ClientInfo) {
		if info.Connected {
			online <- info
		}
	})
	connectPahoAs(t, first.opt.TcpPort, "check-client", "check-thing")
	_ = waitPresenceEvent(t, online)
	if err := first.Shutdown(); err != nil {
		t.Fatal(err)
	}

	next := startBroker(t, cfg)
	t.Cleanup(func() { _ = next.Shutdown() })
	retained := make(chan string, 1)
	if err := next.Subscribe(t.Context(), connector.TopicPresence("check-thing"), func(m connector.Message) { retained <- string(m.Payload()) }); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-retained:
		if evt := parsePresence(t, mustJSONCodec(t), got); evt.EventType != connector.EventDisconnected {
			t.Fatalf("retained presence after restart is %s, want disconnected", evt.EventType)
		}
	case <-time.After(time.Second):
		t.Fatal("no retained presence after restart")
	}
}

func writeMQTTUTF8(buf *bytes.Buffer, s string) {
	var lenBuf [2]byte
	binary.BigEndian.PutUint16(lenBuf[:], uint16(len(s)))
	buf.Write(lenBuf[:])
	buf.WriteString(s)
}

func encodeMQTTPacket(header byte, body []byte) []byte {
	var out bytes.Buffer
	out.WriteByte(header)
	x := len(body)
	for {
		encodedByte := byte(x % 128)
		x /= 128
		if x > 0 {
			encodedByte |= 0x80
		}
		out.WriteByte(encodedByte)
		if x == 0 {
			break
		}
	}
	out.Write(body)
	return out.Bytes()
}

func TestBrokerSlowAndHalfOpenClientDoesNotBlockHealthyClient(t *testing.T) {
	b := newTestBroker(t)

	rawConn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", b.opt.TcpPort), 2*time.Second)
	if err != nil {
		t.Fatalf("dial slow client: %v", err)
	}
	defer rawConn.Close()
	_ = rawConn.SetDeadline(time.Now().Add(5 * time.Second))

	// CONNECT (MQTT 3.1.1, CleanSession=1, Username flag=1)
	var connBody bytes.Buffer
	writeMQTTUTF8(&connBody, "MQTT")
	connBody.WriteByte(0x04) // protocol level 3.1.1
	connBody.WriteByte(0x82) // username flag + clean session
	connBody.Write([]byte{0x00, 0x3c})
	writeMQTTUTF8(&connBody, "slow-half-open")
	writeMQTTUTF8(&connBody, "slow-half-open")
	if _, err := rawConn.Write(encodeMQTTPacket(0x10, connBody.Bytes())); err != nil {
		t.Fatalf("write CONNECT: %v", err)
	}
	var connAck [4]byte
	if _, err := io.ReadFull(rawConn, connAck[:]); err != nil {
		t.Fatalf("read CONNACK: %v", err)
	}
	if connAck[0] != 0x20 || connAck[3] != 0x00 {
		t.Fatalf("unexpected CONNACK: %x", connAck)
	}

	// SUBSCRIBE "test/slow/+" with QoS 1
	var subBody bytes.Buffer
	subBody.Write([]byte{0x00, 0x01})
	writeMQTTUTF8(&subBody, "test/slow/+")
	subBody.WriteByte(0x01)
	if _, err := rawConn.Write(encodeMQTTPacket(0x82, subBody.Bytes())); err != nil {
		t.Fatalf("write SUBSCRIBE: %v", err)
	}
	var subAck [5]byte
	if _, err := io.ReadFull(rawConn, subAck[:]); err != nil {
		t.Fatalf("read SUBACK: %v", err)
	}
	if subAck[0] != 0x90 {
		t.Fatalf("unexpected SUBACK: %x", subAck)
	}
	// Clear deadline and intentionally stop reading from rawConn to simulate a stalled/half-open peer.
	_ = rawConn.SetDeadline(time.Time{})
	waitConnected(t, b, "slow-half-open")

	healthy := connectPahoAs(t, b.opt.TcpPort, "healthy-dev", "healthy-dev")
	waitConnected(t, b, "healthy-dev")
	healthyCh := make(chan string, 32)
	if tok := healthy.Subscribe("test/healthy/ping", 1, func(_ mqtt.Client, m mqtt.Message) {
		healthyCh <- string(m.Payload())
	}); !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatalf("healthy subscribe: %v", tok.Error())
	}

	// Flood slow subscriber while concurrently delivering to healthy subscriber.
	payload := bytes.Repeat([]byte("x"), 4096)
	start := time.Now()
	const slowMsgs = 300
	for i := range slowMsgs {
		if err := b.PublishReliable("test/slow/msg", payload); err != nil {
			t.Fatalf("PublishReliable(slow) %d failed: %v", i, err)
		}
	}
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Fatalf("PublishReliable(slow) took %v, expected non-blocking < 2s", elapsed)
	}

	// Monitoring snapshot must not block on the stalled client's socket write lock.
	pageStart := time.Now()
	page := b.ClientsPage(1, 20, "")
	if elapsed := time.Since(pageStart); elapsed >= 500*time.Millisecond {
		t.Fatalf("ClientsPage took %v while slow client stalled, expected < 500ms", elapsed)
	}
	if page.Total < 2 {
		t.Fatalf("ClientsPage Total = %d, want >= 2", page.Total)
	}

	const healthyMsgs = 20
	for i := range healthyMsgs {
		if err := b.PublishReliable("test/healthy/ping", fmt.Appendf(nil, "ping-%d", i)); err != nil {
			t.Fatalf("PublishReliable(healthy) %d failed: %v", i, err)
		}
	}

	deadline := time.After(2 * time.Second)
	for i := range healthyMsgs {
		select {
		case <-healthyCh:
		case <-deadline:
			t.Fatalf("timed out waiting for healthy message %d/%d", i+1, healthyMsgs)
		}
	}

	// Broker shutdown must finish promptly even with the stalled TCP socket still open.
	shutStart := time.Now()
	if err := b.Shutdown(); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if elapsed := time.Since(shutStart); elapsed >= 5*time.Second {
		t.Fatalf("Shutdown took %v with half-open client open", elapsed)
	}
}
