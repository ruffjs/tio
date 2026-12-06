package cluster

import (
	"context"
	"encoding/json/v2"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go"

	"ruff.io/tio/connector"
)

type methodTokenKey struct {
	thingID string
	token   string
}

type methodOriginEntry struct {
	originNodeID string
	expiresAt    time.Time
}

type methodRouter struct {
	ttl time.Duration

	mu      sync.Mutex
	origins map[methodTokenKey]methodOriginEntry

	subMu      sync.RWMutex
	nextSubID  atomic.Uint64
	legacySubs map[uint64]func(connector.Message)
	simpleSubs map[uint64]func(connector.Message)
}

func newMethodRouter(ttl time.Duration) *methodRouter {
	if ttl <= 0 {
		ttl = defaultMethodRespTTL
	}
	return &methodRouter{
		ttl:        ttl,
		origins:    make(map[methodTokenKey]methodOriginEntry),
		legacySubs: make(map[uint64]func(connector.Message)),
		simpleSubs: make(map[uint64]func(connector.Message)),
	}
}

func (r *methodRouter) recordOrigin(thingID, token, originNodeID string) {
	if thingID == "" || token == "" || originNodeID == "" {
		return
	}
	r.mu.Lock()
	r.origins[methodTokenKey{thingID: thingID, token: token}] = methodOriginEntry{
		originNodeID: originNodeID,
		expiresAt:    time.Now().Add(r.ttl),
	}
	r.mu.Unlock()
}

func (r *methodRouter) lookupOrigin(thingID, token string) (string, bool) {
	key := methodTokenKey{thingID: thingID, token: token}
	now := time.Now()
	r.mu.Lock()
	entry, ok := r.origins[key]
	if ok && now.After(entry.expiresAt) {
		delete(r.origins, key)
		ok = false
	}
	r.mu.Unlock()
	if !ok {
		return "", false
	}
	return entry.originNodeID, true
}

func (r *methodRouter) runGC(ctx context.Context, stopCh <-chan struct{}) {
	interval := min(max(r.ttl/4, 5*time.Second), 30*time.Second)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-stopCh:
			return
		case now := <-ticker.C:
			r.mu.Lock()
			for k, v := range r.origins {
				if now.After(v.expiresAt) {
					delete(r.origins, k)
				}
			}
			r.mu.Unlock()
		}
	}
}

func (r *methodRouter) addLegacySub(cb func(connector.Message)) uint64 {
	id := r.nextSubID.Add(1)
	r.subMu.Lock()
	r.legacySubs[id] = cb
	r.subMu.Unlock()
	return id
}

func (r *methodRouter) removeLegacySub(id uint64) {
	r.subMu.Lock()
	delete(r.legacySubs, id)
	r.subMu.Unlock()
}

func (r *methodRouter) addSimpleSub(cb func(connector.Message)) uint64 {
	id := r.nextSubID.Add(1)
	r.subMu.Lock()
	r.simpleSubs[id] = cb
	r.subMu.Unlock()
	return id
}

func (r *methodRouter) removeSimpleSub(id uint64) {
	r.subMu.Lock()
	delete(r.simpleSubs, id)
	r.subMu.Unlock()
}

func (r *methodRouter) dispatch(isLegacy bool, msg connector.Message) {
	r.subMu.RLock()
	var cbs []func(connector.Message)
	if isLegacy {
		cbs = make([]func(connector.Message), 0, len(r.legacySubs))
		for _, cb := range r.legacySubs {
			cbs = append(cbs, cb)
		}
	} else {
		cbs = make([]func(connector.Message), 0, len(r.simpleSubs))
		for _, cb := range r.simpleSubs {
			cbs = append(cbs, cb)
		}
	}
	r.subMu.RUnlock()

	for _, cb := range cbs {
		cb(msg)
	}
}

func (c *Connector) onLocalMethodResp(msg connector.Message, expectLegacy bool, localCB func(connector.Message)) {
	thingID, token, isLegacy, ok := ParseMethodResponse(msg.Topic(), msg.Payload())
	if ok && isLegacy == expectLegacy {
		if originNodeID, found := c.methodRouter.lookupOrigin(thingID, token); found && originNodeID != c.nodeID {
			if c.nc != nil {
				env := methodRespEnvelope{
					Topic:   msg.Topic(),
					Payload: msg.Payload(),
					ThingID: thingID,
					Token:   token,
				}
				data, err := json.Marshal(env)
				if err != nil {
					slog.Error("marshal cross-node method resp", "thingId", thingID, "error", err)
					return
				}
				if err := c.nc.Publish(subjectNodeMethodResp(originNodeID), data); err != nil {
					slog.Warn("forward method resp failed", "originNode", originNodeID, "thingId", thingID, "error", err)
				}
				return
			}
		}
	}
	// Request originated locally (or unparseable/no remote origin): handle locally.
	localCB(msg)
}

func (c *Connector) handleMethodRespMsg(msg *nats.Msg) {
	var env methodRespEnvelope
	if err := json.Unmarshal(msg.Data, &env); err != nil {
		slog.Warn("unmarshal cluster method resp", "nodeId", c.nodeID, "error", err)
		return
	}
	_, _, isLegacy, ok := ParseMethodResponse(env.Topic, env.Payload)
	if !ok {
		slog.Debug("ignoring unparseable forwarded method resp", "nodeId", c.nodeID, "topic", env.Topic)
		return
	}
	c.methodRouter.dispatch(isLegacy, &clusterMsg{
		topic:   env.Topic,
		payload: env.Payload,
	})
}
