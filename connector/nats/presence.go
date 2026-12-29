package nats

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"ruff.io/tio/connector"
	"ruff.io/tio/metrics"

	server "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

const (
	presenceKVBucket                 = "TIO_PRESENCE"
	presenceKeyPrefix                = "presence."
	externalReconcileLeaseKey        = "leader.reconcile"
	reconcileInterval                = 10 * time.Second
	defaultExternalReconcileInterval = 30 * time.Second
	systemRequestTimeout  = 2 * time.Second
	systemResponseQuiet   = 200 * time.Millisecond
	sysConnectSubj        = "$SYS.ACCOUNT." + AppAccountName + ".CONNECT"
	sysDisconnectSubj     = "$SYS.ACCOUNT." + AppAccountName + ".DISCONNECT"
	controlDisconnectSubj = "$tio.control.disconnect"

	presenceEventShards   = 64
	presenceEventShardCap = 2048
	presenceMqttShards    = 32
	presenceMqttShardCap  = 2048
)

type localConnInfo struct {
	cid        uint64
	mqttClient string
	ip         string
}

type localConnShard struct {
	mu    sync.RWMutex
	conns map[string]map[uint64]localConnInfo
}

type pendingPresenceEntry struct {
	reason string
	gen    uint64
}

type presenceEventJob struct {
	thingId    string
	reason     string
	client     sysClientInfo
	serverName string
	serverID   string
	isConnect  bool
}

type presencePublishJob struct {
	thingId   string
	payload   []byte
	retained  bool
	clearOnly bool
	done      chan struct{}
}

func presenceShardIndex(thingId string, shards int) int {
	var h uint32 = 2166136261
	for i := range len(thingId) {
		h ^= uint32(thingId[i])
		h *= 16777619
	}
	return int(h % uint32(shards))
}

type PresenceRecord struct {
	ThingId     string `json:"thingId"`
	Connected   bool   `json:"connected"`
	ServerId    string `json:"serverId"`
	ClientId    string `json:"clientId"`
	RemoteAddr  string `json:"remoteAddr"`
	TimestampUs int64  `json:"timestampUs"`
	InstanceId  string `json:"instanceId,omitempty"`
	ConnId      uint64 `json:"connId,omitempty"`
}

type sysClientInfo struct {
	User       string `json:"user,omitzero"`
	Name       string `json:"name,omitzero"`
	Host       string `json:"host,omitzero"`
	ID         uint64 `json:"id,omitzero"`
	Account    string `json:"acc,omitzero"`
	Server     string `json:"server,omitzero"`
	MQTTClient string `json:"client_id,omitzero"`
	Kind       string `json:"kind,omitzero"`
	ClientType string `json:"client_type,omitzero"`
}

type sysServerInfo struct {
	Name string `json:"name"`
	ID   string `json:"id"`
}

type sysConnectEvent struct {
	Server sysServerInfo `json:"server"`
	Client sysClientInfo `json:"client"`
}

type sysDisconnectEvent struct {
	Server sysServerInfo `json:"server"`
	Client sysClientInfo `json:"client"`
	Reason string        `json:"reason"`
}

func (c *Connector) presenceReplicas() int {
	if c.isExternal() {
		return max(1, c.cfg.External.PresenceReplicas)
	}
	return c.cfg.Server.PresenceReplicas
}

func (c *Connector) initPresence() error {
	var kv nats.KeyValue
	if err := retryStartup(c.ctx, startupRetryTimeout, startupRetryInterval, func() error {
		var err error
		kv, err = c.js.CreateKeyValue(&nats.KeyValueConfig{
			Bucket:   presenceKVBucket,
			History:  5,
			Replicas: c.presenceReplicas(),
		})
		if err != nil && c.ctx.Err() == nil {
			slog.Warn("create presence KV bucket failed, retrying", "error", err)
		}
		return err
	}); err != nil {
		return fmt.Errorf("create presence KV bucket: %w", err)
	}
	c.kv = kv

	ctx := c.ctx
	pub := c.mqttPub

	for i := range presenceEventShards {
		ch := make(chan presenceEventJob, presenceEventShardCap)
		c.presenceEventChs[i] = ch
		c.presenceEventWg.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case job := <-ch:
					if c.isExternal() {
						c.processExternalPresenceEvent(job)
					} else {
						c.processPresenceEvent(job)
					}
				}
			}
		})
	}

	for i := range presenceMqttShards {
		ch := make(chan presencePublishJob, presenceMqttShardCap)
		c.presencePubChs[i] = ch
		c.presencePubWg.Go(func() {
			for {
				select {
				case <-ctx.Done():
					return
				case job := <-ch:
					if job.clearOnly {
						if err := publishWith(pub, connector.TopicPresence(job.thingId), 1, true, nil); err != nil {
							if ctx.Err() == nil {
								slog.Error("clear retained presence via MQTT", "thingId", job.thingId, "error", err)
							}
						}
						if job.done != nil {
							close(job.done)
						}
						continue
					}
					if err := publishWith(pub, connector.TopicPresenceEvent(job.thingId), 1, false, job.payload); err != nil {
						if ctx.Err() == nil {
							slog.Error("publish presence event via MQTT", "thingId", job.thingId, "error", err)
						}
					}
					if job.retained {
						if err := publishWith(pub, connector.TopicPresence(job.thingId), 1, true, job.payload); err != nil {
							if ctx.Err() == nil {
								slog.Error("publish retained presence via MQTT", "thingId", job.thingId, "error", err)
							}
						}
					}
					if job.done != nil {
						close(job.done)
					}
				}
			}
		})
	}

	var (
		connectSub    *nats.Subscription
		disconnectSub *nats.Subscription
		err           error
	)
	if c.isExternal() {
		connectSub, err = c.sysConn.QueueSubscribe(sysConnectSubj, "tio-presence", c.enqueueExternalConnectEvent)
		if err != nil {
			return fmt.Errorf("queue-subscribe connect events: %w", err)
		}
		disconnectSub, err = c.sysConn.QueueSubscribe(sysDisconnectSubj, "tio-presence", c.enqueueExternalDisconnectEvent)
		if err != nil {
			_ = connectSub.Unsubscribe()
			return fmt.Errorf("queue-subscribe disconnect events: %w", err)
		}
	} else {
		connectSub, err = c.sysConn.Subscribe(sysConnectSubj, c.enqueueConnectEvent)
		if err != nil {
			return fmt.Errorf("subscribe connect events: %w", err)
		}
		disconnectSub, err = c.sysConn.Subscribe(sysDisconnectSubj, c.enqueueDisconnectEvent)
		if err != nil {
			_ = connectSub.Unsubscribe()
			return fmt.Errorf("subscribe disconnect events: %w", err)
		}
	}
	c.sysConnectSub = connectSub
	c.sysDisconnectSub = disconnectSub
	if err := c.sysConn.Flush(); err != nil {
		return fmt.Errorf("flush presence subscriptions: %w", err)
	}

	c.presenceReconcileWg.Go(func() {
		c.startReconciliation(ctx)
	})

	return nil
}

func (c *Connector) enqueueExternalConnectEvent(msg *nats.Msg) {
	var evt sysConnectEvent
	if err := json.Unmarshal(msg.Data, &evt); err != nil {
		slog.Error("parse external connect event", "error", err)
		return
	}
	thingId := evt.Client.User
	if thingId == "" || strings.HasPrefix(thingId, "$") {
		return
	}
	evt.Client.Server = evt.Server.Name
	c.enqueuePresenceEvent(presenceEventJob{
		thingId:    thingId,
		client:     evt.Client,
		serverName: evt.Server.Name,
		serverID:   evt.Server.ID,
		isConnect:  true,
	})
}

func (c *Connector) enqueueExternalDisconnectEvent(msg *nats.Msg) {
	var evt sysDisconnectEvent
	if err := json.Unmarshal(msg.Data, &evt); err != nil {
		slog.Error("parse external disconnect event", "error", err)
		return
	}
	thingId := evt.Client.User
	if thingId == "" || strings.HasPrefix(thingId, "$") {
		return
	}
	evt.Client.Server = evt.Server.Name
	c.enqueuePresenceEvent(presenceEventJob{
		thingId:    thingId,
		reason:     evt.Reason,
		client:     evt.Client,
		serverName: evt.Server.Name,
		serverID:   evt.Server.ID,
		isConnect:  false,
	})
}

func (c *Connector) initControl() error {
	_, err := c.natsConn.Subscribe(controlDisconnectSubj, func(msg *nats.Msg) {
		var req controlDisconnectRequest
		if err := json.Unmarshal(msg.Data, &req); err != nil {
			return
		}
		// In a cluster, all servers receive this message, but only the owner should respond.
		if req.ServerId != c.cfg.Server.ServerName {
			return
		}

		closed, err := c.disconnectLocal(req.ThingId, true)
		resp := controlDisconnectResponse{Disconnected: err == nil && (closed || req.AllowAbsent)}
		if err != nil {
			resp.Error = err.Error()
		} else if !resp.Disconnected {
			resp.Error = fmt.Sprintf("no connection found for %q on server %q", req.ThingId, req.ServerId)
		}
		data, err := json.Marshal(resp, json.Deterministic(true), json.FormatNilMapAsNull(true), json.FormatNilSliceAsNull(true))
		if err != nil {
			return
		}
		if err := msg.Respond(data); err != nil {
			slog.Error("control disconnect: respond", "thingId", req.ThingId, "error", err)
		}
	})
	if err != nil {
		return fmt.Errorf("subscribe control disconnect: %w", err)
	}
	return c.natsConn.Flush()
}

func (c *Connector) enqueueConnectEvent(msg *nats.Msg) {
	var evt sysConnectEvent
	if err := json.Unmarshal(msg.Data, &evt); err != nil {
		slog.Error("parse connect event", "error", err)
		return
	}
	if evt.Server.Name != c.cfg.Server.ServerName {
		return
	}
	thingId := evt.Client.User
	if thingId == "" || strings.HasPrefix(thingId, "$") {
		return
	}
	// Record live connect in the local connection index immediately so any
	// earlier queued disconnect for an older CID on the same thingId sees the
	// replacement connection without a spurious offline flap or Connz scan.
	if evt.Client.ID != 0 {
		c.presenceMu.RLock()
		srv := c.natsSvr
		if srv != nil && srv.Server().GetClient(evt.Client.ID) != nil {
			c.recordLocalConn(thingId, localConnInfo{
				cid:        evt.Client.ID,
				mqttClient: evt.Client.MQTTClient,
				ip:         evt.Client.Host,
			})
		}
		c.presenceMu.RUnlock()
	}
	c.enqueuePresenceEvent(presenceEventJob{
		thingId:   thingId,
		client:    evt.Client,
		isConnect: true,
	})
}

func (c *Connector) enqueueDisconnectEvent(msg *nats.Msg) {
	var evt sysDisconnectEvent
	if err := json.Unmarshal(msg.Data, &evt); err != nil {
		slog.Error("parse disconnect event", "error", err)
		return
	}
	if evt.Server.Name != c.cfg.Server.ServerName {
		return
	}
	thingId := evt.Client.User
	if thingId == "" || strings.HasPrefix(thingId, "$") {
		return
	}
	c.enqueuePresenceEvent(presenceEventJob{
		thingId:   thingId,
		reason:    evt.Reason,
		client:    evt.Client,
		isConnect: false,
	})
}

func (c *Connector) enqueuePresenceEvent(job presenceEventJob) {
	c.presenceMu.RLock()
	idx := presenceShardIndex(job.thingId, presenceEventShards)
	ch := c.presenceEventChs[idx]
	if ch == nil {
		c.presenceMu.RUnlock()
		return
	}
	select {
	case ch <- job:
		c.presenceMu.RUnlock()
	default:
		c.presenceMu.RUnlock()
		c.recordPendingPresence(job.thingId, job.reason)
		metrics.InternalQueueDropped.WithLabelValues("presence_event").Inc()
		if n := c.presenceEventDrops.Add(1); n == 1 || n%100 == 0 {
			slog.Warn("presence event queue full; deferred reconciliation", "thingId", job.thingId, "dropped", n)
		}
	}
}

func (c *Connector) handleConnectEvent(msg *nats.Msg) {
	var evt sysConnectEvent
	if err := json.Unmarshal(msg.Data, &evt); err != nil {
		slog.Error("parse connect event", "error", err)
		return
	}

	if evt.Server.Name != c.cfg.Server.ServerName {
		return
	}

	thingId := evt.Client.User
	if thingId == "" || strings.HasPrefix(thingId, "$") {
		return
	}

	c.processPresenceEvent(presenceEventJob{
		thingId:   thingId,
		client:    evt.Client,
		isConnect: true,
	})
}

func (c *Connector) handleDisconnectEvent(msg *nats.Msg) {
	var evt sysDisconnectEvent
	if err := json.Unmarshal(msg.Data, &evt); err != nil {
		slog.Error("parse disconnect event", "error", err)
		return
	}
	if evt.Server.Name != c.cfg.Server.ServerName {
		return
	}
	thingId := evt.Client.User
	if thingId == "" || strings.HasPrefix(thingId, "$") {
		return
	}
	c.processPresenceEvent(presenceEventJob{
		thingId:   thingId,
		reason:    evt.Reason,
		client:    evt.Client,
		isConnect: false,
	})
}

func (c *Connector) processPresenceEvent(job presenceEventJob) {
	c.presenceMu.RLock()
	defer c.presenceMu.RUnlock()
	if c.ctx == nil || c.ctx.Err() != nil || c.natsSvr == nil || c.kv == nil {
		return
	}

	idx := presenceShardIndex(job.thingId, presenceEventShards)
	c.thingShardMu[idx].Lock()
	defer c.thingShardMu[idx].Unlock()

	if job.client.ID != 0 {
		if job.isConnect {
			if c.natsSvr.Server().GetClient(job.client.ID) != nil {
				c.recordLocalConn(job.thingId, localConnInfo{
					cid:        job.client.ID,
					mqttClient: job.client.MQTTClient,
					ip:         job.client.Host,
				})
			}
		} else {
			c.deleteLocalConn(job.thingId, job.client.ID)
		}
	}

	c.syncLocalPresenceHeld(job.thingId, job.reason, job.client.ID == 0)
}

func (c *Connector) recordPendingPresence(thingId, reason string) {
	gen := c.pendingGen.Add(1)
	c.pendingMu.Lock()
	if c.pendingPresence == nil {
		c.pendingPresence = make(map[string]pendingPresenceEntry)
	}
	c.pendingPresence[thingId] = pendingPresenceEntry{reason: reason, gen: gen}
	c.pendingMu.Unlock()
}

func (c *Connector) pendingPresenceGen(thingId string) uint64 {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	return c.pendingPresence[thingId].gen
}

// clearPendingPresence removes thingId from pendingPresence. When expectedGen
// is non-zero, it only deletes if no newer pending event arrived concurrently.
func (c *Connector) clearPendingPresence(thingId string, expectedGen uint64) {
	c.pendingMu.Lock()
	if expectedGen == 0 {
		delete(c.pendingPresence, thingId)
	} else if entry, ok := c.pendingPresence[thingId]; ok && entry.gen == expectedGen {
		delete(c.pendingPresence, thingId)
	}
	c.pendingMu.Unlock()
}

func (c *Connector) drainPendingPresence() map[string]pendingPresenceEntry {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	if len(c.pendingPresence) == 0 {
		return nil
	}
	pending := c.pendingPresence
	c.pendingPresence = make(map[string]pendingPresenceEntry)
	return pending
}

func (c *Connector) recordLocalConn(thingId string, info localConnInfo) {
	idx := presenceShardIndex(thingId, presenceEventShards)
	shard := &c.localConnShards[idx]
	shard.mu.Lock()
	defer shard.mu.Unlock()
	if shard.conns == nil {
		shard.conns = make(map[string]map[uint64]localConnInfo)
	}
	conns := shard.conns[thingId]
	if conns == nil {
		conns = make(map[uint64]localConnInfo, 1)
		shard.conns[thingId] = conns
	}
	conns[info.cid] = info
}

func (c *Connector) deleteLocalConn(thingId string, cid uint64) {
	idx := presenceShardIndex(thingId, presenceEventShards)
	shard := &c.localConnShards[idx]
	shard.mu.Lock()
	defer shard.mu.Unlock()
	if conns := shard.conns[thingId]; conns != nil {
		delete(conns, cid)
		if len(conns) == 0 {
			delete(shard.conns, thingId)
		}
	}
}

func (c *Connector) deleteLocalUser(thingId string) {
	idx := presenceShardIndex(thingId, presenceEventShards)
	shard := &c.localConnShards[idx]
	shard.mu.Lock()
	defer shard.mu.Unlock()
	delete(shard.conns, thingId)
}

func (c *Connector) refreshLocalConns(ctx context.Context, srv *NatsServer, conns []*server.ConnInfo) {
	if srv == nil || ctx.Err() != nil {
		return
	}
	ns := srv.Server()

	// Group snapshot connections by shard without holding any shard locks.
	var byShard [presenceEventShards][]*server.ConnInfo
	for _, ci := range conns {
		user := ci.AuthorizedUser
		if user == "" || strings.HasPrefix(user, "$") {
			continue
		}
		idx := presenceShardIndex(user, presenceEventShards)
		byShard[idx] = append(byShard[idx], ci)
	}

	for i := range c.localConnShards {
		if ctx.Err() != nil {
			return
		}
		shard := &c.localConnShards[i]
		shard.mu.Lock()
		if shard.conns == nil && len(byShard[i]) > 0 {
			shard.conns = make(map[string]map[uint64]localConnInfo, len(byShard[i]))
		}
		for user, userConns := range shard.conns {
			for cid := range userConns {
				if ns.GetClient(cid) == nil {
					delete(userConns, cid)
				}
			}
			if len(userConns) == 0 {
				delete(shard.conns, user)
			}
		}
		for _, ci := range byShard[i] {
			if ns.GetClient(ci.Cid) == nil {
				continue
			}
			user := ci.AuthorizedUser
			userConns := shard.conns[user]
			if userConns == nil {
				userConns = make(map[uint64]localConnInfo, 1)
				shard.conns[user] = userConns
			}
			userConns[ci.Cid] = localConnInfo{
				cid:        ci.Cid,
				mqttClient: ci.MQTTClient,
				ip:         ci.IP,
			}
		}
		shard.mu.Unlock()
	}
	if ctx.Err() == nil {
		c.localConnsSynced.Store(true)
	}
}

func (c *Connector) resolveLocalConnection(thingId string, allowConnzFallback bool) (localConnInfo, bool, error) {
	if c.natsSvr == nil {
		return localConnInfo{}, false, fmt.Errorf("nats server is not running")
	}
	ns := c.natsSvr.Server()

	idx := presenceShardIndex(thingId, presenceEventShards)
	shard := &c.localConnShards[idx]
	synced := c.localConnsSynced.Load()

	shard.mu.RLock()
	var latest localConnInfo
	var found bool
	var staleCids []uint64
	if userConns := shard.conns[thingId]; len(userConns) > 0 {
		for cid, info := range userConns {
			if ns.GetClient(cid) != nil {
				if !found || cid > latest.cid {
					latest = info
					found = true
				}
			} else {
				staleCids = append(staleCids, cid)
			}
		}
	}
	shard.mu.RUnlock()

	if len(staleCids) > 0 {
		shard.mu.Lock()
		if userConns := shard.conns[thingId]; userConns != nil {
			for _, cid := range staleCids {
				delete(userConns, cid)
			}
			if len(userConns) == 0 {
				delete(shard.conns, thingId)
			}
		}
		shard.mu.Unlock()
	}

	if found {
		return latest, true, nil
	}
	if !allowConnzFallback && synced {
		return localConnInfo{}, false, nil
	}

	conns, err := c.localConnections(thingId)
	if err != nil {
		return localConnInfo{}, false, err
	}
	if len(conns) == 0 {
		return localConnInfo{}, false, nil
	}
	ci := conns[len(conns)-1]
	info := localConnInfo{
		cid:        ci.Cid,
		mqttClient: ci.MQTTClient,
		ip:         ci.IP,
	}
	c.recordLocalConn(thingId, info)
	return info, true, nil
}

// Call with presenceMu held (exclusive Lock); each retry reads both the latest owner and connections.
func (c *Connector) syncLocalPresence(thingId, reason string) {
	idx := presenceShardIndex(thingId, presenceEventShards)
	c.thingShardMu[idx].Lock()
	defer c.thingShardMu[idx].Unlock()
	c.syncLocalPresenceHeld(thingId, reason, true)
}

func (c *Connector) syncLocalPresenceSharded(thingId, reason string, allowConnzFallback bool) {
	c.presenceMu.RLock()
	defer c.presenceMu.RUnlock()
	if c.ctx == nil || c.ctx.Err() != nil || c.natsSvr == nil || c.kv == nil {
		return
	}
	idx := presenceShardIndex(thingId, presenceEventShards)
	c.thingShardMu[idx].Lock()
	defer c.thingShardMu[idx].Unlock()
	c.syncLocalPresenceHeld(thingId, reason, allowConnzFallback)
}

func isPresenceCASConflict(err error) bool {
	return errors.Is(err, nats.ErrKeyExists) || errors.Is(err, nats.ErrKeyRevisionMismatch)
}

// Call with presenceMu (Lock or RLock) and thingShardMu[shard] held.
func (c *Connector) syncLocalPresenceHeld(thingId, reason string, allowConnzFallback bool) {
	// If a prior event for this thingId was dropped or deferred, force a Connz
	// verification before clearing its pending entry so no dropped connect is lost.
	seenPendingGen := c.pendingPresenceGen(thingId)
	if seenPendingGen != 0 {
		allowConnzFallback = true
	}
	for range 3 {
		if c.ctx.Err() != nil {
			return
		}
		err := c.trySyncLocalPresence(thingId, reason, allowConnzFallback)
		if err == nil {
			if seenPendingGen != 0 {
				c.clearPendingPresence(thingId, seenPendingGen)
			}
			return
		}
		if !isPresenceCASConflict(err) {
			slog.Error("update local presence", "thingId", thingId, "error", err)
			if errors.Is(err, nats.ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
				c.recordPendingPresence(thingId, reason)
			}
			return
		}
	}
	c.recordPendingPresence(thingId, reason)
	slog.Warn("presence revision conflicts; deferred reconciliation", "thingId", thingId)
}

func (c *Connector) trySyncLocalPresence(thingId, reason string, allowConnzFallback bool) error {
	if err := c.ctx.Err(); err != nil {
		return err
	}
	epoch, err := c.presenceStreamEpoch()
	if err != nil {
		return err
	}
	key := presenceKeyPrefix + thingId
	entry, err := c.kv.Get(key)
	if err != nil && !errors.Is(err, nats.ErrKeyNotFound) {
		return fmt.Errorf("get presence record: %w", err)
	}
	var rec PresenceRecord
	var revision uint64
	if err == nil {
		if err := json.Unmarshal(entry.Value(), &rec); err != nil {
			return fmt.Errorf("parse presence record: %w", err)
		}
		revision = entry.Revision()
	}
	conn, connected, err := c.resolveLocalConnection(thingId, allowConnzFallback)
	if err != nil {
		return fmt.Errorf("get local presence connections: %w", err)
	}
	if !connected && (revision == 0 || !rec.Connected || rec.ServerId != c.cfg.Server.ServerName) {
		return nil
	}
	if connected {
		instanceId := c.natsSvr.Server().ID()
		if rec.Connected && rec.InstanceId == instanceId && rec.ConnId == conn.cid {
			return nil
		}
		rec.ClientId, rec.RemoteAddr = conn.mqttClient, conn.ip
		rec.InstanceId, rec.ConnId = instanceId, conn.cid
	}
	now := time.Now()
	rec.ThingId, rec.ServerId = thingId, c.cfg.Server.ServerName
	rec.Connected, rec.TimestampUs = connected, now.UnixMicro()
	data, _ := json.Marshal(rec, json.Deterministic(true), json.FormatNilMapAsNull(true), json.FormatNilSliceAsNull(true))
	revision, epoch, err = c.writePresence(key, data, revision, epoch)
	if err != nil {
		return err
	}
	eventType := connector.EventDisconnected
	ci := presenceClientInfo(rec, revision, epoch)
	ci.ClientId = thingId
	if connected {
		eventType = connector.EventConnected
	} else {
		ci.DisconnectReason = reason
	}
	c.publishMqttPresence(thingId, now, eventType, rec)
	if c.presenceHandler != nil {
		c.presenceHandler(ci)
	}
	return nil
}

func (c *Connector) presenceStreamEpoch() (int64, error) {
	return presenceStreamEpochFromServer(c.natsSvr, c.js, c.isSingleNode())
}

func presenceStreamEpochFromServer(srv *NatsServer, js nats.JetStreamContext, singleNode bool) (int64, error) {
	if srv != nil && srv.Server() != nil {
		if detail, err := srv.Server().JszAccount(&server.JSzOptions{
			Account: AppAccountName,
			Streams: true,
		}); err == nil && detail != nil {
			want := "KV_" + presenceKVBucket
			for i := range detail.Streams {
				if detail.Streams[i].Name == want {
					return detail.Streams[i].Created.UnixNano(), nil
				}
			}
		}
		if singleNode {
			return presenceStreamEpoch(js)
		}
	}
	return presenceStreamEpoch(js)
}

func presenceStreamEpoch(js nats.JetStreamContext) (int64, error) {
	if js == nil {
		return 0, errors.New("jetstream not started")
	}
	stream, err := js.StreamInfo("KV_" + presenceKVBucket)
	if err != nil {
		return 0, fmt.Errorf("get presence stream: %w", err)
	}
	return stream.Created.UnixNano(), nil
}

func (c *Connector) writePresence(key string, data []byte, revision uint64, epoch int64) (uint64, int64, error) {
	var err error
	prevRevision := revision
	if revision == 0 {
		revision, err = c.kv.Create(key, data)
	} else {
		revision, err = c.kv.Update(key, data, revision)
	}
	if err != nil {
		return 0, 0, err
	}
	var currentEpoch int64
	// In a cluster, if a revision did not advance past prevRevision or on Create
	// after a possible stream replacement, verify with authoritative StreamInfo
	// when a local replica could lag; otherwise use fast in-process JszAccount.
	if !c.isSingleNode() && prevRevision > 0 && revision <= prevRevision {
		currentEpoch, err = presenceStreamEpoch(c.js)
	} else {
		currentEpoch, err = c.presenceStreamEpoch()
	}
	if err != nil {
		return 0, 0, err
	}
	if currentEpoch != epoch {
		// A replacement stream can reuse revisions from the previous stream.
		entry, err := c.kv.GetRevision(key, revision)
		if errors.Is(err, nats.ErrKeyNotFound) || err == nil && !bytes.Equal(entry.Value(), data) {
			return 0, 0, nats.ErrKeyExists
		}
		if err != nil {
			return 0, 0, err
		}
	}
	return revision, currentEpoch, nil
}

func (c *Connector) localConnections(user string) ([]*server.ConnInfo, error) {
	return localConnections(c.ctx, c.natsSvr, user)
}

func localConnections(ctx context.Context, srv *NatsServer, user string) ([]*server.ConnInfo, error) {
	if srv == nil {
		return nil, fmt.Errorf("nats server is not running")
	}
	opts := server.ConnzOptions{Username: true, Account: AppAccountName, User: user, Limit: server.DefaultConnListSize}
	var result []*server.ConnInfo
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		page, err := srv.Server().Connz(&opts)
		if err != nil {
			return nil, err
		}
		result = append(result, page.Conns...)
		opts.Offset += opts.Limit
		if len(page.Conns) < opts.Limit || opts.Offset >= page.Total {
			return result, nil
		}
	}
}

func (c *Connector) compensatePresence(includeStored bool) {
	c.presenceMu.RLock()
	if c.ctx == nil || c.ctx.Err() != nil || c.natsSvr == nil || c.kv == nil {
		c.presenceMu.RUnlock()
		return
	}
	ctx := c.ctx
	srv := c.natsSvr
	kv := c.kv
	c.presenceMu.RUnlock()

	conns, err := localConnections(ctx, srv, "")
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("scan presence connections", "error", err)
		}
		return
	}
	c.refreshLocalConns(ctx, srv, conns)
	users := make(map[string]bool, len(conns))
	for _, ci := range conns {
		users[ci.AuthorizedUser] = true
	}
	if includeStored {
		keys, err := kv.Keys(nats.Context(ctx))
		if err != nil && !errors.Is(err, nats.ErrNoKeysFound) {
			if ctx.Err() == nil {
				slog.Error("scan presence records", "error", err)
			}
			return
		}
		for _, key := range keys {
			if after, ok := strings.CutPrefix(key, presenceKeyPrefix); ok {
				users[after] = true
			}
		}
	}
	for user := range users {
		if ctx.Err() != nil {
			return
		}
		if user != "" && !strings.HasPrefix(user, "$") {
			c.syncLocalPresenceSharded(user, "reconciled after system reconnect", false)
		}
	}
}

func (c *Connector) publishMqttPresence(thingId string, ts time.Time, eventType string, rec PresenceRecord) {
	if c.deviceCodec == nil {
		return
	}

	payload, err := c.deviceCodec.Marshal(connector.PresenceEvent{
		Timestamp:   ts.UnixMilli(),
		TimestampUs: ts.UnixMicro(),
		EventType:   eventType,
		ThingId:     thingId,
		ClientId:    rec.ClientId,
		RemoteAddr:  rec.RemoteAddr,
	})
	if err != nil {
		slog.Error("marshal presence event", "thingId", thingId, "error", err)
		return
	}

	idx := presenceShardIndex(thingId, presenceMqttShards)
	ch := c.presencePubChs[idx]
	if ch == nil {
		if err := c.publishMqttLocked(connector.TopicPresenceEvent(thingId), 1, false, payload); err != nil {
			slog.Error("publish presence event via MQTT", "thingId", thingId, "error", err)
		}
		if c.presenceRetained {
			if err := c.publishMqttLocked(connector.TopicPresence(thingId), 1, true, payload); err != nil {
				slog.Error("publish retained presence via MQTT", "thingId", thingId, "error", err)
			}
		}
		return
	}

	job := presencePublishJob{
		thingId:  thingId,
		payload:  payload,
		retained: c.presenceRetained,
	}
	select {
	case ch <- job:
	default:
		metrics.InternalQueueDropped.WithLabelValues("presence_mqtt").Inc()
		if n := c.presenceMqttDropped.Add(1); n == 1 || n%100 == 0 {
			slog.Warn("presence MQTT publish queue full; dropping event", "thingId", thingId, "eventType", eventType, "dropped", n)
		}
	}
}

type reconcileLease struct {
	InstanceID      string `json:"instanceId"`
	ExpiresAtUnixMs int64  `json:"expiresAtUnixMs"`
}

func (c *Connector) externalReconcileInterval() time.Duration {
	if c.cfg.External.ReconcileIntervalSec > 0 {
		return time.Duration(c.cfg.External.ReconcileIntervalSec) * time.Second
	}
	return defaultExternalReconcileInterval
}

func (c *Connector) tryAcquireExternalReconcileLease(kv nats.KeyValue, ttl time.Duration) bool {
	if kv == nil || c.instanceID == "" {
		return false
	}
	now := time.Now().UnixMilli()
	next := reconcileLease{
		InstanceID:      c.instanceID,
		ExpiresAtUnixMs: now + ttl.Milliseconds(),
	}
	payload, err := json.Marshal(next, json.Deterministic(true), json.FormatNilMapAsNull(true), json.FormatNilSliceAsNull(true))
	if err != nil {
		return false
	}
	entry, err := kv.Get(externalReconcileLeaseKey)
	if errors.Is(err, nats.ErrKeyNotFound) {
		_, err = kv.Create(externalReconcileLeaseKey, payload)
		return err == nil
	}
	if err != nil {
		return false
	}
	var cur reconcileLease
	if json.Unmarshal(entry.Value(), &cur) == nil && cur.InstanceID != c.instanceID && now < cur.ExpiresAtUnixMs {
		return false
	}
	_, err = kv.Update(externalReconcileLeaseKey, payload, entry.Revision())
	return err == nil
}

func (c *Connector) startReconciliation(ctx context.Context) {
	interval := reconcileInterval
	if c.isExternal() {
		interval = c.externalReconcileInterval()
		// Spread startup ticks slightly across replicas.
		jitter := min(3*time.Second, interval/4)
		if jitter > 0 {
			delay := time.Duration(presenceShardIndex(c.instanceID, 1000)) * jitter / 1000
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.presenceReconnect:
			if ctx.Err() == nil {
				if c.isExternal() {
					c.reconcileExternal()
				} else {
					c.compensatePresence(true)
				}
			}
		case <-ticker.C:
			if ctx.Err() == nil {
				if c.isExternal() {
					c.presenceMu.RLock()
					kv := c.kv
					c.presenceMu.RUnlock()
					if c.tryAcquireExternalReconcileLease(kv, interval+5*time.Second) {
						c.reconcileExternal()
					}
				} else {
					c.reconcile()
				}
			}
		}
	}
}

func (c *Connector) processExternalPresenceEvent(job presenceEventJob) {
	c.presenceMu.RLock()
	if c.ctx == nil || c.ctx.Err() != nil || c.kv == nil {
		c.presenceMu.RUnlock()
		return
	}
	kv := c.kv
	js := c.js
	c.presenceMu.RUnlock()

	idx := presenceShardIndex(job.thingId, presenceEventShards)
	c.thingShardMu[idx].Lock()
	defer c.thingShardMu[idx].Unlock()

	key := presenceKeyPrefix + job.thingId
	now := time.Now()
	rec := PresenceRecord{
		ThingId:     job.thingId,
		Connected:   job.isConnect,
		ServerId:    cmp.Or(job.serverName, job.client.Server),
		InstanceId:  job.serverID,
		ConnId:      job.client.ID,
		ClientId:    cmp.Or(job.client.MQTTClient, job.thingId),
		RemoteAddr:  job.client.Host,
		TimestampUs: now.UnixMicro(),
	}

	const maxCASRetries = 5
	for range maxCASRetries {
		epoch, err := presenceStreamEpoch(js)
		if err != nil {
			slog.Warn("external presence: get stream epoch failed", "thingId", job.thingId, "error", err)
			return
		}
		var rev uint64
		existing, getErr := kv.Get(key)
		if getErr == nil {
			rev = existing.Revision()
			var cur PresenceRecord
			if json.Unmarshal(existing.Value(), &cur) == nil {
				if !job.isConnect {
					if !cur.Connected {
						return
					}
					// Ignore stale disconnect if a newer connection on the same or
					// another NATS server already owns this thingId.
					if cur.InstanceId != "" && rec.InstanceId != "" && cur.InstanceId != rec.InstanceId {
						return
					}
					if cur.ConnId != 0 && rec.ConnId != 0 && cur.ConnId != rec.ConnId {
						return
					}
				} else if cur.Connected && cur.InstanceId != "" && cur.InstanceId == rec.InstanceId && cur.ConnId != 0 && cur.ConnId == rec.ConnId {
					return
				}
			}
		} else if errors.Is(getErr, nats.ErrKeyNotFound) {
			if !job.isConnect {
				return
			}
		} else {
			slog.Warn("external presence: get key failed", "thingId", job.thingId, "error", getErr)
			return
		}

		data, err := json.Marshal(rec, json.Deterministic(true), json.FormatNilMapAsNull(true), json.FormatNilSliceAsNull(true))
		if err != nil {
			return
		}
		newRev, finalEpoch, writeErr := c.writePresence(key, data, rev, epoch)
		if isPresenceCASConflict(writeErr) {
			continue
		}
		if writeErr != nil {
			slog.Error("external presence: write failed", "thingId", job.thingId, "error", writeErr)
			return
		}

		eventType := connector.EventDisconnected
		if job.isConnect {
			eventType = connector.EventConnected
		}
		c.publishMqttPresence(job.thingId, now, eventType, rec)
		if c.presenceHandler != nil {
			ci := presenceClientInfo(rec, newRev, finalEpoch)
			if !job.isConnect {
				ci.DisconnectReason = job.reason
			}
			c.presenceHandler(ci)
		}
		return
	}
	slog.Warn("external presence: CAS retries exhausted", "thingId", job.thingId)
}

type liveExternalConn struct {
	serverName string
	serverID   string
	cid        uint64
	mqttClient string
	ip         string
	start      time.Time
}

func (c *Connector) reconcileExternal() {
	c.presenceMu.RLock()
	if c.ctx == nil || c.ctx.Err() != nil || c.sysConn == nil || c.kv == nil {
		c.presenceMu.RUnlock()
		return
	}
	ctx := c.ctx
	sysConn := c.sysConn
	js := c.js
	kv := c.kv
	c.presenceMu.RUnlock()

	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	varzList, err := sysPingVarz(rctx, sysConn)
	if err != nil || len(varzList) == 0 {
		return
	}

	perServer, err := sysPingConnz(rctx, sysConn, &server.ConnzOptions{
		Account:  AppAccountName,
		Username: true,
	})
	if err != nil {
		return
	}
	allComplete := len(perServer) == len(varzList)
	for _, sc := range perServer {
		if !sc.Complete {
			allComplete = false
			break
		}
	}
	if !allComplete {
		slog.Warn("reconcile: incomplete cluster connz snapshot; skipping stale-offline marking",
			"varzNodes", len(varzList), "connzNodes", len(perServer))
	}
	type connKey struct {
		serverID string
		cid      uint64
	}
	liveByKey := make(map[connKey]bool)
	liveByUser := make(map[string]liveExternalConn)
	for _, sc := range perServer {
		for _, ci := range sc.Conns {
			user := ci.AuthorizedUser
			if user == "" || strings.HasPrefix(user, "$") {
				continue
			}
			liveByKey[connKey{serverID: sc.ServerID, cid: ci.Cid}] = true
			cand := liveExternalConn{
				serverName: sc.ServerName,
				serverID:   sc.ServerID,
				cid:        ci.Cid,
				mqttClient: ci.MQTTClient,
				ip:         ci.IP,
				start:      ci.Start,
			}
			if prev, exists := liveByUser[user]; !exists || cand.start.After(prev.start) || (cand.start.Equal(prev.start) && cand.cid > prev.cid) {
				liveByUser[user] = cand
			}
		}
	}

	epoch, err := presenceStreamEpoch(js)
	if err != nil {
		return
	}
	entries, err := snapshotPresenceEntries(rctx, kv)
	if err != nil {
		return
	}
	seen := make(map[string]presenceSnapshotEntry, len(entries))
	for _, e := range entries {
		seen[e.rec.ThingId] = e
		if !e.rec.Connected || !allComplete {
			continue
		}
		if _, alive := liveByUser[e.rec.ThingId]; alive {
			continue
		}
		if e.rec.InstanceId != "" && e.rec.ConnId != 0 && liveByKey[connKey{serverID: e.rec.InstanceId, cid: e.rec.ConnId}] {
			continue
		}
		c.reconcileDeadServerEntry(e, epoch)
	}
	for user, live := range liveByUser {
		if ctx.Err() != nil {
			return
		}
		existing, ok := seen[user]
		if ok && existing.rec.Connected {
			continue
		}
		c.reconcileLiveExternalEntry(user, live, existing, ok, epoch)
	}
}

func (c *Connector) reconcileLiveExternalEntry(thingId string, live liveExternalConn, existing presenceSnapshotEntry, hasExisting bool, epoch int64) {
	c.presenceMu.RLock()
	defer c.presenceMu.RUnlock()
	if c.ctx == nil || c.ctx.Err() != nil || c.kv == nil {
		return
	}
	idx := presenceShardIndex(thingId, presenceEventShards)
	c.thingShardMu[idx].Lock()
	defer c.thingShardMu[idx].Unlock()

	now := time.Now()
	rec := PresenceRecord{
		ThingId:     thingId,
		Connected:   true,
		ServerId:    live.serverName,
		InstanceId:  live.serverID,
		ConnId:      live.cid,
		ClientId:    cmp.Or(live.mqttClient, thingId),
		RemoteAddr:  live.ip,
		TimestampUs: now.UnixMicro(),
	}
	key := presenceKeyPrefix + thingId
	var rev uint64
	if hasExisting {
		rev = existing.revision
	}
	data, err := json.Marshal(rec, json.Deterministic(true), json.FormatNilMapAsNull(true), json.FormatNilSliceAsNull(true))
	if err != nil {
		return
	}
	newRev, finalEpoch, err := c.writePresence(key, data, rev, epoch)
	if isPresenceCASConflict(err) {
		return
	}
	if err != nil {
		slog.Error("reconcile: heal missed external presence", "key", key, "error", err)
		return
	}
	c.publishMqttPresence(thingId, now, connector.EventConnected, rec)
	if c.presenceHandler != nil {
		c.presenceHandler(presenceClientInfo(rec, newRev, finalEpoch))
	}
}

type presenceSnapshotEntry struct {
	key      string
	rec      PresenceRecord
	revision uint64
}

func snapshotPresenceEntries(ctx context.Context, kv nats.KeyValue) ([]presenceSnapshotEntry, error) {
	watcher, err := kv.WatchAll(nats.Context(ctx), nats.IgnoreDeletes())
	if err != nil {
		return nil, err
	}
	defer watcher.Stop()

	byKey := make(map[string]presenceSnapshotEntry)
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case entry, ok := <-watcher.Updates():
			if !ok {
				select {
				case err := <-watcher.Error():
					if err != nil {
						return nil, err
					}
				default:
				}
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return nil, errors.New("presence KV snapshot interrupted before completion")
			}
			if entry == nil {
				entries := make([]presenceSnapshotEntry, 0, len(byKey))
				for _, e := range byKey {
					entries = append(entries, e)
				}
				return entries, nil
			}
			key := entry.Key()
			if _, ok := strings.CutPrefix(key, presenceKeyPrefix); !ok {
				continue
			}
			var rec PresenceRecord
			if json.Unmarshal(entry.Value(), &rec) != nil {
				continue
			}
			byKey[key] = presenceSnapshotEntry{
				key:      key,
				rec:      rec,
				revision: entry.Revision(),
			}
		}
	}
}

func (c *Connector) reconcile() {
	c.presenceMu.RLock()
	if c.ctx == nil || c.ctx.Err() != nil || c.natsSvr == nil || c.kv == nil {
		c.presenceMu.RUnlock()
		return
	}
	ctx := c.ctx
	srv := c.natsSvr
	sysConn := c.sysConn
	js := c.js
	kv := c.kv
	c.presenceMu.RUnlock()

	for thingId, entry := range c.drainPendingPresence() {
		c.syncLocalPresenceSharded(thingId, entry.reason, true)
	}

	// Read KV state without presenceMu so connect/disconnect events are not
	// blocked behind scanning a large presence bucket. Shutdown can nil the
	// connector fields after we release the lock, so only use the snapshots.
	epoch, err := presenceStreamEpochFromServer(srv, js, c.isSingleNode())
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("reconcile: get presence stream", "error", err)
		}
		return
	}
	entries, err := snapshotPresenceEntries(ctx, kv)
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("reconcile: snapshot presence KV", "error", err)
		}
		return
	}
	if ctx.Err() != nil {
		return
	}

	// Sample liveness and local connections after the KV snapshot so decisions
	// are not based on state older than the records being checked.
	needAlive := false
	for _, e := range entries {
		if e.rec.Connected && e.rec.ServerId != c.cfg.Server.ServerName {
			needAlive = true
			break
		}
	}
	aliveServers := make(map[string]bool)
	if needAlive {
		aliveServers = c.queryAliveServersWith(ctx, srv, sysConn)
	}

	conns, err := localConnections(ctx, srv, "")
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("reconcile: get connz", "error", err)
		}
		return
	}
	c.refreshLocalConns(ctx, srv, conns)

	activeUsers := make(map[string]bool)
	for _, ci := range conns {
		user := ci.AuthorizedUser
		if user == "" || strings.HasPrefix(user, "$") {
			continue
		}
		activeUsers[user] = true
	}

	for _, e := range entries {
		if ctx.Err() != nil {
			return
		}
		user := strings.TrimPrefix(e.key, presenceKeyPrefix)
		rec := e.rec
		active := activeUsers[user]
		delete(activeUsers, user)

		if rec.ServerId == c.cfg.Server.ServerName {
			if rec.Connected && !active {
				c.syncLocalPresenceSharded(rec.ThingId, "reconciled stale presence", true)
			}
			continue
		}

		if rec.Connected && !aliveServers[rec.ServerId] {
			c.reconcileDeadServerEntry(e, epoch)
		}
	}
	for user := range activeUsers {
		if ctx.Err() != nil {
			return
		}
		c.syncLocalPresenceSharded(user, "reconciled missing presence", false)
	}
}

func (c *Connector) reconcileDeadServerEntry(e presenceSnapshotEntry, epoch int64) {
	c.presenceMu.RLock()
	defer c.presenceMu.RUnlock()
	if c.ctx == nil || c.ctx.Err() != nil || (!c.isExternal() && c.natsSvr == nil) || c.kv == nil {
		return
	}
	idx := presenceShardIndex(e.rec.ThingId, presenceEventShards)
	c.thingShardMu[idx].Lock()
	defer c.thingShardMu[idx].Unlock()

	rec := e.rec
	now := time.Now()
	rec.Connected = false
	rec.TimestampUs = now.UnixMicro()
	data, _ := json.Marshal(rec, json.Deterministic(true), json.FormatNilMapAsNull(true), json.FormatNilSliceAsNull(true))
	revision, epoch, err := c.writePresence(e.key, data, e.revision, epoch)
	if isPresenceCASConflict(err) {
		return
	}
	if err != nil {
		slog.Error("reconcile: put stale presence", "key", e.key, "error", err)
		return
	}

	c.publishMqttPresence(rec.ThingId, now, connector.EventDisconnected, rec)

	if c.presenceHandler != nil {
		ci := presenceClientInfo(rec, revision, epoch)
		ci.ClientId = rec.ThingId
		ci.DisconnectReason = "reconciled stale presence"
		c.presenceHandler(ci)
	}
}

// isSingleNode uses static config, not the momentary route count: a seed node
// may have no routes while still being part of a cluster.
func (c *Connector) isSingleNode() bool {
	if c.isExternal() {
		return false
	}
	return len(c.cfg.Server.Routes) == 0 && c.cfg.Server.ClusterPort == 0
}

func (c *Connector) queryAliveServers() map[string]bool {
	return c.queryAliveServersWith(c.ctx, c.natsSvr, c.sysConn)
}

func (c *Connector) queryAliveServersWith(ctx context.Context, srv *NatsServer, sysConn *nats.Conn) map[string]bool {
	result := make(map[string]bool)

	if srv != nil {
		v, err := srv.Server().Varz(nil)
		if err == nil && v != nil {
			result[v.Name] = true
		}
	}

	// A single node only knows itself: asking $SYS only adds latency.
	if ctx.Err() == nil && sysConn != nil && !c.isSingleNode() {
		for name := range requestAliveServersFrom(sysConn, "$SYS.REQ.SERVER.PING", systemRequestTimeout) {
			result[name] = true
		}
	}

	if len(result) == 0 && srv != nil {
		v, _ := srv.Server().Varz(nil)
		if v != nil {
			result[v.Name] = true
		}
	}

	return result
}

func (c *Connector) requestAliveServers(subject string, timeout time.Duration) map[string]bool {
	return requestAliveServersFrom(c.sysConn, subject, timeout)
}

func requestAliveServersFrom(sysConn *nats.Conn, subject string, timeout time.Duration) map[string]bool {
	result := make(map[string]bool)
	if sysConn == nil {
		return result
	}
	inbox := nats.NewInbox()
	sub, err := sysConn.SubscribeSync(inbox)
	if err != nil {
		return result
	}
	defer sub.Unsubscribe()

	if err := sysConn.PublishRequest(subject, inbox, nil); err != nil {
		return result
	}
	if err := sysConn.Flush(); err != nil {
		return result
	}

	// First iteration waits the full timeout; subsequent iterations use the quiet period.
	// If no servers respond, the full timeout elapses before returning an empty result.
	deadline := time.Now().Add(timeout)
	wait := timeout
	for {
		msg, err := sub.NextMsg(wait)
		if err != nil {
			return result
		}

		var stats struct {
			Server struct {
				Name string `json:"name"`
			} `json:"server"`
		}
		if json.Unmarshal(msg.Data, &stats) == nil && stats.Server.Name != "" {
			result[stats.Server.Name] = true
		}

		remaining := time.Until(deadline)
		if remaining <= 0 {
			return result
		}
		wait = min(systemResponseQuiet, remaining)
	}
}
