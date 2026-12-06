package cluster

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"ruff.io/tio/connector"
)

const (
	defaultNodeLostFetchBatch  = 128
	defaultFullScanEveryRounds = 30
)

// NodeLease is the exclusive liveness record stored in TIO_NODES/{nodeId} with
// bucket TTL = cluster.leaseTTL.
type NodeLease struct {
	NodeID        string `json:"nodeId"`
	InstanceID    string `json:"instanceId"`
	StartedAtUs   int64  `json:"startedAtUs"`
	HeartbeatAtUs int64  `json:"heartbeatAtUs"`
}

// LeaderLock is the reconciler leader lock stored in TIO_LOCKS/reconciler with
// bucket TTL = cluster.leaseTTL.
type LeaderLock struct {
	NodeID        string `json:"nodeId"`
	InstanceID    string `json:"instanceId"`
	AcquiredAtUs  int64  `json:"acquiredAtUs"`
	HeartbeatAtUs int64  `json:"heartbeatAtUs"`
}

type leaseStatus uint8

const (
	leaseStatusUnknown leaseStatus = iota
	leaseStatusAlive
	leaseStatusDead
)

func isJSKVConflict(err error) bool {
	return errors.Is(err, jetstream.ErrKeyExists) ||
		errors.Is(err, jetstream.ErrKeyRevisionMismatch) ||
		errors.Is(err, nats.ErrKeyExists) ||
		errors.Is(err, nats.ErrKeyRevisionMismatch)
}

func validateTTLKVBucketStream(bucket string, info *nats.StreamInfo, wantReplicas int, wantTTL time.Duration) error {
	if err := validateKVBucketStream(bucket, info, wantReplicas); err != nil {
		return err
	}
	if info.Config.MaxAge != wantTTL {
		return fmt.Errorf("%w: kv bucket %s (stream KV_%s) ttl/maxAge expected=%s actual=%s (existing data preserved)",
			ErrResourceConfigMismatch, bucket, bucket, wantTTL, info.Config.MaxAge)
	}
	return nil
}

func ensureTTLKVBucket(attemptCtx context.Context, nc *nats.Conn, jsAPI jetstream.JetStream, name string, replicas int, ttl time.Duration) (jetstream.KeyValue, error) {
	want := max(replicas, 1)
	attemptJS, err := nc.JetStream()
	if err != nil {
		return nil, err
	}
	streamName := "KV_" + name
	info, err := attemptJS.StreamInfo(streamName, nats.Context(attemptCtx))
	switch {
	case err == nil:
		if vErr := validateTTLKVBucketStream(name, info, want, ttl); vErr != nil {
			return nil, vErr
		}
	case errors.Is(err, nats.ErrStreamNotFound):
		_, cErr := jsAPI.CreateKeyValue(attemptCtx, jetstream.KeyValueConfig{
			Bucket:   name,
			Storage:  jetstream.FileStorage,
			History:  1,
			Replicas: want,
			TTL:      ttl,
		})
		if cErr != nil {
			existing, infoErr := attemptJS.StreamInfo(streamName, nats.Context(attemptCtx))
			if infoErr != nil {
				return nil, cErr
			}
			if vErr := validateTTLKVBucketStream(name, existing, want, ttl); vErr != nil {
				return nil, vErr
			}
		} else if created, infoErr := attemptJS.StreamInfo(streamName, nats.Context(attemptCtx)); infoErr == nil {
			if vErr := validateTTLKVBucketStream(name, created, want, ttl); vErr != nil {
				return nil, vErr
			}
		}
	default:
		return nil, err
	}
	return jsAPI.KeyValue(attemptCtx, name)
}

// currentLease returns the active lease generation and instanceID. When the
// node is self-fenced, unregistered, or shutting down, active is false.
func (c *Connector) currentLease() (uint64, string, bool) {
	gen, instance, active, _ := c.currentLeaseWithCtx()
	return gen, instance, active
}

func (c *Connector) currentLeaseWithCtx() (uint64, string, bool, context.Context) {
	c.leaseMu.Lock()
	defer c.leaseMu.Unlock()
	if c.shuttingDown.Load() || !c.leaseActive || c.leaseCtx == nil || !time.Now().Before(c.leaseDeadline) {
		return 0, "", false, nil
	}
	return c.leaseGen, c.leaseInstanceID, true, c.leaseCtx
}

func (c *Connector) isCurrentLease(gen uint64) bool {
	current, _, active := c.currentLease()
	return active && current == gen
}

// Decision reads use the stream leader. KV direct reads can observe a lagging replica.
func (c *Connector) readKVLeader(ctx context.Context, bucket, key string) (*nats.RawStreamMsg, error) {
	ctx, cancel := context.WithTimeout(ctx, c.kvOpTimeout())
	defer cancel()
	entry, err := c.js.GetLastMsg("KV_"+bucket, "$KV."+bucket+"."+key, nats.Context(ctx))
	if errors.Is(err, nats.ErrMsgNotFound) {
		return nil, nil
	}
	return entry, err
}

func isKVDelete(header nats.Header) bool {
	op := header.Get("KV-Operation")
	return op == "DEL" || op == "PURGE"
}

func (c *Connector) updatePresenceCAS(ctx context.Context, key string, data []byte, revision uint64) (uint64, error) {
	ctx, cancel := context.WithTimeout(ctx, c.kvOpTimeout())
	defer cancel()
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	c.kvMu.RLock()
	kv, write := c.presenceKV, c.presenceCAS
	c.kvMu.RUnlock()
	if kv == nil {
		return 0, errors.New("TIO_PRESENCE KV unavailable")
	}
	if write != nil {
		return write(ctx, key, data, revision)
	}
	ack, err := c.js.Publish("$KV."+BucketPresence+"."+key, data, nats.Context(ctx),
		nats.ExpectStream("KV_"+BucketPresence), nats.ExpectLastSequencePerSubject(revision))
	if err != nil {
		if apiErr, ok := errors.AsType[*nats.APIError](err); ok &&
			(apiErr.ErrorCode == nats.JSErrCodeStreamWrongLastSequence || apiErr.ErrorCode == nats.JSErrCodeStreamWrongLastSequenceConstant) {
			return 0, fmt.Errorf("%w: %w", nats.ErrKeyRevisionMismatch, err)
		}
		return 0, err
	}
	return ack.Sequence, nil
}

func (c *Connector) notifyLeaseWake() {
	select {
	case c.leaseWakeCh <- struct{}{}:
	default:
	}
}

func (c *Connector) markReconcilerFullScanNeeded() {
	c.reconcileFullScan.Store(true)
}

func (c *Connector) cancelLeaseContextOnly() {
	c.leaseMu.Lock()
	cancel := c.leaseCancel
	c.leaseCancel = nil
	c.leaseMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (c *Connector) cancelReconcilerLeaderOnly() {
	c.reconcileMu.Lock()
	cancel := c.leaderCancel
	c.leaderCancel = nil
	c.reconcileMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (c *Connector) stepDownReconcilerLeader() {
	c.reconcileMu.Lock()
	c.leaderHeld = false
	c.leaderRev = 0
	c.leaderDeadline = time.Time{}
	cancel := c.leaderCancel
	c.leaderCancel = nil
	c.reconcileMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// tryAcquireNodeLease attempts an exclusive Create on TIO_NODES/{nodeId} with a
// fresh lease generation and instanceId. Returns (false, nil) if an existing
// unexpired lease still owns the nodeId.
func (c *Connector) tryAcquireNodeLease(parentCtx, opCtx context.Context) (bool, error) {
	nodesKV := c.getNodesKV()
	if nodesKV == nil {
		return false, errors.New("TIO_NODES KV unavailable")
	}

	c.leaseMu.Lock()
	nextGen := c.leaseGen + 1
	c.leaseMu.Unlock()

	now := time.Now()
	instID := fmt.Sprintf("%s-g%d-%d", c.nodeID, nextGen, now.UnixNano())
	rec := NodeLease{
		NodeID:        c.nodeID,
		InstanceID:    instID,
		StartedAtUs:   now.UnixMicro(),
		HeartbeatAtUs: now.UnixMicro(),
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return false, fmt.Errorf("marshal node lease: %w", err)
	}

	reqStart := time.Now()
	rev, err := nodesKV.Create(opCtx, c.nodeID, data)
	if err != nil {
		if isJSKVConflict(err) {
			return false, nil
		}
		return false, err
	}

	deadline := reqStart.Add(c.opt.LeaseTTL)
	if !time.Now().Before(deadline) {
		relCtx, relCancel := context.WithTimeout(context.Background(), time.Second)
		_ = nodesKV.Delete(relCtx, c.nodeID, jetstream.LastRevision(rev))
		relCancel()
		return false, context.DeadlineExceeded
	}

	c.leaseMu.Lock()
	if c.stopping.Load() || c.shuttingDown.Load() {
		c.leaseMu.Unlock()
		relCtx, relCancel := context.WithTimeout(context.Background(), time.Second)
		_ = nodesKV.Delete(relCtx, c.nodeID, jetstream.LastRevision(rev))
		relCancel()
		return false, context.Canceled
	}
	leaseCtx, leaseCancel := context.WithCancel(parentCtx)
	c.leaseGen = nextGen
	c.leaseInstanceID = instID
	c.leaseRev = rev
	c.leaseActive = true
	c.leaseDeadline = deadline
	c.leaseStartedAt = rec.StartedAtUs
	c.leaseCtx = leaseCtx
	c.leaseCancel = leaseCancel
	c.fencingDone = nil
	c.leaseMu.Unlock()

	c.notifyLeaseWake()
	return true, nil
}

func (c *Connector) registerInitialNodeLease(parentCtx, initCtx context.Context) error {
	start := time.Now()
	backoff := 150 * time.Millisecond
	var lastErr error
	loggedConflict := false

	for attempt := 0; ; attempt++ {
		if err := initCtx.Err(); err != nil {
			if lastErr != nil {
				return fmt.Errorf("aborted after %s: %w (last error: %w)", time.Since(start).Round(time.Millisecond), err, lastErr)
			}
			return fmt.Errorf("aborted waiting for exclusive node lease after %s: %w", time.Since(start).Round(time.Millisecond), err)
		}

		opCtx, cancel := context.WithTimeout(initCtx, min(c.kvOpTimeout(), 2*time.Second))
		acquired, err := c.tryAcquireNodeLease(parentCtx, opCtx)
		cancel()
		if err == nil && acquired {
			if ctxErr := initCtx.Err(); ctxErr != nil {
				return ctxErr
			}
			return nil
		}
		if err == nil && !acquired {
			// Another instance with the same nodeId still holds an unexpired lease.
			if !loggedConflict {
				loggedConflict = true
				slog.Info("Waiting for existing node lease to release or expire before opening admission",
					"nodeId", c.nodeID, "leaseTTL", c.opt.LeaseTTL)
			}
			select {
			case <-initCtx.Done():
				return fmt.Errorf("timeout waiting for existing node lease %s to expire: %w", c.nodeID, initCtx.Err())
			case <-c.stopCh:
				return context.Canceled
			case <-time.After(150 * time.Millisecond):
			}
			continue
		}

		lastErr = err
		if attempt == 0 || attempt%10 == 0 {
			slog.Warn("retrying initial node lease registration",
				"nodeId", c.nodeID, "elapsed", time.Since(start).Round(time.Millisecond), "error", err)
		}
		select {
		case <-initCtx.Done():
			return fmt.Errorf("timed out after %s: %w (last error: %w)", time.Since(start).Round(time.Millisecond), initCtx.Err(), lastErr)
		case <-c.stopCh:
			return context.Canceled
		case <-time.After(backoff):
			backoff = min(backoff*2, 500*time.Millisecond)
		}
	}
}

func (c *Connector) runLeaseHeartbeatLoop(ctx context.Context) {
	lastRenewFailed := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.stopCh:
			return
		default:
		}

		c.leaseMu.Lock()
		active := c.leaseActive
		gen := c.leaseGen
		instID := c.leaseInstanceID
		rev := c.leaseRev
		startedAt := c.leaseStartedAt
		deadline := c.leaseDeadline
		leaseCtx := c.leaseCtx
		fencingDone := c.fencingDone
		c.leaseMu.Unlock()

		if !active {
			lastRenewFailed = false
			if fencingDone != nil {
				select {
				case <-fencingDone:
				case <-ctx.Done():
					return
				case <-c.stopCh:
					return
				}
			}
			if c.pauseLeaseRenew.Load() {
				if !sleepContext(ctx, c.stopCh, min(c.opt.HeartbeatInterval/2, 100*time.Millisecond)) {
					return
				}
				continue
			}

			opCtx, cancel := context.WithTimeout(ctx, min(c.kvOpTimeout(), 2*time.Second))
			acquired, err := c.tryAcquireNodeLease(ctx, opCtx)
			cancel()
			if err == nil && acquired {
				_, newInst, _ := c.currentLease()
				c.markReconcilerFullScanNeeded()
				slog.Info("Node lease recovered after self-fencing",
					"nodeId", c.nodeID, "instanceId", newInst)
				continue
			}
			if err != nil && !errors.Is(err, context.Canceled) {
				slog.Debug("node lease recovery attempt failed", "nodeId", c.nodeID, "error", err)
			}
			if !sleepContext(ctx, c.stopCh, min(c.opt.HeartbeatInterval/2, 200*time.Millisecond)) {
				return
			}
			continue
		}

		waitDur := c.opt.HeartbeatInterval
		if lastRenewFailed {
			waitDur = min(c.opt.HeartbeatInterval/4, 250*time.Millisecond)
			waitDur = max(waitDur, 25*time.Millisecond)
		}
		if rem := time.Until(deadline); rem > 0 && rem < waitDur {
			waitDur = rem / 2
		}

		timer := time.NewTimer(waitDur)
		var leaseCanceled bool
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-c.stopCh:
			timer.Stop()
			return
		case <-leaseCtx.Done():
			timer.Stop()
			leaseCanceled = true
		case <-timer.C:
		}
		if leaseCanceled {
			continue
		}

		if c.pauseLeaseRenew.Load() {
			continue
		}

		ok := c.renewNodeLease(leaseCtx, gen, instID, rev, startedAt, deadline)
		lastRenewFailed = !ok
	}
}

func (c *Connector) renewNodeLease(leaseCtx context.Context, gen uint64, instID string, rev uint64, startedAt int64, deadline time.Time) bool {
	nodesKV := c.getNodesKV()
	if nodesKV == nil {
		return false
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		c.selfFence(gen, "lease deadline passed before renew")
		return false
	}

	rec := NodeLease{
		NodeID:        c.nodeID,
		InstanceID:    instID,
		StartedAtUs:   startedAt,
		HeartbeatAtUs: time.Now().UnixMicro(),
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return false
	}

	reqStart := time.Now()
	opTimeout := min(c.kvOpTimeout(), remaining)
	opCtx, cancel := context.WithTimeout(leaseCtx, opTimeout)
	newRev, err := nodesKV.Update(opCtx, c.nodeID, data, rev)
	cancel()

	if err != nil {
		if c.stopping.Load() || c.shuttingDown.Load() {
			return false
		}
		if isJSKVConflict(err) || errors.Is(err, jetstream.ErrKeyNotFound) {
			c.selfFence(gen, fmt.Sprintf("lease revision conflict or deleted: %v", err))
			return false
		}
		slog.Warn("node lease heartbeat renew failed",
			"nodeId", c.nodeID, "instanceId", instID, "rev", rev,
			"remaining", time.Until(deadline).Round(time.Millisecond), "error", err)
		if !time.Now().Before(deadline) {
			c.selfFence(gen, "lease TTL expired during renew failure")
		}
		return false
	}

	newDeadline := reqStart.Add(c.opt.LeaseTTL)
	c.leaseMu.Lock()
	if !c.leaseActive || c.leaseGen != gen {
		// Generation was already fenced; a late ACK must never resurrect it.
		c.leaseMu.Unlock()
		return false
	}
	if !time.Now().Before(c.leaseDeadline) {
		c.leaseMu.Unlock()
		c.selfFence(gen, "lease renew ACK arrived after deadline")
		return false
	}
	c.leaseRev = newRev
	c.leaseDeadline = newDeadline
	c.leaseMu.Unlock()
	c.notifyLeaseWake()
	return true
}

// runSelfFenceTimer runs independently of any NATS/KV RPC so a blocked network
// call can never delay self-fencing past the local monotonic leaseDeadline.
func (c *Connector) runSelfFenceTimer(ctx context.Context) {
	for {
		c.leaseMu.Lock()
		active := c.leaseActive
		gen := c.leaseGen
		deadline := c.leaseDeadline
		c.leaseMu.Unlock()

		if !active {
			select {
			case <-ctx.Done():
				return
			case <-c.stopCh:
				return
			case <-c.leaseWakeCh:
			}
			continue
		}

		wait := time.Until(deadline)
		if wait <= 0 {
			c.selfFenceExpired(gen)
			continue
		}

		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-c.stopCh:
			timer.Stop()
			return
		case <-c.leaseWakeCh:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		case <-timer.C:
			c.leaseMu.Lock()
			expired := c.leaseActive && c.leaseGen == gen && !time.Now().Before(c.leaseDeadline)
			c.leaseMu.Unlock()
			if expired {
				c.selfFenceExpired(gen)
			}
		}
	}
}

// selfFence immediately revokes the local generation, cancels in-flight work
// (including reconciler leadership), and silently closes all established and
// mid-handshake local sessions belonging to gen.
func (c *Connector) selfFenceExpired(gen uint64) {
	c.fenceLease(gen, "lease TTL expired", true)
}

func (c *Connector) selfFence(gen uint64, reason string) {
	c.fenceLease(gen, reason, false)
}

func (c *Connector) fenceLease(gen uint64, reason string, requireExpired bool) {
	if c.stopping.Load() || c.shuttingDown.Load() {
		return
	}

	c.leaseMu.Lock()
	if !c.leaseActive || c.leaseGen != gen || (requireExpired && time.Now().Before(c.leaseDeadline)) {
		c.leaseMu.Unlock()
		return
	}
	oldInst := c.leaseInstanceID
	c.leaseActive = false
	cancel := c.leaseCancel
	c.leaseCancel = nil
	done := make(chan struct{})
	c.fencingDone = done
	c.leaseMu.Unlock()

	slog.Warn("Node lease lost; self-fencing local sessions and admission",
		"nodeId", c.nodeID, "instanceId", oldInst, "gen", gen, "reason", reason)

	if cancel != nil {
		cancel()
	}
	c.stepDownReconcilerLeader()

	var toClose []uint64
	c.things.Range(func(_, v any) bool {
		st := v.(*thingState)
		st.mu.Lock()
		for seq, pc := range st.pending {
			if pc.leaseGen == gen {
				pc.fenced = true
				toClose = append(toClose, seq)
			}
		}
		for seq, ls := range st.sessions {
			if ls.leaseGen == gen && (ls.owned || !ls.suppressed) {
				ls.owned = false
				ls.suppressed = true
				if st.activeSeq == seq {
					st.activeSeq = 0
				}
				toClose = append(toClose, seq)
			}
		}
		st.mu.Unlock()
		return true
	})

	for _, seq := range toClose {
		c.local.CloseSessionWithTakeover(seq)
	}

	close(done)
	c.notifyLeaseWake()
}

// releaseLeaseAndLockOnShutdown runs serially in Shutdown() after reconciler
// and heartbeat goroutines have stopped, releasing TIO_LOCKS/reconciler and
// TIO_NODES/{nodeId} by their last confirmed revision.
func (c *Connector) releaseLeaseAndLockOnShutdown() {
	relCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	c.reconcileMu.Lock()
	leaderHeld := c.leaderHeld
	leaderRev := c.leaderRev
	c.leaderHeld = false
	c.leaderRev = 0
	c.leaderDeadline = time.Time{}
	c.reconcileMu.Unlock()

	if leaderHeld && leaderRev > 0 {
		if locksKV := c.getLocksKV(); locksKV != nil {
			if err := locksKV.Delete(relCtx, LockKeyReconciler, jetstream.LastRevision(leaderRev)); err != nil &&
				!errors.Is(err, jetstream.ErrKeyNotFound) && !isJSKVConflict(err) {
				slog.Warn("release reconciler lock on shutdown failed", "nodeId", c.nodeID, "rev", leaderRev, "error", err)
			}
		}
	}

	c.leaseMu.Lock()
	leaseActive := c.leaseActive
	leaseRev := c.leaseRev
	c.leaseActive = false
	c.leaseRev = 0
	c.leaseDeadline = time.Time{}
	c.leaseMu.Unlock()

	if leaseActive && leaseRev > 0 {
		if nodesKV := c.getNodesKV(); nodesKV != nil {
			if err := nodesKV.Delete(relCtx, c.nodeID, jetstream.LastRevision(leaseRev)); err != nil &&
				!errors.Is(err, jetstream.ErrKeyNotFound) && !isJSKVConflict(err) {
				slog.Warn("release node lease on shutdown failed", "nodeId", c.nodeID, "rev", leaseRev, "error", err)
			}
		}
	}
}

// --- Reconciler Leader Election & Zombie Session Cleanup ---

func (c *Connector) runReconcilerLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.reconcileStopCh:
			return
		default:
		}

		gen, instID, active, leaseCtx := c.currentLeaseWithCtx()
		if !active || leaseCtx == nil {
			if !sleepContext(ctx, c.reconcileStopCh, 150*time.Millisecond) {
				return
			}
			continue
		}

		if c.pauseLeaderRenew.Load() {
			if !sleepContext(ctx, c.reconcileStopCh, 100*time.Millisecond) {
				return
			}
			continue
		}

		rev, deadline, acquired := c.tryAcquireReconcilerLock(leaseCtx, gen, instID)
		if acquired {
			c.runAsReconcilerLeader(ctx, leaseCtx, gen, instID, rev, deadline)
			continue
		}

		base := min(c.opt.ReconcileInterval/2, 300*time.Millisecond)
		base = max(base, 50*time.Millisecond)
		jitter := time.Duration(rand.IntN(int(max(base/2, time.Millisecond))))
		if !sleepContext(ctx, c.reconcileStopCh, base+jitter) {
			return
		}
	}
}

func (c *Connector) tryAcquireReconcilerLock(leaseCtx context.Context, gen uint64, instID string) (uint64, time.Time, bool) {
	locksKV := c.getLocksKV()
	if locksKV == nil {
		return 0, time.Time{}, false
	}
	now := time.Now()
	lock := LeaderLock{
		NodeID:        c.nodeID,
		InstanceID:    instID,
		AcquiredAtUs:  now.UnixMicro(),
		HeartbeatAtUs: now.UnixMicro(),
	}
	data, err := json.Marshal(lock)
	if err != nil {
		return 0, time.Time{}, false
	}

	reqStart := time.Now()
	opCtx, cancel := context.WithTimeout(leaseCtx, min(c.kvOpTimeout(), 2*time.Second))
	rev, err := locksKV.Create(opCtx, LockKeyReconciler, data)
	cancel()
	if err != nil {
		return 0, time.Time{}, false
	}
	deadline := reqStart.Add(c.opt.LeaseTTL)
	if !time.Now().Before(deadline) {
		relCtx, relCancel := context.WithTimeout(context.Background(), time.Second)
		_ = locksKV.Delete(relCtx, LockKeyReconciler, jetstream.LastRevision(rev))
		relCancel()
		return 0, time.Time{}, false
	}
	curGen, _, active := c.currentLease()
	if !active || curGen != gen {
		relCtx, relCancel := context.WithTimeout(context.Background(), time.Second)
		_ = locksKV.Delete(relCtx, LockKeyReconciler, jetstream.LastRevision(rev))
		relCancel()
		return 0, time.Time{}, false
	}
	return rev, deadline, true
}

func (c *Connector) runAsReconcilerLeader(parentCtx, leaseCtx context.Context, gen uint64, instID string, rev uint64, deadline time.Time) {
	acquiredAt := time.Now().UnixMicro()
	leaderCtx, leaderCancel := context.WithCancel(leaseCtx)

	c.reconcileMu.Lock()
	c.leaderHeld = true
	c.leaderRev = rev
	c.leaderDeadline = deadline
	c.leaderLeaseGen = gen
	c.leaderCancel = leaderCancel
	c.reconcileMu.Unlock()

	c.markReconcilerFullScanNeeded()
	slog.Info("Acquired reconciler leader lock", "nodeId", c.nodeID, "instanceId", instID, "rev", rev)

	// Run scans in a dedicated child goroutine with a scanCtx that cancels
	// immediately on Shutdown (reconcileStopCh) or leadership loss (leaderCtx),
	// without aborting an in-flight leader lock renewal RPC.
	scanCtx, scanCancel := context.WithCancel(leaderCtx)
	go func() {
		select {
		case <-c.reconcileStopCh:
			scanCancel()
		case <-scanCtx.Done():
		}
	}()
	var scanWG sync.WaitGroup
	scanWG.Go(func() {
		c.runReconcileScanLoop(scanCtx)
	})

	defer func() {
		scanCancel()
		leaderCancel()
		scanWG.Wait()
		if !c.shuttingDown.Load() {
			c.reconcileMu.Lock()
			if c.leaderLeaseGen == gen {
				c.leaderHeld = false
				c.leaderRev = 0
				c.leaderDeadline = time.Time{}
				c.leaderCancel = nil
			}
			c.reconcileMu.Unlock()
			slog.Info("Stepped down from reconciler leader", "nodeId", c.nodeID, "instanceId", instID)
		}
	}()

	for {
		rem := time.Until(deadline)
		if rem <= 0 {
			slog.Warn("Reconciler leader lock TTL expired; stepping down", "nodeId", c.nodeID, "instanceId", instID)
			return
		}

		waitDur := c.opt.HeartbeatInterval
		if rem < waitDur {
			waitDur = rem
		}

		renewTimer := time.NewTimer(waitDur)
		deadlineTimer := time.NewTimer(rem)
		select {
		case <-parentCtx.Done():
			renewTimer.Stop()
			deadlineTimer.Stop()
			return
		case <-c.reconcileStopCh:
			renewTimer.Stop()
			deadlineTimer.Stop()
			return
		case <-leaderCtx.Done():
			renewTimer.Stop()
			deadlineTimer.Stop()
			return
		case <-deadlineTimer.C:
			renewTimer.Stop()
			slog.Warn("Reconciler leader lock deadline reached; stepping down", "nodeId", c.nodeID, "instanceId", instID)
			return
		case <-renewTimer.C:
			deadlineTimer.Stop()
		}

		if c.pauseLeaderRenew.Load() {
			continue
		}

		locksKV := c.getLocksKV()
		if locksKV == nil {
			return
		}

		lock := LeaderLock{
			NodeID:        c.nodeID,
			InstanceID:    instID,
			AcquiredAtUs:  acquiredAt,
			HeartbeatAtUs: time.Now().UnixMicro(),
		}
		data, err := json.Marshal(lock)
		if err != nil {
			return
		}

		reqStart := time.Now()
		opRem := time.Until(deadline)
		if opRem <= 0 {
			return
		}
		opCtx, cancel := context.WithTimeout(leaderCtx, min(c.kvOpTimeout(), opRem))
		newRev, err := locksKV.Update(opCtx, LockKeyReconciler, data, rev)
		cancel()
		if err != nil {
			if c.shuttingDown.Load() || leaderCtx.Err() != nil {
				return
			}
			if isJSKVConflict(err) || errors.Is(err, jetstream.ErrKeyNotFound) {
				slog.Warn("Reconciler leader lock lost on CAS renew", "nodeId", c.nodeID, "rev", rev, "error", err)
				return
			}
			slog.Warn("Reconciler leader lock renew failed", "nodeId", c.nodeID, "rev", rev, "error", err)
			return
		}

		newDeadline := reqStart.Add(c.opt.LeaseTTL)
		if !time.Now().Before(deadline) {
			return
		}
		rev = newRev
		deadline = newDeadline
		c.reconcileMu.Lock()
		if c.leaderHeld && c.leaderLeaseGen == gen {
			c.leaderRev = newRev
			c.leaderDeadline = newDeadline
		}
		c.reconcileMu.Unlock()
	}
}

func (c *Connector) runReconcileScanLoop(leaderCtx context.Context) {
	round := 0
	for {
		if leaderCtx.Err() != nil {
			return
		}
		round++
		if round%defaultFullScanEveryRounds == 0 {
			c.markReconcilerFullScanNeeded()
		}
		c.reconcileOnce(leaderCtx)

		timer := time.NewTimer(c.opt.ReconcileInterval)
		select {
		case <-leaderCtx.Done():
			timer.Stop()
			return
		case <-c.reconcileStopCh:
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (c *Connector) snapshotNodeLeases(ctx context.Context) (map[string]NodeLease, error) {
	nodesKV := c.getNodesKV()
	if nodesKV == nil {
		return nil, errors.New("TIO_NODES KV unavailable")
	}
	opCtx, cancel := context.WithTimeout(ctx, c.kvOpTimeout())
	defer cancel()

	keys, err := nodesKV.Keys(opCtx)
	if err != nil {
		if errors.Is(err, jetstream.ErrNoKeysFound) {
			return map[string]NodeLease{}, nil
		}
		return nil, err
	}

	out := make(map[string]NodeLease, len(keys))
	for _, key := range keys {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		e, gErr := nodesKV.Get(opCtx, key)
		if gErr != nil {
			if errors.Is(gErr, jetstream.ErrKeyNotFound) {
				continue
			}
			return nil, gErr
		}
		var nl NodeLease
		if uErr := json.Unmarshal(e.Value(), &nl); uErr == nil && nl.InstanceID != "" {
			out[key] = nl
		}
	}
	return out, nil
}

func leaseAliveInMap(leases map[string]NodeLease, nodeID, instanceID string) bool {
	if nodeID == "" || instanceID == "" {
		return false
	}
	nl, ok := leases[nodeID]
	return ok && nl.InstanceID == instanceID
}

func (c *Connector) checkOwnerLeaseStatus(ctx context.Context, nodeID, instanceID string) leaseStatus {
	if nodeID == "" || instanceID == "" {
		// Legacy Phase 2 record without instanceId or empty owner -> treat as dead.
		return leaseStatusDead
	}
	entry, err := c.readKVLeader(ctx, BucketNodes, nodeID)
	if err != nil {
		return leaseStatusUnknown
	}
	if entry == nil || isKVDelete(entry.Header) {
		return leaseStatusDead
	}
	var nl NodeLease
	if err := json.Unmarshal(entry.Data, &nl); err != nil {
		return leaseStatusUnknown
	}
	if nl.InstanceID == instanceID {
		return leaseStatusAlive
	}
	return leaseStatusDead
}

func (c *Connector) reconcileOnce(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	presenceKV := c.getPresenceKV()
	if presenceKV == nil {
		return
	}

	liveNodes, err := c.snapshotNodeLeases(ctx)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("reconciler failed to snapshot TIO_NODES; retrying next round", "nodeId", c.nodeID, "error", err)
		}
		return
	}

	candidateSet := make(map[string]struct{})
	for _, e := range c.snapshotRawPresence() {
		rec := e.Record
		if rec.Pending {
			if !leaseAliveInMap(liveNodes, rec.NodeID, rec.InstanceID) {
				candidateSet[rec.ThingID] = struct{}{}
			}
			continue
		}
		if rec.Connected && !leaseAliveInMap(liveNodes, rec.NodeID, rec.InstanceID) {
			candidateSet[rec.ThingID] = struct{}{}
		}
	}

	if c.reconcileFullScan.Swap(false) {
		opCtx, cancel := context.WithTimeout(ctx, c.kvOpTimeout())
		keys, kErr := presenceKV.Keys(nats.Context(opCtx))
		cancel()
		if kErr != nil && !errors.Is(kErr, nats.ErrNoKeysFound) {
			// Re-arm full scan for next round if Keys failed transiently.
			c.reconcileFullScan.Store(true)
			if ctx.Err() == nil {
				slog.Warn("reconciler full scan Keys(TIO_PRESENCE) failed", "nodeId", c.nodeID, "error", kErr)
			}
		} else {
			c.routeMu.RLock()
			for _, k := range keys {
				if _, inRaw := c.rawPresence[k]; inRaw {
					continue
				}
				if rt, inRoutes := c.routes[k]; !inRoutes || rt.Record.Connected {
					candidateSet[k] = struct{}{}
				}
			}
			c.routeMu.RUnlock()
		}
	}

	if len(candidateSet) == 0 {
		return
	}

	workers := min(len(candidateSet), max(c.opt.ReconcileWorkers, 1))
	jobs := make(chan string, len(candidateSet))
	for thingID := range candidateSet {
		jobs <- thingID
	}
	close(jobs)

	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for thingID := range jobs {
				if ctx.Err() != nil {
					return
				}
				c.reconcileThing(ctx, thingID)
			}
		})
	}
	wg.Wait()
}

func (c *Connector) reconcileThing(ctx context.Context, thingID string) {
	if ctx.Err() != nil {
		return
	}
	if hook := c.reconcileBeforeHook.Load(); hook != nil {
		(*hook)(thingID)
	}
	entry, err := c.readKVLeader(ctx, BucketPresence, thingID)
	if err != nil || entry == nil || isKVDelete(entry.Header) {
		return
	}
	var rec PresenceRecord
	if err := json.Unmarshal(entry.Data, &rec); err != nil {
		return
	}
	if rec.ThingID == "" {
		rec.ThingID = thingID
	}
	curRev := entry.Sequence

	// Row 1: Already offline -> skip state cleanup (durable consumer handles delivery).
	if !rec.Connected && !rec.Pending {
		return
	}

	// Step 2: Re-check the authoritative owner/candidate lease directly in TIO_NODES.
	ownerStatus := c.checkOwnerLeaseStatus(ctx, rec.NodeID, rec.InstanceID)
	if ownerStatus != leaseStatusDead {
		// Row 3 (Pending candidate alive) or live committed owner, or transient read error -> skip.
		return
	}

	now := time.Now()
	var nextRec PresenceRecord

	if !rec.Pending {
		// Row 2: Committed online owner is dead -> CAS offline with node-lost.
		nextRec = PresenceRecord{
			ThingID:          thingID,
			NodeID:           rec.NodeID,
			InstanceID:       rec.InstanceID,
			ClientID:         rec.ClientID,
			Connected:        false,
			Pending:          false,
			Restored:         false,
			PrevOwner:        nil,
			ClaimVersion:     rec.ClaimVersion,
			Epoch:            c.nextEpoch(rec.Epoch),
			RemoteAddr:       rec.RemoteAddr,
			ConnectedAtUs:    rec.ConnectedAtUs,
			DisconnectedAtUs: now.UnixMicro(),
			DisconnectReason: DisconnectReasonNodeLost,
			UpdatedAtUs:      now.UnixMicro(),
		}
	} else {
		// Pending candidate is dead: inspect PrevOwner.
		if rec.PrevOwner != nil && rec.PrevOwner.NodeID != "" {
			prevStatus := c.checkOwnerLeaseStatus(ctx, rec.PrevOwner.NodeID, rec.PrevOwner.InstanceID)
			if prevStatus == leaseStatusUnknown {
				return
			}
			maxClaimVer := max(rec.ClaimVersion, rec.PrevOwner.ClaimVersion)
			nextEpoch := c.nextEpoch(max(rec.Epoch, rec.PrevOwner.Epoch))
			if prevStatus == leaseStatusAlive {
				// Row 4: Pending candidate dead, PrevOwner alive -> restore PrevOwner via Restored=true.
				nextRec = PresenceRecord{
					ThingID:       thingID,
					NodeID:        rec.PrevOwner.NodeID,
					InstanceID:    rec.PrevOwner.InstanceID,
					ClientID:      rec.PrevOwner.ClientID,
					Connected:     true,
					Pending:       false,
					Restored:      true,
					PrevOwner:     nil,
					ClaimVersion:  maxClaimVer,
					Epoch:         nextEpoch,
					RemoteAddr:    rec.PrevOwner.RemoteAddr,
					ConnectedAtUs: rec.PrevOwner.ConnectedAtUs,
					UpdatedAtUs:   now.UnixMicro(),
				}
			} else {
				// Row 5a: Both Pending candidate and PrevOwner dead -> offline with node-lost.
				nextRec = PresenceRecord{
					ThingID:          thingID,
					NodeID:           rec.PrevOwner.NodeID,
					InstanceID:       rec.PrevOwner.InstanceID,
					ClientID:         cmp.Or(rec.PrevOwner.ClientID, rec.ClientID),
					Connected:        false,
					Pending:          false,
					Restored:         false,
					PrevOwner:        nil,
					ClaimVersion:     maxClaimVer,
					Epoch:            nextEpoch,
					RemoteAddr:       cmp.Or(rec.PrevOwner.RemoteAddr, rec.RemoteAddr),
					ConnectedAtUs:    cmp.Or(rec.PrevOwner.ConnectedAtUs, rec.ConnectedAtUs),
					DisconnectedAtUs: now.UnixMicro(),
					DisconnectReason: DisconnectReasonNodeLost,
					UpdatedAtUs:      now.UnixMicro(),
				}
			}
		} else {
			// Row 5b: Pending candidate dead and no PrevOwner -> clean unfinished candidate
			// without emitting a spurious node-lost disconnect event.
			nextRec = PresenceRecord{
				ThingID:          thingID,
				NodeID:           rec.NodeID,
				InstanceID:       rec.InstanceID,
				ClientID:         rec.ClientID,
				Connected:        false,
				Pending:          false,
				Restored:         false,
				PrevOwner:        nil,
				ClaimVersion:     rec.ClaimVersion,
				Epoch:            c.nextEpoch(rec.Epoch),
				RemoteAddr:       rec.RemoteAddr,
				ConnectedAtUs:    rec.ConnectedAtUs,
				DisconnectedAtUs: now.UnixMicro(),
				DisconnectReason: "handshake aborted",
				UpdatedAtUs:      now.UnixMicro(),
			}
		}
	}

	if rec.NodeLost != nil && !nextRec.Connected {
		nextRec.restoreNodeLost(rec.NodeLost)
	}
	data, err := json.Marshal(nextRec)
	if err != nil {
		return
	}
	if _, err := c.updatePresenceCAS(ctx, thingID, data, curRev); err != nil {
		// CAS conflict means a device reconnected or another writer won; skip cleanly.
		if !isKVConflict(err) && ctx.Err() == nil {
			slog.Warn("reconciler CAS update failed", "nodeId", c.nodeID, "thingId", thingID, "rev", curRev, "error", err)
		}
	}
}

// --- Shared Durable JetStream Delivery for node-lost Offline Events ---

func (c *Connector) ensureNodeLostConsumer(ctx context.Context) (jetstream.Consumer, error) {
	if c.jsAPI == nil {
		return nil, errors.New("JetStream API unavailable")
	}
	streamName := "KV_" + BucketPresence
	opCtx, cancel := context.WithTimeout(ctx, c.kvOpTimeout())
	defer cancel()

	cons, err := c.jsAPI.Consumer(opCtx, streamName, ConsumerNodeLost)
	if err == nil {
		return cons, nil
	}
	if !errors.Is(err, jetstream.ErrConsumerNotFound) {
		return nil, err
	}

	ackWait := min(max(c.opt.LeaseTTL/2, 500*time.Millisecond), 10*time.Second)
	cfg := jetstream.ConsumerConfig{
		Name:          ConsumerNodeLost,
		Durable:       ConsumerNodeLost,
		FilterSubject: "$KV." + BucketPresence + ".>",
		AckPolicy:     jetstream.AckExplicitPolicy,
		DeliverPolicy: jetstream.DeliverAllPolicy,
		AckWait:       ackWait,
		MaxAckPending: 1024,
	}
	cons, err = c.jsAPI.CreateOrUpdateConsumer(opCtx, streamName, cfg)
	if err != nil {
		// Concurrent node may have just created it.
		if existing, gErr := c.jsAPI.Consumer(opCtx, streamName, ConsumerNodeLost); gErr == nil {
			return existing, nil
		}
		return nil, err
	}
	return cons, nil
}

func (c *Connector) startNodeLostDelivery(parentCtx, initCtx context.Context) (jetstream.MessagesContext, error) {
	if err := initCtx.Err(); err != nil {
		return nil, err
	}
	var iter jetstream.MessagesContext
	err := retryJetStreamInit(initCtx, ConsumerNodeLost, c.opt.PresenceReplicas, func(attemptCtx context.Context) error {
		cons, cErr := c.ensureNodeLostConsumer(attemptCtx)
		if cErr != nil {
			return cErr
		}
		it, mErr := cons.Messages(jetstream.PullMaxMessages(defaultNodeLostFetchBatch))
		if mErr != nil {
			return mErr
		}
		iter = it
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("init durable %s consumer: %w", ConsumerNodeLost, err)
	}
	if err := parentCtx.Err(); err != nil {
		if iter != nil {
			iter.Stop()
		}
		return nil, err
	}
	return iter, nil
}

func (c *Connector) runNodeLostDeliveryLoop(ctx context.Context, iter jetstream.MessagesContext) {
	loopCtx, loopCancel := context.WithCancel(ctx)
	defer loopCancel()
	go func() {
		select {
		case <-c.reconcileStopCh:
			loopCancel()
		case <-loopCtx.Done():
		}
	}()

	defer func() {
		if iter != nil {
			iter.Stop()
		}
	}()

	for {
		if loopCtx.Err() != nil {
			return
		}

		if iter == nil {
			cons, err := c.ensureNodeLostConsumer(loopCtx)
			if err != nil {
				if loopCtx.Err() == nil && !c.shuttingDown.Load() {
					slog.Warn("ensure durable node-lost consumer failed", "nodeId", c.nodeID, "error", err)
				}
				if !sleepContext(loopCtx, c.reconcileStopCh, 300*time.Millisecond) {
					return
				}
				continue
			}
			it, err := cons.Messages(jetstream.PullMaxMessages(defaultNodeLostFetchBatch))
			if err != nil {
				if loopCtx.Err() == nil && !c.shuttingDown.Load() {
					slog.Warn("open durable node-lost iterator failed", "nodeId", c.nodeID, "error", err)
				}
				if !sleepContext(loopCtx, c.reconcileStopCh, 300*time.Millisecond) {
					return
				}
				continue
			}
			iter = it
		}

		firstMsg, err := iter.Next(jetstream.NextContext(loopCtx))
		if err != nil {
			if loopCtx.Err() != nil || c.shuttingDown.Load() {
				return
			}
			if errors.Is(err, jetstream.ErrMsgIteratorClosed) {
				iter.Stop()
				iter = nil
				if !sleepContext(loopCtx, c.reconcileStopCh, 200*time.Millisecond) {
					return
				}
				continue
			}
			slog.Debug("durable node-lost iterator next error", "nodeId", c.nodeID, "error", err)
			iter.Stop()
			iter = nil
			if !sleepContext(loopCtx, c.reconcileStopCh, 300*time.Millisecond) {
				return
			}
			continue
		}

		msgs := make([]jetstream.Msg, 1, defaultNodeLostFetchBatch)
		msgs[0] = firstMsg
		// Coalesce burst arrivals into a single DB batch without adding steady-state latency.
		for len(msgs) < defaultNodeLostFetchBatch && loopCtx.Err() == nil {
			m, nErr := iter.Next(jetstream.NextMaxWait(10 * time.Millisecond))
			if nErr != nil {
				break
			}
			msgs = append(msgs, m)
		}

		_, _, active, leaseCtx := c.currentLeaseWithCtx()
		if !active {
			// Self-fenced node must not process/commit durable deliveries; let
			// healthy nodes take them immediately.
			for _, m := range msgs {
				_ = m.NakWithDelay(300 * time.Millisecond)
			}
			continue
		}

		batchCtx, batchCancel := context.WithCancel(leaseCtx)
		stopCancel := context.AfterFunc(loopCtx, batchCancel)
		c.processNodeLostBatch(batchCtx, msgs)
		stopCancel()
		batchCancel()
	}
}

type nodeLostDeliveryItem struct {
	msg     jetstream.Msg
	thingID string
	rec     PresenceRecord
	kvRev   uint64
	ci      connector.ClientInfo
}

func (c *Connector) processNodeLostBatch(ctx context.Context, msgs []jetstream.Msg) {

	prefix := "$KV." + BucketPresence + "."
	deliverList := make([]nodeLostDeliveryItem, 0, len(msgs))

	for _, msg := range msgs {
		if isKVDelete(msg.Headers()) {
			_ = msg.Ack()
			continue
		}

		var rec PresenceRecord
		if err := json.Unmarshal(msg.Data(), &rec); err != nil {
			_ = msg.Ack()
			continue
		}
		if rec.Connected || rec.Pending || rec.DisconnectReason != DisconnectReasonNodeLost {
			_ = msg.Ack()
			continue
		}

		thingID := rec.ThingID
		if thingID == "" {
			thingID = strings.TrimPrefix(msg.Subject(), prefix)
		}
		if thingID == "" {
			_ = msg.Ack()
			continue
		}

		meta, err := msg.Metadata()
		if err != nil {
			_ = msg.NakWithDelay(300 * time.Millisecond)
			continue
		}
		kvRev := meta.Sequence.Stream

		// Re-verify authoritative KV state before delivery: skip obsolete
		// node-lost events already superseded by a newer online/reconnect record.
		latestEntry, err := c.readKVLeader(ctx, BucketPresence, thingID)
		if err != nil {
			_ = msg.NakWithDelay(300 * time.Millisecond)
			continue
		}
		if latestEntry == nil || isKVDelete(latestEntry.Header) || latestEntry.Sequence > kvRev {
			// A provisional reconnect carries the offline result and republishes it
			// with the original identity if it cannot complete.
			_ = msg.Ack()
			continue
		}
		if latestEntry.Sequence != kvRev {
			_ = msg.NakWithDelay(300 * time.Millisecond)
			continue
		}

		ci := RouteEntry{Record: rec, KVRev: kvRev}.toClientInfo()
		deliverList = append(deliverList, nodeLostDeliveryItem{
			msg:     msg,
			thingID: thingID,
			rec:     rec,
			kvRev:   kvRev,
			ci:      ci,
		})
	}

	if len(deliverList) == 0 {
		return
	}

	// Step 1: Synchronously batch-commit DB conn_status guarded by (Epoch, Revision).
	// shadow.Repository keys conn_status rows by ClientId == thingId.
	dbBatch := make([]connector.ClientInfo, len(deliverList))
	for i, item := range deliverList {
		dbCI := item.ci
		dbCI.ClientId = item.thingID
		dbBatch[i] = dbCI
	}
	dbCtx, dbCancel := context.WithTimeout(ctx, max(c.kvOpTimeout(), 5*time.Second))
	dbErr := c.syncPresenceWrite(dbCtx, dbBatch)
	dbCancel()
	if dbErr != nil {
		slog.Warn("durable node-lost DB batch commit failed; will redeliver",
			"nodeId", c.nodeID, "count", len(deliverList), "error", dbErr)
		for _, item := range deliverList {
			_ = item.msg.NakWithDelay(500 * time.Millisecond)
		}
		return
	}

	// Step 2: Publish each external presence event to TIO_MQTT with a
	// deterministic MsgID (thingId + kvRev) and wait for PubAck before Acking.
	for _, item := range deliverList {
		payload, _, mErr := c.local.MarshalPresenceEvent(item.ci)
		if mErr != nil {
			slog.Error("marshal node-lost presence event failed", "thingId", item.thingID, "error", mErr)
			_ = item.msg.NakWithDelay(500 * time.Millisecond)
			continue
		}

		if hook := c.nodeLostPublishHook.Load(); hook != nil {
			if hErr := (*hook)(item.thingID, item.kvRev); hErr != nil {
				_ = item.msg.NakWithDelay(200 * time.Millisecond)
				continue
			}
		}

		subject := "tio." + item.thingID + ".presence"
		eventRev := item.kvRev
		if item.rec.NodeLost != nil {
			eventRev = item.rec.NodeLost.Revision
		}
		msgID := fmt.Sprintf("node-lost:%s:%d", item.thingID, eventRev)
		pubCtx, pubCancel := context.WithTimeout(ctx, c.kvOpTimeout())
		_, pubErr := c.jsAPI.Publish(pubCtx, subject, payload, jetstream.WithMsgID(msgID))
		pubCancel()
		if pubErr != nil {
			slog.Warn("publish durable node-lost event to TIO_MQTT failed; will redeliver",
				"nodeId", c.nodeID, "thingId", item.thingID, "rev", item.kvRev, "error", pubErr)
			_ = item.msg.NakWithDelay(500 * time.Millisecond)
			continue
		}

		// Optionally emit local non-retained simple MQTT presence in "event" mode.
		c.local.PublishLocalSimplePresence(item.thingID, payload)

		if ackErr := item.msg.Ack(); ackErr != nil {
			slog.Warn("ack durable node-lost message failed", "nodeId", c.nodeID, "thingId", item.thingID, "error", ackErr)
		}
	}
}

func sleepContext(ctx context.Context, stopCh <-chan struct{}, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-stopCh:
		return false
	case <-t.C:
		return true
	}
}
