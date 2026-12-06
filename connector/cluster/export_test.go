package cluster

import (
	"time"

	"github.com/nats-io/nats.go"

	"ruff.io/tio/connector/mqtt/embed"
)

// SetPresenceKVForTest overrides the presence KV handle (e.g. nil to simulate
// KV outage in unit tests).
func (c *Connector) SetPresenceKVForTest(kv nats.KeyValue) {
	c.kvMu.Lock()
	c.presenceKV = kv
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
	return c.allocateClaimVersion()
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
