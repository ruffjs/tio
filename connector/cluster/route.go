package cluster

import (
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

	"ruff.io/tio/connector"
	"ruff.io/tio/connector/mqtt/embed"
)

const (
	defaultCASMaxRetries      = 16
	defaultKVOpTimeout        = 3 * time.Second
	defaultDisconnectRetries  = 6
	defaultWatcherInitTimeout = 10 * time.Second
)

// ErrSupersededClaim indicates a candidate session's claim version was already
// overtaken by a newer candidate in TIO_PRESENCE.
var ErrSupersededClaim = errors.New("presence claim superseded by newer session")

// OwnerSnapshot preserves the previously committed online owner while a
// candidate MQTT handshake is still pending (before CONNACK completes). It is
// internal to TIO_PRESENCE KV and never exposed in external presence payloads.
type OwnerSnapshot struct {
	NodeID        string `json:"nodeId"`
	ClientID      string `json:"clientId,omitempty"`
	ClaimVersion  uint64 `json:"claimVersion,omitzero"`
	Epoch         int64  `json:"epoch,omitzero"`
	RemoteAddr    string `json:"remoteAddr,omitempty"`
	ConnectedAtUs int64  `json:"connectedAtUs,omitzero"`
}

// PresenceRecord is the authoritative internal ownership and connectivity
// record stored in the TIO_PRESENCE NATS KV bucket (keyed by thingId).
// ClaimVersion, Epoch, Pending, Restored, and PrevOwner are tio-internal only
// and never exposed in external MQTT/NATS presence payloads.
type PresenceRecord struct {
	ThingID          string         `json:"thingId"`
	NodeID           string         `json:"nodeId"`
	ClientID         string         `json:"clientId,omitempty"`
	Connected        bool           `json:"connected"`
	Pending          bool           `json:"pending,omitzero"`
	Restored         bool           `json:"restored,omitzero"`
	PrevOwner        *OwnerSnapshot `json:"prevOwner,omitzero"`
	ClaimVersion     uint64         `json:"claimVersion,omitzero"`
	Epoch            int64          `json:"epoch"`
	RemoteAddr       string         `json:"remoteAddr,omitempty"`
	ConnectedAtUs    int64          `json:"connectedAtUs,omitzero"`
	DisconnectedAtUs int64          `json:"disconnectedAtUs,omitzero"`
	DisconnectReason string         `json:"disconnectReason,omitempty"`
	UpdatedAtUs      int64          `json:"updatedAtUs"`
}

// EffectiveOwner returns the currently committed owner for downlink routing
// and kick operations. While a candidate handshake is Pending, any previously
// committed PrevOwner remains the effective owner until the candidate commits.
func (r PresenceRecord) EffectiveOwner() PresenceRecord {
	if !r.Pending {
		return r
	}
	if r.PrevOwner == nil || r.PrevOwner.NodeID == "" {
		return PresenceRecord{
			ThingID:      r.ThingID,
			Connected:    false,
			ClaimVersion: r.ClaimVersion,
			Epoch:        r.Epoch,
			UpdatedAtUs:  r.UpdatedAtUs,
		}
	}
	return PresenceRecord{
		ThingID:       r.ThingID,
		NodeID:        r.PrevOwner.NodeID,
		ClientID:      r.PrevOwner.ClientID,
		Connected:     true,
		ClaimVersion:  r.ClaimVersion,
		Epoch:         r.Epoch,
		RemoteAddr:    r.PrevOwner.RemoteAddr,
		ConnectedAtUs: r.PrevOwner.ConnectedAtUs,
		UpdatedAtUs:   r.UpdatedAtUs,
	}
}

// RouteEntry is a cached view of a PresenceRecord with its authoritative NATS
// KV revision.
type RouteEntry struct {
	Record  PresenceRecord
	KVRev   uint64
	syncGen uint64
}

func (r RouteEntry) toClientInfo() connector.ClientInfo {
	ci := connector.ClientInfo{
		ClientId:         r.Record.ClientID,
		Username:         r.Record.ThingID,
		Connected:        r.Record.Connected,
		DisconnectReason: r.Record.DisconnectReason,
		RemoteAddr:       r.Record.RemoteAddr,
		PresenceEpoch:    r.Record.Epoch,
		PresenceRevision: r.KVRev,
	}
	if ci.ClientId == "" {
		ci.ClientId = r.Record.ThingID
	}
	if r.Record.ConnectedAtUs > 0 {
		t := time.UnixMicro(r.Record.ConnectedAtUs)
		ci.ConnectedAt = &t
	}
	if r.Record.DisconnectedAtUs > 0 {
		t := time.UnixMicro(r.Record.DisconnectedAtUs)
		ci.DisconnectedAt = &t
	}
	return ci
}

// localSession tracks one established physical MQTT connection in embed.Broker.
type localSession struct {
	seq         uint64
	clientID    string
	remoteAddr  string
	connectedAt time.Time

	owned         bool
	suppressed    bool
	ownerEpoch    int64
	ownerRev      uint64
	ownerClaimVer uint64
}

// pendingClaim holds a KV ownership claim won during OnPreConnect (before
// comqtt replaces any existing same-clientId session) while the MQTT handshake
// (SendConnack) completes.
type pendingClaim struct {
	seq           uint64
	clientID      string
	remoteAddr    string
	connectedAt   time.Time
	claimVersion  uint64
	rec           PresenceRecord
	rev           uint64
	prevOwner     *OwnerSnapshot
	prevConnected bool
	superseded    bool
}

type thingState struct {
	mu              sync.Mutex
	emitMu          sync.Mutex // serializes per-thing presence version check + MQTT/DB/NATS emission
	sessions        map[uint64]*localSession
	pending         map[uint64]*pendingClaim
	activeSeq       uint64
	maxSeenRev      uint64
	maxSeenEpoch    int64
	maxSeenClaimVer uint64
	maxSeenNode     string
	publishedRev    uint64
}

func newThingState() *thingState {
	return &thingState{
		sessions: make(map[uint64]*localSession),
		pending:  make(map[uint64]*pendingClaim),
	}
}

func (c *Connector) getThingState(thingID string) *thingState {
	if v, ok := c.things.Load(thingID); ok {
		return v.(*thingState)
	}
	st := newThingState()
	actual, _ := c.things.LoadOrStore(thingID, st)
	return actual.(*thingState)
}

func (c *Connector) nextEpoch(floor int64) int64 {
	now := time.Now().UnixNano()
	for {
		cur := c.lastEpoch.Load()
		next := max(now, cur+1)
		if floor >= next {
			next = floor + 1
		}
		if c.lastEpoch.CompareAndSwap(cur, next) {
			return next
		}
	}
}

// allocateClaimVersion allocates a single immutable, globally monotonic version
// from the shared JetStream sequence stream (TIO_PRESENCE_SEQ), avoiding any
// reliance on cross-host wall clocks.
func (c *Connector) allocateClaimVersion() (uint64, error) {
	if c.js == nil {
		return 0, errors.New("cluster JetStream unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.kvOpTimeout())
	defer cancel()
	ack, err := c.js.Publish(SubjectPresenceSeq, nil, nats.Context(ctx))
	if err != nil {
		return 0, fmt.Errorf("allocate claim version: %w", err)
	}
	return ack.Sequence, nil
}

// AllocateClaimVersionForTest exposes claim version allocation for failover
// monotonicity tests.
func (c *Connector) AllocateClaimVersionForTest() (uint64, error) {
	return c.allocateClaimVersion()
}

func isKVConflict(err error) bool {
	return errors.Is(err, nats.ErrKeyExists) || errors.Is(err, nats.ErrKeyRevisionMismatch)
}

func (c *Connector) updateRouteCache(thingID string, rec PresenceRecord, rev uint64, syncGen uint64) {
	c.routeMu.Lock()
	defer c.routeMu.Unlock()
	if existing, ok := c.routes[thingID]; ok {
		if rev < existing.KVRev || (rev == existing.KVRev && rec.Epoch < existing.Record.Epoch) {
			if syncGen > existing.syncGen {
				existing.syncGen = syncGen
				c.routes[thingID] = existing
			}
			return
		}
	}
	c.routes[thingID] = RouteEntry{
		Record:  rec,
		KVRev:   rev,
		syncGen: syncGen,
	}
}

func (c *Connector) deleteRouteCache(thingID string, rev uint64) {
	c.routeMu.Lock()
	defer c.routeMu.Unlock()
	if existing, ok := c.routes[thingID]; ok && rev > 0 && rev < existing.KVRev {
		return
	}
	delete(c.routes, thingID)
}

func (c *Connector) getRoute(thingID string) (RouteEntry, bool) {
	c.routeMu.RLock()
	defer c.routeMu.RUnlock()
	e, ok := c.routes[thingID]
	return e, ok
}

func (c *Connector) snapshotRoutes() []RouteEntry {
	c.routeMu.RLock()
	defer c.routeMu.RUnlock()
	out := make([]RouteEntry, 0, len(c.routes))
	for _, e := range c.routes {
		out = append(out, e)
	}
	return out
}

// isLogicalOwner reports whether this node currently holds confirmed cluster
// ownership AND a live physical connection for thingID.
func (c *Connector) isLogicalOwner(thingID string) (uint64, int64, uint64, bool) {
	v, ok := c.things.Load(thingID)
	if !ok {
		return 0, 0, 0, false
	}
	st := v.(*thingState)
	st.mu.Lock()
	seq := st.activeSeq
	var ls *localSession
	if seq != 0 {
		ls = st.sessions[seq]
	}
	if ls == nil || !ls.owned || ls.suppressed {
		st.mu.Unlock()
		return 0, 0, 0, false
	}
	epoch, rev := ls.ownerEpoch, ls.ownerRev
	st.mu.Unlock()

	if !c.local.HasLiveSession(seq) {
		return 0, 0, 0, false
	}
	if route, ok := c.getRoute(thingID); ok {
		if route.Record.NodeID != c.nodeID && isNewerVersion(route.KVRev, route.Record.Epoch, rev, epoch) {
			return 0, 0, 0, false
		}
	}
	return seq, epoch, rev, true
}

func isNewerVersion(revA uint64, epochA int64, revB uint64, epochB int64) bool {
	if revA != revB {
		return revA > revB
	}
	return epochA > epochB
}

// OnPreConnect implements embed.SessionCoordinator.
// It runs inside comqtt's OnConnectAuthenticate — after auth/ACL pass and
// BEFORE inheritClientSession replaces any existing same-clientId session.
// All fallible ownership arbitration (shared sequence allocation + TIO_PRESENCE
// KV CAS) happens here: any failure rejects ONLY the candidate and leaves any
// existing valid session (same or different clientId), KV, and DB intact.
func (c *Connector) OnPreConnect(s embed.SessionInfo) bool {
	thingID := s.Username
	if strings.HasPrefix(thingID, "$") {
		return true
	}
	if !validKVKey(thingID) {
		return false
	}
	if c.getPresenceKV() == nil {
		slog.Warn("rejecting connect: TIO_PRESENCE KV unavailable",
			"nodeId", c.nodeID, "thingId", thingID, "clientId", s.ClientID, "seq", s.Seq)
		return false
	}

	claimVer, err := c.allocateClaimVersion()
	if err != nil {
		slog.Warn("rejecting connect: allocate claim version failed",
			"nodeId", c.nodeID, "thingId", thingID, "clientId", s.ClientID, "seq", s.Seq, "error", err)
		return false
	}

	st := c.getThingState(thingID)
	claimRes, err := c.claimPresenceKV(thingID, s, claimVer)
	if err != nil {
		slog.Warn("rejecting connect: cluster presence claim failed",
			"nodeId", c.nodeID, "thingId", thingID, "clientId", s.ClientID, "seq", s.Seq,
			"claimVersion", claimVer, "error", err)
		if claimRes.wroteAttempted && !errors.Is(err, ErrSupersededClaim) {
			// If the KV write actually landed on the server before an ACK
			// timeout, asynchronously verify by ClaimVersion and roll back.
			c.reconcileAbortedClaimAsync(thingID, &pendingClaim{
				seq:           s.Seq,
				clientID:      s.ClientID,
				remoteAddr:    s.RemoteAddr,
				connectedAt:   s.EventTime,
				claimVersion:  claimVer,
				rec:           claimRes.rec,
				prevOwner:     claimRes.prevOwner,
				prevConnected: claimRes.prevConnected,
			})
		}
		return false
	}

	st.mu.Lock()
	if isNewerVersion(st.maxSeenRev, st.maxSeenEpoch, claimRes.rev, claimRes.rec.Epoch) ||
		st.maxSeenClaimVer > claimVer {
		// Already overtaken by a strictly newer session while our CAS returned.
		st.mu.Unlock()
		return false
	}

	pc := &pendingClaim{
		seq:           s.Seq,
		clientID:      s.ClientID,
		remoteAddr:    s.RemoteAddr,
		connectedAt:   s.EventTime,
		claimVersion:  claimVer,
		rec:           claimRes.rec,
		rev:           claimRes.rev,
		prevOwner:     claimRes.prevOwner,
		prevConnected: claimRes.prevConnected,
	}
	for _, oldPending := range st.pending {
		if oldPending.rev < claimRes.rev || oldPending.claimVersion < claimVer {
			oldPending.superseded = true
		}
	}
	st.pending[s.Seq] = pc
	st.mu.Unlock()
	return true
}

// OnSessionEstablished implements embed.SessionCoordinator.
// Transitions the pre-won Pending KV claim to committed (Pending: false) via
// CAS, then closes any superseded older local physical session (different
// clientId) and notifies the displaced remote owner.
func (c *Connector) OnSessionEstablished(s embed.SessionInfo) {
	thingID := s.Username
	if strings.HasPrefix(thingID, "$") || !validKVKey(thingID) {
		return
	}

	st := c.getThingState(thingID)
	var pc *pendingClaim
	var alreadySuperseded bool
	var abortedBeforeLive bool

	st.mu.Lock()
	pc = st.pending[s.Seq]
	delete(st.pending, s.Seq)
	switch {
	case pc == nil:
		alreadySuperseded = true
	case pc.superseded ||
		isNewerVersion(st.maxSeenRev, st.maxSeenEpoch, pc.rev, pc.rec.Epoch) ||
		st.maxSeenClaimVer > pc.claimVersion:
		alreadySuperseded = true
	case !c.local.HasLiveSession(s.Seq):
		abortedBeforeLive = true
	}
	st.mu.Unlock()

	if alreadySuperseded {
		c.local.CloseSessionWithTakeover(s.Seq)
		return
	}
	if abortedBeforeLive {
		c.cleanupAbortedClaim(thingID, pc)
		return
	}

	var committedRec PresenceRecord
	var committedRev uint64
	if pc.rec.Pending {
		// Cross-node takeover: commit Pending -> Committed via CAS (with
		// ClaimVersion read-back to detect ACK-lost commits).
		var superseded bool
		var err error
		committedRec, committedRev, superseded, err = c.commitEstablishedKV(thingID, pc)
		if err != nil {
			c.local.CloseSessionWithTakeover(s.Seq)
			if !superseded {
				slog.Warn("cluster presence stage-2 commit failed; reconciling pending claim",
					"nodeId", c.nodeID, "thingId", thingID, "seq", s.Seq, "claimVersion", pc.claimVersion, "error", err)
				c.cleanupAbortedClaim(thingID, pc)
			}
			return
		}
	} else {
		// Same-node / offline connect: already authoritatively committed in
		// OnPreConnect before comqtt replaced any local session.
		committedRec = pc.rec
		committedRev = pc.rev
	}

	var supersededLocal []uint64
	var lostAfterCommit bool
	var diedAfterCommit bool

	st.mu.Lock()
	switch {
	case isNewerVersion(st.maxSeenRev, st.maxSeenEpoch, committedRev, committedRec.Epoch) ||
		st.maxSeenClaimVer > pc.claimVersion:
		lostAfterCommit = true
	case !c.local.HasLiveSession(s.Seq):
		diedAfterCommit = true
	default:
		ls := &localSession{
			seq:           s.Seq,
			clientID:      s.ClientID,
			remoteAddr:    s.RemoteAddr,
			connectedAt:   s.EventTime,
			owned:         true,
			ownerEpoch:    committedRec.Epoch,
			ownerRev:      committedRev,
			ownerClaimVer: pc.claimVersion,
		}
		for oldSeq, old := range st.sessions {
			if oldSeq == s.Seq {
				continue
			}
			old.owned = false
			old.suppressed = true
			supersededLocal = append(supersededLocal, oldSeq)
		}
		st.sessions[s.Seq] = ls
		st.activeSeq = s.Seq
		st.maxSeenRev = committedRev
		st.maxSeenEpoch = committedRec.Epoch
		st.maxSeenClaimVer = pc.claimVersion
		st.maxSeenNode = c.nodeID
	}
	st.mu.Unlock()

	if lostAfterCommit {
		c.local.CloseSessionWithTakeover(s.Seq)
		return
	}
	if diedAfterCommit {
		c.commitDisconnect(thingID, s, pc.connectedAt, committedRec.Epoch, committedRev, pc.claimVersion, "closed during establish", true)
		return
	}

	// Only AFTER ownership is committed do we close exact older local physical sessions.
	for _, oldSeq := range supersededLocal {
		c.local.CloseSessionWithTakeover(oldSeq)
	}

	c.updateRouteCache(thingID, committedRec, committedRev, 0)

	if pc.prevOwner != nil && pc.prevOwner.NodeID != "" && pc.prevOwner.NodeID != c.nodeID {
		c.sendTakeover(pc.prevOwner.NodeID, thingID, s.ClientID, committedRec.Epoch, committedRev, pc.claimVersion)
	}

	ci := connector.ClientInfo{
		ClientId:         s.ClientID,
		Username:         thingID,
		Connected:        true,
		ConnectedAt:      new(s.EventTime),
		RemoteAddr:       s.RemoteAddr,
		PresenceEpoch:    committedRec.Epoch,
		PresenceRevision: committedRev,
	}
	c.emitPresenceIfCurrent(thingID, st, ci, true)
}

func (c *Connector) commitEstablishedKV(thingID string, pc *pendingClaim) (PresenceRecord, uint64, bool, error) {
	kv := c.getPresenceKV()
	if kv == nil {
		return PresenceRecord{}, 0, false, errors.New("TIO_PRESENCE KV unavailable")
	}
	committedEpoch := c.nextEpoch(pc.rec.Epoch)
	rec := PresenceRecord{
		ThingID:       thingID,
		NodeID:        c.nodeID,
		ClientID:      pc.clientID,
		Connected:     true,
		Pending:       false,
		ClaimVersion:  pc.claimVersion,
		Epoch:         committedEpoch,
		RemoteAddr:    pc.remoteAddr,
		ConnectedAtUs: pc.connectedAt.UnixMicro(),
		UpdatedAtUs:   time.Now().UnixMicro(),
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return PresenceRecord{}, 0, false, fmt.Errorf("marshal committed presence: %w", err)
	}
	rev, err := kv.Update(thingID, data, pc.rev)
	if err == nil {
		return rec, rev, false, nil
	}

	// Read back authoritative KV by ClaimVersion to distinguish:
	// (a) commit actually landed on server but ACK was lost/timed out,
	// (b) a strictly newer owner superseded this candidate, or
	// (c) commit genuinely failed and our Pending record still sits in KV.
	if entry, gErr := kv.Get(thingID); gErr == nil {
		var cur PresenceRecord
		if json.Unmarshal(entry.Value(), &cur) == nil {
			if cur.ClaimVersion == pc.claimVersion &&
				cur.NodeID == c.nodeID &&
				cur.ClientID == pc.clientID &&
				cur.Connected &&
				!cur.Pending {
				return cur, entry.Revision(), false, nil
			}
			if cur.ClaimVersion > pc.claimVersion {
				return PresenceRecord{}, 0, true, ErrSupersededClaim
			}
		}
	}

	if isKVConflict(err) || errors.Is(err, nats.ErrKeyNotFound) {
		return PresenceRecord{}, 0, true, err
	}
	return PresenceRecord{}, 0, false, fmt.Errorf("kv commit presence: %w", err)
}

// OnCandidateAborted implements embed.SessionCoordinator.
// Invoked if a candidate passed OnPreConnect (won KV CAS) but failed the MQTT
// handshake (e.g. SendConnack write error) before OnSessionEstablished ran.
func (c *Connector) OnCandidateAborted(s embed.SessionInfo) {
	thingID := s.Username
	if strings.HasPrefix(thingID, "$") || !validKVKey(thingID) {
		return
	}
	v, ok := c.things.Load(thingID)
	if !ok {
		return
	}
	st := v.(*thingState)

	st.mu.Lock()
	pc := st.pending[s.Seq]
	delete(st.pending, s.Seq)
	st.mu.Unlock()
	if pc == nil {
		return
	}
	c.cleanupAbortedClaim(thingID, pc)
}

func (c *Connector) cleanupAbortedClaim(thingID string, pc *pendingClaim) {
	if pc == nil {
		return
	}
	if !c.reconcileAbortedClaimOnce(thingID, pc) {
		c.reconcileAbortedClaimAsync(thingID, pc)
	}
}

func (c *Connector) reconcileAbortedClaimAsync(thingID string, pc *pendingClaim) {
	if pc == nil {
		return
	}
	cp := *pc
	if pc.prevOwner != nil {
		prevCopy := *pc.prevOwner
		cp.prevOwner = &prevCopy
	}
	c.bgWG.Go(func() {
		backoff := 50 * time.Millisecond
		for range 24 {
			if c.stopping.Load() {
				return
			}
			select {
			case <-c.stopCh:
				return
			case <-time.After(backoff):
			}
			if c.reconcileAbortedClaimOnce(thingID, &cp) {
				return
			}
			backoff = min(backoff*2, 500*time.Millisecond)
		}
		slog.Warn("exhausted async pending claim reconciliation retries",
			"nodeId", c.nodeID, "thingId", thingID, "claimVersion", cp.claimVersion)
	})
}

// reconcileAbortedClaimOnce reads back TIO_PRESENCE by pc.claimVersion and
// restores/releases ONLY state currently held by this exact aborted candidate.
// Returns true when converged (or superseded by a newer owner); returns false
// on transient errors or CAS conflicts that should be retried.
func (c *Connector) reconcileAbortedClaimOnce(thingID string, pc *pendingClaim) bool {
	if pc == nil {
		return true
	}
	st := c.getThingState(thingID)

	var restoreLS *localSession
	var restoreSeq uint64
	st.mu.Lock()
	if pc.superseded || st.maxSeenClaimVer > pc.claimVersion {
		st.mu.Unlock()
		return true
	}
	if oldSeq := st.activeSeq; oldSeq != 0 && oldSeq != pc.seq {
		if old := st.sessions[oldSeq]; old != nil && old.owned && !old.suppressed && c.local.HasLiveSession(oldSeq) {
			cp := *old
			restoreLS = &cp
			restoreSeq = oldSeq
		}
	}
	st.mu.Unlock()

	kv := c.getPresenceKV()
	if kv == nil {
		return false
	}

	entry, err := kv.Get(thingID)
	if err != nil {
		if errors.Is(err, nats.ErrKeyNotFound) {
			return true
		}
		return false
	}
	var cur PresenceRecord
	if uErr := json.Unmarshal(entry.Value(), &cur); uErr != nil {
		return true
	}
	curRev := entry.Revision()

	// Strict ClaimVersion guard: never modify state owned by another candidate/owner.
	if cur.ClaimVersion != pc.claimVersion || cur.NodeID != c.nodeID || !cur.Connected || cur.Restored {
		return true
	}

	// Case A: An older valid local session (different clientId) is still live on
	// this node because commit never ran; restore TIO_PRESENCE back to it via CAS.
	if restoreLS != nil {
		restoredEpoch := c.nextEpoch(max(cur.Epoch, pc.rec.Epoch))
		restoredRec := PresenceRecord{
			ThingID:       thingID,
			NodeID:        c.nodeID,
			ClientID:      restoreLS.clientID,
			Connected:     true,
			Pending:       false,
			Restored:      true,
			ClaimVersion:  pc.claimVersion,
			Epoch:         restoredEpoch,
			RemoteAddr:    restoreLS.remoteAddr,
			ConnectedAtUs: restoreLS.connectedAt.UnixMicro(),
			UpdatedAtUs:   time.Now().UnixMicro(),
		}
		data, mErr := json.Marshal(restoredRec)
		if mErr != nil {
			return true
		}
		restoredRev, uErr := kv.Update(thingID, data, curRev)
		if uErr != nil {
			return false
		}
		st.mu.Lock()
		if curSess := st.sessions[restoreSeq]; curSess != nil && curSess.owned && !curSess.suppressed {
			curSess.ownerEpoch = restoredEpoch
			curSess.ownerRev = restoredRev
			curSess.ownerClaimVer = pc.claimVersion
		}
		if isNewerVersion(restoredRev, restoredEpoch, st.maxSeenRev, st.maxSeenEpoch) {
			st.maxSeenRev = restoredRev
			st.maxSeenEpoch = restoredEpoch
			st.maxSeenNode = c.nodeID
		}
		if pc.claimVersion > st.maxSeenClaimVer {
			st.maxSeenClaimVer = pc.claimVersion
		}
		st.mu.Unlock()
		c.updateRouteCache(thingID, restoredRec, restoredRev, 0)
		return true
	}

	// Case B: A remote node was the previously committed online owner when this
	// candidate started its handshake; restore TIO_PRESENCE back to that remote
	// owner with Restored=true via CAS. If the remote session has already
	// disconnected in the meantime, that node's watcher sees Restored=true with
	// no live session and transitions KV & DB cleanly to offline.
	prevOwner := pc.prevOwner
	if prevOwner == nil {
		prevOwner = cur.PrevOwner
	}
	if prevOwner != nil && prevOwner.NodeID != "" && prevOwner.NodeID != c.nodeID {
		restoredEpoch := c.nextEpoch(max(cur.Epoch, pc.rec.Epoch))
		restoredRec := PresenceRecord{
			ThingID:       thingID,
			NodeID:        prevOwner.NodeID,
			ClientID:      prevOwner.ClientID,
			Connected:     true,
			Pending:       false,
			Restored:      true,
			ClaimVersion:  pc.claimVersion,
			Epoch:         restoredEpoch,
			RemoteAddr:    prevOwner.RemoteAddr,
			ConnectedAtUs: prevOwner.ConnectedAtUs,
			UpdatedAtUs:   time.Now().UnixMicro(),
		}
		data, mErr := json.Marshal(restoredRec)
		if mErr != nil {
			return true
		}
		restoredRev, uErr := kv.Update(thingID, data, curRev)
		if uErr != nil {
			return false
		}
		st.mu.Lock()
		if isNewerVersion(restoredRev, restoredEpoch, st.maxSeenRev, st.maxSeenEpoch) {
			st.maxSeenRev = restoredRev
			st.maxSeenEpoch = restoredEpoch
			st.maxSeenNode = restoredRec.NodeID
		}
		if pc.claimVersion > st.maxSeenClaimVer {
			st.maxSeenClaimVer = pc.claimVersion
		}
		st.mu.Unlock()
		c.updateRouteCache(thingID, restoredRec, restoredRev, 0)
		return true
	}

	// Case C: No live local or remote owner remains; release KV cleanly to
	// offline via CAS on curRev.
	now := time.Now()
	offEpoch := c.nextEpoch(max(cur.Epoch, pc.rec.Epoch))
	offRec := PresenceRecord{
		ThingID:          thingID,
		NodeID:           c.nodeID,
		ClientID:         pc.clientID,
		Connected:        false,
		ClaimVersion:     pc.claimVersion,
		Epoch:            offEpoch,
		RemoteAddr:       pc.remoteAddr,
		ConnectedAtUs:    pc.connectedAt.UnixMicro(),
		DisconnectedAtUs: now.UnixMicro(),
		DisconnectReason: "handshake aborted",
		UpdatedAtUs:      now.UnixMicro(),
	}
	data, mErr := json.Marshal(offRec)
	if mErr != nil {
		return true
	}
	newRev, uErr := kv.Update(thingID, data, curRev)
	if uErr != nil {
		return false
	}
	s := embed.SessionInfo{
		Seq:        pc.seq,
		ClientID:   pc.clientID,
		Username:   thingID,
		RemoteAddr: pc.remoteAddr,
		EventTime:  now,
	}
	c.finalizeDisconnect(thingID, s, pc.connectedAt, offRec, newRev, pc.prevConnected)
	return true
}

type claimResult struct {
	rec            PresenceRecord
	rev            uint64
	prevOwner      *OwnerSnapshot
	prevConnected  bool
	wroteAttempted bool
}

func (c *Connector) claimPresenceKV(thingID string, s embed.SessionInfo, claimVer uint64) (claimResult, error) {
	kv := c.getPresenceKV()
	if kv == nil {
		return claimResult{}, errors.New("TIO_PRESENCE KV unavailable")
	}

	deadline := time.Now().Add(c.kvOpTimeout())
	for attempt := range defaultCASMaxRetries {
		if time.Now().After(deadline) {
			return claimResult{}, context.DeadlineExceeded
		}

		entry, err := kv.Get(thingID)
		if err != nil {
			if errors.Is(err, nats.ErrKeyNotFound) {
				// Offline / brand-new connect: commit Pending=false directly in
				// OnPreConnect so no fallible Stage 2 KV write occurs after CONNACK.
				epoch := c.nextEpoch(0)
				rec := PresenceRecord{
					ThingID:       thingID,
					NodeID:        c.nodeID,
					ClientID:      s.ClientID,
					Connected:     true,
					Pending:       false,
					ClaimVersion:  claimVer,
					Epoch:         epoch,
					RemoteAddr:    s.RemoteAddr,
					ConnectedAtUs: s.EventTime.UnixMicro(),
					UpdatedAtUs:   time.Now().UnixMicro(),
				}
				data, mErr := json.Marshal(rec)
				if mErr != nil {
					return claimResult{}, fmt.Errorf("marshal presence: %w", mErr)
				}
				rev, cErr := kv.Create(thingID, data)
				if cErr == nil {
					return claimResult{rec: rec, rev: rev}, nil
				}
				if isKVConflict(cErr) {
					sleepJitter(attempt)
					continue
				}
				return claimResult{rec: rec, wroteAttempted: true}, fmt.Errorf("kv create presence: %w", cErr)
			}
			return claimResult{}, fmt.Errorf("kv get presence: %w", err)
		}

		var oldRec PresenceRecord
		if uErr := json.Unmarshal(entry.Value(), &oldRec); uErr != nil {
			slog.Warn("corrupt TIO_PRESENCE value; overwriting via CAS", "thingId", thingID, "error", uErr)
		}
		// Never allow an older candidate's CAS retry to overtake a newer session.
		if oldRec.ClaimVersion >= claimVer {
			return claimResult{}, fmt.Errorf("%w: existing=%d candidate=%d", ErrSupersededClaim, oldRec.ClaimVersion, claimVer)
		}

		var prevOwner *OwnerSnapshot
		switch {
		case oldRec.Connected && !oldRec.Pending && oldRec.NodeID != "":
			prevOwner = &OwnerSnapshot{
				NodeID:        oldRec.NodeID,
				ClientID:      oldRec.ClientID,
				ClaimVersion:  oldRec.ClaimVersion,
				Epoch:         oldRec.Epoch,
				RemoteAddr:    oldRec.RemoteAddr,
				ConnectedAtUs: oldRec.ConnectedAtUs,
			}
		case oldRec.Pending && oldRec.PrevOwner != nil && oldRec.PrevOwner.NodeID != "":
			cp := *oldRec.PrevOwner
			prevOwner = &cp
		}

		// Use 2-stage Pending ONLY when displacing a live REMOTE owner so that
		// the remote node's watcher never closes the remote session before this
		// candidate finishes CONNACK. For same-node or offline connects, commit
		// Pending=false atomically here BEFORE comqtt's inheritClientSession
		// replaces any local same-clientId socket.
		isCrossNodeTakeover := prevOwner != nil && prevOwner.NodeID != "" && prevOwner.NodeID != c.nodeID
		epoch := c.nextEpoch(oldRec.Epoch)
		rec := PresenceRecord{
			ThingID:       thingID,
			NodeID:        c.nodeID,
			ClientID:      s.ClientID,
			Connected:     true,
			Pending:       isCrossNodeTakeover,
			ClaimVersion:  claimVer,
			Epoch:         epoch,
			RemoteAddr:    s.RemoteAddr,
			ConnectedAtUs: s.EventTime.UnixMicro(),
			UpdatedAtUs:   time.Now().UnixMicro(),
		}
		if isCrossNodeTakeover {
			rec.PrevOwner = prevOwner
		}
		data, mErr := json.Marshal(rec)
		if mErr != nil {
			return claimResult{}, fmt.Errorf("marshal presence: %w", mErr)
		}
		rev, uErr := kv.Update(thingID, data, entry.Revision())
		if uErr == nil {
			return claimResult{
				rec:           rec,
				rev:           rev,
				prevOwner:     prevOwner,
				prevConnected: prevOwner != nil,
			}, nil
		}
		if isKVConflict(uErr) {
			sleepJitter(attempt)
			continue
		}
		return claimResult{
			rec:            rec,
			prevOwner:      prevOwner,
			prevConnected:  prevOwner != nil,
			wroteAttempted: true,
		}, fmt.Errorf("kv update presence: %w", uErr)
	}

	return claimResult{}, fmt.Errorf("presence CAS retries exhausted for %q", thingID)
}

// OnSessionDisconnected implements embed.SessionCoordinator.
func (c *Connector) OnSessionDisconnected(s embed.SessionInfo, discErr error, takenOver bool) {
	thingID := s.Username
	if strings.HasPrefix(thingID, "$") || !validKVKey(thingID) {
		return
	}

	v, ok := c.things.Load(thingID)
	if !ok {
		return
	}
	st := v.(*thingState)

	st.mu.Lock()
	ls := st.sessions[s.Seq]
	delete(st.sessions, s.Seq)
	if ls == nil {
		st.mu.Unlock()
		return
	}
	wasOwned := ls.owned && st.activeSeq == s.Seq
	// Suppress offline ONLY when THIS authenticated thing itself has a valid
	// successor. A different thing connecting with the same clientId causes
	// comqtt to stop this socket with ErrSessionTakenOver, which must NOT
	// suppress releasing this thing's KV/DB presence.
	hasSameThingSuccessor := ls.suppressed ||
		(st.activeSeq != 0 && st.activeSeq != s.Seq) ||
		isNewerVersion(st.maxSeenRev, st.maxSeenEpoch, ls.ownerRev, ls.ownerEpoch)
	if !hasSameThingSuccessor && takenOver {
		for _, pc := range st.pending {
			if !pc.superseded && pc.clientID == s.ClientID &&
				(pc.claimVersion > ls.ownerClaimVer || isNewerVersion(pc.rev, pc.rec.Epoch, ls.ownerRev, ls.ownerEpoch)) {
				hasSameThingSuccessor = true
				break
			}
		}
	}
	ownerEpoch := ls.ownerEpoch
	ownerRev := ls.ownerRev
	ownerClaimVer := ls.ownerClaimVer
	connectedAt := ls.connectedAt
	if st.activeSeq == s.Seq {
		st.activeSeq = 0
	}
	ls.owned = false
	st.mu.Unlock()

	if !wasOwned || hasSameThingSuccessor {
		return
	}

	discReason := ""
	if discErr != nil {
		discReason = discErr.Error()
		if len(discReason) > 256 {
			discReason = discReason[:256]
		}
	}

	c.commitDisconnect(thingID, s, connectedAt, ownerEpoch, ownerRev, ownerClaimVer, discReason, true)
}

func isSameDisconnectRecord(cur, want PresenceRecord) bool {
	return !cur.Connected && !cur.Pending &&
		cur.ThingID == want.ThingID &&
		cur.NodeID == want.NodeID &&
		cur.ClientID == want.ClientID &&
		cur.ClaimVersion == want.ClaimVersion &&
		cur.Epoch == want.Epoch &&
		cur.DisconnectedAtUs == want.DisconnectedAtUs
}

type disconnectInspectOutcome uint8

const (
	disconnectReadFailed disconnectInspectOutcome = iota
	disconnectStillOwned
	disconnectCommitted
	disconnectSuperseded
)

// inspectDisconnectKV checks authoritative KV after a failed disconnect CAS
// update to distinguish four outcomes:
//   - disconnectCommitted: THIS exact offline record already committed (e.g. lost ACK)
//   - disconnectSuperseded: key deleted or a newer revision/owner already overtook ownerRev
//   - disconnectStillOwned: ownerRev is still intact so caller should retry CAS update
//   - disconnectReadFailed: KV read failed transiently; caller MUST keep retrying (bounded)
func inspectDisconnectKV(
	kv nats.KeyValue,
	thingID string,
	ownerRev uint64,
	want PresenceRecord,
) (PresenceRecord, uint64, disconnectInspectOutcome) {
	if kv == nil {
		return PresenceRecord{}, 0, disconnectReadFailed
	}
	entry, err := kv.Get(thingID)
	if err != nil {
		if errors.Is(err, nats.ErrKeyNotFound) {
			return PresenceRecord{}, 0, disconnectSuperseded
		}
		return PresenceRecord{}, 0, disconnectReadFailed
	}
	rev := entry.Revision()
	if rev <= ownerRev {
		return PresenceRecord{}, 0, disconnectStillOwned
	}
	var cur PresenceRecord
	if err := json.Unmarshal(entry.Value(), &cur); err == nil && isSameDisconnectRecord(cur, want) {
		return cur, rev, disconnectCommitted
	}
	return PresenceRecord{}, 0, disconnectSuperseded
}

func (c *Connector) commitDisconnect(
	thingID string,
	s embed.SessionInfo,
	connectedAt time.Time,
	ownerEpoch int64,
	ownerRev uint64,
	ownerClaimVer uint64,
	discReason string,
	emit bool,
) {
	offEpoch := c.nextEpoch(ownerEpoch)
	offRec := PresenceRecord{
		ThingID:          thingID,
		NodeID:           c.nodeID,
		ClientID:         s.ClientID,
		Connected:        false,
		ClaimVersion:     ownerClaimVer,
		Epoch:            offEpoch,
		RemoteAddr:       s.RemoteAddr,
		ConnectedAtUs:    connectedAt.UnixMicro(),
		DisconnectedAtUs: s.EventTime.UnixMicro(),
		DisconnectReason: discReason,
		UpdatedAtUs:      time.Now().UnixMicro(),
	}
	data, err := json.Marshal(offRec)
	if err != nil {
		slog.Error("marshal disconnect presence", "thingId", thingID, "error", err)
		return
	}

	kv := c.getPresenceKV()
	if kv == nil {
		c.releasePresenceKVAsync(thingID, s, connectedAt, ownerRev, offRec, data, emit)
		return
	}

	newRev, err := kv.Update(thingID, data, ownerRev)
	if err != nil {
		if errors.Is(err, nats.ErrKeyNotFound) {
			slog.Debug("suppressing disconnect: presence key deleted",
				"nodeId", c.nodeID, "thingId", thingID, "ownerRev", ownerRev)
			return
		}
		curRec, curRev, outcome := inspectDisconnectKV(kv, thingID, ownerRev, offRec)
		switch outcome {
		case disconnectCommitted:
			slog.Warn("presence disconnect ACK lost but offline record committed; finalizing idempotently",
				"nodeId", c.nodeID, "thingId", thingID, "ownerRev", ownerRev, "committedRev", curRev)
			c.finalizeDisconnect(thingID, s, connectedAt, curRec, curRev, emit)
			return
		case disconnectSuperseded:
			slog.Debug("suppressing disconnect: presence ownership already advanced",
				"nodeId", c.nodeID, "thingId", thingID, "ownerRev", ownerRev)
			return
		}
		// disconnectStillOwned or disconnectReadFailed (even after CAS conflict!):
		// schedule bounded async recovery with the exact same offRec/data.
		slog.Warn("presence disconnect CAS/read-back inconclusive; scheduling async recovery",
			"nodeId", c.nodeID, "thingId", thingID, "ownerRev", ownerRev, "error", err)
		c.releasePresenceKVAsync(thingID, s, connectedAt, ownerRev, offRec, data, emit)
		return
	}

	c.finalizeDisconnect(thingID, s, connectedAt, offRec, newRev, emit)
}

func (c *Connector) finalizeDisconnect(
	thingID string,
	s embed.SessionInfo,
	connectedAt time.Time,
	offRec PresenceRecord,
	newRev uint64,
	emit bool,
) {
	st := c.getThingState(thingID)
	st.mu.Lock()
	if isNewerVersion(newRev, offRec.Epoch, st.maxSeenRev, st.maxSeenEpoch) {
		st.maxSeenRev = newRev
		st.maxSeenEpoch = offRec.Epoch
		st.maxSeenNode = c.nodeID
	}
	st.mu.Unlock()

	c.updateRouteCache(thingID, offRec, newRev, 0)
	if !emit {
		return
	}

	ci := connector.ClientInfo{
		ClientId:         s.ClientID,
		Username:         thingID,
		Connected:        false,
		ConnectedAt:      new(connectedAt),
		DisconnectedAt:   new(s.EventTime),
		DisconnectReason: offRec.DisconnectReason,
		RemoteAddr:       s.RemoteAddr,
		PresenceEpoch:    offRec.Epoch,
		PresenceRevision: newRev,
	}
	c.emitPresenceIfCurrent(thingID, st, ci, false)
}

// emitPresenceIfCurrent serializes per-thing version checking and synchronous
// MQTT/DB/NATS emission (via st.emitMu, keeping slow TIO_RETAINED KV writes
// outside the lock) so an older presence callback on this node can never
// overtake a newer one without blocking other devices.
func (c *Connector) emitPresenceIfCurrent(thingID string, st *thingState, ci connector.ClientInfo, connected bool) {
	st.emitMu.Lock()

	st.mu.Lock()
	if ci.PresenceRevision <= st.publishedRev ||
		isNewerVersion(st.maxSeenRev, st.maxSeenEpoch, ci.PresenceRevision, ci.PresenceEpoch) {
		st.mu.Unlock()
		st.emitMu.Unlock()
		slog.Debug("suppressing stale presence callback",
			"nodeId", c.nodeID, "thingId", thingID, "connected", connected,
			"rev", ci.PresenceRevision, "maxSeenRev", st.maxSeenRev, "publishedRev", st.publishedRev)
		return
	}
	if route, ok := c.getRoute(thingID); ok && isNewerVersion(route.KVRev, route.Record.Epoch, ci.PresenceRevision, ci.PresenceEpoch) {
		st.mu.Unlock()
		st.emitMu.Unlock()
		slog.Debug("suppressing stale presence callback against route cache",
			"nodeId", c.nodeID, "thingId", thingID, "connected", connected,
			"rev", ci.PresenceRevision, "routeRev", route.KVRev)
		return
	}
	st.publishedRev = ci.PresenceRevision
	st.mu.Unlock()

	topic, payload, ok := c.local.EmitPresenceEventOnly(ci)
	st.emitMu.Unlock()

	if ok {
		c.syncPresenceRetained(topic, payload, connected, ci.PresenceEpoch, ci.PresenceRevision)
	}
}

func (c *Connector) releasePresenceKVAsync(
	thingID string,
	s embed.SessionInfo,
	connectedAt time.Time,
	ownerRev uint64,
	offRec PresenceRecord,
	data []byte,
	emit bool,
) {
	c.bgWG.Go(func() {
		backoff := 100 * time.Millisecond
		for range defaultDisconnectRetries {
			if c.stopping.Load() {
				return
			}
			kv := c.getPresenceKV()
			if kv != nil {
				newRev, err := kv.Update(thingID, data, ownerRev)
				if err == nil {
					c.finalizeDisconnect(thingID, s, connectedAt, offRec, newRev, emit)
					return
				}
				if errors.Is(err, nats.ErrKeyNotFound) {
					return
				}
				curRec, curRev, outcome := inspectDisconnectKV(kv, thingID, ownerRev, offRec)
				switch outcome {
				case disconnectCommitted:
					slog.Warn("async presence disconnect read-back confirmed committed offline record",
						"nodeId", c.nodeID, "thingId", thingID, "ownerRev", ownerRev, "committedRev", curRev)
					c.finalizeDisconnect(thingID, s, connectedAt, curRec, curRev, emit)
					return
				case disconnectSuperseded:
					return
				}
				// disconnectStillOwned or disconnectReadFailed: keep bounded retrying
				// with the same offRec/data until authoritative KV confirms outcome.
			}
			select {
			case <-c.stopCh:
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, 2*time.Second)
		}
		slog.Warn("exhausted async presence disconnect CAS retries",
			"nodeId", c.nodeID, "thingId", thingID, "ownerRev", ownerRev)
	})
}

// handleTakeover enforces that any local session or pending candidate older
// than (newRev, newEpoch, newClaimVer) is immediately suppressed and closed
// without emitting disconnect/offline.
func (c *Connector) handleTakeover(thingID, newNodeID, clientID string, newEpoch int64, newRev, newClaimVer uint64) {
	if newNodeID == "" || newNodeID == c.nodeID {
		return
	}

	st := c.getThingState(thingID)
	var toClose []uint64

	st.mu.Lock()
	if !isNewerVersion(newRev, newEpoch, st.maxSeenRev, st.maxSeenEpoch) {
		st.mu.Unlock()
		return
	}
	st.maxSeenRev = newRev
	st.maxSeenEpoch = newEpoch
	if newClaimVer > st.maxSeenClaimVer {
		st.maxSeenClaimVer = newClaimVer
	}
	st.maxSeenNode = newNodeID

	for _, pc := range st.pending {
		if isNewerVersion(newRev, newEpoch, pc.rev, pc.rec.Epoch) || (newClaimVer > 0 && newClaimVer > pc.claimVersion) {
			pc.superseded = true
		}
	}
	for seq, ls := range st.sessions {
		if ls.owned && isNewerVersion(newRev, newEpoch, ls.ownerRev, ls.ownerEpoch) {
			ls.owned = false
			ls.suppressed = true
			if st.activeSeq == seq {
				st.activeSeq = 0
			}
			toClose = append(toClose, seq)
		}
	}
	st.mu.Unlock()

	for _, seq := range toClose {
		c.local.CloseSessionWithTakeover(seq)
	}

	c.updateRouteCache(thingID, PresenceRecord{
		ThingID:      thingID,
		NodeID:       newNodeID,
		ClientID:     clientID,
		Connected:    true,
		ClaimVersion: newClaimVer,
		Epoch:        newEpoch,
		UpdatedAtUs:  time.Now().UnixMicro(),
	}, newRev, 0)
}

func (c *Connector) startPresenceWatcher(parentCtx, initCtx context.Context) error {
	if err := initCtx.Err(); err != nil {
		return err
	}
	kv := c.getPresenceKV()
	if kv == nil {
		return errors.New("TIO_PRESENCE KV not initialized")
	}

	initialSynced := make(chan struct{})
	var initialOnce sync.Once
	markSynced := func() {
		initialOnce.Do(func() { close(initialSynced) })
	}

	watcher, err := watchAllBounded(parentCtx, initCtx, kv)
	if err != nil {
		return fmt.Errorf("watch TIO_PRESENCE: %w", err)
	}

	c.bgWG.Go(func() {
		c.runPresenceWatcherLoop(parentCtx, watcher, markSynced)
	})

	select {
	case <-initialSynced:
		return initCtx.Err()
	case <-initCtx.Done():
		return fmt.Errorf("timeout waiting for TIO_PRESENCE initial sync: %w", initCtx.Err())
	case <-parentCtx.Done():
		return parentCtx.Err()
	}
}

func (c *Connector) runPresenceWatcherLoop(ctx context.Context, watcher nats.KeyWatcher, onInitialSync func()) {
	var syncGen uint64 = 1
	for {
		if watcher != nil {
			c.consumePresenceWatcher(ctx, watcher, syncGen, onInitialSync)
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

		kv := c.getPresenceKV()
		if kv == nil {
			continue
		}
		next, err := kv.WatchAll(nats.Context(ctx))
		if err != nil {
			slog.Warn("recreate TIO_PRESENCE watcher failed", "nodeId", c.nodeID, "error", err)
			continue
		}
		syncGen++
		watcher = next
	}
}

func (c *Connector) consumePresenceWatcher(ctx context.Context, watcher nats.KeyWatcher, syncGen uint64, onInitialSync func()) {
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
			if entry == nil {
				if inSnapshot {
					inSnapshot = false
					if syncGen > 1 {
						c.pruneStaleRoutes(syncGen)
					}
					onInitialSync()
				}
				continue
			}
			c.applyPresenceWatchEntry(entry, syncGen)
		}
	}
}

func (c *Connector) pruneStaleRoutes(syncGen uint64) {
	c.routeMu.Lock()
	defer c.routeMu.Unlock()
	for k, e := range c.routes {
		if e.syncGen < syncGen && e.Record.NodeID != c.nodeID {
			delete(c.routes, k)
		}
	}
}

func (c *Connector) applyPresenceWatchEntry(entry nats.KeyValueEntry, syncGen uint64) {
	thingID := entry.Key()
	switch entry.Operation() {
	case nats.KeyValueDelete, nats.KeyValuePurge:
		c.deleteRouteCache(thingID, entry.Revision())
		return
	}

	var rec PresenceRecord
	if err := json.Unmarshal(entry.Value(), &rec); err != nil {
		slog.Warn("unmarshal TIO_PRESENCE entry failed", "key", thingID, "error", err)
		return
	}
	if rec.ThingID == "" {
		rec.ThingID = thingID
	}
	rev := entry.Revision()

	// Never trigger takeover or disturb the existing owner while a candidate
	// handshake is still Pending (CONNACK has not succeeded yet).
	if rec.Pending {
		if rec.PrevOwner != nil && rec.PrevOwner.NodeID != "" && rec.PrevOwner.NodeID != c.nodeID {
			c.updateRouteCache(thingID, rec.EffectiveOwner(), rev, syncGen)
		}
		return
	}

	c.updateRouteCache(thingID, rec, rev, syncGen)

	if rec.Connected && rec.NodeID != "" && rec.NodeID != c.nodeID {
		c.handleTakeover(thingID, rec.NodeID, rec.ClientID, rec.Epoch, rev, rec.ClaimVersion)
		return
	}

	// Advance per-thing high-water mark so any delayed callback on this node
	// sees the newer revision even for offline records or same-node transitions.
	st := c.getThingState(thingID)
	var releaseRestored bool
	st.mu.Lock()
	if rec.Restored && rec.Connected && rec.NodeID == c.nodeID {
		var matchedLive bool
		if seq := st.activeSeq; seq != 0 {
			if ls := st.sessions[seq]; ls != nil && ls.owned && !ls.suppressed &&
				(rec.ClientID == "" || ls.clientID == rec.ClientID) &&
				c.local.HasLiveSession(seq) {
				matchedLive = true
				if rev > ls.ownerRev {
					ls.ownerRev = rev
					ls.ownerEpoch = rec.Epoch
					if rec.ClaimVersion > ls.ownerClaimVer {
						ls.ownerClaimVer = rec.ClaimVersion
					}
				}
			}
		}
		if !matchedLive && len(st.pending) == 0 {
			releaseRestored = true
		}
	}
	if isNewerVersion(rev, rec.Epoch, st.maxSeenRev, st.maxSeenEpoch) {
		st.maxSeenRev = rev
		st.maxSeenEpoch = rec.Epoch
		st.maxSeenNode = rec.NodeID
	}
	if rec.ClaimVersion > st.maxSeenClaimVer {
		st.maxSeenClaimVer = rec.ClaimVersion
	}
	st.mu.Unlock()

	if releaseRestored {
		// This node's session already disconnected while a remote candidate was
		// Pending, and the remote candidate subsequently aborted and restored
		// ownership to us. Release the restored KV record to offline via CAS.
		connectedAt := time.UnixMicro(rec.ConnectedAtUs)
		if rec.ConnectedAtUs <= 0 {
			connectedAt = time.Now()
		}
		s := embed.SessionInfo{
			ClientID:   rec.ClientID,
			Username:   thingID,
			RemoteAddr: rec.RemoteAddr,
			EventTime:  time.Now(),
		}
		c.bgWG.Go(func() {
			c.commitDisconnect(thingID, s, connectedAt, rec.Epoch, rev, rec.ClaimVersion, "disconnected during aborted takeover", true)
		})
	}
}

func sleepJitter(attempt int) {
	base := time.Duration(min(attempt+1, 6)) * 2 * time.Millisecond
	jitter := time.Duration(rand.IntN(4)) * time.Millisecond
	time.Sleep(base + jitter)
}
