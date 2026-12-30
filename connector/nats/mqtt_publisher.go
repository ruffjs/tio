package nats

import (
	"context"
	"crypto/tls"
	"fmt"
	"sync"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"ruff.io/tio/connector"
)

const (
	mqttConnectTimeout = 5 * time.Second
	mqttPublishTimeout = 5 * time.Second
	mqttQuiesceMs      = 250
)

type mqttPublisher struct {
	client     mqtt.Client
	serverName string
	brokerURL  string
	mqttPort   int
	user       string
	password   string
	tlsConfig  *tls.Config
	connected  bool
	mu         sync.Mutex
}

func newMqttPublisher(serverName string, mqttPort int, user, password string, tlsConfig *tls.Config) *mqttPublisher {
	var brokerURL string
	if tlsConfig != nil {
		brokerURL = fmt.Sprintf("ssl://127.0.0.1:%d", mqttPort)
	} else {
		brokerURL = fmt.Sprintf("tcp://127.0.0.1:%d", mqttPort)
	}
	return newMqttPublisherURL(serverName, brokerURL, user, password, tlsConfig)
}

func newMqttPublisherURL(instanceID, brokerURL, user, password string, tlsConfig *tls.Config) *mqttPublisher {
	return &mqttPublisher{
		serverName: instanceID,
		brokerURL:  brokerURL,
		user:       user,
		password:   password,
		tlsConfig:  tlsConfig,
	}
}

func (p *mqttPublisher) Connect(ctx context.Context) error {
	clientID := fmt.Sprintf("$tio-mqtt-pub-%s", p.serverName)

	opts := mqtt.NewClientOptions().
		AddBroker(p.brokerURL).
		SetProtocolVersion(4).
		SetConnectTimeout(mqttConnectTimeout).
		SetClientID(clientID).
		SetUsername(p.user).
		SetPassword(p.password).
		SetAutoReconnect(true).
		SetConnectRetryInterval(1 * time.Second)

	if p.tlsConfig != nil {
		opts.SetTLSConfig(p.tlsConfig)
	}

	c := mqtt.NewClient(opts)
	token := c.Connect()

	select {
	case <-ctx.Done():
		c.Disconnect(mqttQuiesceMs)
		return ctx.Err()
	case <-token.Done():
		if token.Error() != nil {
			c.Disconnect(0)
			return fmt.Errorf("mqtt publisher connect: %w", token.Error())
		}
	}

	p.mu.Lock()
	p.client = c
	p.connected = true
	p.mu.Unlock()

	return nil
}

func (p *mqttPublisher) Publish(topic string, qos byte, retained bool, payload []byte) error {
	return p.publish(topic, qos, retained, payload, nil)
}

func (p *mqttPublisher) publish(topic string, qos byte, retained bool, payload []byte, timing *connector.MethodTiming) error {
	if p == nil {
		return fmt.Errorf("mqtt publisher not started")
	}
	if _, err := MqttPublishTopicToNatsSubject(topic); err != nil {
		return fmt.Errorf("invalid mqtt topic: %w", err)
	}

	p.mu.Lock()
	c := p.client
	p.mu.Unlock()

	if c == nil || !c.IsConnected() {
		return fmt.Errorf("mqtt publisher not connected")
	}

	var start time.Time
	if timing != nil {
		start = time.Now()
	}
	token := c.Publish(topic, qos, retained, payload)
	if timing != nil {
		timing.Record("mqtt_publish_call_ms", start)
		defer timing.Record("mqtt_puback_wait_ms", time.Now())
	}

	if !token.WaitTimeout(mqttPublishTimeout) {
		return fmt.Errorf("%w on topic %q", connector.ErrPublishTimeout, topic)
	}
	if token.Error() != nil {
		return fmt.Errorf("mqtt publish: %w", token.Error())
	}

	return nil
}

func (p *mqttPublisher) Disconnect() {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.client != nil {
		p.client.Disconnect(mqttQuiesceMs)
	}
	p.connected = false
}
