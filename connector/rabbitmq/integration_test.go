package rabbitmq

import (
	"context"
	"os"
	"testing"
	"time"

	"ruff.io/tio/config"
	"ruff.io/tio/connector"
	"ruff.io/tio/pkg/codec"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

func integrationConnector(t *testing.T, ctx context.Context) *Connector {
	t.Helper()
	amqpURL := os.Getenv("RABBITMQ_AMQP_URL")
	if amqpURL == "" {
		t.Skip("set RABBITMQ_AMQP_URL to run")
	}
	mgmtURL := os.Getenv("RABBITMQ_MGMT_URL")
	if mgmtURL == "" {
		mgmtURL = "http://127.0.0.1:15672"
	}
	c, err := NewConnector(config.RabbitMQConfig{
		AMQPURL:            amqpURL,
		ManagementURL:      mgmtURL,
		ManagementUser:     os.Getenv("RABBITMQ_MGMT_USER"),
		ManagementPassword: os.Getenv("RABBITMQ_MGMT_PASS"),
		MQTTURL:            "tcp://127.0.0.1:1883",
		MQTTUser:           "tio",
		MQTTPassword:       "tio",
		VHost:              "/",
	}, mustCodec(t), "legacy")
	if err != nil {
		t.Fatal(err)
	}
	allow := func(connector.AuthContext) (connector.AuthResult, bool) {
		return connector.AuthResult{Principal: "ok"}, true
	}
	acl := func(string, string, string, bool) bool { return true }
	if err := c.ConfigureAuth(allow, acl); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Shutdown() })
	return c
}

func mustCodec(t *testing.T) codec.Codec {
	t.Helper()
	c, err := codec.New("json")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestIntegrationPubSub(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := integrationConnector(t, ctx)

	got := make(chan string, 1)
	if err := c.QueueSubscribe(ctx, "$iothub/things/+/messages/property", "itest", func(m connector.Message) {
		got <- string(m.Payload())
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if err := c.Publish("$iothub/things/d1/messages/property", []byte("hello")); err != nil {
		t.Fatal(err)
	}
	select {
	case msg := <-got:
		if msg != "hello" {
			t.Fatalf("got %q", msg)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("message not received")
	}

	if err := c.PublishReliable("$iothub/things/d1/messages/property", []byte("reliable")); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationPresence(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := integrationConnector(t, ctx)

	opts := mqtt.NewClientOptions().
		AddBroker("tcp://127.0.0.1:1883").
		SetUsername("tio").SetPassword("tio").
		SetClientID("presence-dev").
		SetCleanSession(true)
	client := mqtt.NewClient(opts)
	token := client.Connect()
	if !token.WaitTimeout(5*time.Second) || token.Error() != nil {
		t.Fatalf("connect: %v", token.Error())
	}

	if !waitFor(func() bool { ok, _ := c.IsConnected("tio"); return ok }, 5*time.Second) {
		t.Fatal("presence did not report connected")
	}
	ci, err := c.ClientInfo("tio")
	if err != nil || ci.RemoteAddr == "" {
		t.Fatalf("client info: %+v %v", ci, err)
	}

	client.Disconnect(250)
	if !waitFor(func() bool { ok, _ := c.IsConnected("tio"); return !ok }, 5*time.Second) {
		t.Fatal("presence did not report disconnected")
	}
}

func TestIntegrationRetained(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := integrationConnector(t, ctx)

	topic := "$iothub/things/d1/retained"
	if err := c.PublishRetained(topic, []byte("kept")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)

	opts := mqtt.NewClientOptions().
		AddBroker("tcp://127.0.0.1:1883").
		SetUsername("tio").SetPassword("tio").
		SetClientID("retained-dev").
		SetCleanSession(true)
	client := mqtt.NewClient(opts)
	token := client.Connect()
	if !token.WaitTimeout(5*time.Second) || token.Error() != nil {
		t.Fatalf("connect: %v", token.Error())
	}
	defer client.Disconnect(250)

	got := make(chan string, 1)
	token = client.Subscribe(topic, 1, func(_ mqtt.Client, m mqtt.Message) { got <- string(m.Payload()) })
	if !token.WaitTimeout(5*time.Second) || token.Error() != nil {
		t.Fatalf("subscribe: %v", token.Error())
	}
	select {
	case msg := <-got:
		if msg != "kept" {
			t.Fatalf("got %q", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("retained message not delivered (AMQP retain header not honored)")
	}
}

func waitFor(cond func() bool, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}
