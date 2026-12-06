package cluster

import (
	"cmp"
	"context"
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

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"ruff.io/tio/connector"
	"ruff.io/tio/connector/mqtt/embed"
)

const (
	defaultKickTimeout       = 2 * time.Second
	defaultMethodRespTTL     = 330 * time.Second
	defaultInitTimeout       = 20 * time.Second
	defaultHeartbeatInterval = 2 * time.Second
	defaultLeaseTTL          = 8 * time.Second
	defaultReconcileInterval = 1 * time.Second
	defaultReconcileWorkers  = 32
)

// ErrResourceConfigMismatch indicates an existing JetStream stream or KV bucket
// has incompatible configuration (such as a replicas mismatch). Startup fails
// immediately without retrying and preserves existing data.
var ErrResourceConfigMismatch = errors.New("cluster JetStream resource config mismatch")

// NATSProvider supplies the shared NATS connection and JetStream context
// (satisfied by *bridge/nats.Bridge).
type NATSProvider interface {
	AppConn() *nats.Conn
	JetStream() nats.JetStreamContext
}

// Options configures a cluster Connector.
type Options struct {
	NodeID            string
	PresenceReplicas  int
	KickTimeout       time.Duration
	MethodRespTTL     time.Duration
	BroadcastDownlink bool
	KVOpTimeout       time.Duration
	InitTimeout       time.Duration
	HeartbeatInterval time.Duration
	LeaseTTL          time.Duration
	ReconcileInterval time.Duration
	ReconcileWorkers  int
}

type downlinkEnvelope struct {
	Topic        string `json:"topic"`
	Payload      []byte `json:"payload"`
	Reliable     bool   `json:"reliable,omitzero"`
	OriginNodeID string `json:"originNodeId,omitempty"`
	MethodToken  string `json:"methodToken,omitempty"`
	TargetEpoch  int64  `json:"targetEpoch,omitzero"`
	TargetRev    uint64 `json:"targetRev,omitzero"`
}

type ctrlMessage struct {
	Action       string `json:"action"` // "takeover" | "kick"
	ThingID      string `json:"thingId"`
	ClientID     string `json:"clientId,omitempty"`
	OriginNode   string `json:"originNode"`
	Epoch        int64  `json:"epoch,omitzero"`
	Rev          uint64 `json:"rev,omitzero"`
	ClaimVersion uint64 `json:"claimVersion,omitzero"`
	CloseAll     bool   `json:"closeAll,omitzero"`
}

type ctrlReply struct {
	Found     bool   `json:"found"`
	ClosedRev uint64 `json:"closedRev,omitzero"`
	Error     string `json:"error,omitempty"`
}

type methodRespEnvelope struct {
	Topic   string `json:"topic"`
	Payload []byte `json:"payload"`
	ThingID string `json:"thingId"`
	Token   string `json:"token"`
}

type cacheInvalidateMsg struct {
	OriginNodeID   string `json:"originNodeId"`
	Scope          string `json:"scope"` // "shadow" | "thing" | "all"
	ThingID        string `json:"thingId,omitempty"`
	GatewayThingID string `json:"gatewayThingId,omitempty"`
}

type clusterMsg struct {
	topic   string
	payload []byte
}

func (m *clusterMsg) Topic() string   { return m.topic }
func (m *clusterMsg) Payload() []byte { return m.payload }

// CacheInvalidateHandler is invoked when another cluster node broadcasts a
// cache invalidation message.
type CacheInvalidateHandler func(scope, thingID, gatewayThingID string)

// GatewayLookup resolves an optional parent gateway thingId for a sub-device.
type GatewayLookup func(thingID string) string

// SyncPresenceWriter synchronously commits a batch of presence updates to the
// backing database guarded by (PresenceEpoch, PresenceRevision).
type SyncPresenceWriter func(ctx context.Context, cis []connector.ClientInfo) error

// Connector wraps a single-node *embed.Broker with NATS-backed cluster
// coordination (TIO_PRESENCE, TIO_RETAINED, TIO_NODES, TIO_LOCKS, Core NATS
// unicast downlink, takeover, kick, direct method response routing, and cache
// invalidation).
type Connector struct {
	local *embed.Broker
	nats  NATSProvider
	opt   Options

	nodeID     string
	instanceID string // stable per-process ID for retained origin dedup

	nc    *nats.Conn
	js    nats.JetStreamContext
	jsAPI jetstream.JetStream

	kvMu        sync.RWMutex
	presenceKV  nats.KeyValue
	presenceCAS func(context.Context, string, []byte, uint64) (uint64, error)
	retainedKV  nats.KeyValue
	nodesKV     jetstream.KeyValue
	locksKV     jetstream.KeyValue

	// Node lease & self-fencing state.
	leaseMu         sync.Mutex
	leaseGen        uint64
	leaseInstanceID string
	leaseRev        uint64
	leaseActive     bool
	leaseDeadline   time.Time
	leaseStartedAt  int64
	leaseCtx        context.Context
	leaseCancel     context.CancelFunc
	fencingDone     chan struct{}
	leaseWakeCh     chan struct{}

	// Reconciler leader election & scan state.
	reconcileMu       sync.Mutex
	leaderHeld        bool
	leaderRev         uint64
	leaderDeadline    time.Time
	leaderLeaseGen    uint64
	leaderCancel      context.CancelFunc
	reconcileFullScan atomic.Bool
	reconcileStopOnce sync.Once
	reconcileStopCh   chan struct{}
	reconcileWG       sync.WaitGroup

	// Synchronous DB writer for durable node-lost delivery.
	syncPresenceMu     sync.RWMutex
	syncPresenceWriter SyncPresenceWriter

	lastEpoch atomic.Int64

	// Per-thing local session & ownership state.
	things sync.Map // thingID -> *thingState

	// Local memory cache of TIO_PRESENCE (effective routes + raw active/pending entries).
	routeMu     sync.RWMutex
	routes      map[string]RouteEntry
	rawPresence map[string]RouteEntry

	// Local retained tracking: watcher is the sole serial applier to local comqtt.
	retainedMu           sync.Mutex
	retainedMeta         map[string]retainedLocalState
	retainedNotify       chan struct{}
	retainedApplyTimeout time.Duration
	localRetainedApplier func(topic string, payload []byte, indexOnly bool) error
	retainedWatcherGate  sync.Mutex
	retainedWatcherBlock chan struct{}

	// Direct method cross-node response routing.
	methodRouter *methodRouter

	// Cache invalidation handlers.
	cacheMu       sync.RWMutex
	cacheHandlers []CacheInvalidateHandler

	gatewayMu     sync.RWMutex
	gatewayLookup GatewayLookup

	subsMu sync.Mutex
	subs   []*nats.Subscription

	// Test hooks exposed only via export_test.go.
	dropTakeoverSend    atomic.Bool
	dropKickRPC         atomic.Bool
	postPreConnectHook  atomic.Pointer[func(embed.SessionInfo)]
	nodeLostPublishHook atomic.Pointer[func(thingID string, rev uint64) error]
	reconcileBeforeHook atomic.Pointer[func(thingID string)]
	pauseLeaseRenew     atomic.Bool
	pauseLeaderRenew    atomic.Bool

	started      atomic.Bool
	shuttingDown atomic.Bool
	stopping     atomic.Bool
	stopOnce     sync.Once
	stopCh       chan struct{}
	bgWG         sync.WaitGroup
}

var _ connector.Connector = (*Connector)(nil)
var _ embed.ClusterExtension = (*Connector)(nil)

// New creates a cluster Connector wrapping local and using the NATS connection
// exposed by provider. Call Prepare (after provider starts NATS) and Start.
func New(local *embed.Broker, provider NATSProvider, opt Options) (*Connector, error) {
	if local == nil {
		return nil, errors.New("cluster connector requires local embed.Broker")
	}
	if provider == nil {
		return nil, errors.New("cluster connector requires NATSProvider")
	}
	nodeID := strings.TrimSpace(opt.NodeID)
	if nodeID == "" {
		host, err := os.Hostname()
		if err != nil {
			return nil, fmt.Errorf("resolve cluster nodeId from hostname: %w", err)
		}
		nodeID = strings.ReplaceAll(strings.TrimSpace(host), ".", "-")
	}
	if !validNodeID(nodeID) {
		return nil, fmt.Errorf("invalid cluster nodeId %q", nodeID)
	}
	opt.NodeID = nodeID
	opt.KickTimeout = cmp.Or(opt.KickTimeout, defaultKickTimeout)
	opt.MethodRespTTL = cmp.Or(opt.MethodRespTTL, defaultMethodRespTTL)
	opt.KVOpTimeout = cmp.Or(opt.KVOpTimeout, defaultKVOpTimeout)
	opt.HeartbeatInterval = cmp.Or(opt.HeartbeatInterval, defaultHeartbeatInterval)
	opt.LeaseTTL = cmp.Or(opt.LeaseTTL, defaultLeaseTTL)
	opt.ReconcileInterval = cmp.Or(opt.ReconcileInterval, defaultReconcileInterval)
	opt.ReconcileWorkers = cmp.Or(opt.ReconcileWorkers, defaultReconcileWorkers)
	if opt.PresenceReplicas <= 0 {
		opt.PresenceReplicas = 1
	}
	if opt.HeartbeatInterval <= 0 {
		return nil, fmt.Errorf("invalid cluster heartbeatInterval %v: must be positive", opt.HeartbeatInterval)
	}
	if opt.LeaseTTL < 2*opt.HeartbeatInterval {
		return nil, fmt.Errorf("invalid cluster leaseTTL %v: must be >= 2 * heartbeatInterval (%v)", opt.LeaseTTL, 2*opt.HeartbeatInterval)
	}
	if opt.ReconcileInterval <= 0 {
		return nil, fmt.Errorf("invalid cluster reconcileInterval %v: must be positive", opt.ReconcileInterval)
	}
	if opt.ReconcileWorkers <= 0 {
		return nil, fmt.Errorf("invalid cluster reconcileWorkers %d: must be positive", opt.ReconcileWorkers)
	}

	c := &Connector{
		local:                local,
		nats:                 provider,
		opt:                  opt,
		nodeID:               nodeID,
		instanceID:           fmt.Sprintf("%s-%d", nodeID, time.Now().UnixNano()),
		routes:               make(map[string]RouteEntry),
		rawPresence:          make(map[string]RouteEntry),
		retainedMeta:         make(map[string]retainedLocalState),
		retainedNotify:       make(chan struct{}),
		retainedApplyTimeout: defaultRetainedApplyTimeout,
		methodRouter:         newMethodRouter(opt.MethodRespTTL),
		leaseWakeCh:          make(chan struct{}, 1),
		reconcileStopCh:      make(chan struct{}),
		stopCh:               make(chan struct{}),
	}
	if err := local.SetClusterExtension(c); err != nil {
		return nil, fmt.Errorf("register cluster extension: %w", err)
	}
	return c, nil
}

func (c *Connector) NodeID() string { return c.nodeID }

// SkipStartupDisconnectSync signals shadow.Service not to run a global
// UpdateAllConnStatusDisconnect sweep when a cluster node joins/restarts.
func (c *Connector) SkipStartupDisconnectSync() bool { return true }

// SetGatewayLookup registers an optional lookup for gateway-bound sub-devices.
func (c *Connector) SetGatewayLookup(fn GatewayLookup) {
	c.gatewayMu.Lock()
	c.gatewayLookup = fn
	c.gatewayMu.Unlock()
}

// SetSyncPresenceWriter registers the synchronous DB writer used by durable
// node-lost offline delivery so JetStream messages are only acknowledged after
// the database batch commits.
func (c *Connector) SetSyncPresenceWriter(fn SyncPresenceWriter) {
	c.syncPresenceMu.Lock()
	c.syncPresenceWriter = fn
	c.syncPresenceMu.Unlock()
}

func (c *Connector) syncPresenceWrite(ctx context.Context, cis []connector.ClientInfo) error {
	c.syncPresenceMu.RLock()
	fn := c.syncPresenceWriter
	c.syncPresenceMu.RUnlock()
	if fn == nil {
		return nil
	}
	return fn(ctx, cis)
}

func (c *Connector) lookupGateway(thingID string) string {
	c.gatewayMu.RLock()
	fn := c.gatewayLookup
	c.gatewayMu.RUnlock()
	if fn == nil {
		return ""
	}
	return fn(thingID)
}

func (c *Connector) kvOpTimeout() time.Duration {
	return cmp.Or(c.opt.KVOpTimeout, defaultKVOpTimeout)
}

func (c *Connector) getPresenceKV() nats.KeyValue {
	c.kvMu.RLock()
	defer c.kvMu.RUnlock()
	return c.presenceKV
}

func (c *Connector) getRetainedKV() nats.KeyValue {
	c.kvMu.RLock()
	defer c.kvMu.RUnlock()
	return c.retainedKV
}

func (c *Connector) getNodesKV() jetstream.KeyValue {
	c.kvMu.RLock()
	defer c.kvMu.RUnlock()
	return c.nodesKV
}

func (c *Connector) getLocksKV() jetstream.KeyValue {
	c.kvMu.RLock()
	defer c.kvMu.RUnlock()
	return c.locksKV
}

// ConfigureAuth delegates auth configuration to the wrapped embed.Broker.
func (c *Connector) ConfigureAuth(authzFn embed.AuthzFn, aclFn embed.AclFn) error {
	return c.local.ConfigureAuth(authzFn, aclFn)
}

// Prepare initializes the local broker (without listeners), ensures NATS KV
// buckets, starts Core NATS control/downlink subscriptions, and completes
// initial snapshot sync for TIO_PRESENCE and TIO_RETAINED.
func (c *Connector) Prepare(ctx context.Context) error {
	if c.started.Load() {
		return nil
	}
	if err := c.local.Prepare(ctx); err != nil {
		return err
	}
	if err := c.initCluster(ctx); err != nil {
		_ = c.Shutdown()
		return err
	}
	return nil
}

func (c *Connector) initCluster(ctx context.Context) error {
	nc := c.nats.AppConn()
	js := c.nats.JetStream()
	if nc == nil || js == nil {
		return errors.New("cluster connector requires started NATS connection and JetStream")
	}
	c.nc = nc
	c.js = js
	jsAPI, err := jetstream.New(nc)
	if err != nil {
		return fmt.Errorf("create JetStream API client: %w", err)
	}
	c.jsAPI = jsAPI
	// Startup remains cancelable. Active leases are owned by Shutdown through MQTT drain.
	leaseRunCtx := context.WithoutCancel(ctx)

	// Single shared initialization budget spanning stream/KV ensure, node lease
	// registration, watcher initial snapshot sync, and cluster subscription flush.
	initTimeout := c.opt.InitTimeout
	if initTimeout <= 0 {
		initTimeout = max(defaultInitTimeout, c.opt.LeaseTTL+10*time.Second)
	}
	initCtx, cancel := context.WithTimeout(ctx, initTimeout)
	defer cancel()

	if err := retryJetStreamInit(initCtx, StreamPresenceSeq, c.opt.PresenceReplicas, func(attemptCtx context.Context) error {
		return ensurePresenceSeqStream(attemptCtx, nc, c.opt.PresenceReplicas)
	}); err != nil {
		return fmt.Errorf("ensure %s stream: %w", StreamPresenceSeq, err)
	}
	var presenceKV nats.KeyValue
	if err := retryJetStreamInit(initCtx, BucketPresence, c.opt.PresenceReplicas, func(attemptCtx context.Context) error {
		var err error
		presenceKV, err = ensureKVBucket(attemptCtx, nc, js, BucketPresence, c.opt.PresenceReplicas)
		return err
	}); err != nil {
		return fmt.Errorf("ensure %s bucket: %w", BucketPresence, err)
	}
	var retainedKV nats.KeyValue
	if err := retryJetStreamInit(initCtx, BucketRetained, c.opt.PresenceReplicas, func(attemptCtx context.Context) error {
		var err error
		retainedKV, err = ensureKVBucket(attemptCtx, nc, js, BucketRetained, c.opt.PresenceReplicas)
		return err
	}); err != nil {
		return fmt.Errorf("ensure %s bucket: %w", BucketRetained, err)
	}
	var nodesKV jetstream.KeyValue
	if err := retryJetStreamInit(initCtx, BucketNodes, c.opt.PresenceReplicas, func(attemptCtx context.Context) error {
		var err error
		nodesKV, err = ensureTTLKVBucket(attemptCtx, nc, jsAPI, BucketNodes, c.opt.PresenceReplicas, c.opt.LeaseTTL)
		return err
	}); err != nil {
		return fmt.Errorf("ensure %s bucket: %w", BucketNodes, err)
	}
	var locksKV jetstream.KeyValue
	if err := retryJetStreamInit(initCtx, BucketLocks, c.opt.PresenceReplicas, func(attemptCtx context.Context) error {
		var err error
		locksKV, err = ensureTTLKVBucket(attemptCtx, nc, jsAPI, BucketLocks, c.opt.PresenceReplicas, c.opt.LeaseTTL)
		return err
	}); err != nil {
		return fmt.Errorf("ensure %s bucket: %w", BucketLocks, err)
	}
	c.kvMu.Lock()
	c.presenceKV = presenceKV
	c.retainedKV = retainedKV
	c.nodesKV = nodesKV
	c.locksKV = locksKV
	c.kvMu.Unlock()

	if err := initCtx.Err(); err != nil {
		return err
	}
	// Claim exclusive node lease BEFORE opening MQTT admission or starting
	// cluster watchers/reconciler. If a previous instance with the same nodeId
	// still holds an unexpired lease, block here until it releases or expires.
	if err := c.registerInitialNodeLease(leaseRunCtx, initCtx); err != nil {
		return fmt.Errorf("register node lease %s: %w", c.nodeID, err)
	}
	// Start lease heartbeat and independent self-fence timer immediately after
	// registration so the lease stays renewed during initial snapshot sync.
	c.bgWG.Go(func() {
		c.runLeaseHeartbeatLoop(leaseRunCtx)
	})
	c.bgWG.Go(func() {
		c.runSelfFenceTimer(leaseRunCtx)
	})

	if err := c.subscribeClusterSubjects(); err != nil {
		return err
	}
	if err := c.startPresenceWatcher(ctx, initCtx); err != nil {
		return err
	}
	if err := c.startRetainedWatcher(ctx, initCtx); err != nil {
		return err
	}
	nodeLostIter, err := c.startNodeLostDelivery(ctx, initCtx)
	if err != nil {
		return err
	}
	c.bgWG.Go(func() {
		c.methodRouter.runGC(ctx, c.stopCh)
	})
	if err := nc.FlushWithContext(initCtx); err != nil {
		if nodeLostIter != nil {
			nodeLostIter.Stop()
		}
		return fmt.Errorf("flush cluster subscriptions: %w", err)
	}
	if err := initCtx.Err(); err != nil {
		if nodeLostIter != nil {
			nodeLostIter.Stop()
		}
		return err
	}
	// Start reconciler leader election & durable node-lost delivery after
	// initial TIO_PRESENCE snapshot sync is complete.
	c.reconcileWG.Go(func() {
		c.runReconcilerLoop(leaseRunCtx)
	})
	c.reconcileWG.Go(func() {
		c.runNodeLostDeliveryLoop(leaseRunCtx, nodeLostIter)
	})
	c.started.Store(true)
	_, instID, _ := c.currentLease()
	slog.Info("Cluster connector ready",
		"nodeId", c.nodeID, "instanceId", instID,
		"presenceReplicas", c.opt.PresenceReplicas,
		"leaseTTL", c.opt.LeaseTTL, "heartbeatInterval", c.opt.HeartbeatInterval)
	return nil
}

func retryJetStreamInit(initCtx context.Context, name string, replicas int, fn func(attemptCtx context.Context) error) error {
	start := time.Now()
	backoff := 150 * time.Millisecond
	var lastErr error
	for attempt := 0; ; attempt++ {
		if err := initCtx.Err(); err != nil {
			if lastErr != nil {
				return fmt.Errorf("init %s aborted after %s (replicas=%d): %w (last error: %w)",
					name, time.Since(start).Round(time.Millisecond), max(replicas, 1), err, lastErr)
			}
			return fmt.Errorf("init %s aborted (replicas=%d): %w", name, max(replicas, 1), err)
		}

		attemptCtx, attemptCancel := context.WithTimeout(initCtx, 2*time.Second)
		err := fn(attemptCtx)
		attemptCancel()
		if err == nil {
			if ctxErr := initCtx.Err(); ctxErr != nil {
				return fmt.Errorf("init %s deadline exceeded after completion (replicas=%d): %w",
					name, max(replicas, 1), ctxErr)
			}
			return nil
		}
		if errors.Is(err, ErrResourceConfigMismatch) {
			return err
		}
		lastErr = err

		if ctxErr := initCtx.Err(); ctxErr != nil {
			return fmt.Errorf("init %s aborted after %s (replicas=%d): %w (last error: %w)",
				name, time.Since(start).Round(time.Millisecond), max(replicas, 1), ctxErr, lastErr)
		}
		if attempt == 0 || attempt%10 == 0 {
			slog.Warn("retrying cluster JetStream initialization",
				"resource", name, "replicas", max(replicas, 1),
				"elapsed", time.Since(start).Round(time.Millisecond), "error", lastErr)
		}
		select {
		case <-initCtx.Done():
			return fmt.Errorf("init %s timed out after %s (replicas=%d): %w (last error: %w)",
				name, time.Since(start).Round(time.Millisecond), max(replicas, 1), initCtx.Err(), lastErr)
		case <-time.After(backoff):
			backoff = min(backoff*2, 500*time.Millisecond)
		}
	}
}

func validatePresenceSeqStream(info *nats.StreamInfo, wantReplicas int) error {
	want := max(wantReplicas, 1)
	if info.Config.Replicas != want {
		return fmt.Errorf("%w: stream %s replicas expected=%d actual=%d (existing data preserved)",
			ErrResourceConfigMismatch, StreamPresenceSeq, want, info.Config.Replicas)
	}
	if info.Config.MaxMsgs != 1 {
		return fmt.Errorf("%w: stream %s maxMsgs expected=1 actual=%d (existing data preserved)",
			ErrResourceConfigMismatch, StreamPresenceSeq, info.Config.MaxMsgs)
	}
	if info.Config.Discard != nats.DiscardOld {
		return fmt.Errorf("%w: stream %s discard expected=%s actual=%s (existing data preserved)",
			ErrResourceConfigMismatch, StreamPresenceSeq, nats.DiscardOld, info.Config.Discard)
	}
	if !slices.Contains(info.Config.Subjects, SubjectPresenceSeq) {
		return fmt.Errorf("%w: stream %s subjects expected=%v actual=%v (existing data preserved)",
			ErrResourceConfigMismatch, StreamPresenceSeq, []string{SubjectPresenceSeq}, info.Config.Subjects)
	}
	return nil
}

func validateKVBucketStream(bucket string, info *nats.StreamInfo, wantReplicas int) error {
	want := max(wantReplicas, 1)
	if info.Config.Replicas != want {
		return fmt.Errorf("%w: kv bucket %s (stream KV_%s) replicas expected=%d actual=%d (existing data preserved)",
			ErrResourceConfigMismatch, bucket, bucket, want, info.Config.Replicas)
	}
	if info.Config.MaxMsgsPerSubject != 1 {
		return fmt.Errorf("%w: kv bucket %s (stream KV_%s) history/maxMsgsPerSubject expected=1 actual=%d (existing data preserved)",
			ErrResourceConfigMismatch, bucket, bucket, info.Config.MaxMsgsPerSubject)
	}
	return nil
}

func ensurePresenceSeqStream(attemptCtx context.Context, nc *nats.Conn, replicas int) error {
	want := max(replicas, 1)
	attemptJS, err := nc.JetStream()
	if err != nil {
		return err
	}
	if info, err := attemptJS.StreamInfo(StreamPresenceSeq, nats.Context(attemptCtx)); err == nil {
		return validatePresenceSeqStream(info, want)
	} else if !errors.Is(err, nats.ErrStreamNotFound) {
		return err
	}
	sc := &nats.StreamConfig{
		Name:     StreamPresenceSeq,
		Subjects: []string{SubjectPresenceSeq},
		MaxMsgs:  1,
		Discard:  nats.DiscardOld,
		Replicas: want,
	}
	if info, err := attemptJS.AddStream(sc, nats.Context(attemptCtx)); err != nil {
		if existing, infoErr := attemptJS.StreamInfo(StreamPresenceSeq, nats.Context(attemptCtx)); infoErr == nil {
			return validatePresenceSeqStream(existing, want)
		}
		return err
	} else if info != nil {
		return validatePresenceSeqStream(info, want)
	}
	return nil
}

func ensureKVBucket(attemptCtx context.Context, nc *nats.Conn, longLivedJS nats.JetStreamContext, name string, replicas int) (nats.KeyValue, error) {
	want := max(replicas, 1)
	attemptJS, err := nc.JetStream()
	if err != nil {
		return nil, err
	}
	streamName := "KV_" + name
	info, err := attemptJS.StreamInfo(streamName, nats.Context(attemptCtx))
	switch {
	case err == nil:
		if vErr := validateKVBucketStream(name, info, want); vErr != nil {
			return nil, vErr
		}
	case errors.Is(err, nats.ErrStreamNotFound):
		// Use the context-native jetstream package so CreateKeyValue strictly
		// honors attemptCtx deadline and immediate cancellation.
		jsAPI, jErr := jetstream.New(nc)
		if jErr != nil {
			return nil, jErr
		}
		_, cErr := jsAPI.CreateKeyValue(attemptCtx, jetstream.KeyValueConfig{
			Bucket:   name,
			History:  1,
			Replicas: want,
		})
		if cErr != nil {
			existing, infoErr := attemptJS.StreamInfo(streamName, nats.Context(attemptCtx))
			if infoErr != nil {
				return nil, cErr
			}
			if vErr := validateKVBucketStream(name, existing, want); vErr != nil {
				return nil, vErr
			}
		} else if created, infoErr := attemptJS.StreamInfo(streamName, nats.Context(attemptCtx)); infoErr == nil {
			if vErr := validateKVBucketStream(name, created, want); vErr != nil {
				return nil, vErr
			}
		}
	default:
		return nil, err
	}

	return bindKVBucketBounded(attemptCtx, longLivedJS, name)
}

func bindKVBucketBounded(attemptCtx context.Context, longLivedJS nats.JetStreamContext, name string) (nats.KeyValue, error) {
	type res struct {
		kv  nats.KeyValue
		err error
	}
	ch := make(chan res, 1)
	go func() {
		kv, err := longLivedJS.KeyValue(name)
		ch <- res{kv: kv, err: err}
	}()
	select {
	case r := <-ch:
		return r.kv, r.err
	case <-attemptCtx.Done():
		return nil, attemptCtx.Err()
	}
}

func watchAllBounded(parentCtx, initCtx context.Context, kv nats.KeyValue) (nats.KeyWatcher, error) {
	type res struct {
		w   nats.KeyWatcher
		err error
	}
	ch := make(chan res, 1)
	go func() {
		w, err := kv.WatchAll(nats.Context(parentCtx))
		ch <- res{w: w, err: err}
	}()
	select {
	case r := <-ch:
		return r.w, r.err
	case <-initCtx.Done():
		go func() {
			if r := <-ch; r.w != nil {
				_ = r.w.Stop()
			}
		}()
		return nil, initCtx.Err()
	case <-parentCtx.Done():
		go func() {
			if r := <-ch; r.w != nil {
				_ = r.w.Stop()
			}
		}()
		return nil, parentCtx.Err()
	}
}

func (c *Connector) subscribeClusterSubjects() error {
	var subs []*nats.Subscription
	add := func(subj string, h nats.MsgHandler) error {
		sub, err := c.nc.Subscribe(subj, h)
		if err != nil {
			return fmt.Errorf("subscribe %s: %w", subj, err)
		}
		subs = append(subs, sub)
		return nil
	}

	if err := add(subjectNodeDown(c.nodeID), c.handleDownlinkMsg); err != nil {
		return err
	}
	if err := add(subjectNodeCtrl(c.nodeID), c.handleCtrlMsg); err != nil {
		return err
	}
	if err := add(subjectNodeMethodResp(c.nodeID), c.handleMethodRespMsg); err != nil {
		return err
	}
	if err := add(SubjectClusterCacheInvalidate, c.handleCacheInvalidateMsg); err != nil {
		return err
	}
	if c.opt.BroadcastDownlink {
		if err := add(SubjectClusterBroadcastDown, c.handleBroadcastDownMsg); err != nil {
			return err
		}
	}

	c.subsMu.Lock()
	c.subs = append(c.subs, subs...)
	c.subsMu.Unlock()
	return nil
}

// Start prepares cluster state (if not already prepared) and opens local MQTT
// listeners.
func (c *Connector) Start(ctx context.Context) error {
	if !c.started.Load() {
		if err := c.Prepare(ctx); err != nil {
			return err
		}
	}
	return c.local.Start(ctx)
}

// Shutdown follows the Phase 3 graceful shutdown order:
//  1. Stop new admissions and stop reconciler + durable node-lost delivery.
//  2. Close local MQTT listeners and disconnect local clients while the node
//     lease remains alive so OnDisconnect commits offline presence cleanly.
//  3. Serially stop heartbeat, self-fence timer, watchers, and subscriptions.
//  4. Release TIO_LOCKS/reconciler and TIO_NODES/{nodeId} by last confirmed revision.
func (c *Connector) Shutdown() error {
	c.shuttingDown.Store(true)

	// 1. Stop reconciler scans & durable node-lost delivery first, letting any
	// in-flight leader lock renewal finish so leaderRev stays exact.
	c.reconcileStopOnce.Do(func() {
		close(c.reconcileStopCh)
	})
	c.reconcileWG.Wait()

	// 2. Disconnect local MQTT clients while TIO_NODES/{nodeId} is still alive.
	err := c.local.Shutdown()

	// 3. Serially stop heartbeat, self-fence timer, watchers, and Core NATS
	// subscriptions, letting any in-flight lease renewal finish so leaseRev
	// stays exact for CAS release.
	c.stopOnce.Do(func() {
		c.stopping.Store(true)
		close(c.stopCh)
	})

	c.subsMu.Lock()
	subs := c.subs
	c.subs = nil
	c.subsMu.Unlock()
	for _, sub := range subs {
		_ = sub.Unsubscribe()
	}

	c.bgWG.Wait()
	c.cancelLeaseContextOnly()
	c.cancelReconcilerLeaderOnly()

	// 4. Release reconciler lock and node lease by last confirmed revision.
	c.releaseLeaseAndLockOnShutdown()
	return err
}

// Publish routes a QoS 0 downlink to the logical owner node.
func (c *Connector) Publish(topic string, payload []byte) error {
	return c.publish(topic, payload, false)
}

// PublishReliable routes a QoS 1 downlink to the logical owner node.
func (c *Connector) PublishReliable(topic string, payload []byte) error {
	return c.publish(topic, payload, true)
}

func (c *Connector) publish(topic string, payload []byte, reliable bool) error {
	targetThingID, hasTarget := ParseTargetThingID(topic)
	if !hasTarget {
		// Non-thingId topic (e.g. custom rule-engine broadcast topic):
		// publish locally and optionally broadcast across cluster nodes.
		var err error
		if reliable {
			err = c.local.PublishReliable(topic, payload)
		} else {
			err = c.local.Publish(topic, payload)
		}
		if c.opt.BroadcastDownlink && c.nc != nil {
			c.publishBroadcastDown(topic, payload, reliable)
		}
		return err
	}

	return c.publishToThing(targetThingID, topic, payload, reliable)
}

func (c *Connector) publishToThing(targetThingID, topic string, payload []byte, reliable bool) error {
	// 1. Fast path: this node is the confirmed logical owner of targetThingID.
	if _, _, _, owned := c.isLogicalOwner(targetThingID); owned {
		if reliable {
			return c.local.PublishReliable(topic, payload)
		}
		return c.local.Publish(topic, payload)
	}

	// 2. Look up route cache for targetThingID.
	route, ok := c.getRoute(targetThingID)
	if !ok || !route.Record.Connected {
		// Check if targetThingID is a gateway-bound sub-device.
		if gwID := c.lookupGateway(targetThingID); gwID != "" && gwID != targetThingID {
			return c.publishToThing(gwID, topic, payload, reliable)
		}
		// Device is offline (or only staging on this node): never deliver to an
		// un-owned/superseded local zombie connection.
		return nil
	}

	// If route points to this node, double-check we are actually logical owner
	// (we already checked above, so this means the socket is closing/staging).
	if route.Record.NodeID == "" || route.Record.NodeID == c.nodeID {
		return nil
	}

	// 3. Unicast forward via Core NATS to the owner node.
	if c.nc == nil {
		return errors.New("cluster NATS connection unavailable")
	}
	env := downlinkEnvelope{
		Topic:        topic,
		Payload:      payload,
		Reliable:     reliable,
		OriginNodeID: c.nodeID,
		TargetEpoch:  route.Record.Epoch,
		TargetRev:    route.KVRev,
	}
	if _, tok, isMethodReq := ParseMethodRequest(topic, payload); isMethodReq {
		env.MethodToken = tok
	}
	data, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("marshal downlink envelope: %w", err)
	}
	if err := c.nc.Publish(subjectNodeDown(route.Record.NodeID), data); err != nil {
		return fmt.Errorf("forward downlink to %s: %w", route.Record.NodeID, err)
	}
	return nil
}

func (c *Connector) publishBroadcastDown(topic string, payload []byte, reliable bool) {
	env := downlinkEnvelope{
		Topic:        topic,
		Payload:      payload,
		Reliable:     reliable,
		OriginNodeID: c.nodeID,
	}
	data, err := json.Marshal(env)
	if err != nil {
		slog.Error("marshal broadcast downlink", "topic", topic, "error", err)
		return
	}
	if err := c.nc.Publish(SubjectClusterBroadcastDown, data); err != nil {
		slog.Error("publish broadcast downlink", "topic", topic, "error", err)
	}
}

func (c *Connector) handleDownlinkMsg(msg *nats.Msg) {
	var env downlinkEnvelope
	if err := json.Unmarshal(msg.Data, &env); err != nil {
		slog.Warn("unmarshal cluster downlink", "nodeId", c.nodeID, "error", err)
		return
	}

	targetThingID, hasTarget := ParseTargetThingID(env.Topic)
	if hasTarget {
		// Verify we are the logical owner of either targetThingID or its gateway.
		ownerOK := false
		if _, _, _, owned := c.isLogicalOwner(targetThingID); owned {
			ownerOK = true
		} else if gwID := c.lookupGateway(targetThingID); gwID != "" && gwID != targetThingID {
			if _, _, _, gwOwned := c.isLogicalOwner(gwID); gwOwned {
				ownerOK = true
			}
		}
		if !ownerOK {
			slog.Debug("dropping forwarded downlink: node is not current logical owner",
				"nodeId", c.nodeID, "thingId", targetThingID, "topic", env.Topic)
			return
		}

		// Record method token -> originNode BEFORE delivering request to device
		// so the response path has zero timing race.
		if env.MethodToken != "" && env.OriginNodeID != "" && env.OriginNodeID != c.nodeID {
			c.methodRouter.recordOrigin(targetThingID, env.MethodToken, env.OriginNodeID)
		}
	}

	var err error
	if env.Reliable {
		err = c.local.PublishReliable(env.Topic, env.Payload)
	} else {
		err = c.local.Publish(env.Topic, env.Payload)
	}
	if err != nil {
		slog.Error("deliver forwarded downlink locally", "nodeId", c.nodeID, "topic", env.Topic, "error", err)
	}
}

func (c *Connector) handleBroadcastDownMsg(msg *nats.Msg) {
	var env downlinkEnvelope
	if err := json.Unmarshal(msg.Data, &env); err != nil {
		slog.Warn("unmarshal broadcast downlink", "nodeId", c.nodeID, "error", err)
		return
	}
	if env.OriginNodeID == c.nodeID {
		return
	}
	var err error
	if env.Reliable {
		err = c.local.PublishReliable(env.Topic, env.Payload)
	} else {
		err = c.local.Publish(env.Topic, env.Payload)
	}
	if err != nil {
		slog.Error("deliver broadcast downlink locally", "nodeId", c.nodeID, "topic", env.Topic, "error", err)
	}
}

func (c *Connector) sendTakeover(targetNodeID, thingID, clientID string, epoch int64, rev, claimVer uint64) {
	if c.nc == nil || targetNodeID == "" || targetNodeID == c.nodeID {
		return
	}
	if c.dropTakeoverSend.Load() {
		return
	}
	msg := ctrlMessage{
		Action:       "takeover",
		ThingID:      thingID,
		ClientID:     clientID,
		OriginNode:   c.nodeID,
		Epoch:        epoch,
		Rev:          rev,
		ClaimVersion: claimVer,
	}
	data, err := json.Marshal(msg)
	if err != nil {
		slog.Error("marshal takeover ctrl", "thingId", thingID, "error", err)
		return
	}
	if err := c.nc.Publish(subjectNodeCtrl(targetNodeID), data); err != nil {
		slog.Warn("publish takeover ctrl failed", "targetNode", targetNodeID, "thingId", thingID, "error", err)
	}
}

func (c *Connector) handleCtrlMsg(msg *nats.Msg) {
	var ctrl ctrlMessage
	if err := json.Unmarshal(msg.Data, &ctrl); err != nil {
		slog.Warn("unmarshal cluster ctrl", "nodeId", c.nodeID, "error", err)
		return
	}
	switch ctrl.Action {
	case "takeover":
		c.handleTakeover(ctrl.ThingID, ctrl.OriginNode, ctrl.ClientID, ctrl.Epoch, ctrl.Rev, ctrl.ClaimVersion)
	case "kick":
		found, closedRev := c.handleLocalKick(ctrl.ThingID, ctrl.Rev, ctrl.CloseAll)
		if msg.Reply != "" {
			rep, _ := json.Marshal(ctrlReply{Found: found, ClosedRev: closedRev})
			_ = msg.Respond(rep)
		}
	default:
		slog.Warn("unknown cluster ctrl action", "nodeId", c.nodeID, "action", ctrl.Action)
	}
}

// handleLocalKick closes a local owned physical session for thingID unless
// targetRev is non-zero and a strictly newer owner revision is already active
// on this node. It snapshots seq and ownerRev from the same owned session and
// stops that exact physical connection via CloseSession, returning (true, ownRev)
// only when that physical session was actually closed.
func (c *Connector) handleLocalKick(thingID string, targetRev uint64, _ bool) (bool, uint64) {
	v, ok := c.things.Load(thingID)
	if !ok {
		return false, 0
	}
	st := v.(*thingState)
	st.mu.Lock()
	seq := st.activeSeq
	ls := st.sessions[seq]
	if ls == nil || !ls.owned || (targetRev > 0 && ls.ownerRev > targetRev) {
		st.mu.Unlock()
		return false, 0
	}
	ownRev := ls.ownerRev
	st.mu.Unlock()
	if c.local.CloseSession(seq, errors.New("manual close")) {
		return true, ownRev
	}
	return false, 0
}

// IsConnected checks logical ownership locally first (O(1)), then local route
// cache (O(1)). Zero network RTT and zero DB queries on the hot path.
func (c *Connector) IsConnected(thingID string) (bool, error) {
	if _, _, _, owned := c.isLogicalOwner(thingID); owned {
		return true, nil
	}
	if route, ok := c.getRoute(thingID); ok {
		if route.Record.NodeID == c.nodeID {
			return false, nil
		}
		return route.Record.Connected, nil
	}
	return false, nil
}

// ClientInfo returns cluster-wide presence metadata from the local route cache
// (falling back to local broker cache if present).
func (c *Connector) ClientInfo(thingID string) (connector.ClientInfo, error) {
	if route, ok := c.getRoute(thingID); ok {
		ci := route.toClientInfo()
		if route.Record.NodeID == c.nodeID {
			_, _, _, owned := c.isLogicalOwner(thingID)
			ci.Connected = owned
		}
		return ci, nil
	}
	return connector.ClientInfo{ClientId: thingID}, fmt.Errorf("%w for %q", connector.ErrConnectionNotFound, thingID)
}

// AllClientInfo returns a snapshot of all cluster-known client presence entries.
func (c *Connector) AllClientInfo() ([]connector.ClientInfo, error) {
	routes := c.snapshotRoutes()
	out := make([]connector.ClientInfo, 0, len(routes))
	for _, r := range routes {
		ci := r.toClientInfo()
		if r.Record.NodeID == c.nodeID {
			_, _, _, owned := c.isLogicalOwner(r.Record.ThingID)
			ci.Connected = owned
		}
		out = append(out, ci)
	}
	return out, nil
}

// Close closes the device connection on whichever cluster node owns it.
func (c *Connector) Close(thingID string) error {
	closed, err := c.kickAcrossCluster(thingID, false)
	if err != nil {
		return err
	}
	if !closed {
		return fmt.Errorf("%w for %q", connector.ErrConnectionNotFound, thingID)
	}
	return nil
}

// CloseAll closes the observed device session across the cluster. It returns
// nil when a physical session is confirmed closed or authoritative KV confirms
// the device is offline/absent, and returns a retryable error when KV still
// shows an online or pending session without close confirmation.
func (c *Connector) CloseAll(thingID string) error {
	_, err := c.kickAcrossCluster(thingID, true)
	return err
}

func (c *Connector) closeLocalForKick(thingID string, closeAll bool) (bool, uint64) {
	return c.handleLocalKick(thingID, 0, closeAll)
}

func (c *Connector) kickAcrossCluster(thingID string, closeAll bool) (bool, error) {
	found, _, err := c.kickAcrossClusterWithRev(thingID, closeAll)
	return found, err
}

// kickAcrossClusterWithRev performs at most one local/cached-owner attempt,
// one authoritative KV refresh when needed, and at most one migration retry.
// Return rules:
//   - (true, closedRev, nil): an observed physical session was confirmed closed,
//     with closedRev equal to that closed session's own revision.
//   - (false, 0, nil): authoritative KV confirmed the device is offline or absent.
//   - (false, 0, err): kick could not be confirmed while KV still shows an
//     online or pending session, or an RPC/KV error occurred (retryable).
func (c *Connector) kickAcrossClusterWithRev(thingID string, closeAll bool) (bool, uint64, error) {
	if closedLocal, localClosedRev := c.closeLocalForKick(thingID, closeAll); closedLocal {
		return true, localClosedRev, nil
	}

	// 1. Fast path: try the node from local route cache first.
	var triedNode string
	var triedRev uint64
	var firstNoResponders bool
	if route, ok := c.getRoute(thingID); ok && route.Record.Connected && route.Record.NodeID != "" && route.Record.NodeID != c.nodeID {
		triedNode = route.Record.NodeID
		triedRev = route.KVRev
		found, remoteRev, err := c.sendKickRPC(triedNode, thingID, triedRev, closeAll)
		if err == nil && found {
			return true, remoteRev, nil
		}
		if err != nil && !errors.Is(err, nats.ErrNoResponders) {
			return false, 0, err
		}
		firstNoResponders = errors.Is(err, nats.ErrNoResponders)
		// Not found or no responders on cached node: re-read authoritative KV below.
	}

	// 2. Authoritative KV check: confirm whether device migrated or is truly offline.
	kv := c.getPresenceKV()
	if kv == nil {
		return false, 0, errors.New("TIO_PRESENCE KV unavailable")
	}
	if !validKVKey(thingID) {
		return false, 0, nil
	}
	entry, err := kv.Get(thingID)
	if err != nil {
		if errors.Is(err, nats.ErrKeyNotFound) {
			return false, 0, nil
		}
		return false, 0, fmt.Errorf("lookup authoritative presence for kick: %w", err)
	}
	var rec PresenceRecord
	if uErr := json.Unmarshal(entry.Value(), &rec); uErr != nil {
		return false, 0, fmt.Errorf("unmarshal authoritative presence for kick: %w", uErr)
	}
	rev := entry.Revision()
	eff := rec.EffectiveOwner()
	if !rec.Pending || eff.NodeID != c.nodeID {
		c.updateRouteCache(thingID, eff, rev, 0)
	}

	if !rec.Connected && !eff.Connected && !rec.Pending {
		return false, 0, nil
	}
	if !eff.Connected || eff.NodeID == "" {
		return false, 0, fmt.Errorf("kick not confirmed while session is pending/active on %s (rev %d)", rec.NodeID, rev)
	}
	if eff.NodeID == c.nodeID {
		if closed2, rev2 := c.closeLocalForKick(thingID, closeAll); closed2 {
			return true, rev2, nil
		}
		return false, 0, fmt.Errorf("kick not confirmed while session is active/pending on %s (rev %d)", eff.NodeID, rev)
	}
	if eff.NodeID == triedNode && rev == triedRev {
		if firstNoResponders {
			return false, 0, fmt.Errorf("owner node %s unreachable for kick: %w", eff.NodeID, nats.ErrNoResponders)
		}
		return false, 0, fmt.Errorf("kick not confirmed while session is active/pending on %s (rev %d)", eff.NodeID, rev)
	}

	// Device migrated to a different node or newer revision: retry once with authoritative rev.
	found, remoteRev, err := c.sendKickRPC(eff.NodeID, thingID, rev, closeAll)
	if err != nil {
		return false, 0, err
	}
	if found {
		return true, remoteRev, nil
	}
	return false, 0, fmt.Errorf("kick not confirmed while session is active/pending on %s (rev %d)", eff.NodeID, rev)
}

func (c *Connector) sendKickRPC(targetNode, thingID string, targetRev uint64, closeAll bool) (bool, uint64, error) {
	if c.dropKickRPC.Load() {
		return false, 0, fmt.Errorf("remote kick on %s: %w", targetNode, nats.ErrNoResponders)
	}
	if c.nc == nil {
		return false, 0, errors.New("cluster NATS connection unavailable")
	}
	req := ctrlMessage{
		Action:     "kick",
		ThingID:    thingID,
		OriginNode: c.nodeID,
		Rev:        targetRev,
		CloseAll:   closeAll,
	}
	data, err := json.Marshal(req)
	if err != nil {
		return false, 0, fmt.Errorf("marshal kick ctrl: %w", err)
	}
	msg, err := c.nc.Request(subjectNodeCtrl(targetNode), data, c.opt.KickTimeout)
	if err != nil {
		return false, 0, fmt.Errorf("remote kick on %s: %w", targetNode, err)
	}
	var rep ctrlReply
	if err := json.Unmarshal(msg.Data, &rep); err != nil {
		return false, 0, fmt.Errorf("unmarshal kick reply: %w", err)
	}
	if rep.Error != "" {
		return rep.Found, rep.ClosedRev, errors.New(rep.Error)
	}
	return rep.Found, rep.ClosedRev, nil
}

// Remove disconnects the thing across the cluster and cleans up its
// TIO_PRESENCE KV record without affecting any newer owner that reconnects
// concurrently. If no physical session was positively confirmed closed while
// authoritative KV still shows an online or pending session, the authoritative
// route is preserved and a retryable error is returned.
func (c *Connector) Remove(thingID string) error {
	cutoffEpoch := c.nextEpoch(0)
	found, closedRev, kickErr := c.kickAcrossClusterWithRev(thingID, true)
	if kickErr != nil || !found {
		kv := c.getPresenceKV()
		if kv == nil || !validKVKey(thingID) {
			if kickErr != nil {
				return fmt.Errorf("remove thing %q: kick failed and presence KV unavailable: %w", thingID, kickErr)
			}
			return fmt.Errorf("remove thing %q: kick unconfirmed and presence KV unavailable", thingID)
		}
		entry, err := kv.Get(thingID)
		if err != nil {
			if errors.Is(err, nats.ErrKeyNotFound) {
				return nil
			}
			if kickErr != nil {
				return fmt.Errorf("remove thing %q: kick failed (%w) and presence lookup failed: %v", thingID, kickErr, err)
			}
			return fmt.Errorf("remove thing %q: kick unconfirmed and presence lookup failed: %w", thingID, err)
		}
		var rec PresenceRecord
		if uErr := json.Unmarshal(entry.Value(), &rec); uErr != nil {
			if kickErr != nil {
				return fmt.Errorf("remove thing %q: kick failed: %w", thingID, kickErr)
			}
			return fmt.Errorf("remove thing %q: unmarshal presence record: %w", thingID, uErr)
		}
		eff := rec.EffectiveOwner()
		if rec.Connected || eff.Connected || rec.Pending {
			if kickErr != nil {
				return fmt.Errorf("remove thing %q: kick unconfirmed while session still online on %s: %w", thingID, eff.NodeID, kickErr)
			}
			return fmt.Errorf("remove thing %q: kick not confirmed (found=false) while session still active/pending on %s", thingID, rec.NodeID)
		}
		// Authoritative KV already confirms the thing is offline: clean up exact offline revision.
		c.cleanupRemovedThing(thingID, cutoffEpoch, 0)
		return nil
	}

	// Positive kick confirmed: closedRev is the exact revision of the physical
	// session that was actually closed.
	c.cleanupRemovedThing(thingID, cutoffEpoch, closedRev)
	c.bgWG.Go(func() {
		select {
		case <-c.stopCh:
			return
		case <-time.After(300 * time.Millisecond):
		}
		c.cleanupRemovedThing(thingID, cutoffEpoch, 0)
	})
	return nil
}

// cleanupRemovedThing removes TIO_PRESENCE only when:
//   - the KV record is already offline (!Connected && !Pending), OR
//   - kickedRev > 0 and the KV record is still at that exact kicked revision.
//
// Any online/pending record at a different/newer revision is left untouched.
func (c *Connector) cleanupRemovedThing(thingID string, cutoffEpoch int64, kickedRev uint64) {
	kv := c.getPresenceKV()
	if kv == nil || !validKVKey(thingID) {
		return
	}

	entry, err := kv.Get(thingID)
	if err != nil {
		return
	}

	var rec PresenceRecord
	if uErr := json.Unmarshal(entry.Value(), &rec); uErr != nil {
		return
	}
	eff := rec.EffectiveOwner()
	rev := entry.Revision()
	if rec.Connected || eff.Connected || rec.Pending {
		// Only allow deleting an online record if it is the exact revision whose
		// kick was just confirmed (and not a newer owner).
		if kickedRev == 0 || rev != kickedRev || rec.Epoch > cutoffEpoch {
			return
		}
	}

	// CAS delete TIO_PRESENCE using the exact revision just inspected.
	if err := kv.Delete(thingID, nats.LastRevision(rev)); err != nil {
		if errors.Is(err, nats.ErrKeyNotFound) {
			c.deleteRouteCache(thingID, rev)
			return
		}
		if !errors.Is(err, nats.ErrKeyRevisionMismatch) {
			slog.Warn("cluster remove delete TIO_PRESENCE failed", "thingId", thingID, "error", err)
			return
		}
		// Revision changed concurrently: only clean up if the latest revision is
		// an offline record (e.g. from the kicked owner's async OnDisconnect).
		latest, gErr := kv.Get(thingID)
		if gErr != nil {
			if errors.Is(gErr, nats.ErrKeyNotFound) {
				c.deleteRouteCache(thingID, rev)
			}
			return
		}
		var latestRec PresenceRecord
		if json.Unmarshal(latest.Value(), &latestRec) != nil {
			return
		}
		latestEff := latestRec.EffectiveOwner()
		if latestRec.Connected || latestEff.Connected || latestRec.Pending {
			return
		}
		latestRev := latest.Revision()
		if dErr := kv.Delete(thingID, nats.LastRevision(latestRev)); dErr != nil && !errors.Is(dErr, nats.ErrKeyNotFound) {
			return
		}
		c.deleteRouteCache(thingID, latestRev)
		return
	}
	c.deleteRouteCache(thingID, rev)
}

func (c *Connector) OnLocalPresence(handler connector.PresenceHandler) {
	c.local.OnLocalPresence(handler)
}

// Subscribe wraps local subscriptions so method response topics also dispatch
// cross-node responses arriving on $tio.node.{nodeId}.mresp.
func (c *Connector) Subscribe(ctx context.Context, topic string, callback func(msg connector.Message)) error {
	switch {
	case IsLegacyMethodRespFilter(topic):
		id := c.methodRouter.addLegacySub(callback)
		c.bgWG.Go(func() {
			select {
			case <-ctx.Done():
			case <-c.stopCh:
			}
			c.methodRouter.removeLegacySub(id)
		})
		return c.local.Subscribe(ctx, topic, func(msg connector.Message) {
			c.onLocalMethodResp(msg, true, callback)
		})
	case IsSimpleMethodRespFilter(topic):
		id := c.methodRouter.addSimpleSub(callback)
		c.bgWG.Go(func() {
			select {
			case <-ctx.Done():
			case <-c.stopCh:
			}
			c.methodRouter.removeSimpleSub(id)
		})
		return c.local.Subscribe(ctx, topic, func(msg connector.Message) {
			c.onLocalMethodResp(msg, false, callback)
		})
	default:
		return c.local.Subscribe(ctx, topic, callback)
	}
}

func (c *Connector) QueueSubscribe(ctx context.Context, topic, queue string, callback func(msg connector.Message)) error {
	return c.Subscribe(ctx, topic, callback)
}

// OnCacheInvalidate registers a callback for remote cache invalidation broadcasts.
func (c *Connector) OnCacheInvalidate(h CacheInvalidateHandler) {
	c.cacheMu.Lock()
	c.cacheHandlers = append(c.cacheHandlers, h)
	c.cacheMu.Unlock()
}

// PublishCacheInvalidate broadcasts a cache invalidation event to peer nodes.
func (c *Connector) PublishCacheInvalidate(scope, thingID, gatewayThingID string) {
	if c.nc == nil || c.stopping.Load() {
		return
	}
	msg := cacheInvalidateMsg{
		OriginNodeID:   c.nodeID,
		Scope:          scope,
		ThingID:        thingID,
		GatewayThingID: gatewayThingID,
	}
	data, err := json.Marshal(msg)
	if err != nil {
		slog.Error("marshal cache invalidate", "scope", scope, "thingId", thingID, "error", err)
		return
	}
	if err := c.nc.Publish(SubjectClusterCacheInvalidate, data); err != nil {
		slog.Warn("publish cache invalidate failed", "scope", scope, "thingId", thingID, "error", err)
	}
}

func (c *Connector) handleCacheInvalidateMsg(msg *nats.Msg) {
	var inv cacheInvalidateMsg
	if err := json.Unmarshal(msg.Data, &inv); err != nil {
		slog.Warn("unmarshal cache invalidate", "nodeId", c.nodeID, "error", err)
		return
	}
	if inv.OriginNodeID == c.nodeID {
		return
	}
	c.cacheMu.RLock()
	handlers := append([]CacheInvalidateHandler(nil), c.cacheHandlers...)
	c.cacheMu.RUnlock()
	for _, h := range handlers {
		h(inv.Scope, inv.ThingID, inv.GatewayThingID)
	}
}
