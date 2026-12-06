package cluster

import (
	"context"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"ruff.io/tio/connector/mqtt/embed"
)

// SetPresenceKVForTest overrides the presence KV handle (e.g. nil to simulate
// KV outage in unit tests).
func (c *Connector) SetPresenceKVForTest(kv nats.KeyValue) {
	c.kvMu.Lock()
	c.presenceKV = kv
	c.presenceCAS = nil
	if kv != nil {
		c.presenceCAS = func(_ context.Context, key string, data []byte, revision uint64) (uint64, error) {
			if revision == 0 {
				return kv.Create(key, data)
			}
			return kv.Update(key, data, revision)
		}
	}
	c.kvMu.Unlock()
}

// SetRetainedKVForTest overrides the retained KV handle for outage tests.
func (c *Connector) SetRetainedKVForTest(kv nats.KeyValue) {
	c.kvMu.Lock()
	c.retainedKV = kv
	c.kvMu.Unlock()
}

// SetRetainedApplyTimeoutForTest overrides how long PublishRetained waits for
// the local TIO_RETAINED watcher to apply a committed revision.
func (c *Connector) SetRetainedApplyTimeoutForTest(d time.Duration) {
	c.retainedMu.Lock()
	c.retainedApplyTimeout = d
	c.retainedMu.Unlock()
}

// SetLocalRetainedApplierForTest overrides the local retained apply function
// invoked by the single-goroutine TIO_RETAINED watcher (e.g. to inject local
// apply errors or deterministic interleavings in tests).
func (c *Connector) SetLocalRetainedApplierForTest(fn func(topic string, payload []byte, indexOnly bool) error) {
	c.retainedMu.Lock()
	c.localRetainedApplier = fn
	c.retainedMu.Unlock()
}

// RetainedAppliedRevForTest returns the highest TIO_RETAINED KV revision
// successfully applied locally for topic.
func (c *Connector) RetainedAppliedRevForTest(topic string) uint64 {
	c.retainedMu.Lock()
	defer c.retainedMu.Unlock()
	return c.retainedMeta[topic].appliedRev
}

// PauseRetainedWatcherForTest pauses or resumes processing in the TIO_RETAINED
// watcher goroutine so tests can deterministically exercise watcher wait timeout
// and retry recovery.
func (c *Connector) PauseRetainedWatcherForTest(pause bool) {
	c.retainedWatcherGate.Lock()
	defer c.retainedWatcherGate.Unlock()
	if pause {
		if c.retainedWatcherBlock == nil {
			c.retainedWatcherBlock = make(chan struct{})
		}
	} else if c.retainedWatcherBlock != nil {
		close(c.retainedWatcherBlock)
		c.retainedWatcherBlock = nil
	}
}

// SetDropTakeoverSendForTest toggles dropping outgoing Core NATS takeover
// notifications to verify watcher-based fallback recovery.
func (c *Connector) SetDropTakeoverSendForTest(drop bool) {
	c.dropTakeoverSend.Store(drop)
}

// SetDropKickRPCForTest toggles failing outgoing Core NATS kick RPCs to
// simulate a transient control-channel outage while KV remains available.
func (c *Connector) SetDropKickRPCForTest(drop bool) {
	c.dropKickRPC.Store(drop)
}

// SeedRouteCacheForTest forces a specific route cache entry for stale-cache
// kick tests.
func (c *Connector) SeedRouteCacheForTest(thingID string, rec PresenceRecord, rev uint64) {
	c.routeMu.Lock()
	c.routes[thingID] = RouteEntry{Record: rec, KVRev: rev}
	c.routeMu.Unlock()
}

// AllocateClaimVersionForTest exposes claim version allocation for failover
// monotonicity tests.
func (c *Connector) AllocateClaimVersionForTest() (uint64, error) {
	return c.allocateClaimVersion(context.Background())
}

// SetPostPreConnectHookForTest installs an optional hook invoked immediately
// before OnPreConnect returns true (while the per-clientId admission lock is
// held and before comqtt enters inheritClientSession).
func (c *Connector) SetPostPreConnectHookForTest(fn func(embed.SessionInfo)) {
	if fn == nil {
		c.postPreConnectHook.Store(nil)
		return
	}
	c.postPreConnectHook.Store(&fn)
}

// SetNodesKVForTest overrides the TIO_NODES KV handle for partition/outage tests.
func (c *Connector) SetNodesKVForTest(kv jetstream.KeyValue) {
	c.kvMu.Lock()
	c.nodesKV = kv
	c.kvMu.Unlock()
}

// NodesKVForTest returns the current TIO_NODES KV handle.
func (c *Connector) NodesKVForTest() jetstream.KeyValue {
	return c.getNodesKV()
}

// LocksKVForTest returns the current TIO_LOCKS KV handle.
func (c *Connector) LocksKVForTest() jetstream.KeyValue {
	return c.getLocksKV()
}

// LeaseStateForTest returns the current lease generation, instanceId, revision,
// and active status.
func (c *Connector) LeaseStateForTest() (gen uint64, instID string, rev uint64, active bool) {
	c.leaseMu.Lock()
	defer c.leaseMu.Unlock()
	return c.leaseGen, c.leaseInstanceID, c.leaseRev, c.leaseActive
}

// IsReconcilerLeaderForTest reports whether this node currently holds the
// reconciler leader lock.
func (c *Connector) IsReconcilerLeaderForTest() bool {
	c.reconcileMu.Lock()
	defer c.reconcileMu.Unlock()
	return c.leaderHeld
}

// SetPauseLeaseRenewForTest pauses or resumes node lease heartbeat renewals and
// post-fence recovery (for deterministic self-fence & partition tests).
func (c *Connector) SetPauseLeaseRenewForTest(pause bool) {
	c.pauseLeaseRenew.Store(pause)
}

// SetPauseLeaderRenewForTest pauses or resumes reconciler leader lock renewals.
func (c *Connector) SetPauseLeaderRenewForTest(pause bool) {
	c.pauseLeaderRenew.Store(pause)
}

// SetNodeLostPublishHookForTest installs an optional hook invoked right before
// durable node-lost delivery publishes to TIO_MQTT (returning an error simulates
// a lost PubAck / transient NATS failure).
func (c *Connector) SetNodeLostPublishHookForTest(fn func(thingID string, rev uint64) error) {
	if fn == nil {
		c.nodeLostPublishHook.Store(nil)
		return
	}
	c.nodeLostPublishHook.Store(&fn)
}

// SetReconcileBeforeHookForTest installs an optional hook invoked before each
// worker reconciles thingID (for deterministic concurrent reconnect race tests).
func (c *Connector) SetReconcileBeforeHookForTest(fn func(thingID string)) {
	if fn == nil {
		c.reconcileBeforeHook.Store(nil)
		return
	}
	c.reconcileBeforeHook.Store(&fn)
}

// TriggerReconcileOnceForTest runs one synchronous reconciliation pass.
func (c *Connector) TriggerReconcileOnceForTest(ctx context.Context) {
	c.reconcileOnce(ctx)
}
