package nats

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"ruff.io/tio/config"
	"ruff.io/tio/metrics"

	"github.com/nats-io/nats.go"
)

// JetStreamOptions configures the optional JetStream persistence of the
// egress bridge. When Enabled, the bridge ensures a TIO_MQTT stream exists.
type JetStreamOptions struct {
	Enabled       bool
	StoreDir      string
	MaxMemory     int64
	MaxStore      int64
	MaxMsgs       int64
	MaxBytes      int64
	Replicas      int
	MaxAgeSeconds int64
}

// QueueOptions bounds the in-memory reliable-egress queue and async inflight window.
type QueueOptions struct {
	MaxMessages int
	MaxBytes    int64
	MaxInflight int
}

// Config configures the optional NATS bridge.
type Config struct {
	Enabled      bool
	Mode         string // "embedded" | "external"
	URL          string // external mode server URL
	Server       config.NatsServerConfig
	AppClient    config.NatsClientConfig
	SystemClient config.NatsClientConfig
	JetStream    JetStreamOptions
	Queue        QueueOptions
}

const (
	streamName                  = "TIO_MQTT"
	defaultQueueMaxMessages     = 20000
	defaultQueueMaxBytes        = 64 << 20
	defaultQueueMaxInflight     = 256
	defaultShutdownDrainTimeout = 10 * time.Second
)

// Bridge is the optional outbound NATS bridge. It implements the
// connector/mqtt/embed.Bridge interface (Forward/ForwardPresence).
type Bridge struct {
	cfg        Config
	superUsers []config.UserPassword

	appConn *nats.Conn
	srv     *NatsServer
	js      nats.JetStreamContext

	core             publisher
	reliable         publisher
	coreQueue        *memQueue
	queue            *memQueue
	coreWorkerCancel context.CancelFunc
	coreWorkerDone   chan struct{}
	worker           *queueWorker

	workerCancel context.CancelFunc
	workerDone   chan struct{}
	drainTimeout time.Duration
	stopping     atomic.Bool
	lastDropWarn atomic.Int64

	sent     atomic.Uint64
	retried  atomic.Uint64
	inflight atomic.Int64
	dropMu   sync.Mutex
	dropped  map[string]uint64
}

func New(cfg Config, superUsers []config.UserPassword) (*Bridge, error) {
	if cfg.Queue.MaxMessages == 0 {
		cfg.Queue.MaxMessages = defaultQueueMaxMessages
	}
	if cfg.Queue.MaxBytes == 0 {
		cfg.Queue.MaxBytes = defaultQueueMaxBytes
	}
	if cfg.Queue.MaxInflight <= 0 {
		cfg.Queue.MaxInflight = defaultQueueMaxInflight
	}
	b := &Bridge{cfg: cfg, superUsers: superUsers, dropped: map[string]uint64{}}
	depthFn := func(int) { b.updateQueuedMetric() }
	b.coreQueue = newMemQueue(cfg.Queue.MaxMessages, cfg.Queue.MaxBytes,
		func(reason, topic string) { b.drop(reason, topic, nil) },
		depthFn)
	if cfg.JetStream.Enabled {
		b.queue = newMemQueue(cfg.Queue.MaxMessages, cfg.Queue.MaxBytes,
			func(reason, topic string) { b.drop(reason, topic, nil) },
			depthFn)
	}
	return b, nil
}

func (b *Bridge) updateQueuedMetric() {
	var depth int
	if b.queue != nil {
		depth += b.queue.len()
	}
	if b.coreQueue != nil {
		depth += b.coreQueue.len()
	}
	metrics.BridgeQueued.WithLabelValues(bridgeName).Set(float64(depth))
}

func (b *Bridge) Enabled() bool { return b.cfg.Enabled }

func (b *Bridge) Start(ctx context.Context) error {
	if !b.Enabled() {
		return nil
	}

	switch b.cfg.Mode {
	case "", "embedded":
		authn := NewNatsAuthenticator(b.superUsers, b.cfg.AppClient, b.cfg.SystemClient)
		srv, err := StartNatsServer(b.cfg.Server, b.cfg.JetStream, authn)
		if err != nil {
			return err
		}
		appAcc, err := srv.Server().LookupAccount(AppAccountName)
		if err != nil {
			srv.Shutdown()
			return fmt.Errorf("lookup APP account: %w", err)
		}
		sysAcc, err := srv.Server().LookupAccount(SysAccountName)
		if err != nil {
			srv.Shutdown()
			return fmt.Errorf("lookup SYS account: %w", err)
		}
		authn.SetAccounts(appAcc, sysAcc)

		nc, err := nats.Connect(srv.ClientURL(),
			nats.UserInfo(b.cfg.AppClient.User, b.cfg.AppClient.Password),
			nats.Name("tio-nats-bridge"),
			nats.FlusherTimeout(5*time.Second))
		if err != nil {
			srv.Shutdown()
			return fmt.Errorf("connect embedded nats: %w", err)
		}
		b.appConn = nc
		b.srv = srv
		srv.logStartup()
	case "external":
		nc, err := nats.Connect(b.cfg.URL,
			nats.UserInfo(b.cfg.AppClient.User, b.cfg.AppClient.Password),
			nats.Name("tio-nats-bridge"),
			nats.FlusherTimeout(5*time.Second))
		if err != nil {
			return fmt.Errorf("connect external nats: %w", err)
		}
		b.appConn = nc
	default:
		return fmt.Errorf("unknown nats mode %q", b.cfg.Mode)
	}

	b.core = corePublisher{conn: b.appConn}
	if b.coreQueue == nil {
		b.coreQueue = newMemQueue(b.cfg.Queue.MaxMessages, b.cfg.Queue.MaxBytes,
			func(reason, topic string) { b.drop(reason, topic, nil) },
			func(int) { b.updateQueuedMetric() })
	}
	if int64(b.cfg.Queue.MaxBytes) < b.appConn.MaxPayload() {
		slog.Warn("nats bridge queue maxBytes is smaller than one max NATS message",
			"maxBytes", b.cfg.Queue.MaxBytes, "maxPayload", b.appConn.MaxPayload())
	}

	if b.cfg.JetStream.Enabled {
		maxInflight := b.effectiveMaxInflight()
		js, err := b.appConn.JetStream(nats.PublishAsyncMaxPending(max(maxInflight*2, 512)))
		if err != nil {
			b.cleanup()
			return fmt.Errorf("jetstream context: %w", err)
		}
		b.js = js
		if err := b.ensureStream(); err != nil {
			b.cleanup()
			return err
		}
		b.reliable = jetStreamPublisher{js: js}
		b.startWorker(b.reliable)
	} else {
		slog.Warn("nats bridge JetStream disabled: QoS >= 1 uplinks use core publish (at-most-once); set nats.jetStream.enabled for reliable delivery")
	}
	b.startCoreWorker(b.core)

	return nil
}

func (b *Bridge) startCoreWorker(p publisher) {
	b.coreWorkerDone = make(chan struct{})
	wctx, cancel := context.WithCancel(context.Background())
	b.coreWorkerCancel = cancel
	w := newQueueWorker(b.coreQueue, p, b.drop)
	w.singleAttempt = true
	w.onSent = func() { b.sent.Add(1) }
	go func() {
		defer close(b.coreWorkerDone)
		w.run(wctx)
	}()
}

func (b *Bridge) effectiveMaxInflight() int {
	if b.cfg.Queue.MaxInflight > 0 {
		return b.cfg.Queue.MaxInflight
	}
	return defaultQueueMaxInflight
}

func (b *Bridge) shutdownDrainTimeout() time.Duration {
	if b.drainTimeout > 0 {
		return b.drainTimeout
	}
	return defaultShutdownDrainTimeout
}

func (b *Bridge) startWorker(p publisher) {
	b.workerDone = make(chan struct{})
	wctx, cancel := context.WithCancel(context.Background())
	b.workerCancel = cancel
	b.worker = newQueueWorker(b.queue, p, b.drop)
	b.worker.maxInflight = b.effectiveMaxInflight()
	b.worker.onSent = func() { b.sent.Add(1) }
	b.worker.onRetry = func() { b.retried.Add(1) }
	b.worker.onInflightDelta = func(delta int64) { b.inflight.Add(delta) }
	go func() {
		defer close(b.workerDone)
		b.worker.run(wctx)
	}()
}

func (b *Bridge) cleanup() {
	if b.appConn != nil {
		b.appConn.Close()
		b.appConn = nil
	}
	if b.srv != nil {
		b.srv.Shutdown()
		b.srv = nil
	}
}

func (b *Bridge) ensureStream() error {
	cfg := b.cfg.JetStream
	if cfg.MaxBytes == 0 && cfg.MaxAgeSeconds == 0 && cfg.MaxMsgs == 0 {
		slog.Warn("nats JetStream stream has no retention limit (maxBytes/maxAgeSeconds/maxMsgs all 0); configure limits in production to avoid filling maxStore",
			"stream", streamName)
	}
	sc := &nats.StreamConfig{
		Name:     streamName,
		Subjects: []string{"$iothub.>", "tio.>"},
		MaxMsgs:  cfg.MaxMsgs,
		MaxBytes: cfg.MaxBytes,
	}
	if cfg.Replicas > 0 {
		sc.Replicas = cfg.Replicas
	}
	if cfg.MaxAgeSeconds > 0 {
		sc.MaxAge = time.Duration(cfg.MaxAgeSeconds) * time.Second
	}

	_, err := b.js.AddStream(sc)
	if err == nil {
		return nil
	}
	if !errors.Is(err, nats.ErrStreamNameAlreadyInUse) {
		return fmt.Errorf("add stream %s: %w", streamName, err)
	}
	if _, err := b.js.UpdateStream(sc); err != nil {
		return fmt.Errorf("update stream %s: %w", streamName, err)
	}
	return nil
}

// Shutdown drains the workers for up to shutdownDrainTimeout (10s by default),
// then closes the connections. The fields stay non-nil so a concurrent Forward
// still sees a closed conn.
func (b *Bridge) Shutdown() error {
	b.stopping.Store(true)

	if b.coreQueue != nil {
		b.coreQueue.close()
	}
	if b.worker != nil && b.queue != nil {
		b.queue.close()
	}

	drainCtx, drainCancel := context.WithTimeout(context.Background(), b.shutdownDrainTimeout())
	defer drainCancel()
	waitWorker(drainCtx, b.coreWorkerDone, b.coreWorkerCancel)
	waitWorker(drainCtx, b.workerDone, b.workerCancel)

	if b.coreQueue != nil {
		b.coreQueue.discard("stopped")
	}
	if b.worker != nil && b.queue != nil {
		b.queue.discard("stopped")
	}

	if b.appConn != nil {
		b.appConn.Close()
	}
	if b.srv != nil {
		b.srv.Shutdown()
	}
	return nil
}

func waitWorker(drainCtx context.Context, done <-chan struct{}, cancel context.CancelFunc) {
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-drainCtx.Done():
		if cancel != nil {
			cancel()
		}
		select {
		case <-done:
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (b *Bridge) Server() *NatsServer { return b.srv }

func (b *Bridge) ClientURL() string {
	if b.srv != nil {
		return b.srv.ClientURL()
	}
	return ""
}

func (b *Bridge) AppConn() *nats.Conn { return b.appConn }

func (b *Bridge) JetStream() nats.JetStreamContext { return b.js }
