package nats

import (
	"bytes"
	"crypto/tls"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/nats-io/nats.go"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"ruff.io/tio/config"
)

func TestStartupLog(t *testing.T) {
	for _, tlsEnabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("tls=%t", tlsEnabled), func(t *testing.T) {
			cfg := testServerConfig(t)
			cfg.MonitorPort = -1
			cfg.ClusterPassword = "route-secret-not-for-logs"
			if tlsEnabled {
				cfg.WsPort = -1
				cfg.MqttTLS = config.NatsTLSConfig{
					CertFile: "../../demos/mtls/certs/server-cert.pem",
					KeyFile:  "../../demos/mtls/certs/server-key.pem",
				}
				cfg.ClientTLS = cfg.MqttTLS
				cfg.WebsocketTLS = cfg.MqttTLS
			}
			s, err := StartNatsServer(cfg, &allowAllAuth{})
			require.NoError(t, err)
			defer s.Shutdown()
			v, err := s.Server().Varz(nil)
			require.NoError(t, err)
			require.Positive(t, v.MQTT.Port)

			var buf bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
			defer slog.SetDefault(previous)
			s.logStartup()
			var record map[string]any
			require.NoError(t, json.Unmarshal(buf.Bytes(), &record))
			require.Equal(t, "INFO", record["level"])
			require.Equal(t, "NATS ready", record["msg"])
			require.Equal(t, net.JoinHostPort(v.MQTT.Host, strconv.Itoa(v.MQTT.Port)), record["mqtt"])
			require.Equal(t, tlsEnabled, record["mqttTLS"])
			require.Equal(t, net.JoinHostPort(v.Host, strconv.Itoa(v.Port)), record["nats"])
			require.Equal(t, tlsEnabled, record["natsTLS"])
			require.Equal(t, tlsEnabled, record["websocketTLS"])
			require.NotNil(t, s.Server().MonitorAddr())
			require.Equal(t, s.Server().MonitorAddr().String(), record["monitor"])
			require.Equal(t, s.Server().StoreDir(), record["storeDir"])
			require.Equal(t, false, record["clusterEnabled"])
			require.Equal(t, "disabled", record["cluster"])
			if tlsEnabled {
				require.Equal(t, net.JoinHostPort(v.Websocket.Host, strconv.Itoa(v.Websocket.Port)), record["websocket"])
			} else {
				require.Equal(t, "disabled", record["websocket"])
			}
			require.False(t, strings.Contains(buf.String(), cfg.ClusterPassword))
		})
	}
}

func TestServerStartsAndIsRunning(t *testing.T) {
	cfg := testServerConfig(t)
	s, err := StartNatsServer(cfg, &allowAllAuth{})
	if err != nil {
		t.Fatalf("failed to start server: %v", err)
	}
	defer s.Shutdown()

	if !s.IsRunning() {
		t.Fatal("server should be running")
	}
}

func TestMQTTConsumerLimitIsLogged(t *testing.T) {
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	cfg := testServerConfig(t)
	cfg.JetStreamDefaultMaxConsumers = 1
	auth := &accountAuth{}
	s, err := StartNatsServer(cfg, auth)
	require.NoError(t, err)
	t.Cleanup(func() {
		if s.IsRunning() {
			s.Shutdown()
		}
	})
	auth.appAcc, err = s.Server().LookupAccount(AppAccountName)
	require.NoError(t, err)
	device := testMqttSubscriber(t, getMqttPort(t, s), "app", "test-password")

	token := device.SubscribeMultiple(map[string]byte{"device/one": 1, "device/two": 1}, nil).(*mqtt.SubscribeToken)
	require.True(t, token.WaitTimeout(3*time.Second))
	require.NoError(t, token.Error())
	result := token.Result()
	require.Len(t, result, 2)
	require.ElementsMatch(t, []byte{1, 0x80}, []byte{result["device/one"], result["device/two"]})
	s.Server().Warnf("JetStream API queue limit reached, dropping %d requests", 10000)

	device.Disconnect(100)
	s.Shutdown()
	require.Regexp(t, `"level":"ERROR","msg":"[^\n]*maximum consumers limit reached \(10026\)","component":"nats"`, buf.String())
	require.Contains(t, buf.String(), `"level":"WARN","msg":"JetStream API queue limit reached, dropping 10000 requests","component":"nats"`)
	require.NotContains(t, buf.String(), "test-password")
}

func TestServerAccountsExist(t *testing.T) {
	cfg := testServerConfig(t)
	s, err := StartNatsServer(cfg, &allowAllAuth{})
	if err != nil {
		t.Fatalf("failed to start server: %v", err)
	}
	defer s.Shutdown()

	srv := s.Server()
	appAcc, err := srv.LookupAccount(AppAccountName)
	if err != nil {
		t.Fatalf("APP account not found: %v", err)
	}
	sysAcc, err := srv.LookupAccount(SysAccountName)
	if err != nil {
		t.Fatalf("SYS account not found: %v", err)
	}

	if appAcc.GetName() != AppAccountName {
		t.Fatalf("APP account name = %q, want %q", appAcc.GetName(), AppAccountName)
	}
	if srv.SystemAccount() != sysAcc {
		t.Fatal("TIO_SYS must be the server system account")
	}
	if sysAcc.GetName() != SysAccountName {
		t.Fatalf("SYS account name = %q, want %q", sysAcc.GetName(), SysAccountName)
	}
}

func TestAccountIsolation(t *testing.T) {
	cfg := testServerConfig(t)
	authn := &accountAuth{}
	s, err := StartNatsServer(cfg, authn)
	if err != nil {
		t.Fatalf("failed to start server: %v", err)
	}
	defer s.Shutdown()

	appAcc, _ := s.Server().LookupAccount(AppAccountName)
	sysAcc, _ := s.Server().LookupAccount(SysAccountName)
	authn.appAcc = appAcc
	authn.sysAcc = sysAcc

	ncApp, err := nats.Connect(s.ClientURL(), nats.UserInfo("app", "app"), nats.Name("app-client"))
	if err != nil {
		t.Fatalf("failed to connect as app: %v", err)
	}
	defer ncApp.Close()

	ncSys, err := nats.Connect(s.ClientURL(), nats.UserInfo("sys", "sys"), nats.Name("sys-client"))
	if err != nil {
		t.Fatalf("failed to connect as sys: %v", err)
	}
	defer ncSys.Close()

	received := make(chan *nats.Msg, 1)
	_, err = ncSys.Subscribe("test.subject", func(msg *nats.Msg) {
		received <- msg
	})
	if err != nil {
		t.Fatalf("failed to subscribe: %v", err)
	}
	ncSys.Flush()

	err = ncApp.Publish("test.subject", []byte("hello"))
	if err != nil {
		t.Fatalf("failed to publish: %v", err)
	}

	select {
	case <-received:
		t.Fatal("SYS account should NOT receive messages from APP account")
	case <-time.After(200 * time.Millisecond):
	}
}

func TestAnonymousRejected(t *testing.T) {
	cfg := testServerConfig(t)
	s, err := StartNatsServer(cfg, &rejectAllAuth{})
	if err != nil {
		t.Fatalf("failed to start server: %v", err)
	}
	defer s.Shutdown()

	_, err = nats.Connect(s.ClientURL(), nats.Name("anon"), nats.Timeout(2*time.Second))
	if err == nil {
		t.Fatal("expected connection to be rejected, but it succeeded")
	}
}

func TestJetStreamAvailable(t *testing.T) {
	cfg := testServerConfig(t)
	authn := &accountAuth{}
	s, err := StartNatsServer(cfg, authn)
	if err != nil {
		t.Fatalf("failed to start server: %v", err)
	}
	defer s.Shutdown()

	appAcc, _ := s.Server().LookupAccount(AppAccountName)
	sysAcc, _ := s.Server().LookupAccount(SysAccountName)
	authn.appAcc = appAcc
	authn.sysAcc = sysAcc

	nc, err := nats.Connect(s.ClientURL(), nats.UserInfo("app", "app"), nats.Name("js-client"))
	if err != nil {
		t.Fatalf("failed to connect: %v", err)
	}
	defer nc.Close()

	js, err := nc.JetStream()
	if err != nil {
		t.Fatalf("failed to get JetStream context: %v", err)
	}

	streamName := fmt.Sprintf("TEST_%d", time.Now().UnixNano())
	_, err = js.AddStream(&nats.StreamConfig{
		Name:     streamName,
		Subjects: []string{"test.js.>"},
		Storage:  nats.FileStorage,
	})
	if err != nil {
		t.Fatalf("failed to create stream: %v", err)
	}

	_, err = js.Publish("test.js.hello", []byte("world"))
	if err != nil {
		t.Fatalf("failed to publish: %v", err)
	}

	msg, err := js.GetLastMsg(streamName, "test.js.hello")
	if err != nil {
		t.Fatalf("failed to get message: %v", err)
	}
	if string(msg.Data) != "world" {
		t.Fatalf("message data = %q, want %q", string(msg.Data), "world")
	}

	err = js.DeleteStream(streamName)
	if err != nil {
		t.Fatalf("failed to delete stream: %v", err)
	}
}

func TestBuildMqttPublisherTLSConfig(t *testing.T) {
	tlsCfg, err := buildMqttPublisherTLSConfig(config.NatsTLSConfig{})
	require.NoError(t, err)
	require.True(t, tlsCfg.InsecureSkipVerify)
	require.Equal(t, uint16(tls.VersionTLS12), tlsCfg.MinVersion)
}

func TestServerName(t *testing.T) {
	cfg := testServerConfig(t)
	cfg.ServerName = "my-test-server"

	s, err := StartNatsServer(cfg, &allowAllAuth{})
	if err != nil {
		t.Fatalf("failed to start server: %v", err)
	}
	defer s.Shutdown()

	if s.Server().Name() != "my-test-server" {
		t.Fatalf("ServerName = %q, want %q", s.Server().Name(), "my-test-server")
	}
}

func TestMqttConsumerMemoryStorageOption(t *testing.T) {
	cfg := testServerConfig(t)
	cfg.MqttConsumerMemoryStorage = true
	opts, err := buildServerOptions(cfg, nil)
	require.NoError(t, err)
	require.True(t, opts.MQTT.ConsumerMemoryStorage)

	cfg.MqttConsumerMemoryStorage = false
	opts, err = buildServerOptions(cfg, nil)
	require.NoError(t, err)
	require.False(t, opts.MQTT.ConsumerMemoryStorage)
}

func TestMqttDowngradeSubToQos0Option(t *testing.T) {
	cfg := testServerConfig(t)
	cfg.MqttDowngradeSubToQos0 = true
	opts, err := buildServerOptions(cfg, nil)
	require.NoError(t, err)
	require.True(t, opts.MQTT.DowngradeSubToQoS0)

	cfg.MqttDowngradeSubToQos0 = false
	opts, err = buildServerOptions(cfg, nil)
	require.NoError(t, err)
	require.False(t, opts.MQTT.DowngradeSubToQoS0)
}

func TestMqttDowngradeSubToQos0Behavior(t *testing.T) {
	cfg := testServerConfig(t)
	cfg.JetStreamDefaultMaxConsumers = 1
	cfg.MqttDowngradeSubToQos0 = true
	auth := &accountAuth{}
	s, err := StartNatsServer(cfg, auth)
	require.NoError(t, err)
	t.Cleanup(func() {
		if s.IsRunning() {
			s.Shutdown()
		}
	})
	auth.appAcc, err = s.Server().LookupAccount(AppAccountName)
	require.NoError(t, err)

	mqttPort := getMqttPort(t, s)
	device := testMqttSubscriber(t, mqttPort, "app", "app")
	t.Cleanup(func() { device.Disconnect(100) })

	received := make(chan mqtt.Message, 1)
	token := device.SubscribeMultiple(map[string]byte{
		"device/one":   1,
		"device/two":   1,
		"device/three": 1,
	}, func(_ mqtt.Client, msg mqtt.Message) {
		if msg.Topic() == "device/one" {
			received <- msg
		}
	}).(*mqtt.SubscribeToken)
	require.True(t, token.WaitTimeout(3*time.Second))
	require.NoError(t, token.Error())
	result := token.Result()
	require.Equal(t, map[string]byte{
		"device/one":   0,
		"device/two":   0,
		"device/three": 0,
	}, result)

	ncApp, err := nats.Connect(s.ClientURL(), nats.UserInfo("app", "app"), nats.Name("app-check"))
	require.NoError(t, err)
	t.Cleanup(ncApp.Close)

	js, err := ncApp.JetStream()
	require.NoError(t, err)
	info, err := js.StreamInfo("$MQTT_msgs")
	if err != nil {
		require.True(t, errors.Is(err, nats.ErrStreamNotFound), "unexpected StreamInfo error: %v", err)
	} else {
		require.Zero(t, info.State.Consumers)
	}

	// Downlink QoS 1 publish is delivered to subscriber at QoS 0.
	pub := newMqttPublisher(cfg.ServerName, mqttPort, "app", "app", nil)
	require.NoError(t, pub.Connect(t.Context()))
	t.Cleanup(pub.Disconnect)
	require.NoError(t, pub.Publish("device/one", 1, false, []byte("downlink-qos1")))

	select {
	case msg := <-received:
		require.Equal(t, byte(0), msg.Qos())
		require.Equal(t, []byte("downlink-qos1"), msg.Payload())
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for downgraded downlink message")
	}

	// Uplink QoS 1 publish still succeeds (PUBACK) and reaches NATS subscribers.
	uplink := make(chan *nats.Msg, 1)
	sub, err := ncApp.Subscribe("device.uplink", func(msg *nats.Msg) {
		uplink <- msg
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	require.NoError(t, ncApp.FlushTimeout(2*time.Second))

	pubTok := device.Publish("device/uplink", 1, false, []byte("uplink-qos1"))
	require.True(t, pubTok.WaitTimeout(3*time.Second))
	require.NoError(t, pubTok.Error())

	select {
	case msg := <-uplink:
		require.Equal(t, []byte("uplink-qos1"), msg.Data)
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for uplink QoS 1 message")
	}

	// Persistent session (cleanSession=false) remains accepted and restores at QoS 0.
	connectPersist := func(ch chan mqtt.Message) mqtt.Client {
		opts := mqtt.NewClientOptions().
			AddBroker(fmt.Sprintf("tcp://127.0.0.1:%d", mqttPort)).
			SetClientID("persist-device-1").
			SetUsername("app").
			SetPassword("app").
			SetCleanSession(false).
			SetAutoReconnect(false).
			SetDefaultPublishHandler(func(_ mqtt.Client, msg mqtt.Message) {
				if msg.Topic() == "device/persist" && ch != nil {
					ch <- msg
				}
			})
		c := mqtt.NewClient(opts)
		tok := c.Connect()
		require.True(t, tok.WaitTimeout(3*time.Second))
		require.NoError(t, tok.Error())
		return c
	}

	p1 := connectPersist(nil)
	subTok := p1.Subscribe("device/persist", 1, nil).(*mqtt.SubscribeToken)
	require.True(t, subTok.WaitTimeout(3*time.Second))
	require.NoError(t, subTok.Error())
	require.Equal(t, map[string]byte{"device/persist": 0}, subTok.Result())
	p1.Disconnect(100)

	persistCh := make(chan mqtt.Message, 1)
	p2 := connectPersist(persistCh)
	t.Cleanup(func() { p2.Disconnect(100) })

	require.NoError(t, pub.Publish("device/persist", 1, false, []byte("restored-qos0")))
	select {
	case msg := <-persistCh:
		require.Equal(t, byte(0), msg.Qos())
		require.Equal(t, []byte("restored-qos0"), msg.Payload())
	case <-time.After(3 * time.Second):
		t.Fatal("timeout waiting for message on restored persistent session")
	}
}

func consumerCreateErrorCount(t *testing.T) float64 {
	t.Helper()
	mfs, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if mf.GetName() == "tio_mqtt_consumer_create_errors_total" {
			if len(mf.GetMetric()) > 0 {
				return mf.GetMetric()[0].GetCounter().GetValue()
			}
		}
	}
	return 0
}

func TestBrokerLoggerCountsConsumerCreateErrors(t *testing.T) {
	var buf bytes.Buffer
	logger := brokerLogger{Logger: slog.New(slog.NewTextHandler(&buf, nil))}
	before := consumerCreateErrorCount(t)

	logger.Errorf("unrelated broker error: %s", "boom")
	require.Equal(t, before, consumerCreateErrorCount(t))

	logger.Errorf("Unable to add JetStream consumer for subscription on %q: timeout", "tio.dev-1.down.*")
	require.Equal(t, before+1, consumerCreateErrorCount(t))
}

func TestStoreDirUsed(t *testing.T) {
	cfg := testServerConfig(t)
	s, err := StartNatsServer(cfg, &allowAllAuth{})
	if err != nil {
		t.Fatalf("failed to start server: %v", err)
	}
	defer s.Shutdown()

	expected := filepath.Join(cfg.StoreDir, "jetstream")
	if s.Server().StoreDir() != expected {
		t.Fatalf("StoreDir = %q, want %q", s.Server().StoreDir(), expected)
	}
}

func TestCleanShutdown(t *testing.T) {
	cfg := testServerConfig(t)
	s, err := StartNatsServer(cfg, &allowAllAuth{})
	if err != nil {
		t.Fatalf("failed to start server: %v", err)
	}

	if !s.IsRunning() {
		t.Fatal("server should be running before shutdown")
	}

	done := make(chan struct{})
	go func() {
		s.Shutdown()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown timed out")
	}

	if s.IsRunning() {
		t.Fatal("server should not be running after shutdown")
	}
}

func TestRestartWithSameStoreDir(t *testing.T) {
	storeDir := t.TempDir()
	authn1 := &accountAuth{}

	cfg := testServerConfig(t)
	cfg.StoreDir = storeDir

	s1, err := StartNatsServer(cfg, authn1)
	if err != nil {
		t.Fatalf("failed to start first server: %v", err)
	}

	appAcc1, _ := s1.Server().LookupAccount(AppAccountName)
	sysAcc1, _ := s1.Server().LookupAccount(SysAccountName)
	authn1.appAcc = appAcc1
	authn1.sysAcc = sysAcc1

	nc, err := nats.Connect(s1.ClientURL(), nats.UserInfo("app", "app"), nats.Name("persist-client"))
	if err != nil {
		t.Fatalf("failed to connect: %v", err)
	}

	js, err := nc.JetStream()
	if err != nil {
		t.Fatalf("failed to get JetStream context: %v", err)
	}

	streamName := fmt.Sprintf("PERSIST_%d", time.Now().UnixNano())
	_, err = js.AddStream(&nats.StreamConfig{
		Name:     streamName,
		Subjects: []string{"persist.>"},
		Storage:  nats.FileStorage,
	})
	if err != nil {
		t.Fatalf("failed to create stream: %v", err)
	}

	_, err = js.Publish("persist.data", []byte("persistent-data"))
	if err != nil {
		t.Fatalf("failed to publish: %v", err)
	}

	nc.Close()
	s1.Shutdown()

	authn2 := &accountAuth{}
	cfg2 := testServerConfig(t)
	cfg2.StoreDir = storeDir

	s2, err := StartNatsServer(cfg2, authn2)
	if err != nil {
		t.Fatalf("failed to start second server: %v", err)
	}
	defer s2.Shutdown()

	appAcc2, _ := s2.Server().LookupAccount(AppAccountName)
	sysAcc2, _ := s2.Server().LookupAccount(SysAccountName)
	authn2.appAcc = appAcc2
	authn2.sysAcc = sysAcc2

	nc2, err := nats.Connect(s2.ClientURL(), nats.UserInfo("app", "app"), nats.Name("persist-client-2"))
	if err != nil {
		t.Fatalf("failed to connect after restart: %v", err)
	}
	defer nc2.Close()

	js2, err := nc2.JetStream()
	if err != nil {
		t.Fatalf("failed to get JetStream context after restart: %v", err)
	}

	msg, err := js2.GetLastMsg(streamName, "persist.data")
	if err != nil {
		t.Fatalf("failed to get persistent message after restart: %v", err)
	}
	if string(msg.Data) != "persistent-data" {
		t.Fatalf("message data = %q, want %q", string(msg.Data), "persistent-data")
	}
}

func TestMqttGatewayPortListening(t *testing.T) {
	cfg := testServerConfig(t)
	cfg.MqttPort = -1

	s, err := StartNatsServer(cfg, &allowAllAuth{})
	if err != nil {
		t.Fatalf("failed to start server: %v", err)
	}
	defer s.Shutdown()

	v, err := s.Server().Varz(nil)
	if err != nil {
		t.Fatalf("failed to get Varz: %v", err)
	}

	mqttPort := v.MQTT.Port
	if mqttPort <= 0 {
		t.Fatal("MQTT port is not assigned - MQTT gateway not listening")
	}

	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", mqttPort), 2*time.Second)
	if err != nil {
		t.Fatalf("failed to connect to MQTT port: %v", err)
	}
	conn.Close()
}

func TestParseRoutesInjectsClusterCredentials(t *testing.T) {
	urls, err := parseRoutes(
		[]string{"nats://node2:6222", "nats://custom:secret@node3:6222"},
		"$tio-route",
		"public",
	)
	require.NoError(t, err)
	require.Len(t, urls, 2)
	require.NotNil(t, urls[0].User)
	require.Equal(t, "$tio-route", urls[0].User.Username())
	pass, ok := urls[0].User.Password()
	require.True(t, ok)
	require.Equal(t, "public", pass)

	// Explicit credentials in a route URL must be preserved.
	require.NotNil(t, urls[1].User)
	require.Equal(t, "custom", urls[1].User.Username())
	pass2, ok := urls[1].User.Password()
	require.True(t, ok)
	require.Equal(t, "secret", pass2)

	// Empty clusterUser leaves URLs without credentials.
	noAuth, err := parseRoutes([]string{"nats://node2:6222"}, "", "")
	require.NoError(t, err)
	require.Nil(t, noAuth[0].User)
}
