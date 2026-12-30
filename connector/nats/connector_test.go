package nats

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"ruff.io/tio/config"
	"ruff.io/tio/connector"
	"ruff.io/tio/pkg/codec"
)

func testConnectorConfig(t *testing.T) config.NatsConfig {
	t.Helper()
	return config.NatsConfig{
		Server:        testServerConfig(t),
		AppClient:     config.NatsClientConfig{User: "$tio-app", Password: "app-secret"},
		SystemClient:  config.NatsClientConfig{User: "$tio-sys", Password: "sys-secret"},
		MqttPublisher: config.NatsClientConfig{User: "$tio-mqtt-publisher", Password: "mqtt-secret"},
	}
}

func allowAllAuthzFn(_ connector.AuthContext) (connector.AuthResult, bool) {
	return connector.AuthResult{Principal: "test-thing", AuthMethod: "allow-all"}, true
}

func testDeviceCodec(t *testing.T) codec.Codec {
	t.Helper()
	c, err := codec.New("json")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func newTestConnector(t *testing.T) *Connector {
	t.Helper()
	cfg := testConnectorConfig(t)
	c, err := NewConnector(cfg, testDeviceCodec(t), "legacy")
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	if err := c.ConfigureAuth(allowAllAuthzFn, nil); err != nil {
		t.Fatalf("ConfigureAuth: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = c.Shutdown() })
	return c
}

func TestWaitReady(t *testing.T) {
	ok, err := waitReady(context.Background(), time.Second, func() bool { return true })
	if err != nil || !ok {
		t.Fatalf("immediately ready: ok=%v err=%v", ok, err)
	}

	ok, err = waitReady(context.Background(), 20*time.Millisecond, func() bool { return false })
	if err != nil || ok {
		t.Fatalf("timeout: ok=%v err=%v", ok, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = waitReady(ctx, time.Second, func() bool { return false })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled: err=%v, want context.Canceled", err)
	}
}

func TestStartClusterWaitHonorsContext(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()

	cfg := testConnectorConfig(t)
	cfg.Server.ClusterPort = port
	cfg.Server.Routes = []string{"nats://127.0.0.1:1"}
	c, err := NewConnector(cfg, testDeviceCodec(t), "legacy")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.ConfigureAuth(allowAllAuthzFn, nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	err = c.Start(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Start error = %v, want context.DeadlineExceeded", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("Start took %v after context timeout", time.Since(start))
	}
}

func TestConnectorFullLifecycle(t *testing.T) {
	c := newTestConnector(t)
	if c.Server() == nil || c.AppConn() == nil || c.SysConn() == nil || c.JetStream() == nil {
		t.Fatal("accessors returned nil after start")
	}
}

func TestStartBeforeConfigureFails(t *testing.T) {
	cfg := testConnectorConfig(t)
	c, err := NewConnector(cfg, testDeviceCodec(t), "legacy")
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	if err := c.Start(context.Background()); err == nil {
		t.Fatal("expected Start to fail without ConfigureAuth")
	}
}

func TestConfigureAuthTwiceFails(t *testing.T) {
	cfg := testConnectorConfig(t)
	c, err := NewConnector(cfg, testDeviceCodec(t), "legacy")
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	if err := c.ConfigureAuth(allowAllAuthzFn, nil); err != nil {
		t.Fatalf("first ConfigureAuth: %v", err)
	}
	if err := c.ConfigureAuth(allowAllAuthzFn, nil); err == nil {
		t.Fatal("expected second ConfigureAuth to fail")
	}
}

func TestPublishNatsCore(t *testing.T) {
	c := newTestConnector(t)

	received := make(chan connector.Message, 1)
	ctx := context.Background()
	if err := c.Subscribe(ctx, "$iothub/things/dev1/data", func(msg connector.Message) { received <- msg }); err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	time.Sleep(50 * time.Millisecond)

	if err := c.Publish("$iothub/things/dev1/data", []byte("hello-nats")); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	select {
	case msg := <-received:
		if msg.Topic() != "$iothub/things/dev1/data" || string(msg.Payload()) != "hello-nats" {
			t.Fatalf("got topic=%q payload=%q", msg.Topic(), msg.Payload())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for message")
	}
}

func TestMethodPublishTiming(t *testing.T) {
	c := newTestConnector(t)
	var timing connector.MethodTiming
	if err := timing.Publish(c, "$iothub/things/dev1/rel", []byte("qos1")); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, attr := range timing.Attrs {
		keys = append(keys, attr.Key)
	}
	if fmt.Sprint(keys) != "[mqtt_publish_call_ms mqtt_puback_wait_ms publish_ms]" {
		t.Fatalf("unexpected publish timings: %v", keys)
	}
}

func TestPublishReliableAndRetained(t *testing.T) {
	c := newTestConnector(t)

	reliableReceived := make(chan connector.Message, 1)
	retainedReceived := make(chan connector.Message, 1)

	ctx := context.Background()
	_ = c.Subscribe(ctx, "$iothub/things/dev1/rel", func(msg connector.Message) { reliableReceived <- msg })
	_ = c.Subscribe(ctx, "$iothub/things/dev1/ret", func(msg connector.Message) { retainedReceived <- msg })
	time.Sleep(50 * time.Millisecond)

	if err := c.PublishReliable("$iothub/things/dev1/rel", []byte("qos1")); err != nil {
		t.Fatalf("PublishReliable: %v", err)
	}
	if err := c.PublishRetained("$iothub/things/dev1/ret", []byte("retained")); err != nil {
		t.Fatalf("PublishRetained: %v", err)
	}

	var gotRel, gotRet bool
	timeout := time.After(5 * time.Second)
	for !gotRel || !gotRet {
		select {
		case msg := <-reliableReceived:
			if string(msg.Payload()) != "qos1" {
				t.Fatalf("reliable payload = %q", msg.Payload())
			}
			gotRel = true
		case msg := <-retainedReceived:
			if string(msg.Payload()) != "retained" {
				t.Fatalf("retained payload = %q", msg.Payload())
			}
			gotRet = true
		case <-timeout:
			t.Fatalf("timeout: reliable=%v retained=%v", gotRel, gotRet)
		}
	}
}

func TestConnectorCleanShutdown(t *testing.T) {
	cfg := testConnectorConfig(t)
	c, err := NewConnector(cfg, testDeviceCodec(t), "legacy")
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	if err := c.ConfigureAuth(allowAllAuthzFn, nil); err != nil {
		t.Fatalf("ConfigureAuth: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}

	done := make(chan error, 1)
	go func() { done <- c.Shutdown() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown timed out")
	}

	if c.AppConn() != nil && c.AppConn().IsConnected() {
		t.Fatal("app connection should be closed")
	}
}

func TestPublishRejectsWildcardTopic(t *testing.T) {
	c := newTestConnector(t)
	if err := c.Publish("$iothub/things/+/data", []byte("x")); err == nil {
		t.Fatal("expected Publish to reject wildcard topic")
	}
}

func TestConcurrentPublishSubscribe(t *testing.T) {
	c := newTestConnector(t)

	const n = 20
	var wg sync.WaitGroup
	received := make(chan struct{}, n)

	ctx := context.Background()
	_ = c.Subscribe(ctx, "$iothub/things/dev1/concurrent/#", func(msg connector.Message) { received <- struct{}{} })
	time.Sleep(50 * time.Millisecond)

	for range n {
		wg.Go(func() {
			_ = c.Publish("$iothub/things/dev1/concurrent/item", []byte("data"))
		})
	}
	wg.Wait()

	got := 0
	timeout := time.After(3 * time.Second)
loop:
	for got < n {
		select {
		case <-received:
			got++
		case <-timeout:
			break loop
		}
	}
	if got == 0 {
		t.Fatal("no messages received")
	}
}

func TestRetryStartup(t *testing.T) {
	t.Run("immediate success", func(t *testing.T) {
		calls := 0
		err := retryStartup(t.Context(), time.Second, 10*time.Millisecond, func() error {
			calls++
			return nil
		})
		if err != nil || calls != 1 {
			t.Fatalf("got err=%v calls=%d, want nil and 1", err, calls)
		}
	})

	t.Run("transient then success", func(t *testing.T) {
		calls := 0
		transient := errors.New("temporary unavailable")
		err := retryStartup(t.Context(), time.Second, 10*time.Millisecond, func() error {
			calls++
			if calls < 3 {
				return transient
			}
			return nil
		})
		if err != nil || calls != 3 {
			t.Fatalf("got err=%v calls=%d, want nil and 3", err, calls)
		}
	})

	t.Run("timeout returns last error", func(t *testing.T) {
		want := errors.New("still unavailable")
		err := retryStartup(t.Context(), 50*time.Millisecond, 10*time.Millisecond, func() error {
			return want
		})
		if !errors.Is(err, want) {
			t.Fatalf("got err=%v, want %v", err, want)
		}
	})

	t.Run("canceled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		calls := 0
		err := retryStartup(ctx, time.Second, 10*time.Millisecond, func() error {
			calls++
			return errors.New("boom")
		})
		if !errors.Is(err, context.Canceled) || calls != 0 {
			t.Fatalf("got err=%v calls=%d, want context.Canceled and 0", err, calls)
		}
	})
}

func TestClusterConcurrentStart(t *testing.T) {
	const nodeCount = 3
	ports := make([]int, nodeCount)
	listeners := make([]net.Listener, nodeCount)
	for i := range nodeCount {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen node %d: %v", i, err)
		}
		listeners[i] = ln
		ports[i] = ln.Addr().(*net.TCPAddr).Port
	}
	for _, ln := range listeners {
		_ = ln.Close()
	}

	connectors := make([]*Connector, nodeCount)
	for i := range nodeCount {
		cfg := testConnectorConfig(t)
		cfg.Server.ServerName = fmt.Sprintf("concurrent-node-%d", i)
		cfg.Server.ClusterName = "tio-concurrent-start-test"
		cfg.Server.ClusterPort = ports[i]
		cfg.Server.ClusterAdvertise = fmt.Sprintf("127.0.0.1:%d", ports[i])
		cfg.Server.ClusterUser = "$tio-route"
		cfg.Server.ClusterPassword = "route-secret"
		cfg.Server.MqttStreamReplicas = nodeCount
		cfg.Server.PresenceReplicas = nodeCount
		cfg.Server.Routes = nil
		for j := range nodeCount {
			if j == i {
				continue
			}
			cfg.Server.Routes = append(cfg.Server.Routes, fmt.Sprintf("nats://127.0.0.1:%d", ports[j]))
		}
		c, err := NewConnector(cfg, testDeviceCodec(t), "dual")
		if err != nil {
			t.Fatalf("NewConnector node %d: %v", i, err)
		}
		if err := c.ConfigureAuth(allowAllAuthzFn, nil); err != nil {
			t.Fatalf("ConfigureAuth node %d: %v", i, err)
		}
		connectors[i] = c
	}
	t.Cleanup(func() {
		for _, c := range connectors {
			_ = c.Shutdown()
		}
	})

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	errs := make([]error, nodeCount)
	var wg sync.WaitGroup
	for i := range nodeCount {
		wg.Go(func() {
			errs[i] = connectors[i].Start(ctx)
		})
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("node %d Start failed: %v", i, err)
		}
		srv := connectors[i].Server().Server()
		if peers := countConnectedRoutePeers(srv); peers != nodeCount-1 {
			t.Fatalf("node %d connected peers = %d, want %d", i, peers, nodeCount-1)
		}
		if !jetStreamClusterReady(srv) {
			t.Fatalf("node %d JetStream cluster not ready after Start", i)
		}
		if connectors[i].kv == nil {
			t.Fatalf("node %d presence KV not initialized", i)
		}
		if connectors[i].mqttPub == nil {
			t.Fatalf("node %d MQTT publisher not initialized", i)
		}
	}

	varzList, err := connectors[0].ClusterVarz(ctx)
	if err != nil {
		t.Fatalf("ClusterVarz failed: %v", err)
	}
	if len(varzList) != nodeCount {
		t.Fatalf("ClusterVarz returned %d nodes, want %d", len(varzList), nodeCount)
	}
	seen := make(map[string]bool, nodeCount)
	for _, v := range varzList {
		if v.Version == "" || v.Connections < 0 {
			t.Fatalf("ClusterVarz returned invalid varz for %q: version=%q conns=%d", v.Name, v.Version, v.Connections)
		}
		seen[v.Name] = true
	}
	for i := range nodeCount {
		name := fmt.Sprintf("concurrent-node-%d", i)
		if !seen[name] {
			t.Fatalf("ClusterVarz missing node %q (got %v)", name, seen)
		}
	}
}

func TestClusterVarzSingleNode(t *testing.T) {
	c := newTestConnector(t)
	varzList, err := c.ClusterVarz(t.Context())
	if err != nil {
		t.Fatalf("ClusterVarz failed: %v", err)
	}
	if len(varzList) != 1 || varzList[0].ID == "" || varzList[0].Name == "" {
		t.Fatalf("ClusterVarz unexpected single-node result: %+v", varzList)
	}
}
