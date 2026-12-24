package nats

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"ruff.io/tio/connector"

	server "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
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
	epoch, err := c.presenceStreamEpoch()
	if err != nil {
		return connector.ClientInfo{}, err
	}
	entry, err := c.kv.Get(presenceKeyPrefix + thingId)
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

	if err := c.checkPresenceEpoch(epoch); err != nil {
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
	epoch, err := c.presenceStreamEpoch()
	if err != nil {
		return nil, err
	}
	keys, err := c.kv.Keys()
	if err != nil && err != nats.ErrNoKeysFound {
		return nil, fmt.Errorf("list presence keys: %w", err)
	}

	var result []connector.ClientInfo
	for _, key := range keys {
		entry, err := c.kv.Get(key)
		if err != nil {
			continue
		}
		var rec PresenceRecord
		if json.Unmarshal(entry.Value(), &rec) != nil {
			continue
		}
		result = append(result, presenceClientInfo(rec, entry.Revision(), epoch))
	}
	return result, c.checkPresenceEpoch(epoch)
}

func (c *Connector) checkPresenceEpoch(epoch int64) error {
	currentEpoch, err := c.presenceStreamEpoch()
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
	c.presenceMu.RUnlock()

	closed, err := c.disconnectLocalWith(ctx, srv, thingId, false)
	if err != nil {
		return err
	}
	if closed {
		return nil
	}
	return c.closeRemoteWith(kv, thingId)
}

func (c *Connector) closeRemoteWith(kv nats.KeyValue, thingId string) error {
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

	return c.requestDisconnect(controlDisconnectRequest{ThingId: thingId, ServerId: rec.ServerId})
}

// CloseAll closes the thing's connections on this node and all routed peers.
func (c *Connector) CloseAll(thingId string) error {
	c.presenceMu.RLock()
	ctx := c.ctx
	srv := c.natsSvr
	c.presenceMu.RUnlock()
	if srv == nil {
		return server.ErrServerNotRunning
	}
	topology, err := srv.Server().Routez(nil)
	if err != nil {
		return fmt.Errorf("list cluster routes: %w", err)
	}
	peers := make(map[string]struct{})
	for _, route := range topology.Routes {
		peers[route.RemoteName] = struct{}{}
	}

	results := make(chan error, len(peers))
	for peer := range peers {
		go func() {
			results <- c.requestDisconnect(controlDisconnectRequest{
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
	payload, err := json.Marshal(req, json.Deterministic(true), json.FormatNilMapAsNull(true), json.FormatNilSliceAsNull(true))
	if err != nil {
		return fmt.Errorf("marshal control disconnect: %w", err)
	}
	reply, err := c.natsConn.Request(controlDisconnectSubj, payload, systemRequestTimeout)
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

	if closed, _ := c.disconnectLocalWith(c.ctx, c.natsSvr, thingId, true); !closed {
		_ = c.closeRemoteWith(c.kv, thingId)
	}
	c.clearPendingPresence(thingId, 0)
	c.deleteLocalUser(thingId)

	key := presenceKeyPrefix + thingId
	if c.kv != nil {
		_ = c.kv.Delete(key)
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
