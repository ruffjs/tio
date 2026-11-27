package rabbitmq

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"ruff.io/tio/config"

	mqtt "github.com/eclipse/paho.mqtt.golang"
)

// mqttPublisher is only used for retained publishes: RabbitMQ's AMQP path
// cannot set the MQTT retain flag.
type mqttPublisher struct {
	cfg    config.RabbitMQConfig
	mu     sync.Mutex
	client mqtt.Client
}

func newMQTTPublisher(cfg config.RabbitMQConfig) *mqttPublisher {
	return &mqttPublisher{cfg: cfg}
}

func (p *mqttPublisher) connect() error {
	if p.cfg.MQTTURL == "" {
		return errors.New("rabbitmq mqttUrl is required for retained messages")
	}
	clientID := p.cfg.MQTTClientID
	if clientID == "" {
		clientID = "tio-retained"
	}
	opts := mqtt.NewClientOptions().
		AddBroker(p.cfg.MQTTURL).
		SetClientID(clientID).
		SetUsername(p.cfg.MQTTUser).
		SetPassword(p.cfg.MQTTPassword).
		SetCleanSession(true).
		SetAutoReconnect(true)
	client := mqtt.NewClient(opts)
	token := client.Connect()
	if !token.WaitTimeout(10*time.Second) || token.Error() != nil {
		return fmt.Errorf("connect retained publisher: %w", token.Error())
	}
	p.mu.Lock()
	p.client = client
	p.mu.Unlock()
	return nil
}

func (p *mqttPublisher) publish(topic string, payload []byte) error {
	p.mu.Lock()
	client := p.client
	p.mu.Unlock()
	if client == nil {
		return errors.New("retained publisher not started")
	}
	token := client.Publish(topic, 1, true, payload)
	if !token.WaitTimeout(5 * time.Second) {
		return fmt.Errorf("retained publish %q timed out", topic)
	}
	return token.Error()
}

func (p *mqttPublisher) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.client != nil {
		p.client.Disconnect(100)
		p.client = nil
	}
}
