package nats

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ruff.io/tio/config"
	"ruff.io/tio/connector"
	"ruff.io/tio/pkg/codec"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"
)

const (
	clusterRoutesTimeout  = 30 * time.Second
	jetStreamReadyTimeout = 30 * time.Second
	startupRetryTimeout   = 15 * time.Second
	startupRetryInterval  = 500 * time.Millisecond
	clusterPollInterval   = 200 * time.Millisecond
)

type Connector struct {
	cfg         config.NatsConfig
	natsSvr     *NatsServer
	auth        *NatsAuthenticator
	authCallout *authCalloutService
	mqttPub     *mqttPublisher
	mqttPubPtr  atomic.Pointer[mqttPublisher]
	instanceID  string

	natsConn         *nats.Conn
	sysConn          *nats.Conn
	sysConnectSub    *nats.Subscription
	sysDisconnectSub *nats.Subscription
	js               nats.JetStreamContext
	kv               nats.KeyValue

	presenceHandler   connector.PresenceHandler
	presenceMu        sync.RWMutex
	thingShardMu      [presenceEventShards]sync.Mutex
	presenceReconnect chan struct{}
	pendingMu         sync.Mutex
	pendingPresence   map[string]pendingPresenceEntry
	pendingGen        atomic.Uint64

	localConnShards  [presenceEventShards]localConnShard
	localConnsSynced atomic.Bool

	presenceReconcileWg sync.WaitGroup
	presenceEventChs    [presenceEventShards]chan presenceEventJob
	presenceEventWg     sync.WaitGroup
	presenceEventDrops  atomic.Int64
	presencePubChs      [presenceMqttShards]chan presencePublishJob
	presencePubWg       sync.WaitGroup
	presenceMqttDropped atomic.Int64

	deviceCodec      codec.Codec
	protocolMode     string
	presenceRetained bool

	ctx    context.Context
	cancel context.CancelFunc

	configured bool
	started    bool
	mu         sync.Mutex
}

// Option configures optional Connector behavior.
type Option func(*Connector)

// WithPresenceRetained enables publishing deprecated retained presence snapshots
// to $iothub/things/{thingId}/presence for legacy MQTT subscribers.
func WithPresenceRetained(enabled bool) Option {
	return func(c *Connector) {
		c.presenceRetained = enabled
	}
}

func NewConnector(cfg config.NatsConfig, deviceCodec codec.Codec, protocolMode string, opts ...Option) (*Connector, error) {
	if deviceCodec == nil {
		return nil, errors.New("device codec is required")
	}
	if protocolMode != "legacy" && protocolMode != "simple" && protocolMode != "dual" {
		return nil, fmt.Errorf("invalid protocol mode: %q", protocolMode)
	}
	c := &Connector{
		cfg:               cfg,
		deviceCodec:       deviceCodec,
		protocolMode:      protocolMode,
		presenceReconnect: make(chan struct{}, 1),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	return c, nil
}

func (c *Connector) ConfigureAuth(authzFn connector.AuthzFn, bg connector.BindingGetter) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.configured {
		return errors.New("connector already configured")
	}

	c.auth = NewNatsAuthenticator(
		authzFn,
		bg,
		c.cfg.SuperUsers,
		c.cfg.AppClient,
		c.cfg.SystemClient,
		c.cfg.MqttPublisher,
		c.protocolMode,
	)
	c.configured = true
	return nil
}

func (c *Connector) Start(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.configured {
		return errors.New("connector not configured: call ConfigureAuth first")
	}
	if c.started {
		return errors.New("connector already started")
	}
	if c.cfg.IsExternal() {
		return c.startExternal(ctx)
	}
	if c.natsSvr != nil {
		return errors.New("server already started: use StartClients to continue")
	}

	appAcc, err := c.startServer()
	if err != nil {
		c.cleanupLocked()
		return err
	}
	sysAcc, err := c.natsSvr.Server().LookupAccount(SysAccountName)
	if err != nil {
		c.cleanupLocked()
		return fmt.Errorf("lookup system account %q: %w", SysAccountName, err)
	}
	if c.natsSvr.Server().SystemAccount() != sysAcc {
		c.cleanupLocked()
		return fmt.Errorf("account %q is not the system account", SysAccountName)
	}
	c.auth.SetAccounts(appAcc, sysAcc)

	if err := c.waitForClusterReady(ctx); err != nil {
		c.cleanupLocked()
		return fmt.Errorf("wait for cluster ready: %w", err)
	}

	if err := c.startServerAndClients(ctx); err != nil {
		return err
	}

	c.started = true
	c.natsSvr.logStartup()
	return nil
}

// waitForClusterReady waits for configured peers and the JetStream meta
// leader. Timeouts log a warning and continue, so surviving nodes can start
// with JetStream quorum even when a configured peer is down.
func (c *Connector) waitForClusterReady(ctx context.Context) error {
	if len(c.cfg.Server.Routes) == 0 {
		return nil
	}
	srv := c.natsSvr.Server()
	seen := make(map[string]struct{}, len(c.cfg.Server.Routes))
	for _, r := range c.cfg.Server.Routes {
		seen[r] = struct{}{}
	}
	want := len(seen)
	ok, err := waitReady(ctx, clusterRoutesTimeout, func() bool {
		return countConnectedRoutePeers(srv) >= want
	})
	if err != nil {
		return err
	}
	if !ok {
		slog.Warn("NATS cluster routes not formed before timeout, continuing",
			"peers", countConnectedRoutePeers(srv), "routes", srv.NumRoutes(), "want", want)
	}
	ok, err = waitReady(ctx, jetStreamReadyTimeout, func() bool {
		return jetStreamClusterReady(srv)
	})
	if err != nil {
		return err
	}
	if !ok {
		slog.Warn("JetStream meta leader not current before timeout, continuing")
	}
	return nil
}

// jetStreamClusterReady verifies both that the local meta Raft node is
// current and that a JetStream meta cluster leader is known. Checking Jsz
// avoids a false positive during early startup when nats-server's
// JetStreamIsCurrent returns true while js.cluster is still nil.
func jetStreamClusterReady(srv *server.Server) bool {
	if !srv.JetStreamIsCurrent() {
		return false
	}
	jsz, err := srv.Jsz(nil)
	return err == nil && jsz != nil && jsz.Meta != nil && jsz.Meta.Leader != ""
}

func retryStartup(ctx context.Context, timeout, interval time.Duration, op func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	lastErr := op()
	if lastErr == nil {
		return nil
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return lastErr
		case <-ticker.C:
			if err := op(); err == nil {
				return nil
			} else {
				lastErr = err
			}
		}
	}
}

// countConnectedRoutePeers counts unique remote servers connected via routes.
// NATS route pooling opens multiple TCP connections per peer (4 by default), so
// srv.NumRoutes() cannot be compared directly against the peer count.
func countConnectedRoutePeers(srv *server.Server) int {
	rz, err := srv.Routez(nil)
	if err != nil || rz == nil {
		return 0
	}
	peers := make(map[string]struct{}, len(rz.Routes))
	for _, r := range rz.Routes {
		id := r.RemoteID
		if id == "" {
			id = r.RemoteName
		}
		if id != "" {
			peers[id] = struct{}{}
		}
	}
	return len(peers)
}

func waitReady(ctx context.Context, timeout time.Duration, ready func() bool) (bool, error) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(clusterPollInterval)
	defer ticker.Stop()
	for {
		if ready() {
			return true, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-deadline.C:
			return ready(), nil
		case <-ticker.C:
		}
	}
}

// StartServerOnly starts the embedded NATS server and configures the
// authenticator, but does not connect internal clients or start
// presence/control. This is intended for cluster testing where all
// servers must be running before MQTT clients can connect.
// StartClients must be called afterwards to complete startup.
func (c *Connector) StartServerOnly() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.configured {
		return errors.New("connector not configured: call ConfigureAuth first")
	}
	if c.started || c.natsSvr != nil {
		return errors.New("connector already started")
	}

	appAcc, err := c.startServer()
	if err != nil {
		c.cleanupLocked()
		return err
	}
	sysAcc, err := c.natsSvr.Server().LookupAccount(SysAccountName)
	if err != nil {
		c.cleanupLocked()
		return fmt.Errorf("lookup system account %q: %w", SysAccountName, err)
	}
	if c.natsSvr.Server().SystemAccount() != sysAcc {
		c.cleanupLocked()
		return fmt.Errorf("account %q is not the system account", SysAccountName)
	}
	c.auth.SetAccounts(appAcc, sysAcc)
	return nil
}

// StartClients connects internal NATS/MQTT clients and starts presence
// and control subsystems. Must be called after StartServerOnly.
func (c *Connector) StartClients(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.configured {
		return errors.New("connector not configured: call ConfigureAuth first")
	}
	if c.started {
		return errors.New("connector already started")
	}
	if c.natsSvr == nil {
		return errors.New("server not started: call StartServerOnly first")
	}

	if err := c.startServerAndClients(ctx); err != nil {
		return err
	}

	c.started = true
	c.natsSvr.logStartup()
	return nil
}

// startServerAndClients connects clients, starts MQTT publisher, and
// initializes presence/control. The server must already be started.
func (c *Connector) startServerAndClients(ctx context.Context) error {
	if err := c.connectClients(ctx); err != nil {
		c.cleanupLocked()
		return err
	}

	if err := c.startMqttPublisher(ctx); err != nil {
		c.cleanupLocked()
		return err
	}

	c.ctx, c.cancel = context.WithCancel(ctx)

	if err := c.initPresence(); err != nil {
		c.cleanupLocked()
		return err
	}

	if err := c.initControl(); err != nil {
		c.cleanupLocked()
		return err
	}
	c.compensatePresence(false)
	return nil
}

func (c *Connector) startExternal(ctx context.Context) error {
	hostname, _ := os.Hostname()
	c.instanceID = cmp.Or(c.cfg.External.InstanceID, hostname, "tio-external")

	if err := c.connectExternalClients(); err != nil {
		c.cleanupLocked()
		return err
	}

	if err := retryStartup(ctx, startupRetryTimeout, startupRetryInterval, func() error {
		_, err := c.js.AccountInfo()
		if err != nil && ctx.Err() == nil {
			slog.Warn("waiting for external JetStream readiness", "error", err)
		}
		return err
	}); err != nil {
		c.cleanupLocked()
		return fmt.Errorf("wait for external JetStream ready: %w", err)
	}

	issuerKP, err := loadNKeySeed(c.cfg.External.AuthIssuerSeed, c.cfg.External.AuthIssuerSeedFile, 'A')
	if err != nil {
		c.cleanupLocked()
		return fmt.Errorf("load auth callout issuer seed: %w", err)
	}
	var xkp nkeys.KeyPair
	if c.cfg.External.AuthXKeySeed != "" || c.cfg.External.AuthXKeySeedFile != "" {
		xkp, err = loadNKeySeed(c.cfg.External.AuthXKeySeed, c.cfg.External.AuthXKeySeedFile, 'X')
		if err != nil {
			c.cleanupLocked()
			return fmt.Errorf("load auth callout xkey seed: %w", err)
		}
	}

	callout, err := startAuthCallout(ctx, c.cfg.External.URLs, c.cfg.AuthClient, issuerKP, xkp, c.auth, c.cfg.External.AuthConcurrency)
	if err != nil {
		c.cleanupLocked()
		return fmt.Errorf("start auth callout service: %w", err)
	}
	c.authCallout = callout

	if err := c.startExternalMqttPublisher(ctx); err != nil {
		c.cleanupLocked()
		return err
	}

	c.ctx, c.cancel = context.WithCancel(ctx)
	if err := c.initPresence(); err != nil {
		c.cleanupLocked()
		return err
	}

	c.started = true
	slog.Info("External NATS connector ready",
		"instanceId", c.instanceID,
		"urls", c.cfg.External.URLs,
		"mqttUrl", c.cfg.External.MqttURL,
		"presenceReplicas", c.presenceReplicas(),
	)
	return nil
}

func (c *Connector) connectExternalClients() error {
	urls := strings.Join(c.cfg.External.URLs, ",")

	appOpts := []nats.Option{
		nats.Name("tio-app-" + c.instanceID),
		nats.UserInfo(c.cfg.AppClient.User, c.cfg.AppClient.Password),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(500 * time.Millisecond),
		nats.Timeout(5 * time.Second),
	}
	if tlsOpt, err := natsClientTLSOptions(c.cfg.AppClient.TLS); err != nil {
		return fmt.Errorf("build app client TLS: %w", err)
	} else if tlsOpt != nil {
		appOpts = append(appOpts, tlsOpt)
	}
	appConn, err := nats.Connect(urls, appOpts...)
	if err != nil {
		return fmt.Errorf("connect external app client: %w", err)
	}
	c.natsConn = appConn

	sysOpts := []nats.Option{
		nats.Name("tio-sys-" + c.instanceID),
		nats.UserInfo(c.cfg.SystemClient.User, c.cfg.SystemClient.Password),
		nats.MaxReconnects(-1),
		nats.ReconnectWait(500 * time.Millisecond),
		nats.Timeout(5 * time.Second),
		nats.ReconnectHandler(func(nc *nats.Conn) {
			if err := nc.FlushTimeout(2 * time.Second); err != nil {
				slog.Error("restore presence subscriptions", "error", err)
				return
			}
			select {
			case c.presenceReconnect <- struct{}{}:
			default:
			}
		}),
	}
	if tlsOpt, err := natsClientTLSOptions(c.cfg.SystemClient.TLS); err != nil {
		appConn.Close()
		return fmt.Errorf("build sys client TLS: %w", err)
	} else if tlsOpt != nil {
		sysOpts = append(sysOpts, tlsOpt)
	}
	sysConn, err := nats.Connect(urls, sysOpts...)
	if err != nil {
		appConn.Close()
		return fmt.Errorf("connect external sys client: %w", err)
	}
	c.sysConn = sysConn

	js, err := appConn.JetStream()
	if err != nil {
		sysConn.Close()
		appConn.Close()
		return fmt.Errorf("get external jetstream context: %w", err)
	}
	c.js = js
	return nil
}

func (c *Connector) startExternalMqttPublisher(ctx context.Context) error {
	var pubTLS *tls.Config
	tlsCfg := c.cfg.MqttPublisher.TLS
	if tlsCfg.CAFile != "" || tlsCfg.CertFile != "" || tlsCfg.KeyFile != "" || tlsCfg.ServerName != "" {
		tc := &tls.Config{
			MinVersion: tls.VersionTLS12,
			ServerName: tlsCfg.ServerName,
		}
		if tlsCfg.CAFile != "" {
			caPEM, err := os.ReadFile(tlsCfg.CAFile)
			if err != nil {
				return fmt.Errorf("read MQTT publisher CA file %q: %w", tlsCfg.CAFile, err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(caPEM) {
				return fmt.Errorf("invalid MQTT publisher CA PEM in %q", tlsCfg.CAFile)
			}
			tc.RootCAs = pool
		}
		if tlsCfg.CertFile != "" || tlsCfg.KeyFile != "" {
			cert, err := tls.LoadX509KeyPair(tlsCfg.CertFile, tlsCfg.KeyFile)
			if err != nil {
				return fmt.Errorf("load MQTT publisher client cert: %w", err)
			}
			tc.Certificates = []tls.Certificate{cert}
		}
		pubTLS = tc
	} else if strings.HasPrefix(c.cfg.External.MqttURL, "ssl://") || strings.HasPrefix(c.cfg.External.MqttURL, "tls://") || strings.HasPrefix(c.cfg.External.MqttURL, "tcps://") {
		pubTLS = &tls.Config{MinVersion: tls.VersionTLS12}
	}

	pub := newMqttPublisherURL(
		c.instanceID,
		c.cfg.External.MqttURL,
		c.cfg.MqttPublisher.User,
		c.cfg.MqttPublisher.Password,
		pubTLS,
	)
	if err := retryStartup(ctx, startupRetryTimeout, startupRetryInterval, func() error {
		err := pub.Connect(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Warn("external MQTT publisher connect failed, retrying", "error", err)
		}
		return err
	}); err != nil {
		return fmt.Errorf("connect external mqtt publisher: %w", err)
	}
	c.mqttPub = pub
	c.mqttPubPtr.Store(pub)
	return nil
}

func (c *Connector) startServer() (*server.Account, error) {
	svr, err := StartNatsServer(c.cfg.Server, c.auth)
	if err != nil {
		return nil, fmt.Errorf("start nats server: %w", err)
	}
	c.natsSvr = svr
	appAcc, err := svr.Server().LookupAccount(AppAccountName)
	if err != nil {
		return nil, fmt.Errorf("lookup APP account: %w", err)
	}
	return appAcc, nil
}

func (c *Connector) connectClients(ctx context.Context) error {
	appConn, err := nats.Connect(
		c.natsSvr.ClientURL(),
		nats.UserInfo(c.cfg.AppClient.User, c.cfg.AppClient.Password),
		nats.Name("tio-app-internal"),
	)
	if err != nil {
		return fmt.Errorf("connect app client: %w", err)
	}
	c.natsConn = appConn

	sysConn, err := nats.Connect(
		c.natsSvr.ClientURL(),
		nats.UserInfo(c.cfg.SystemClient.User, c.cfg.SystemClient.Password),
		nats.Name("tio-sys-internal"),
		nats.ReconnectHandler(func(nc *nats.Conn) {
			if err := nc.FlushTimeout(2 * time.Second); err != nil {
				slog.Error("restore presence subscriptions", "error", err)
				return
			}
			select {
			case c.presenceReconnect <- struct{}{}:
			default:
			}
		}),
	)
	if err != nil {
		appConn.Close()
		return fmt.Errorf("connect sys client: %w", err)
	}
	c.sysConn = sysConn

	js, err := appConn.JetStream()
	if err != nil {
		sysConn.Close()
		appConn.Close()
		return fmt.Errorf("get jetstream context: %w", err)
	}
	c.js = js
	return nil
}

func (c *Connector) startMqttPublisher(ctx context.Context) error {
	v, err := c.natsSvr.Server().Varz(nil)
	if err != nil {
		return fmt.Errorf("get server varz: %w", err)
	}
	mqttPort := v.MQTT.Port
	if mqttPort <= 0 {
		return fmt.Errorf("MQTT gateway port not available")
	}

	var pubTLS *tls.Config
	if !tlsConfigEmpty(c.cfg.Server.MqttTLS) {
		tlsCfg, err := buildMqttPublisherTLSConfig(c.cfg.Server.MqttTLS)
		if err != nil {
			return fmt.Errorf("build MQTT publisher TLS config: %w", err)
		}
		pubTLS = tlsCfg
	}

	pub := newMqttPublisher(
		c.cfg.Server.ServerName,
		mqttPort,
		c.cfg.MqttPublisher.User,
		c.cfg.MqttPublisher.Password,
		pubTLS,
	)
	if err := retryStartup(ctx, startupRetryTimeout, startupRetryInterval, func() error {
		err := pub.Connect(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Warn("MQTT publisher connect failed, retrying", "error", err)
		}
		return err
	}); err != nil {
		return fmt.Errorf("connect mqtt publisher: %w", err)
	}
	c.mqttPub = pub
	c.mqttPubPtr.Store(pub)
	return nil
}

func (c *Connector) Shutdown() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cleanupLocked()
}

func (c *Connector) cleanupLocked() error {
	var firstErr error
	if c.sysConnectSub != nil {
		_ = c.sysConnectSub.Unsubscribe()
		c.sysConnectSub = nil
	}
	if c.sysDisconnectSub != nil {
		_ = c.sysDisconnectSub.Unsubscribe()
		c.sysDisconnectSub = nil
	}
	if c.cancel != nil {
		c.cancel()
		c.cancel = nil
	}
	if c.authCallout != nil {
		c.authCallout.Close()
		c.authCallout = nil
	}
	if c.mqttPub != nil {
		c.mqttPub.Disconnect()
		c.mqttPubPtr.Store(nil)
	}
	c.presenceReconcileWg.Wait()
	c.presenceEventWg.Wait()
	c.presencePubWg.Wait()

	// Drain client connections before nilling natsSvr/kv so any in-flight
	// control callback finishes safely while the server reference is valid,
	// and without holding presenceMu to avoid Drain deadlocks.
	if c.natsConn != nil {
		if err := c.natsConn.Drain(); err != nil && firstErr == nil {
			firstErr = err
		}
		c.natsConn.Close()
	}
	if c.sysConn != nil {
		if err := c.sysConn.Drain(); err != nil && firstErr == nil {
			firstErr = err
		}
		c.sysConn.Close()
	}

	c.presenceMu.Lock()
	c.pendingMu.Lock()
	c.pendingPresence = nil
	c.pendingMu.Unlock()
	for i := range c.localConnShards {
		c.localConnShards[i].mu.Lock()
		c.localConnShards[i].conns = nil
		c.localConnShards[i].mu.Unlock()
	}
	c.localConnsSynced.Store(false)
	for i := range c.presenceEventChs {
		c.presenceEventChs[i] = nil
	}
	for i := range c.presencePubChs {
		c.presencePubChs[i] = nil
	}
	c.mqttPub = nil
	c.natsConn = nil
	c.sysConn = nil
	natsSvr := c.natsSvr
	c.natsSvr = nil
	c.kv = nil
	c.js = nil
	c.presenceMu.Unlock()

	if natsSvr != nil {
		natsSvr.Shutdown()
	}
	c.started = false
	return firstErr
}

func (c *Connector) Publish(topic string, payload []byte) error {
	subject, err := MqttPublishTopicToNatsSubject(topic)
	if err != nil {
		return err
	}
	c.presenceMu.RLock()
	nc := c.natsConn
	c.presenceMu.RUnlock()
	if nc == nil {
		return errors.New("nats connection not started")
	}
	return nc.Publish(subject, payload)
}

func (c *Connector) PublishReliable(topic string, payload []byte) error {
	return c.publishMqtt(topic, 1, false, payload)
}

func (c *Connector) PublishReliableTimed(topic string, payload []byte, timing *connector.MethodTiming) error {
	return c.mqttPubPtr.Load().publish(topic, 1, false, payload, timing)
}

func (c *Connector) PublishRetained(topic string, payload []byte) error {
	return c.publishMqtt(topic, 1, true, payload)
}

func (c *Connector) publishMqtt(topic string, qos byte, retained bool, payload []byte) error {
	return publishWith(c.mqttPubPtr.Load(), topic, qos, retained, payload)
}

// publishMqttLocked is for callers that already hold mu or presenceMu. It does
// not take mu, so presence code holding presenceMu cannot deadlock against a
// caller holding mu and waiting for presenceMu (Shutdown, tests).
func (c *Connector) publishMqttLocked(topic string, qos byte, retained bool, payload []byte) error {
	return publishWith(c.mqttPub, topic, qos, retained, payload)
}

func publishWith(pub *mqttPublisher, topic string, qos byte, retained bool, payload []byte) error {
	return pub.Publish(topic, qos, retained, payload)
}

func (c *Connector) isExternal() bool {
	return c.cfg.IsExternal()
}

func (c *Connector) IsCluster() bool {
	if c.isExternal() {
		return len(c.cfg.External.URLs) > 1 || c.cfg.External.PresenceReplicas > 1
	}
	return len(c.cfg.Server.Routes) > 0 || c.cfg.Server.ClusterPort != 0
}

// IsExternal reports whether the connector is connected to an external standalone NATS cluster.
func (c *Connector) IsExternal() bool {
	return c.isExternal()
}

// MonitorServer returns the broker.Server backend for either embedded or external mode.
func (c *Connector) MonitorServer() interface {
	Varz(opts *server.VarzOptions) (*server.Varz, error)
	Connz(opts *server.ConnzOptions) (*server.Connz, error)
} {
	if c.isExternal() {
		return &externalMonitorBackend{connector: c}
	}
	if c.natsSvr == nil {
		return nil
	}
	return c.natsSvr.Server()
}

// ClusterVarz gathers Varz snapshots from all reachable cluster nodes via the
// NATS $SYS account. Local server Varz is always included as the fallback/seed.
func (c *Connector) ClusterVarz(ctx context.Context) ([]*server.Varz, error) {
	c.presenceMu.RLock()
	srv, sys := c.natsSvr, c.sysConn
	c.presenceMu.RUnlock()
	if c.isExternal() {
		return sysPingVarz(ctx, sys)
	}
	if srv == nil {
		return nil, server.ErrServerNotRunning
	}

	local, err := srv.Server().Varz(nil)
	if err != nil {
		return nil, err
	}
	if sys == nil || !sys.IsConnected() || c.isSingleNode() {
		return []*server.Varz{local}, nil
	}
	peers := countConnectedRoutePeers(srv.Server())
	if peers == 0 {
		return []*server.Varz{local}, nil
	}

	results := map[string]*server.Varz{
		local.ID: local,
	}
	inbox := nats.NewInbox()
	sub, err := sys.SubscribeSync(inbox)
	if err != nil {
		return []*server.Varz{local}, nil
	}
	defer func() { _ = sub.Unsubscribe() }()

	if err := sys.PublishRequest("$SYS.REQ.SERVER.PING.VARZ", inbox, []byte("{}")); err != nil {
		return []*server.Varz{local}, nil
	}
	_ = sys.FlushTimeout(200 * time.Millisecond)

	reqCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()

	expected := 1 + peers
	for len(results) < expected {
		msg, err := sub.NextMsgWithContext(reqCtx)
		if err != nil {
			break
		}
		var env sysVarzFullEnvelope
		if err := json.Unmarshal(msg.Data, &env); err != nil {
			continue
		}
		id := env.Data.ID
		if id == "" {
			id = env.Server.ID
		}
		if id == "" || id == local.ID {
			continue
		}
		name := env.Data.Name
		if name == "" {
			name = env.Server.Name
		}
		results[id] = &server.Varz{
			ID:             id,
			Name:           name,
			Version:        env.Data.Version,
			Connections:    env.Data.Connections,
			Subscriptions:  env.Data.Subscriptions,
			Mem:            env.Data.Mem,
			CPU:            env.Data.CPU,
			Cores:          env.Data.Cores,
			Uptime:         env.Data.Uptime,
			SlowConsumers:  env.Data.SlowConsumers,
			JetStream:      server.JetStreamVarz{Stats: env.Data.JetStream.Stats},
			InClientMsgs:   env.Data.InClientMsgs,
			OutClientMsgs:  env.Data.OutClientMsgs,
			InClientBytes:  env.Data.InClientBytes,
			OutClientBytes: env.Data.OutClientBytes,
		}
	}

	out := make([]*server.Varz, 0, len(results))
	for _, v := range results {
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b *server.Varz) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out, nil
}

func (c *Connector) Server() *NatsServer              { return c.natsSvr }
func (c *Connector) AppConn() *nats.Conn              { return c.natsConn }
func (c *Connector) SysConn() *nats.Conn              { return c.sysConn }
func (c *Connector) JetStream() nats.JetStreamContext { return c.js }

func (c *Connector) OnLocalPresence(handler connector.PresenceHandler) {
	c.presenceMu.Lock()
	defer c.presenceMu.Unlock()
	c.presenceHandler = handler
}

var _ connector.Connector = (*Connector)(nil)
