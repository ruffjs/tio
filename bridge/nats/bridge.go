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
	MaxAgeSeconds int64
}

// QueueOptions bounds the in-memory reliable-egress queue.
type QueueOptions struct {
	MaxMessages int
	MaxBytes    int64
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
	streamName              = "TIO_MQTT"
	defaultQueueMaxMessages = 8192
	defaultQueueMaxBytes    = 16 << 20
	shutdownDrainTimeout    = 3 * time.Second
)

// Bridge is the optional outbound NATS bridge. It implements the
// connector/mqtt/embed.Bridge interface (Forward/ForwardPresence).
type Bridge struct {
	cfg        Config
	superUsers []config.UserPassword

	appConn *nats.Conn
	srv     *NatsServer
	js      nats.JetStreamContext

	core     publisher
	reliable publisher
	queue    *memQueue
	worker   *queueWorker

	workerCancel context.CancelFunc
	workerDone   chan struct{}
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
	b := &Bridge{cfg: cfg, superUsers: superUsers, dropped: map[string]uint64{}}
	b.queue = newMemQueue(cfg.Queue.MaxMessages, cfg.Queue.MaxBytes,
		func(reason, topic string) { b.drop(reason, topic, nil) },
		func(depth int) { metrics.BridgeQueued.WithLabelValues(bridgeName).Set(float64(depth)) })
	return b, nil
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
	if int64(b.cfg.Queue.MaxBytes) < b.appConn.MaxPayload() {
		slog.Warn("nats bridge queue maxBytes is smaller than one max NATS message",
			"maxBytes", b.cfg.Queue.MaxBytes, "maxPayload", b.appConn.MaxPayload())
	}

	if b.cfg.JetStream.Enabled {
		js, err := b.appConn.JetStream()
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

	return nil
}

func (b *Bridge) startWorker(p publisher) {
	b.workerDone = make(chan struct{})
	wctx, cancel := context.WithCancel(context.Background())
	b.workerCancel = cancel
	b.worker = newQueueWorker(b.queue, p, b.drop)
	b.worker.onSent = func() { b.sent.Add(1) }
	b.worker.onRetry = func() { b.retried.Add(1) }
	b.worker.onInflight = func(v int64) { b.inflight.Store(v) }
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
	sc := &nats.StreamConfig{
		Name:     streamName,
		Subjects: []string{"$iothub.>", "tio.>"},
		MaxMsgs:  cfg.MaxMsgs,
		MaxBytes: cfg.MaxBytes,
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

// Shutdown drains the worker for up to 3s, then closes the connections. The
// fields stay non-nil so a concurrent Forward still sees a closed conn.
func (b *Bridge) Shutdown() error {
	b.stopping.Store(true)

	if b.worker != nil {
		b.queue.close()
		select {
		case <-b.workerDone:
		case <-time.After(shutdownDrainTimeout):
			if b.workerCancel != nil {
				b.workerCancel()
			}
			select {
			case <-b.workerDone:
			case <-time.After(100 * time.Millisecond):
			}
		}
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

func (b *Bridge) Server() *NatsServer { return b.srv }

func (b *Bridge) ClientURL() string {
	if b.srv != nil {
		return b.srv.ClientURL()
	}
	return ""
}

func (b *Bridge) AppConn() *nats.Conn { return b.appConn }

func (b *Bridge) JetStream() nats.JetStreamContext { return b.js }
