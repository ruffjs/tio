package nats

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"ruff.io/tio/connector"

	server "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

type controlDisconnectRequest struct {
	ThingId     string `json:"thingId"`
	ServerId    string `json:"serverId"`
	AllowAbsent bool   `json:"allowAbsent,omitzero"`
}

type controlDisconnectResponse struct {
	Disconnected bool   `json:"disconnected"`
	Error        string `json:"error,omitzero"`
}

func (c *Connector) IsConnected(thingId string) (bool, error) {
	c.presenceMu.RLock()
	kv := c.kv
	c.presenceMu.RUnlock()
	if kv == nil {
		return false, errors.New("presence store not started")
	}
	entry, err := kv.Get(presenceKeyPrefix + thingId)
	if err == nats.ErrKeyNotFound {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("get presence for %q: %w", thingId, err)
	}
	var rec PresenceRecord
	if err := json.Unmarshal(entry.Value(), &rec); err != nil {
		return false, fmt.Errorf("unmarshal presence for %q: %w", thingId, err)
	}
	return rec.Connected, nil
}

func (c *Connector) ClientInfo(thingId string) (connector.ClientInfo, error) {
	c.presenceMu.RLock()
	srv, js, kv := c.natsSvr, c.js, c.kv
	c.presenceMu.RUnlock()
	if kv == nil {
		return connector.ClientInfo{}, errors.New("presence store not started")
	}
	epoch, err := presenceStreamEpochFromServer(srv, js, c.isSingleNode())
	if err != nil {
		return connector.ClientInfo{}, err
	}
	entry, err := kv.Get(presenceKeyPrefix + thingId)
	if err == nats.ErrKeyNotFound {
		return connector.ClientInfo{}, fmt.Errorf("presence not found for %q", thingId)
	}
	if err != nil {
		return connector.ClientInfo{}, fmt.Errorf("get presence for %q: %w", thingId, err)
	}
	var rec PresenceRecord
	if err := json.Unmarshal(entry.Value(), &rec); err != nil {
		return connector.ClientInfo{}, fmt.Errorf("unmarshal presence for %q: %w", thingId, err)
	}

	if err := c.checkPresenceEpochWith(srv, js, epoch); err != nil {
		return connector.ClientInfo{}, err
	}
	return presenceClientInfo(rec, entry.Revision(), epoch), nil
}

func presenceClientInfo(rec PresenceRecord, revision uint64, epoch int64) connector.ClientInfo {
	ci := connector.ClientInfo{
		ClientId:         rec.ClientId,
		Username:         rec.ThingId,
		Connected:        rec.Connected,
		RemoteAddr:       rec.RemoteAddr,
		PresenceEpoch:    epoch,
		PresenceRevision: revision,
	}
	ts := time.UnixMicro(rec.TimestampUs)
	if rec.Connected {
		ci.ConnectedAt = &ts
	} else {
		ci.DisconnectedAt = &ts
	}
	return ci
}

func (c *Connector) AllClientInfo() ([]connector.ClientInfo, error) {
	c.presenceMu.RLock()
	srv, js, kv := c.natsSvr, c.js, c.kv
	c.presenceMu.RUnlock()
	if kv == nil {
		return nil, errors.New("presence store not started")
	}
	epoch, err := presenceStreamEpochFromServer(srv, js, c.isSingleNode())
	if err != nil {
		return nil, err
	}
	keys, err := kv.Keys()
	if err != nil && err != nats.ErrNoKeysFound {
		return nil, fmt.Errorf("list presence keys: %w", err)
	}

	var result []connector.ClientInfo
	for _, key := range keys {
		if !strings.HasPrefix(key, presenceKeyPrefix) {
			continue
		}
		entry, err := kv.Get(key)
		if err != nil {
			continue
		}
		var rec PresenceRecord
		if json.Unmarshal(entry.Value(), &rec) != nil {
			continue
		}
		result = append(result, presenceClientInfo(rec, entry.Revision(), epoch))
	}
	return result, c.checkPresenceEpochWith(srv, js, epoch)
}

func (c *Connector) checkPresenceEpochWith(srv *NatsServer, js nats.JetStreamContext, epoch int64) error {
	currentEpoch, err := presenceStreamEpochFromServer(srv, js, c.isSingleNode())
	if err == nil && currentEpoch != epoch {
		return errors.New("presence stream changed while reading records")
	}
	return err
}

func (c *Connector) disconnectLocal(thingId string, thorough bool) (bool, error) {
	c.presenceMu.RLock()
	ctx := c.ctx
	srv := c.natsSvr
	c.presenceMu.RUnlock()
	return c.disconnectLocalWith(ctx, srv, thingId, thorough)
}

func (c *Connector) disconnectLocalWith(ctx context.Context, srv *NatsServer, thingId string, thorough bool) (bool, error) {
	if srv == nil {
		return false, server.ErrServerNotRunning
	}
	ns := srv.Server()

	idx := presenceShardIndex(thingId, presenceEventShards)
	shard := &c.localConnShards[idx]
	shard.mu.RLock()
	var trackedCids []uint64
	if userConns := shard.conns[thingId]; len(userConns) > 0 {
		trackedCids = make([]uint64, 0, len(userConns))
		for cid := range userConns {
			trackedCids = append(trackedCids, cid)
		}
	}
	shard.mu.RUnlock()

	var closed bool
	var disconnectErr error
	for _, cid := range trackedCids {
		if ns.GetClient(cid) == nil {
			continue
		}
		if err := ns.DisconnectClientByID(cid); err == nil {
			closed = true
		} else {
			disconnectErr = errors.Join(disconnectErr, fmt.Errorf("disconnect connection %d: %w", cid, err))
		}
	}
	if closed && !thorough && c.presenceEventDrops.Load() == 0 {
		return true, disconnectErr
	}

	conns, err := localConnections(ctx, srv, thingId)
	if err != nil {
		return closed, fmt.Errorf("get connections for %q: %w", thingId, err)
	}
	for _, ci := range conns {
		if ci.AuthorizedUser == thingId {
			if err := ns.DisconnectClientByID(ci.Cid); err == nil {
				closed = true
			} else {
				disconnectErr = errors.Join(disconnectErr, fmt.Errorf("disconnect connection %d: %w", ci.Cid, err))
			}
		}
	}
	return closed, disconnectErr
}

func (c *Connector) Close(thingId string) error {
	c.presenceMu.RLock()
	ctx := c.ctx
	srv := c.natsSvr
	kv := c.kv
	nc := c.natsConn
	sys := c.sysConn
	c.presenceMu.RUnlock()

	if c.isExternal() {
		return c.closeExternalWith(ctx, sys, thingId, false)
	}

	closed, err := c.disconnectLocalWith(ctx, srv, thingId, false)
	if err != nil {
		return err
	}
	if closed {
		return nil
	}
	return c.closeRemoteWith(kv, nc, thingId)
}

func (c *Connector) closeExternalWith(ctx context.Context, sys *nats.Conn, thingId string, allowAbsent bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	qctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	perServer, err := sysPingConnz(qctx, sys, &server.ConnzOptions{
		Account:  AppAccountName,
		User:     thingId,
		Username: true,
	})
	if err != nil {
		return fmt.Errorf("query external connections for %q: %w", thingId, err)
	}
	kicked := 0
	var kickErr error
	for _, sc := range perServer {
		for _, ci := range sc.Conns {
			if ci.AuthorizedUser != thingId {
				continue
			}
			if err := sysKickClient(qctx, sys, sc.ServerID, ci.Cid); err != nil {
				kickErr = errors.Join(kickErr, err)
			} else {
				kicked++
			}
		}
	}
	if kickErr != nil {
		return kickErr
	}
	if kicked == 0 && !allowAbsent {
		return fmt.Errorf("%w for %q", connector.ErrConnectionNotFound, thingId)
	}
	return nil
}

func (c *Connector) closeRemoteWith(kv nats.KeyValue, nc *nats.Conn, thingId string) error {
	if kv == nil {
		return fmt.Errorf("%w for %q", connector.ErrConnectionNotFound, thingId)
	}

	entry, err := kv.Get(presenceKeyPrefix + thingId)
	if errors.Is(err, nats.ErrKeyNotFound) {
		return fmt.Errorf("%w for %q", connector.ErrConnectionNotFound, thingId)
	}
	if err != nil {
		return fmt.Errorf("get presence for %q: %w", thingId, err)
	}
	var rec PresenceRecord
	if err := json.Unmarshal(entry.Value(), &rec); err != nil {
		return fmt.Errorf("unmarshal presence for %q: %w", thingId, err)
	}
	if !rec.Connected {
		return fmt.Errorf("%w for %q", connector.ErrConnectionNotFound, thingId)
	}

	return c.requestDisconnectWith(nc, controlDisconnectRequest{ThingId: thingId, ServerId: rec.ServerId})
}

// CloseAll closes the thing's connections on this node and all routed peers.
func (c *Connector) CloseAll(thingId string) error {
	c.presenceMu.RLock()
	ctx := c.ctx
	srv := c.natsSvr
	nc := c.natsConn
	sys := c.sysConn
	c.presenceMu.RUnlock()
	if c.isExternal() {
		return c.closeExternalWith(ctx, sys, thingId, true)
	}
	if srv == nil {
		return server.ErrServerNotRunning
	}
	topology, err := srv.Server().Routez(nil)
	if err != nil {
		return fmt.Errorf("list cluster routes: %w", err)
	}
	peers := make(map[string]struct{})
	for _, route := range topology.Routes {
		if route.RemoteName != "" {
			peers[route.RemoteName] = struct{}{}
		}
	}

	results := make(chan error, len(peers))
	for peer := range peers {
		go func() {
			results <- c.requestDisconnectWith(nc, controlDisconnectRequest{
				ThingId: thingId, ServerId: peer, AllowAbsent: true,
			})
		}()
	}
	_, err = c.disconnectLocalWith(ctx, srv, thingId, true)
	for range peers {
		err = errors.Join(err, <-results)
	}
	return err
}

func (c *Connector) requestDisconnect(req controlDisconnectRequest) error {
	c.presenceMu.RLock()
	nc := c.natsConn
	c.presenceMu.RUnlock()
	return c.requestDisconnectWith(nc, req)
}

func (c *Connector) requestDisconnectWith(nc *nats.Conn, req controlDisconnectRequest) error {
	if nc == nil {
		return errors.New("nats connection not started")
	}
	payload, err := json.Marshal(req, json.Deterministic(true), json.FormatNilMapAsNull(true), json.FormatNilSliceAsNull(true))
	if err != nil {
		return fmt.Errorf("marshal control disconnect: %w", err)
	}
	reply, err := nc.Request(controlDisconnectSubj, payload, systemRequestTimeout)
	if err != nil {
		return fmt.Errorf("request disconnect of %q from server %q: %w", req.ThingId, req.ServerId, err)
	}
	var resp controlDisconnectResponse
	if err := json.Unmarshal(reply.Data, &resp); err != nil {
		return fmt.Errorf("unmarshal control disconnect response: %w", err)
	}
	if !resp.Disconnected {
		if resp.Error == "" {
			resp.Error = "disconnect was not confirmed"
		}
		return fmt.Errorf("disconnect %q from server %q: %s", req.ThingId, req.ServerId, resp.Error)
	}
	return nil
}

func (c *Connector) Remove(thingId string) error {
	c.presenceMu.RLock()
	defer c.presenceMu.RUnlock()
	idx := presenceShardIndex(thingId, presenceEventShards)
	c.thingShardMu[idx].Lock()
	defer c.thingShardMu[idx].Unlock()

	if c.isExternal() {
		_ = c.closeExternalWith(c.ctx, c.sysConn, thingId, true)
	} else if closed, _ := c.disconnectLocalWith(c.ctx, c.natsSvr, thingId, true); !closed {
		_ = c.closeRemoteWith(c.kv, c.natsConn, thingId)
	}
	c.clearPendingPresence(thingId, 0)
	if !c.isExternal() {
		c.deleteLocalUser(thingId)
	}

	key := presenceKeyPrefix + thingId
	if err := c.purgePresenceKey(c.ctx, key); err != nil {
		slog.Warn("purge presence key failed", "thingId", thingId, "key", key, "error", err)
	}

	if c.presenceRetained {
		pubIdx := presenceShardIndex(thingId, presenceMqttShards)
		if ch := c.presencePubChs[pubIdx]; ch != nil && c.ctx != nil {
			done := make(chan struct{})
			select {
			case ch <- presencePublishJob{thingId: thingId, clearOnly: true, done: done}:
				select {
				case <-done:
				case <-c.ctx.Done():
				}
			case <-c.ctx.Done():
			}
		} else {
			_ = c.publishMqttLocked(connector.TopicPresence(thingId), 1, true, nil)
		}
	}

	return nil
}

func (c *Connector) purgePresenceKey(ctx context.Context, key string) error {
	if c.natsConn != nil {
		js, err := jetstream.New(c.natsConn)
		if err == nil {
			reqCtx, cancel := context.WithTimeout(cmp.Or(ctx, context.Background()), systemRequestTimeout)
			defer cancel()
			streamName := "KV_" + presenceKVBucket
			if s, err := js.Stream(reqCtx, streamName); err == nil {
				if err := s.Purge(reqCtx, jetstream.WithPurgeSubject("$KV."+presenceKVBucket+"."+key)); err == nil {
					return nil
				}
			}
		}
	}
	if c.kv != nil {
		return c.kv.Purge(key)
	}
	return nil
}
