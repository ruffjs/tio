package embed

import (
	"bytes"
	"errors"
	"net"
	"sync"
	"time"

	mqtt "github.com/wind-c/comqtt/v2/mqtt"
	"github.com/wind-c/comqtt/v2/mqtt/packets"
)

type clientAdmissionEntry struct {
	mu   sync.Mutex
	refs int
}

// clusterRuntime holds per-session admission, candidate, and sequence state
// used exclusively when a ClusterExtension is attached to Broker. In
// single-node mode this struct is never allocated and none of its hooks are
// registered with comqtt.
type clusterRuntime struct {
	ext ClusterExtension

	mu                 sync.Mutex
	pendingCandidates  map[*mqtt.Client]SessionInfo
	pendingByConn      map[net.Conn]SessionInfo
	liveSessions       map[uint64]*mqtt.Client
	sessionSeqByClient map[*mqtt.Client]uint64
	liveClientSeq      map[string]uint64

	admissionMu       sync.Mutex
	admissionLocks    map[string]*clientAdmissionEntry
	admissionByClient map[*mqtt.Client]string
	admissionByConn   map[net.Conn]*mqtt.Client
}

func newClusterRuntime(ext ClusterExtension) *clusterRuntime {
	return &clusterRuntime{
		ext:                ext,
		pendingCandidates:  make(map[*mqtt.Client]SessionInfo),
		pendingByConn:      make(map[net.Conn]SessionInfo),
		liveSessions:       make(map[uint64]*mqtt.Client),
		sessionSeqByClient: make(map[*mqtt.Client]uint64),
		liveClientSeq:      make(map[string]uint64),
		admissionLocks:     make(map[string]*clientAdmissionEntry),
		admissionByClient:  make(map[*mqtt.Client]string),
		admissionByConn:    make(map[net.Conn]*mqtt.Client),
	}
}

func (rt *clusterRuntime) reset() {
	rt.mu.Lock()
	clear(rt.pendingCandidates)
	clear(rt.pendingByConn)
	clear(rt.liveSessions)
	clear(rt.sessionSeqByClient)
	clear(rt.liveClientSeq)
	rt.mu.Unlock()

	rt.admissionMu.Lock()
	clear(rt.admissionLocks)
	clear(rt.admissionByClient)
	clear(rt.admissionByConn)
	rt.admissionMu.Unlock()
}

func (rt *clusterRuntime) acquireClientAdmission(cl *mqtt.Client) {
	if cl == nil {
		return
	}
	rt.admissionMu.Lock()
	entry := rt.admissionLocks[cl.ID]
	if entry == nil {
		entry = &clientAdmissionEntry{}
		rt.admissionLocks[cl.ID] = entry
	}
	entry.refs++
	rt.admissionMu.Unlock()

	entry.mu.Lock()

	rt.admissionMu.Lock()
	rt.admissionByClient[cl] = cl.ID
	if cl.Net.Conn != nil {
		rt.admissionByConn[cl.Net.Conn] = cl
	}
	rt.admissionMu.Unlock()
}

func (rt *clusterRuntime) releaseClientAdmission(cl *mqtt.Client) {
	if cl == nil {
		return
	}
	rt.admissionMu.Lock()
	clientID, ok := rt.admissionByClient[cl]
	if !ok {
		rt.admissionMu.Unlock()
		return
	}
	delete(rt.admissionByClient, cl)
	if cl.Net.Conn != nil && rt.admissionByConn[cl.Net.Conn] == cl {
		delete(rt.admissionByConn, cl.Net.Conn)
	}
	entry := rt.admissionLocks[clientID]
	if entry != nil {
		entry.refs--
		if entry.refs <= 0 {
			delete(rt.admissionLocks, clientID)
		}
	}
	rt.admissionMu.Unlock()

	if entry != nil {
		entry.mu.Unlock()
	}
}

func (rt *clusterRuntime) releaseClientAdmissionByConn(conn net.Conn) {
	if conn == nil {
		return
	}
	rt.admissionMu.Lock()
	cl := rt.admissionByConn[conn]
	rt.admissionMu.Unlock()
	if cl != nil {
		rt.releaseClientAdmission(cl)
	}
}

func (rt *clusterRuntime) registerCandidate(b *Broker, cl *mqtt.Client, username string) SessionInfo {
	info := SessionInfo{
		Seq:        b.sessionSeq.Add(1),
		ClientID:   cl.ID,
		Username:   username,
		RemoteAddr: cl.Net.Remote,
		EventTime:  time.Now(),
	}
	rt.mu.Lock()
	rt.pendingCandidates[cl] = info
	if cl.Net.Conn != nil {
		rt.pendingByConn[cl.Net.Conn] = info
	}
	rt.mu.Unlock()
	return info
}

func (rt *clusterRuntime) cancelCandidate(cl *mqtt.Client) {
	rt.mu.Lock()
	delete(rt.pendingCandidates, cl)
	if cl.Net.Conn != nil {
		delete(rt.pendingByConn, cl.Net.Conn)
	}
	rt.mu.Unlock()
}

func (rt *clusterRuntime) consumeAbortedCandidate(conn net.Conn) (SessionInfo, bool) {
	if conn == nil {
		return SessionInfo{}, false
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	info, ok := rt.pendingByConn[conn]
	if !ok {
		return SessionInfo{}, false
	}
	delete(rt.pendingByConn, conn)
	for cl, cInfo := range rt.pendingCandidates {
		if cInfo.Seq == info.Seq {
			delete(rt.pendingCandidates, cl)
			break
		}
	}
	return info, true
}

func (rt *clusterRuntime) onConnClosed(conn net.Conn) {
	rt.releaseClientAdmissionByConn(conn)
	if aborted, ok := rt.consumeAbortedCandidate(conn); ok {
		rt.ext.OnCandidateAborted(aborted)
	}
}

func (rt *clusterRuntime) registerLiveSession(b *Broker, cl *mqtt.Client, username string) SessionInfo {
	rt.mu.Lock()
	defer rt.mu.Unlock()

	info, hasCand := rt.pendingCandidates[cl]
	if hasCand {
		delete(rt.pendingCandidates, cl)
		if cl.Net.Conn != nil {
			delete(rt.pendingByConn, cl.Net.Conn)
		}
		info.EventTime = time.Now()
	} else {
		info = SessionInfo{
			Seq:        b.sessionSeq.Add(1),
			ClientID:   cl.ID,
			Username:   username,
			RemoteAddr: cl.Net.Remote,
			EventTime:  time.Now(),
		}
	}
	seq := info.Seq
	rt.liveSessions[seq] = cl
	rt.sessionSeqByClient[cl] = seq
	rt.liveClientSeq[cl.ID] = seq

	b.markLive(cl.ID, username)
	return info
}

func (rt *clusterRuntime) unregisterLiveSession(b *Broker, cl *mqtt.Client) uint64 {
	rt.mu.Lock()
	defer rt.mu.Unlock()

	seq, ok := rt.sessionSeqByClient[cl]
	if ok {
		delete(rt.sessionSeqByClient, cl)
		delete(rt.liveSessions, seq)
	}
	if curSeq, exists := rt.liveClientSeq[cl.ID]; !exists || curSeq == seq {
		delete(rt.liveClientSeq, cl.ID)
		b.markOffline(cl.ID)
	}
	return seq
}

func (rt *clusterRuntime) hasLiveSession(seq uint64) bool {
	if seq == 0 {
		return false
	}
	rt.mu.Lock()
	cl := rt.liveSessions[seq]
	rt.mu.Unlock()
	return cl != nil && !cl.Closed()
}

func (rt *clusterRuntime) closeSession(seq uint64, reason error) bool {
	if seq == 0 {
		return false
	}
	rt.mu.Lock()
	cl := rt.liveSessions[seq]
	if cl == nil {
		for cand, info := range rt.pendingCandidates {
			if info.Seq == seq {
				cl = cand
				break
			}
		}
	}
	rt.mu.Unlock()
	if cl == nil || cl.Closed() {
		return false
	}
	cl.Stop(reason)
	return true
}

// clusterAuthHook wraps authHook to run cluster ownership arbitration after
// auth/ACL pass and BEFORE comqtt's inheritClientSession replaces any existing
// same-clientId session.
type clusterAuthHook struct {
	mqtt.HookBase
	b    *Broker
	auth authHook
	rt   *clusterRuntime
}

func (h *clusterAuthHook) ID() string {
	return "auth"
}

func (h *clusterAuthHook) Provides(b byte) bool {
	return h.auth.Provides(b)
}

func (h *clusterAuthHook) OnConnectAuthenticate(cl *mqtt.Client, pk packets.Packet) bool {
	if !h.auth.OnConnectAuthenticate(cl, pk) {
		return false
	}

	// Holding the per-clientId admission lock across [OnPreConnect ..
	// OnSessionEstablished] ensures an older candidate paused after OnPreConnect
	// cannot be overtaken on this broker and later close a newer same-clientId
	// winner inside comqtt's inheritClientSession.
	h.rt.acquireClientAdmission(cl)
	info := h.rt.registerCandidate(h.b, cl, string(cl.Properties.Username))
	if !h.rt.ext.OnPreConnect(info) {
		h.rt.cancelCandidate(cl)
		if svr := h.b.server(); svr != nil {
			_ = svr.SendConnack(cl, packets.ErrServerUnavailable, false, nil)
		}
		cl.Stop(packets.ErrServerUnavailable)
		h.rt.releaseClientAdmission(cl)
		return false
	}
	// Bound handshake write stalls (SendConnack / ResendInflightMessages)
	// while the per-clientId admission lock is held; cleared in
	// OnSessionEstablished.
	if cl.Net.Conn != nil {
		_ = cl.Net.Conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	}
	return true
}

func (h *clusterAuthHook) OnACLCheck(cl *mqtt.Client, topic string, write bool) bool {
	return h.auth.OnACLCheck(cl, topic, write)
}

// clusterPresenceHook delegates session established and disconnect events to
// ClusterExtension instead of emitting local presence directly.
type clusterPresenceHook struct {
	mqtt.HookBase
	b  *Broker
	rt *clusterRuntime
}

func (h *clusterPresenceHook) ID() string {
	return "presence"
}

func (h *clusterPresenceHook) Provides(b byte) bool {
	return b == mqtt.OnSessionEstablished || b == mqtt.OnDisconnect
}

func (h *clusterPresenceHook) OnSessionEstablished(cl *mqtt.Client, pk packets.Packet) {
	if cl.Net.Conn != nil {
		_ = cl.Net.Conn.SetWriteDeadline(time.Time{})
	}
	defer h.rt.releaseClientAdmission(cl)

	configureTCPKeepAlive(cl)

	username := string(cl.Properties.Username)
	svr := h.b.server()
	if svr == nil {
		return
	}
	if existing, ok := svr.Clients.Get(cl.ID); !ok || existing != cl || existing.Closed() {
		return
	}
	info := h.rt.registerLiveSession(h.b, cl, username)
	h.rt.ext.OnSessionEstablished(info)
}

func (h *clusterPresenceHook) OnDisconnect(cl *mqtt.Client, err error, expire bool) {
	seq := h.rt.unregisterLiveSession(h.b, cl)
	if seq == 0 {
		return
	}
	takenOver := errors.Is(cl.StopCause(), packets.ErrSessionTakenOver)
	h.rt.ext.OnSessionDisconnected(SessionInfo{
		Seq:        seq,
		ClientID:   cl.ID,
		Username:   string(cl.Properties.Username),
		RemoteAddr: cl.Net.Remote,
		EventTime:  time.Now(),
	}, err, takenOver)
}

// clusterPublishHook intercepts non-inline retained MQTT publishes via
// ClusterExtension before forwarding to the NATS bridge and dispatching live
// subscriber delivery once in OnPublished.
type clusterPublishHook struct {
	mqtt.HookBase
	b  *Broker
	rt *clusterRuntime
}

func (h *clusterPublishHook) ID() string {
	return "publish"
}

func (h *clusterPublishHook) Provides(b byte) bool {
	return b == mqtt.OnPublish || b == mqtt.OnPublished
}

func (h *clusterPublishHook) OnPublish(cl *mqtt.Client, pk packets.Packet) (packets.Packet, error) {
	if !cl.Net.Inline {
		var interceptedRetain bool
		if pk.FixedHeader.Retain {
			meta := extractRetainedMeta(pk)
			if err := h.rt.ext.OnRetainedPublish(pk.TopicName, bytes.Clone(pk.Payload), meta); err != nil {
				if cl.Properties.ProtocolVersion == 5 && pk.FixedHeader.Qos > 0 {
					return pk, packets.ErrUnspecifiedError
				}
				return pk, packets.ErrRejectPacket
			}
			interceptedRetain = true
		}
		if h.b.bridge != nil && forwardable(h.b.opt.ProtocolMode, pk.TopicName) {
			h.b.bridge.Forward(pk.TopicName, pk.Payload, pk.FixedHeader.Qos)
		}
		if interceptedRetain {
			// Setting pk.Ignore=true with err=nil tells comqtt to:
			// - skip s.retainMessage (cluster watcher is sole index writer)
			// - still execute standard QoS 1/2 PUBACK/PUBREC handling
			// - avoid logging a hook error
			// - invoke OnPublished with the original packet (RETAIN=1, original QoS,
			//   origin, MQTT 5 properties) for single live subscriber delivery.
			pk.Ignore = true
			return pk, nil
		}
	}
	return pk, nil
}

func (h *clusterPublishHook) OnPublished(cl *mqtt.Client, pk packets.Packet) {
	if !cl.Net.Inline && pk.Ignore && pk.FixedHeader.Retain {
		if svr := h.b.server(); svr != nil {
			pk.Ignore = false
			svr.PublishToSubscribers(pk, true)
		}
	}
}

func extractRetainedMeta(pk packets.Packet) RetainedMeta {
	created := pk.Created
	if created <= 0 {
		created = time.Now().Unix()
	}
	meta := RetainedMeta{
		Qos:               pk.FixedHeader.Qos,
		PayloadFormatFlag: pk.Properties.PayloadFormatFlag,
		PayloadFormat:     pk.Properties.PayloadFormat,
		ContentType:       pk.Properties.ContentType,
		ResponseTopic:     pk.Properties.ResponseTopic,
		CreatedUnix:       created,
	}
	if len(pk.Properties.CorrelationData) > 0 {
		meta.CorrelationData = bytes.Clone(pk.Properties.CorrelationData)
	}
	if len(pk.Properties.User) > 0 {
		meta.UserProperties = make([]UserProperty, len(pk.Properties.User))
		for i, u := range pk.Properties.User {
			meta.UserProperties[i] = UserProperty{Key: u.Key, Val: u.Val}
		}
	}
	if pk.Properties.MessageExpiryInterval > 0 {
		meta.ExpiresAtUnix = created + int64(pk.Properties.MessageExpiryInterval)
	}
	return meta
}
