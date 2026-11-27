package rabbitmq

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"ruff.io/tio/config"
	"ruff.io/tio/connector"
	"ruff.io/tio/pkg/codec"

	amqp "github.com/rabbitmq/amqp091-go"
)

const (
	exchangeName       = "amq.topic"
	eventConsumerDelay = time.Second
)

type Connector struct {
	cfg         config.RabbitMQConfig
	deviceCodec codec.Codec

	auth *AuthHandler
	mgmt *Management
	pres *presence

	mu      sync.Mutex
	conn    *amqp.Connection
	pubCh   *amqp.Channel
	relCh   *amqp.Channel
	relConf chan amqp.Confirmation
	pubMu   sync.Mutex
	relMu   sync.Mutex
	subs    []func()
	started bool
	cancel  context.CancelFunc

	mqttPub        *mqttPublisher
	eventReady     chan struct{}
	eventReadyOnce sync.Once

	eventMu           sync.Mutex
	eventUp           bool
	eventDownAt       time.Time
	reconcileNow      chan struct{}
	reconcileFailures int
}

func NewConnector(cfg config.RabbitMQConfig, deviceCodec codec.Codec, protocolMode string) (*Connector, error) {
	if deviceCodec == nil {
		return nil, errors.New("device codec is required")
	}
	if protocolMode != "legacy" && protocolMode != "simple" && protocolMode != "dual" {
		return nil, fmt.Errorf("invalid protocol mode: %q", protocolMode)
	}
	if cfg.AMQPURL == "" {
		return nil, errors.New("rabbitmq amqpUrl is required")
	}
	if cfg.ManagementURL == "" || cfg.ManagementUser == "" {
		return nil, errors.New("rabbitmq managementUrl and managementUser are required")
	}
	if cfg.ReconcileFailureLimit <= 0 {
		cfg.ReconcileFailureLimit = 3
	}
	c := &Connector{
		cfg:          cfg,
		deviceCodec:  deviceCodec,
		mgmt:         NewManagement(cfg.ManagementURL, cfg.ManagementUser, cfg.ManagementPassword, cfg.VHost),
		pres:         newPresence(cfg.PresenceGrace()),
		reconcileNow: make(chan struct{}, 1),
		eventReady:   make(chan struct{}),
	}
	c.pres.emit = c.emitPresence
	return c, nil
}

func (c *Connector) ConfigureAuth(authz connector.AuthzFn, acl AclFn) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.started {
		return errors.New("connector already started")
	}
	c.auth = NewAuthHandler(authz, acl, c.cfg.VHost)
	return nil
}

// AuthHandler returns the HTTP handler for RabbitMQ's auth backend. Start the
// server before Start so clients can be authorized during startup.
func (c *Connector) AuthHandler() *AuthHandler {
	return c.auth
}

func (c *Connector) Start(ctx context.Context) error {
	c.mu.Lock()
	if c.auth == nil {
		c.mu.Unlock()
		return errors.New("connector not configured: call ConfigureAuth first")
	}
	if c.started {
		c.mu.Unlock()
		return errors.New("connector already started")
	}
	conn, err := dialAMQP(c.cfg.AMQPURL)
	if err != nil {
		c.mu.Unlock()
		return fmt.Errorf("connect rabbitmq: %w", err)
	}
	c.conn = conn
	if err := c.openPublishChannelsLocked(); err != nil {
		conn.Close()
		c.mu.Unlock()
		return err
	}
	if c.cfg.MQTTURL != "" {
		c.mqttPub = newMQTTPublisher(c.cfg)
		if err := c.mqttPub.connect(); err != nil {
			conn.Close()
			c.mu.Unlock()
			return err
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	c.cancel = cancel
	c.started = true
	c.mu.Unlock()

	go c.eventLoop(ctx)
	select {
	case <-c.eventReady:
	case <-time.After(5 * time.Second):
		slog.Warn("RabbitMQ event consumer not ready; presence starts from reconciliation")
	}
	go c.reconcileLoop(ctx)
	go c.watchConnection(ctx, conn)
	c.reconcile(ctx)
	return nil
}

func (c *Connector) Shutdown() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cancel != nil {
		c.cancel()
		c.cancel = nil
	}
	for _, closeSub := range c.subs {
		closeSub()
	}
	c.subs = nil
	if c.mqttPub != nil {
		c.mqttPub.close()
		c.mqttPub = nil
	}
	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}
	c.pubCh = nil
	c.relCh = nil
	c.started = false
	return nil
}

func (c *Connector) watchConnection(ctx context.Context, conn *amqp.Connection) {
	closed := conn.NotifyClose(make(chan *amqp.Error, 1))
	select {
	case <-ctx.Done():
	case <-closed:
		if ctx.Err() == nil {
			slog.Error("RabbitMQ connection closed")
			c.setEventConsumerUp(false)
		}
	}
}

func (c *Connector) openPublishChannelsLocked() error {
	pubCh, err := c.conn.Channel()
	if err != nil {
		return fmt.Errorf("open publish channel: %w", err)
	}
	relCh, err := c.conn.Channel()
	if err != nil {
		pubCh.Close()
		return fmt.Errorf("open reliable channel: %w", err)
	}
	if err := relCh.Confirm(false); err != nil {
		pubCh.Close()
		relCh.Close()
		return fmt.Errorf("enable publisher confirms: %w", err)
	}
	c.pubCh = pubCh
	c.relCh = relCh
	c.relConf = relCh.NotifyPublish(make(chan amqp.Confirmation, 1))
	return nil
}

func (c *Connector) ensureChannels() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil || c.conn.IsClosed() {
		conn, err := dialAMQP(c.cfg.AMQPURL)
		if err != nil {
			return err
		}
		c.conn = conn
		go c.watchConnection(context.Background(), conn)
	}
	if c.pubCh == nil || c.pubCh.IsClosed() || c.relCh == nil || c.relCh.IsClosed() {
		return c.openPublishChannelsLocked()
	}
	return nil
}

func (c *Connector) Publish(topic string, payload []byte) error {
	key, err := MqttPublishTopicToRoutingKey(topic)
	if err != nil {
		return err
	}
	return c.publish(key, payload, false, nil)
}

func (c *Connector) PublishReliable(topic string, payload []byte) error {
	key, err := MqttPublishTopicToRoutingKey(topic)
	if err != nil {
		return err
	}
	return c.publish(key, payload, true, nil)
}

// PublishRetained goes through MQTT: AMQP publishes cannot set the retain flag.
// RabbitMQ's retained store is node-local and wildcard subscriptions do not
// receive retained messages.
func (c *Connector) PublishRetained(topic string, payload []byte) error {
	c.mu.Lock()
	pub := c.mqttPub
	c.mu.Unlock()
	if pub == nil {
		return errors.New("rabbitmq mqttUrl is not configured: retained publish unavailable")
	}
	return pub.publish(topic, payload)
}

func (c *Connector) publish(key string, payload []byte, reliable bool, headers amqp.Table) error {
	if err := c.ensureChannels(); err != nil {
		return err
	}
	msg := amqp.Publishing{
		ContentType:  "application/octet-stream",
		Body:         payload,
		Timestamp:    time.Now(),
		DeliveryMode: amqp.Transient,
		Headers:      headers,
	}
	if reliable {
		msg.DeliveryMode = amqp.Persistent
	}

	c.mu.Lock()
	pubCh, relCh, relConf := c.pubCh, c.relCh, c.relConf
	c.mu.Unlock()

	if reliable {
		if relCh == nil {
			return errors.New("publisher not started")
		}
		c.relMu.Lock()
		defer c.relMu.Unlock()
		if err := relCh.PublishWithContext(context.Background(), exchangeName, key, false, false, msg); err != nil {
			return fmt.Errorf("publish %q: %w", key, err)
		}
		select {
		case confirm, ok := <-relConf:
			if !ok || !confirm.Ack {
				return fmt.Errorf("publish %q not confirmed", key)
			}
		case <-time.After(c.cfg.PublishTimeout()):
			return fmt.Errorf("publish %q confirm timeout", key)
		}
		return nil
	}

	if pubCh == nil {
		return errors.New("publisher not started")
	}
	c.pubMu.Lock()
	defer c.pubMu.Unlock()
	if err := pubCh.PublishWithContext(context.Background(), exchangeName, key, false, false, msg); err != nil {
		return fmt.Errorf("publish %q: %w", key, err)
	}
	return nil
}

func (c *Connector) Subscribe(ctx context.Context, topic string, cb func(connector.Message)) error {
	key, err := MqttFilterToRoutingKey(topic)
	if err != nil {
		return err
	}
	done, err := c.openSubscription(ctx, topic, key, "", cb, false)
	if err != nil {
		return err
	}
	go c.resubscribeLoop(ctx, topic, key, "", cb, false, done)
	return nil
}

func (c *Connector) QueueSubscribe(ctx context.Context, topic, queue string, cb func(connector.Message)) error {
	key, err := MqttFilterToRoutingKey(topic)
	if err != nil {
		return err
	}
	done, err := c.openSubscription(ctx, topic, key, queue, cb, true)
	if err != nil {
		return err
	}
	go c.resubscribeLoop(ctx, topic, key, queue, cb, true, done)
	return nil
}

func (c *Connector) resubscribeLoop(ctx context.Context, topic, key, queue string, cb func(connector.Message), manualAck bool, done <-chan struct{}) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-done:
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(eventConsumerDelay):
			}
			d, err := c.openSubscription(ctx, topic, key, queue, cb, manualAck)
			if err == nil {
				done = d
				slog.Info("RabbitMQ subscription restored", "topic", topic)
				break
			}
			slog.Warn("RabbitMQ subscription restore failed", "topic", topic, "error", err)
		}
	}
}

func (c *Connector) openSubscription(ctx context.Context, topic, key, queue string, cb func(connector.Message), manualAck bool) (<-chan struct{}, error) {
	ch, err := c.channel()
	if err != nil {
		return nil, err
	}
	var q string
	if queue == "" {
		declared, err := ch.QueueDeclare("", false, true, true, false, nil)
		if err != nil {
			ch.Close()
			return nil, fmt.Errorf("declare subscription queue: %w", err)
		}
		q = declared.Name
	} else {
		q = queueName(queue, topic)
		if _, err := ch.QueueDeclare(q, true, false, false, false, nil); err != nil {
			ch.Close()
			return nil, fmt.Errorf("declare queue %q: %w", q, err)
		}
		if err := ch.Qos(50, 0, false); err != nil {
			ch.Close()
			return nil, fmt.Errorf("set prefetch: %w", err)
		}
	}
	if err := ch.QueueBind(q, key, exchangeName, false, nil); err != nil {
		ch.Close()
		return nil, fmt.Errorf("bind %q: %w", key, err)
	}
	deliveries, err := ch.Consume(q, "", !manualAck, queue == "", false, false, nil)
	if err != nil {
		ch.Close()
		return nil, fmt.Errorf("consume %q: %w", topic, err)
	}
	done := make(chan struct{})
	go func() {
		<-ctx.Done()
		ch.Close()
	}()
	c.trackSub(func() { ch.Close() })
	go consumeLoop(deliveries, manualAck, cb, done)
	return done, nil
}

func (c *Connector) channel() (*amqp.Channel, error) {
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil || conn.IsClosed() {
		if err := c.ensureChannels(); err != nil {
			return nil, err
		}
		c.mu.Lock()
		conn = c.conn
		c.mu.Unlock()
	}
	return conn.Channel()
}

func (c *Connector) trackSub(closeFn func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.started {
		closeFn()
		return
	}
	c.subs = append(c.subs, closeFn)
}

func consumeLoop(deliveries <-chan amqp.Delivery, manualAck bool, cb func(connector.Message), done chan struct{}) {
	defer close(done)
	for d := range deliveries {
		topic, err := RoutingKeyToMqttTopic(d.RoutingKey)
		if err != nil {
			slog.Warn("RabbitMQ delivery with unconvertible routing key", "key", d.RoutingKey, "error", err)
			if manualAck {
				_ = d.Ack(false)
			}
			continue
		}
		cb(rmqMessage{topic: topic, payload: d.Body})
		if manualAck {
			_ = d.Ack(false)
		}
	}
}

type rmqMessage struct {
	topic   string
	payload []byte
}

func (m rmqMessage) Topic() string   { return m.topic }
func (m rmqMessage) Payload() []byte { return m.payload }

func (c *Connector) eventLoop(ctx context.Context) {
	for {
		errE := c.consumeEvents(ctx)
		if errE != nil && ctx.Err() == nil {
			slog.Warn("RabbitMQ event consumer stopped", "error", errE)
			c.setEventConsumerUp(false)
		}
		if ctx.Err() != nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(eventConsumerDelay):
		}
	}
}

var _ connector.Connector = (*Connector)(nil)
