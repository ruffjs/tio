package cluster

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/nats-io/nats.go"

	"ruff.io/tio/connector/mqtt/embed"
)

const defaultRetainedApplyTimeout = 3 * time.Second

type retainedEnvelope struct {
	Topic             string               `json:"topic"`
	Payload           []byte               `json:"payload"`
	Qos               *uint8               `json:"qos,omitzero"`
	PayloadFormatFlag bool                 `json:"payloadFormatFlag,omitzero"`
	PayloadFormat     byte                 `json:"payloadFormat,omitzero"`
	ContentType       string               `json:"contentType,omitempty"`
	ResponseTopic     string               `json:"responseTopic,omitempty"`
	CorrelationData   []byte               `json:"correlationData,omitempty"`
	UserProperties    []embed.UserProperty `json:"userProperties,omitempty"`
	CreatedUnix       int64                `json:"createdUnix,omitzero"`
	ExpiresAtUnix     int64                `json:"expiresAtUnix,omitzero"`
	OriginNodeID      string               `json:"originNodeId,omitempty"`
	OriginInstance    string               `json:"originInstance,omitempty"`
	ClientOriginated  bool                 `json:"clientOriginated,omitzero"`
	PresenceConnected bool                 `json:"presenceConnected,omitzero"`
	PresenceEpoch     int64                `json:"presenceEpoch,omitzero"`
	PresenceRevision  uint64               `json:"presenceRevision,omitzero"`
	UpdatedAtUs       int64                `json:"updatedAtUs"`
}

// effectiveQoS returns the stored MQTT QoS (0, 1, or 2), defaulting legacy
// TIO_RETAINED entries written without the qos field to QoS 1 while preserving
// explicit QoS 0.
func (e retainedEnvelope) effectiveQoS() byte {
	if e.Qos == nil || *e.Qos > 2 {
		return 1
	}
	return *e.Qos
}

func (e retainedEnvelope) toRetainedMeta() embed.RetainedMeta {
	return embed.RetainedMeta{
		Qos:               e.effectiveQoS(),
		PayloadFormatFlag: e.PayloadFormatFlag,
		PayloadFormat:     e.PayloadFormat,
		ContentType:       e.ContentType,
		ResponseTopic:     e.ResponseTopic,
		CorrelationData:   e.CorrelationData,
		UserProperties:    e.UserProperties,
		CreatedUnix:       e.CreatedUnix,
		ExpiresAtUnix:     e.ExpiresAtUnix,
	}
}

type retainedLocalState struct {
	appliedRev    uint64
	presenceEpoch int64
	presenceRev   uint64
	syncGen       uint64
	lastErrRev    uint64
	lastErr       error
}

// PublishRetained treats TIO_RETAINED KV as authoritative: it commits the put
// or delete marker to KV first, propagates KV errors without mutating local
// state, and waits for the TIO_RETAINED watcher to serially apply that exact
// KV revision (or newer) to the local comqtt broker.
func (c *Connector) PublishRetained(topic string, payload []byte) error {
	meta := embed.RetainedMeta{Qos: 1, CreatedUnix: time.Now().Unix()}
	if len(payload) == 0 {
		delRev, err := c.deleteRetainedKV(topic, meta, false)
		if err != nil {
			return fmt.Errorf("delete retained %q in %s: %w", topic, BucketRetained, err)
		}
		if err := c.waitRetainedApplied(topic, delRev); err != nil {
			return fmt.Errorf("wait local retained delete %q rev=%d: %w", topic, delRev, err)
		}
		return nil
	}

	rev, err := c.putRetainedKV(topic, payload, meta, false, false, 0, 0)
	if err != nil {
		return fmt.Errorf("put retained %q in %s: %w", topic, BucketRetained, err)
	}
	if err := c.waitRetainedApplied(topic, rev); err != nil {
		return fmt.Errorf("wait local retained apply %q rev=%d: %w", topic, rev, err)
	}
	return nil
}

// OnRetainedPublish implements embed.ClusterExtension.
// It synchronously intercepts non-inline MQTT retained publishes/deletes BEFORE
// comqtt updates its local retained index, commits to authoritative
// TIO_RETAINED KV with the publisher's original QoS, transferable MQTT 5
// properties, and absolute expiry timestamp, and waits for the single-goroutine
// TIO_RETAINED watcher to apply that revision (or newer) to the local index.
func (c *Connector) OnRetainedPublish(topic string, payload []byte, meta embed.RetainedMeta) error {
	if c.stopping.Load() || !c.started.Load() {
		return errors.New("cluster connector not ready")
	}
	if len(payload) == 0 {
		delRev, err := c.deleteRetainedKV(topic, meta, true)
		if err != nil {
			return fmt.Errorf("delete client retained %q in %s: %w", topic, BucketRetained, err)
		}
		if err := c.waitRetainedApplied(topic, delRev); err != nil {
			return fmt.Errorf("wait client retained delete %q rev=%d: %w", topic, delRev, err)
		}
		return nil
	}

	rev, err := c.putRetainedKV(topic, payload, meta, true, false, 0, 0)
	if err != nil {
		return fmt.Errorf("put client retained %q in %s: %w", topic, BucketRetained, err)
	}
	if err := c.waitRetainedApplied(topic, rev); err != nil {
		return fmt.Errorf("wait client retained apply %q rev=%d: %w", topic, rev, err)
	}
	return nil
}

func (c *Connector) putRetainedKV(
	topic string,
	payload []byte,
	meta embed.RetainedMeta,
	clientOriginated bool,
	presenceConnected bool,
	presenceEpoch int64,
	presenceRev uint64,
) (uint64, error) {
	kv := c.getRetainedKV()
	if kv == nil {
		return 0, errors.New("TIO_RETAINED KV unavailable")
	}
	key := EncodeRetainedKey(topic)
	env := retainedEnvelope{
		Topic:             topic,
		Payload:           payload,
		Qos:               new(meta.Qos),
		PayloadFormatFlag: meta.PayloadFormatFlag,
		PayloadFormat:     meta.PayloadFormat,
		ContentType:       meta.ContentType,
		ResponseTopic:     meta.ResponseTopic,
		CorrelationData:   meta.CorrelationData,
		UserProperties:    meta.UserProperties,
		CreatedUnix:       meta.CreatedUnix,
		ExpiresAtUnix:     meta.ExpiresAtUnix,
		OriginNodeID:      c.nodeID,
		OriginInstance:    c.instanceID,
		ClientOriginated:  clientOriginated,
		PresenceConnected: presenceConnected,
		PresenceEpoch:     presenceEpoch,
		PresenceRevision:  presenceRev,
		UpdatedAtUs:       time.Now().UnixMicro(),
	}
	data, err := json.Marshal(env)
	if err != nil {
		return 0, fmt.Errorf("marshal retained envelope: %w", err)
	}
	return kv.Put(key, data)
}

// deleteRetainedKV writes a native NATS KV DEL marker directly via JetStream so
// kv.Get still reports ErrKeyNotFound and the caller receives the exact
// JetStream stream sequence (revision) of THIS delete operation. Attaching the
// internal retainedEnvelope metadata lets live watchers distinguish server vs.
// device clears, preserve original QoS/properties, deduplicate the origin node
// for device clears, and keep startup snapshots index-only.
func (c *Connector) deleteRetainedKV(topic string, meta embed.RetainedMeta, clientOriginated bool) (uint64, error) {
	kv := c.getRetainedKV()
	if kv == nil {
		return 0, errors.New("TIO_RETAINED KV unavailable")
	}
	if c.js == nil {
		return 0, errors.New("cluster JetStream unavailable")
	}
	env := retainedEnvelope{
		Topic:             topic,
		Qos:               new(meta.Qos),
		PayloadFormatFlag: meta.PayloadFormatFlag,
		PayloadFormat:     meta.PayloadFormat,
		ContentType:       meta.ContentType,
		ResponseTopic:     meta.ResponseTopic,
		CorrelationData:   meta.CorrelationData,
		UserProperties:    meta.UserProperties,
		CreatedUnix:       meta.CreatedUnix,
		ExpiresAtUnix:     meta.ExpiresAtUnix,
		OriginNodeID:      c.nodeID,
		OriginInstance:    c.instanceID,
		ClientOriginated:  clientOriginated,
		UpdatedAtUs:       time.Now().UnixMicro(),
	}
	data, err := json.Marshal(env)
	if err != nil {
		return 0, fmt.Errorf("marshal retained delete envelope: %w", err)
	}
	key := EncodeRetainedKey(topic)
	msg := nats.NewMsg("$KV." + BucketRetained + "." + key)
	msg.Header.Set("KV-Operation", "DEL")
	msg.Data = data

	ctx, cancel := context.WithTimeout(context.Background(), c.kvOpTimeout())
	defer cancel()
	ack, err := c.js.PublishMsg(msg, nats.Context(ctx))
	if err != nil {
		return 0, err
	}
	return ack.Sequence, nil
}

func (c *Connector) waitRetainedApplied(topic string, targetRev uint64) error {
	if targetRev == 0 {
		return nil
	}
	c.retainedMu.Lock()
	timeout := c.retainedApplyTimeout
	if timeout <= 0 {
		timeout = defaultRetainedApplyTimeout
	}
	c.retainedMu.Unlock()

	deadline := time.NewTimer(timeout)
	defer deadline.Stop()

	for {
		c.retainedMu.Lock()
		st := c.retainedMeta[topic]
		if st.appliedRev >= targetRev {
			c.retainedMu.Unlock()
			return nil
		}
		if st.lastErr != nil && st.lastErrRev >= targetRev {
			err := st.lastErr
			c.retainedMu.Unlock()
			return fmt.Errorf("local retained apply rev=%d failed: %w", st.lastErrRev, err)
		}
		ch := c.retainedNotify
		c.retainedMu.Unlock()

		select {
		case <-ch:
		case <-c.stopCh:
			return errors.New("cluster connector stopped")
		case <-deadline.C:
			return context.DeadlineExceeded
		}
	}
}

func (c *Connector) notifyRetainedLocked() {
	close(c.retainedNotify)
	c.retainedNotify = make(chan struct{})
}

func (c *Connector) applyLocalRetained(topic string, payload []byte, meta embed.RetainedMeta, indexOnly bool) error {
	c.retainedMu.Lock()
	override := c.localRetainedApplier
	c.retainedMu.Unlock()
	if override != nil {
		return override(topic, payload, indexOnly)
	}
	if indexOnly {
		return c.local.SetLocalRetainedOnlyWithMeta(topic, payload, meta)
	}
	return c.local.PublishRetainedWithMeta(topic, payload, meta)
}

// syncPresenceRetained updates $iothub/things/{id}/presence in TIO_RETAINED
// using CAS so a stale presence event cannot overwrite a newer owner's snapshot.
// The TIO_RETAINED watcher then applies the winning entry serially by KV revision.
func (c *Connector) syncPresenceRetained(topic string, payload []byte, connected bool, epoch int64, rev uint64) {
	kv := c.getRetainedKV()
	if kv == nil || topic == "" {
		return
	}
	key := EncodeRetainedKey(topic)
	env := retainedEnvelope{
		Topic:             topic,
		Payload:           payload,
		Qos:               new(uint8(1)),
		OriginNodeID:      c.nodeID,
		OriginInstance:    c.instanceID,
		PresenceConnected: connected,
		PresenceEpoch:     epoch,
		PresenceRevision:  rev,
		UpdatedAtUs:       time.Now().UnixMicro(),
	}
	data, err := json.Marshal(env)
	if err != nil {
		slog.Error("marshal presence retained envelope", "topic", topic, "error", err)
		return
	}

	for attempt := range 8 {
		entry, err := kv.Get(key)
		if err != nil {
			if errors.Is(err, nats.ErrKeyNotFound) {
				if _, cErr := kv.Create(key, data); cErr == nil {
					return
				} else if isKVConflict(cErr) {
					sleepJitter(attempt)
					continue
				} else {
					slog.Warn("create presence retained KV failed", "topic", topic, "error", cErr)
					return
				}
			}
			slog.Warn("get presence retained KV failed", "topic", topic, "error", err)
			return
		}

		var existing retainedEnvelope
		if uErr := json.Unmarshal(entry.Value(), &existing); uErr == nil {
			if isNewerVersion(existing.PresenceRevision, existing.PresenceEpoch, rev, epoch) {
				return
			}
		}

		if _, uErr := kv.Update(key, data, entry.Revision()); uErr == nil {
			return
		} else if isKVConflict(uErr) {
			sleepJitter(attempt)
			continue
		} else {
			slog.Warn("update presence retained KV failed", "topic", topic, "error", uErr)
			return
		}
	}
}

// deletePresenceRetainedIfNotNewer removes a thing's retained presence only if
// no newer online owner (PresenceConnected && PresenceEpoch > cutoffEpoch) has
// written it since Remove began. Watcher propagates the deletion locally.
func (c *Connector) deletePresenceRetainedIfNotNewer(topic string, cutoffEpoch int64) {
	kv := c.getRetainedKV()
	if kv == nil {
		return
	}
	key := EncodeRetainedKey(topic)
	entry, err := kv.Get(key)
	if err != nil {
		return
	}
	var existing retainedEnvelope
	if uErr := json.Unmarshal(entry.Value(), &existing); uErr == nil {
		if existing.PresenceConnected && existing.PresenceEpoch > cutoffEpoch {
			return
		}
	}
	if err := kv.Delete(key, nats.LastRevision(entry.Revision())); err != nil {
		if !errors.Is(err, nats.ErrKeyRevisionMismatch) && !errors.Is(err, nats.ErrKeyNotFound) {
			slog.Warn("delete presence retained KV failed", "topic", topic, "error", err)
		}
	}
}

func (c *Connector) startRetainedWatcher(parentCtx, initCtx context.Context) error {
	if err := initCtx.Err(); err != nil {
		return err
	}
	kv := c.getRetainedKV()
	if kv == nil {
		return errors.New("TIO_RETAINED KV not initialized")
	}

	initialSynced := make(chan struct{})
	var initialOnce sync.Once
	markSynced := func() {
		initialOnce.Do(func() { close(initialSynced) })
	}

	watcher, err := watchAllBounded(parentCtx, initCtx, kv)
	if err != nil {
		return fmt.Errorf("watch TIO_RETAINED: %w", err)
	}

	c.bgWG.Go(func() {
		c.runRetainedWatcherLoop(parentCtx, watcher, markSynced)
	})

	select {
	case <-initialSynced:
		return initCtx.Err()
	case <-initCtx.Done():
		return fmt.Errorf("timeout waiting for TIO_RETAINED initial sync: %w", initCtx.Err())
	case <-parentCtx.Done():
		return parentCtx.Err()
	}
}

func (c *Connector) runRetainedWatcherLoop(ctx context.Context, watcher nats.KeyWatcher, onInitialSync func()) {
	var syncGen uint64 = 1
	for {
		if watcher != nil {
			c.consumeRetainedWatcher(ctx, watcher, syncGen, onInitialSync)
			_ = watcher.Stop()
			watcher = nil
		}
		select {
		case <-ctx.Done():
			return
		case <-c.stopCh:
			return
		case <-time.After(500 * time.Millisecond):
		}

		kv := c.getRetainedKV()
		if kv == nil {
			continue
		}
		next, err := kv.WatchAll(nats.Context(ctx))
		if err != nil {
			slog.Warn("recreate TIO_RETAINED watcher failed", "nodeId", c.nodeID, "error", err)
			continue
		}
		syncGen++
		watcher = next
	}
}

func (c *Connector) waitRetainedWatcherGate(ctx context.Context) bool {
	c.retainedWatcherGate.Lock()
	ch := c.retainedWatcherBlock
	c.retainedWatcherGate.Unlock()
	if ch == nil {
		return true
	}
	select {
	case <-ch:
		return true
	case <-ctx.Done():
		return false
	case <-c.stopCh:
		return false
	}
}

func (c *Connector) consumeRetainedWatcher(ctx context.Context, watcher nats.KeyWatcher, syncGen uint64, onInitialSync func()) {
	inSnapshot := true
	updates := watcher.Updates()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.stopCh:
			return
		case entry, ok := <-updates:
			if !ok {
				return
			}
			if !c.waitRetainedWatcherGate(ctx) {
				return
			}
			if entry == nil {
				if inSnapshot {
					inSnapshot = false
					if syncGen > 1 {
						c.pruneStaleRetained(syncGen)
					}
					onInitialSync()
				}
				continue
			}
			c.applyRetainedWatchEntry(entry, syncGen, inSnapshot)
		}
	}
}

func (c *Connector) pruneStaleRetained(syncGen uint64) {
	var stale []string
	c.retainedMu.Lock()
	for topic, st := range c.retainedMeta {
		if st.syncGen < syncGen {
			stale = append(stale, topic)
			delete(c.retainedMeta, topic)
		}
	}
	c.notifyRetainedLocked()
	c.retainedMu.Unlock()

	for _, topic := range stale {
		_ = c.applyLocalRetained(topic, nil, embed.RetainedMeta{}, true)
	}
}

func (c *Connector) applyRetainedWatchEntry(entry nats.KeyValueEntry, syncGen uint64, inSnapshot bool) {
	rev := entry.Revision()

	switch entry.Operation() {
	case nats.KeyValueDelete, nats.KeyValuePurge:
		topic, err := DecodeRetainedKey(entry.Key())
		if err != nil {
			slog.Warn("decode deleted retained key failed", "key", entry.Key(), "error", err)
			return
		}
		c.retainedMu.Lock()
		st := c.retainedMeta[topic]
		if rev <= st.appliedRev {
			if syncGen > st.syncGen {
				st.syncGen = syncGen
				c.retainedMeta[topic] = st
			}
			c.retainedMu.Unlock()
			return
		}
		c.retainedMu.Unlock()

		meta := embed.RetainedMeta{}
		indexOnly := true
		if !inSnapshot && len(entry.Value()) > 0 {
			var env retainedEnvelope
			if err := json.Unmarshal(entry.Value(), &env); err == nil {
				meta = env.toRetainedMeta()
				// On live stream, forward an empty retained PUBLISH to existing
				// subscribers unless this node already delivered the device's
				// original empty PUBLISH via OnPublished, or the message expired.
				isOriginClientClear := env.ClientOriginated && env.OriginInstance != "" && env.OriginInstance == c.instanceID
				isExpired := env.ExpiresAtUnix > 0 && env.ExpiresAtUnix <= time.Now().Unix()
				if !isOriginClientClear && !isExpired {
					indexOnly = false
				}
			}
		}

		if err := c.applyLocalRetained(topic, nil, meta, indexOnly); err != nil {
			slog.Warn("delete local retained failed; keeping appliedRev unchanged",
				"nodeId", c.nodeID, "topic", topic, "rev", rev, "error", err)
			c.retainedMu.Lock()
			st = c.retainedMeta[topic]
			st.lastErrRev = rev
			st.lastErr = err
			c.retainedMeta[topic] = st
			c.notifyRetainedLocked()
			c.retainedMu.Unlock()
			return
		}

		c.retainedMu.Lock()
		st = c.retainedMeta[topic]
		if rev > st.appliedRev {
			st.appliedRev = rev
		}
		if rev >= st.lastErrRev {
			st.lastErr = nil
			st.lastErrRev = 0
		}
		st.syncGen = syncGen
		c.retainedMeta[topic] = st
		c.notifyRetainedLocked()
		c.retainedMu.Unlock()
		return
	}

	var env retainedEnvelope
	if err := json.Unmarshal(entry.Value(), &env); err != nil {
		slog.Warn("unmarshal TIO_RETAINED entry failed", "key", entry.Key(), "error", err)
		return
	}
	if env.Topic == "" {
		topic, err := DecodeRetainedKey(entry.Key())
		if err != nil {
			return
		}
		env.Topic = topic
	}

	c.retainedMu.Lock()
	st := c.retainedMeta[env.Topic]
	if rev <= st.appliedRev {
		if syncGen > st.syncGen {
			st.syncGen = syncGen
			c.retainedMeta[env.Topic] = st
		}
		c.retainedMu.Unlock()
		return
	}
	if env.PresenceEpoch > 0 && isNewerVersion(st.presenceRev, st.presenceEpoch, env.PresenceRevision, env.PresenceEpoch) {
		st.appliedRev = rev
		st.syncGen = syncGen
		if rev >= st.lastErrRev {
			st.lastErr = nil
			st.lastErrRev = 0
		}
		c.retainedMeta[env.Topic] = st
		c.notifyRetainedLocked()
		c.retainedMu.Unlock()
		return
	}
	c.retainedMu.Unlock()

	// Drop already-expired retained entries (e.g. during restart snapshot or
	// delayed delivery) so they are never replayed or re-timed.
	payload := env.Payload
	meta := env.toRetainedMeta()
	indexOnly := inSnapshot ||
		(env.ClientOriginated && env.OriginInstance != "" && env.OriginInstance == c.instanceID)
	if env.ExpiresAtUnix > 0 && env.ExpiresAtUnix <= time.Now().Unix() {
		payload = nil
		meta = embed.RetainedMeta{}
		indexOnly = true
	}

	if err := c.applyLocalRetained(env.Topic, payload, meta, indexOnly); err != nil {
		slog.Warn("apply retained message locally failed; keeping appliedRev unchanged",
			"nodeId", c.nodeID, "topic", env.Topic, "rev", rev, "error", err)
		c.retainedMu.Lock()
		st = c.retainedMeta[env.Topic]
		st.lastErrRev = rev
		st.lastErr = err
		c.retainedMeta[env.Topic] = st
		c.notifyRetainedLocked()
		c.retainedMu.Unlock()
		return
	}

	c.retainedMu.Lock()
	st = c.retainedMeta[env.Topic]
	if rev > st.appliedRev {
		st.appliedRev = rev
	}
	if rev >= st.lastErrRev {
		st.lastErr = nil
		st.lastErrRev = 0
	}
	st.syncGen = syncGen
	if env.PresenceEpoch > 0 && isNewerVersion(env.PresenceRevision, env.PresenceEpoch, st.presenceRev, st.presenceEpoch) {
		st.presenceEpoch = env.PresenceEpoch
		st.presenceRev = env.PresenceRevision
	}
	c.retainedMeta[env.Topic] = st
	c.notifyRetainedLocked()
	c.retainedMu.Unlock()
}
