package shadow

import (
	"container/heap"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	mrand "math/rand"
	"slices"
	"sync"
	"time"

	"ruff.io/tio/connector"
	"ruff.io/tio/metrics"
)

const clearTopic = "$tio/internal/shadow/clear"

const (
	RetryResultSkipped RetryPublishResult = iota
	RetryResultSent
	RetryResultError
)

type RetryPublishResult int

type DeltaRetryMsg struct {
	Version   int64
	Delta     StateValue
	DeltaMeta MetaValue
	Desired   StateValue
}

type DeltaRetrySubscribe func(ctx context.Context, thingId string, msg DeltaRetryMsg) RetryPublishResult

type retryClearMsg struct {
	ThingId    string `json:"thingId"`
	Version    int64  `json:"version,omitempty"`
	Delete     bool   `json:"delete,omitempty"`
	OriginNode string `json:"originNode,omitempty"`
}

type deltaRetryConfig struct {
	delays         []time.Duration
	jitter         float64
	manualCooldown time.Duration
	getTimeout     time.Duration
	ratePerSec     int
	workers        int
	maxPending     int
}

func defaultDeltaRetryConfig() *deltaRetryConfig {
	return &deltaRetryConfig{
		delays:         []time.Duration{30 * time.Second, 90 * time.Second, 270 * time.Second},
		jitter:         0.2,
		manualCooldown: 2 * time.Second,
		getTimeout:     time.Second,
		ratePerSec:     500,
		workers:        8,
		maxPending:     10000,
	}
}

type deltaRetryEntry struct {
	thingId     string
	version     int64
	attempt     int
	nextRetryAt time.Time
	index       int
	cancelled   bool
}

type deltaRetryHeap []*deltaRetryEntry

func (h deltaRetryHeap) Len() int           { return len(h) }
func (h deltaRetryHeap) Less(i, j int) bool { return h[i].nextRetryAt.Before(h[j].nextRetryAt) }
func (h deltaRetryHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}
func (h *deltaRetryHeap) Push(x any) {
	e := x.(*deltaRetryEntry)
	e.index = len(*h)
	*h = append(*h, e)
}
func (h *deltaRetryHeap) Pop() any {
	old := *h
	n := len(old)
	e := old[n-1]
	old[n-1] = nil
	e.index = -1
	*h = old[:n-1]
	return e
}

type retryBroadcaster interface {
	Publish(topic string, payload []byte) error
	Subscribe(ctx context.Context, topic string, callback func(msg connector.Message)) error
}

type retryClusterChecker interface {
	IsCluster() bool
}

func (s *shadowSvc) initDeltaRetry(ctx context.Context) {
	if !s.cfg.IsDeltaRetryEnabled() {
		return
	}
	s.retryOnce.Do(func() {
		if s.retryCfg == nil {
			s.retryCfg = defaultDeltaRetryConfig()
		}
		if s.retryPending == nil {
			s.retryPending = make(map[string]*deltaRetryEntry)
		}
		if s.retryInFlight == nil {
			s.retryInFlight = make(map[string]*deltaRetryEntry)
		}
		if s.retryWake == nil {
			s.retryWake = make(chan struct{}, 1)
		}
		if s.retryLastManual == nil {
			s.retryLastManual = make(map[string]time.Time)
		}
		if s.retrySelfID == "" {
			s.retrySelfID = newRetrySelfID()
		}

		var bcast retryBroadcaster
		var cluster bool
		if checker, ok := s.connectorChecker.(retryClusterChecker); ok && checker.IsCluster() {
			if b, ok := s.connectorChecker.(retryBroadcaster); ok {
				bcast = b
				cluster = true
			}
		}
		s.retryMu.Lock()
		s.retryCluster = cluster
		s.retryBroadcaster = bcast
		s.retryStarted = true
		s.retryMu.Unlock()

		if bcast != nil {
			if err := bcast.Subscribe(ctx, clearTopic, s.handleRetryClear); err != nil {
				slog.Warn("subscribe shadow retry clear topic", "error", err)
			}
		}
		go s.retryLoop(ctx)
	})
}

func newRetrySelfID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return time.Now().Format("20060102150405.000000000")
	}
	return hex.EncodeToString(b[:])
}

func (s *shadowSvc) retryPendingCount() int {
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	return len(s.retryPending)
}

func (s *shadowSvc) updateRetryPendingMetricLocked() {
	metrics.ShadowDeltaRetryPending.Set(float64(len(s.retryPending)))
}

func (s *shadowSvc) retryDelay(attempt int) time.Duration {
	delays := s.retryCfg.delays
	if len(delays) == 0 {
		return 30 * time.Second
	}
	if attempt < 0 {
		attempt = 0
	}
	if attempt >= len(delays) {
		attempt = len(delays) - 1
	}
	d := delays[attempt]
	if s.retryCfg.jitter <= 0 {
		return d
	}
	factor := 1 + (mrand.Float64()*2-1)*s.retryCfg.jitter
	return time.Duration(float64(d) * factor)
}

func (s *shadowSvc) enqueueRetryLocked(thingId string, version int64, attempt int, next time.Time) bool {
	if e, ok := s.retryPending[thingId]; ok {
		e.version = version
		e.attempt = attempt
		e.nextRetryAt = next
		heap.Fix(&s.retryHeap, e.index)
		return true
	}
	if s.retryCfg.maxPending > 0 && len(s.retryPending) >= s.retryCfg.maxPending {
		metrics.ShadowDeltaRetryDropped.Inc()
		if n := s.retryDroppedLogs.Add(1); n == 1 || n%100 == 0 {
			slog.Warn("shadow delta retry pending full, dropping new entry", "thingId", thingId, "dropped", n)
		}
		return false
	}
	e := &deltaRetryEntry{
		thingId:     thingId,
		version:     version,
		attempt:     attempt,
		nextRetryAt: next,
		index:       -1,
	}
	s.retryPending[thingId] = e
	heap.Push(&s.retryHeap, e)
	s.updateRetryPendingMetricLocked()
	return true
}

func (s *shadowSvc) hasRetrySubscribers() bool {
	s.subMu.RLock()
	defer s.subMu.RUnlock()
	return len(s.deltaRetrySubs) > 0
}

func (s *shadowSvc) enqueueRetry(thingId string, version int64) {
	if !s.hasRetrySubscribers() {
		return
	}
	s.retryMu.Lock()
	if !s.retryStarted {
		s.retryMu.Unlock()
		return
	}
	if s.retryCfg == nil {
		s.retryCfg = defaultDeltaRetryConfig()
	}
	if s.retryPending == nil {
		s.retryPending = make(map[string]*deltaRetryEntry)
	}
	if old, ok := s.retryInFlight[thingId]; ok {
		old.cancelled = true
		delete(s.retryInFlight, thingId)
	}
	ok := s.enqueueRetryLocked(thingId, version, 0, time.Now().Add(s.retryDelay(0)))
	s.retryMu.Unlock()
	if ok {
		select {
		case s.retryWake <- struct{}{}:
		default:
		}
	}
}

func (s *shadowSvc) removeRetryLocked(thingId string) bool {
	removed := false
	if e, ok := s.retryPending[thingId]; ok {
		delete(s.retryPending, thingId)
		if e.index >= 0 && e.index < len(s.retryHeap) {
			heap.Remove(&s.retryHeap, e.index)
		}
		removed = true
	}
	if e, ok := s.retryInFlight[thingId]; ok {
		e.cancelled = true
		delete(s.retryInFlight, thingId)
		removed = true
	}
	delete(s.retryLastManual, thingId)
	if removed {
		s.updateRetryPendingMetricLocked()
	}
	return removed
}

func (s *shadowSvc) removeRetry(thingId string) bool {
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	return s.removeRetryLocked(thingId)
}

func (s *shadowSvc) cancelRetry(thingId string, version int64, deleted bool) bool {
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	removed := false
	if e, ok := s.retryPending[thingId]; ok && (deleted || version >= e.version) {
		delete(s.retryPending, thingId)
		if e.index >= 0 && e.index < len(s.retryHeap) {
			heap.Remove(&s.retryHeap, e.index)
		}
		removed = true
	}
	if e, ok := s.retryInFlight[thingId]; ok && (deleted || version >= e.version) {
		e.cancelled = true
		delete(s.retryInFlight, thingId)
		removed = true
	}
	if removed {
		delete(s.retryLastManual, thingId)
		s.updateRetryPendingMetricLocked()
	}
	return removed
}

func (s *shadowSvc) broadcastRetryClear(thingId string, version int64, deleted bool) {
	s.retryMu.Lock()
	cluster, bcast, self := s.retryCluster, s.retryBroadcaster, s.retrySelfID
	s.retryMu.Unlock()
	if !cluster || bcast == nil {
		return
	}
	payload, err := json.Marshal(retryClearMsg{
		ThingId: thingId, Version: version, Delete: deleted, OriginNode: self,
	})
	if err != nil {
		return
	}
	if err := bcast.Publish(clearTopic, payload); err != nil {
		slog.Debug("publish shadow retry clear failed", "thingId", thingId, "error", err)
	}
}

func (s *shadowSvc) handleRetryClear(msg connector.Message) {
	var m retryClearMsg
	if err := json.Unmarshal(msg.Payload(), &m); err != nil || m.ThingId == "" {
		return
	}
	s.retryMu.Lock()
	self := s.retrySelfID
	s.retryMu.Unlock()
	if m.OriginNode == self {
		return
	}
	s.cancelRetry(m.ThingId, m.Version, m.Delete)
}

func patchIntersectsDelta(patch, delta map[string]any) bool {
	for k, pv := range patch {
		if pv == nil {
			continue
		}
		dv, ok := delta[k]
		if !ok {
			continue
		}
		pm, pIsMap := pv.(map[string]any)
		dm, dIsMap := dv.(map[string]any)
		if pIsMap && dIsMap {
			if len(pm) == 0 && len(dm) == 0 {
				return true
			}
			if patchIntersectsDelta(pm, dm) {
				return true
			}
			continue
		}
		return true
	}
	return false
}

func (s *shadowSvc) manualDeltaResync(rs *Shadow, patch StateValue) {
	if rs == nil || !s.hasRetrySubscribers() {
		return
	}
	delta, _ := DeltaState(rs.State.Desired, rs.State.Reported, rs.Metadata.Desired)
	if IsStateValueEmpty(delta) || !patchIntersectsDelta(patch, delta) {
		return
	}
	s.retryMu.Lock()
	if !s.retryStarted {
		s.retryMu.Unlock()
		return
	}
	if s.retryCfg == nil {
		s.retryCfg = defaultDeltaRetryConfig()
	}
	now := time.Now()
	if last, ok := s.retryLastManual[rs.ThingId]; ok && now.Sub(last) < s.retryCfg.manualCooldown {
		s.retryMu.Unlock()
		return
	}
	if s.retryLastManual == nil {
		s.retryLastManual = make(map[string]time.Time)
	}
	if s.retryCfg.maxPending > 0 && len(s.retryLastManual) >= s.retryCfg.maxPending {
		for id, ts := range s.retryLastManual {
			if now.Sub(ts) >= s.retryCfg.manualCooldown {
				delete(s.retryLastManual, id)
			}
		}
	}
	if s.retryPending == nil {
		s.retryPending = make(map[string]*deltaRetryEntry)
	}
	if old, ok := s.retryInFlight[rs.ThingId]; ok {
		old.cancelled = true
		delete(s.retryInFlight, rs.ThingId)
	}
	// -1 means the immediate manual send does not consume the 30s/90s/270s retry budget.
	ok := s.enqueueRetryLocked(rs.ThingId, rs.Version, -1, now)
	if ok {
		s.retryLastManual[rs.ThingId] = now
	} else {
		delete(s.retryLastManual, rs.ThingId)
	}
	s.retryMu.Unlock()
	if ok {
		select {
		case s.retryWake <- struct{}{}:
		default:
		}
	}
}

func (s *shadowSvc) nextDueRetry() (*deltaRetryEntry, time.Duration) {
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	if len(s.retryHeap) == 0 {
		return nil, 0
	}
	now := time.Now()
	top := s.retryHeap[0]
	if top.nextRetryAt.After(now) {
		return nil, top.nextRetryAt.Sub(now)
	}
	heap.Pop(&s.retryHeap)
	delete(s.retryPending, top.thingId)
	if old, ok := s.retryInFlight[top.thingId]; ok {
		old.cancelled = true
	}
	if s.retryInFlight == nil {
		s.retryInFlight = make(map[string]*deltaRetryEntry)
	}
	top.cancelled = false
	s.retryInFlight[top.thingId] = top
	s.updateRetryPendingMetricLocked()
	return top, 0
}

func (s *shadowSvc) finishRetryInFlight(e *deltaRetryEntry) {
	s.retryMu.Lock()
	if cur, ok := s.retryInFlight[e.thingId]; ok && cur == e {
		delete(s.retryInFlight, e.thingId)
	}
	s.retryMu.Unlock()
}

func (s *shadowSvc) isRetryCancelled(e *deltaRetryEntry) bool {
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	return e.cancelled
}

func (s *shadowSvc) retryRateWait(ctx context.Context) error {
	rate := s.retryCfg.ratePerSec
	if rate <= 0 {
		return nil
	}
	interval := time.Second / time.Duration(rate)
	if interval <= 0 {
		return nil
	}
	now := time.Now()
	s.retryRateMu.Lock()
	wait := time.Duration(0)
	if s.retryRateNext.After(now) {
		wait = s.retryRateNext.Sub(now)
		s.retryRateNext = s.retryRateNext.Add(interval)
	} else {
		s.retryRateNext = now.Add(interval)
	}
	s.retryRateMu.Unlock()
	if wait <= 0 {
		return nil
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (s *shadowSvc) retryLoop(ctx context.Context) {
	workers := max(s.retryCfg.workers, 1)
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	defer wg.Wait()

	for {
		entry, wait := s.nextDueRetry()
		if entry != nil {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			if err := s.retryRateWait(ctx); err != nil {
				<-sem
				return
			}
			wg.Go(func() {
				defer func() { <-sem }()
				s.executeRetry(ctx, entry)
			})
			continue
		}
		if wait > 0 {
			t := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-s.retryWake:
				if !t.Stop() {
					select {
					case <-t.C:
					default:
					}
				}
			case <-t.C:
			}
		} else {
			select {
			case <-ctx.Done():
				return
			case <-s.retryWake:
			}
		}
	}
}

func (s *shadowSvc) executeRetry(ctx context.Context, e *deltaRetryEntry) {
	defer s.finishRetryInFlight(e)
	if ctx.Err() != nil {
		return
	}
	// Step 1: online check (NATS KV), no DB access for offline devices.
	online := true
	if s.connectorChecker != nil {
		var err error
		online, err = s.connectorChecker.IsConnected(e.thingId)
		if err != nil {
			s.finishRetryAttempt(e, "error", true)
			return
		}
	}
	if !online {
		s.finishRetryAttempt(e, "offline", false)
		return
	}

	// Step 2: DB is the single source of truth.
	getCtx, cancel := context.WithTimeout(ctx, s.retryCfg.getTimeout)
	ss, err := s.repo.Get(getCtx, e.thingId)
	cancel()
	if err != nil {
		s.finishRetryAttempt(e, "error", true)
		return
	}
	if ss == nil {
		s.finishRetryAttempt(e, "deleted", false)
		return
	}
	delta, deltaMeta := DeltaState(ss.State.Desired, ss.State.Reported, ss.Metadata.Desired)
	if IsStateValueEmpty(delta) {
		s.finishRetryAttempt(e, "converged", false)
		return
	}
	if slices.Contains(s.cfg.IgnoreMetadataFor, TopicUpdateDelta) {
		deltaMeta = nil
	}
	if s.isRetryCancelled(e) {
		return
	}

	msg := DeltaRetryMsg{
		Version:   ss.Version,
		Delta:     delta,
		DeltaMeta: deltaMeta,
		Desired:   ss.State.Desired,
	}
	subs := s.snapshotDeltaRetrySubscribers()
	result := RetryResultSkipped
	anySent := false
	anyError := false
	for _, sub := range subs {
		switch sub(ctx, e.thingId, msg) {
		case RetryResultSent:
			anySent = true
		case RetryResultError:
			anyError = true
		}
	}
	switch {
	case anySent:
		result = RetryResultSent
	case anyError:
		result = RetryResultError
	default:
		result = RetryResultSkipped
	}

	switch result {
	case RetryResultSent:
		metrics.ShadowDeltaRetryAttempts.WithLabelValues("sent").Inc()
		if e.attempt+1 >= len(s.retryCfg.delays) {
			s.finishRetryExhausted(e)
			return
		}
		s.rescheduleRetry(e, e.attempt+1, ss.Version)
	case RetryResultSkipped:
		s.finishRetryAttempt(e, "skipped", false)
	case RetryResultError:
		s.finishRetryAttempt(e, "error", true)
	}
}

func (s *shadowSvc) rescheduleRetry(prev *deltaRetryEntry, nextAttempt int, version int64) {
	s.retryMu.Lock()
	if prev.cancelled {
		s.retryMu.Unlock()
		return
	}
	if _, exists := s.retryPending[prev.thingId]; exists {
		// A newer state change or manual resync already owns this thingId.
		s.retryMu.Unlock()
		return
	}
	next := time.Now().Add(s.retryDelay(nextAttempt))
	ok := s.enqueueRetryLocked(prev.thingId, version, nextAttempt, next)
	s.retryMu.Unlock()
	if ok {
		select {
		case s.retryWake <- struct{}{}:
		default:
		}
	}
}

func (s *shadowSvc) finishRetryAttempt(e *deltaRetryEntry, result string, retryable bool) {
	metrics.ShadowDeltaRetryAttempts.WithLabelValues(result).Inc()
	if !retryable {
		if result == "converged" || result == "deleted" {
			s.retryMu.Lock()
			delete(s.retryLastManual, e.thingId)
			s.retryMu.Unlock()
		}
		return
	}
	if e.attempt+1 >= len(s.retryCfg.delays) {
		s.finishRetryExhausted(e)
		return
	}
	s.rescheduleRetry(e, e.attempt+1, e.version)
}

func (s *shadowSvc) finishRetryExhausted(e *deltaRetryEntry) {
	metrics.ShadowDeltaRetryAttempts.WithLabelValues("exhausted").Inc()
	if n := s.retryExhaustedLogs.Add(1); n == 1 || n%100 == 0 {
		slog.Warn("shadow delta retry exhausted", "thingId", e.thingId, "exhausted", n)
	}
	s.retryMu.Lock()
	delete(s.retryLastManual, e.thingId)
	s.retryMu.Unlock()
}
