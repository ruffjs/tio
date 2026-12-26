package shadow

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"ruff.io/tio/connector"
	dbmock "ruff.io/tio/db/mock"
)

type retryTestConnector struct {
	mu           sync.Mutex
	online       map[string]bool
	onlineErr    error
	isConnCalls  atomic.Int32
	cluster      bool
	published    []retryClearMsg
	clearSub     func(msg connector.Message)
	clearTopic   string
}

func (c *retryTestConnector) IsConnected(thingId string) (bool, error) {
	c.isConnCalls.Add(1)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.onlineErr != nil {
		return false, c.onlineErr
	}
	if c.online == nil {
		return true, nil
	}
	v, ok := c.online[thingId]
	if !ok {
		return true, nil
	}
	return v, nil
}

func (c *retryTestConnector) ClientInfo(thingId string) (connector.ClientInfo, error) {
	return connector.ClientInfo{ClientId: thingId}, nil
}

func (c *retryTestConnector) AllClientInfo() ([]connector.ClientInfo, error) {
	return nil, nil
}

func (c *retryTestConnector) OnLocalPresence(connector.PresenceHandler) {}
func (c *retryTestConnector) Start(context.Context) error               { return nil }
func (c *retryTestConnector) Close(string) error                        { return nil }
func (c *retryTestConnector) Remove(string) error                       { return nil }
func (c *retryTestConnector) IsCluster() bool                           { return c.cluster }

func (c *retryTestConnector) Publish(topic string, payload []byte) error {
	var msg retryClearMsg
	if err := json.Unmarshal(payload, &msg); err != nil {
		return err
	}
	c.mu.Lock()
	c.published = append(c.published, msg)
	c.mu.Unlock()
	return nil
}

func (c *retryTestConnector) Subscribe(_ context.Context, topic string, cb func(msg connector.Message)) error {
	c.mu.Lock()
	c.clearTopic = topic
	c.clearSub = cb
	c.mu.Unlock()
	return nil
}

func (c *retryTestConnector) deliverClear(msg retryClearMsg) {
	c.mu.Lock()
	cb := c.clearSub
	c.mu.Unlock()
	if cb == nil {
		return
	}
	payload, _ := json.Marshal(msg)
	cb(retryTestMessage{payload: payload})
}

type retryTestMessage struct{ payload []byte }

func (m retryTestMessage) Topic() string   { return clearTopic }
func (m retryTestMessage) Payload() []byte { return m.payload }

type countingRetryRepo struct {
	Repo
	gets       atomic.Int32
	failGet    atomic.Bool
	getStarted chan struct{}
	releaseGet <-chan struct{}
}

func (r *countingRetryRepo) Get(ctx context.Context, thingId string) (*Shadow, error) {
	r.gets.Add(1)
	if r.getStarted != nil {
		select {
		case r.getStarted <- struct{}{}:
		default:
		}
	}
	if r.releaseGet != nil {
		select {
		case <-r.releaseGet:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if r.failGet.Load() {
		return nil, errors.New("db temporarily unavailable")
	}
	return r.Repo.Get(ctx, thingId)
}

func newRetryTestSvc(t *testing.T, conn *retryTestConnector) (*shadowSvc, *countingRetryRepo) {
	t.Helper()
	db := dbmock.NewSqliteConnTest()
	require.NoError(t, db.AutoMigrate(&Entity{}, &ConnStatusEntity{}))
	repo := &countingRetryRepo{Repo: NewShadowRepo(db)}
	svc := NewTestSvc(repo, conn, Config{}).(*shadowSvc)
	svc.retryCfg.delays = []time.Duration{20 * time.Millisecond, 30 * time.Millisecond, 40 * time.Millisecond}
	svc.retryCfg.jitter = 0
	svc.retryCfg.manualCooldown = 10 * time.Millisecond
	svc.retryCfg.getTimeout = time.Second
	svc.retryCfg.ratePerSec = 10000
	svc.retryCfg.workers = 4
	svc.retryCfg.maxPending = 1000
	return svc, repo
}

func TestDeltaRetryResendsLatestStateAndExhausts(t *testing.T) {
	ctx := t.Context()
	conn := &retryTestConnector{}
	svc, repo := newRetryTestSvc(t, conn)
	svc.Init(ctx)

	var mu sync.Mutex
	var got []DeltaRetryMsg
	svc.SubscribeDeltaRetry(func(_ context.Context, thingId string, msg DeltaRetryMsg) RetryPublishResult {
		mu.Lock()
		got = append(got, msg)
		mu.Unlock()
		return RetryResultSent
	})

	const id = "retry-exhaust"
	_, err := svc.Create(ctx, id)
	require.NoError(t, err)
	_, err = svc.SetDesired(ctx, id, StateReq{State: StateDR{Desired: StateValue{"color": "red"}}})
	require.NoError(t, err)
	// Unrelated reported field bumps version while delta stays non-empty; SetTag keeps version unchanged.
	_, err = svc.SetReported(ctx, id, StateReq{State: StateDR{Reported: StateValue{"temp": 21}}})
	require.NoError(t, err)
	require.NoError(t, svc.SetTag(ctx, id, TagsReq{Tags: TagsValue{"floor": "1"}}))
	latest, err := repo.Get(ctx, id)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) >= 3
	}, 2*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool { return svc.retryPendingCount() == 0 }, 2*time.Second, 10*time.Millisecond)
	time.Sleep(100 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, got, 3)
	for _, msg := range got {
		require.Equal(t, latest.Version, msg.Version)
		require.Equal(t, StateValue{"color": "red"}, msg.Delta)
		require.Equal(t, StateValue{"color": "red"}, msg.Desired)
	}
}

func TestDeltaRetryConvergesBeforeDueWithoutDBRead(t *testing.T) {
	ctx := t.Context()
	conn := &retryTestConnector{}
	svc, repo := newRetryTestSvc(t, conn)
	svc.retryCfg.delays = []time.Duration{200 * time.Millisecond, 200 * time.Millisecond, 200 * time.Millisecond}
	svc.Init(ctx)

	var calls atomic.Int32
	svc.SubscribeDeltaRetry(func(_ context.Context, _ string, _ DeltaRetryMsg) RetryPublishResult {
		calls.Add(1)
		return RetryResultSent
	})

	const id = "retry-converge"
	_, err := svc.Create(ctx, id)
	require.NoError(t, err)
	_, err = svc.SetDesired(ctx, id, StateReq{State: StateDR{Desired: StateValue{"color": "red"}}})
	require.NoError(t, err)
	require.Equal(t, 1, svc.retryPendingCount())
	_, err = svc.SetReported(ctx, id, StateReq{State: StateDR{Reported: StateValue{"color": "red"}}})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return svc.retryPendingCount() == 0 }, time.Second, 10*time.Millisecond)
	getsAfterConverge := repo.gets.Load()

	time.Sleep(280 * time.Millisecond)
	require.Equal(t, int32(0), calls.Load())
	require.Equal(t, getsAfterConverge, repo.gets.Load())
}

func TestDeltaRetryClearBroadcastVersionGuardAndDelete(t *testing.T) {
	ctx := t.Context()
	conn := &retryTestConnector{cluster: true}
	svc, _ := newRetryTestSvc(t, conn)
	svc.Init(ctx)
	require.Equal(t, clearTopic, conn.clearTopic)

	var calls atomic.Int32
	svc.SubscribeDeltaRetry(func(_ context.Context, _ string, _ DeltaRetryMsg) RetryPublishResult {
		calls.Add(1)
		return RetryResultSent
	})

	const id = "retry-clear"
	_, err := svc.Create(ctx, id)
	require.NoError(t, err)
	desired, err := svc.SetDesired(ctx, id, StateReq{State: StateDR{Desired: StateValue{"color": "red"}}})
	require.NoError(t, err)
	require.Equal(t, 1, svc.retryPendingCount())

	conn.deliverClear(retryClearMsg{ThingId: id, Version: desired.Version - 1, OriginNode: "node-b"})
	time.Sleep(10 * time.Millisecond)
	require.Equal(t, 1, svc.retryPendingCount(), "stale clear must not remove newer pending")

	conn.deliverClear(retryClearMsg{ThingId: id, Version: desired.Version, OriginNode: "node-b"})
	require.Eventually(t, func() bool { return svc.retryPendingCount() == 0 }, time.Second, 10*time.Millisecond, "same-version clear removes pending")

	const id2 = "retry-delete"
	_, err = svc.Create(ctx, id2)
	require.NoError(t, err)
	_, err = svc.SetDesired(ctx, id2, StateReq{State: StateDR{Desired: StateValue{"color": "blue"}}})
	require.NoError(t, err)
	require.Equal(t, 1, svc.retryPendingCount())
	svc.NotifyDeleted(id2)
	require.Equal(t, 0, svc.retryPendingCount())

	conn.mu.Lock()
	defer conn.mu.Unlock()
	var deleteMsg *retryClearMsg
	for i := range conn.published {
		if conn.published[i].ThingId == id2 && conn.published[i].Delete {
			deleteMsg = &conn.published[i]
		}
	}
	require.NotNil(t, deleteMsg)
}

func TestDeltaRetryOfflineAndTransientError(t *testing.T) {
	ctx := t.Context()
	conn := &retryTestConnector{online: map[string]bool{}}
	svc, repo := newRetryTestSvc(t, conn)
	svc.retryCfg.delays = []time.Duration{30 * time.Millisecond, 40 * time.Millisecond, 50 * time.Millisecond}
	svc.Init(ctx)

	var calls atomic.Int32
	svc.SubscribeDeltaRetry(func(_ context.Context, _ string, _ DeltaRetryMsg) RetryPublishResult {
		calls.Add(1)
		return RetryResultSent
	})

	const offlineID = "retry-offline"
	conn.online[offlineID] = false
	_, err := svc.Create(ctx, offlineID)
	require.NoError(t, err)
	_, err = svc.SetDesired(ctx, offlineID, StateReq{State: StateDR{Desired: StateValue{"color": "red"}}})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return svc.retryPendingCount() == 0 }, time.Second, 10*time.Millisecond)
	require.Equal(t, int32(0), calls.Load())

	const dbErrID = "retry-db-error"
	_, err = svc.Create(ctx, dbErrID)
	require.NoError(t, err)
	baseGets := repo.gets.Load()
	repo.failGet.Store(true)
	_, err = svc.SetDesired(ctx, dbErrID, StateReq{State: StateDR{Desired: StateValue{"color": "red"}}})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return svc.retryPendingCount() == 1 && repo.gets.Load() > baseGets+1
	}, time.Second, 10*time.Millisecond)
	repo.failGet.Store(false)
	require.Eventually(t, func() bool {
		return calls.Load() >= 1
	}, time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool { return svc.retryPendingCount() == 0 }, 2*time.Second, 10*time.Millisecond)
}

func TestDeltaRetryManualResyncThrottledWithoutVersionBump(t *testing.T) {
	ctx := t.Context()
	conn := &retryTestConnector{}
	svc, _ := newRetryTestSvc(t, conn)
	svc.retryCfg.delays = []time.Duration{30 * time.Millisecond, 40 * time.Millisecond, 50 * time.Millisecond}
	svc.retryCfg.manualCooldown = 200 * time.Millisecond
	svc.Init(ctx)

	var calls atomic.Int32
	svc.SubscribeDeltaRetry(func(_ context.Context, _ string, _ DeltaRetryMsg) RetryPublishResult {
		calls.Add(1)
		return RetryResultSent
	})

	const id = "retry-manual"
	_, err := svc.Create(ctx, id)
	require.NoError(t, err)
	first, err := svc.SetDesired(ctx, id, StateReq{State: StateDR{Desired: StateValue{"color": "red"}}})
	require.NoError(t, err)
	// changed=false; should schedule an immediate resync without bumping version.
	second, err := svc.SetDesired(ctx, id, StateReq{State: StateDR{Desired: StateValue{"color": "red"}}})
	require.NoError(t, err)
	require.Equal(t, first.Version, second.Version)
	require.Eventually(t, func() bool { return calls.Load() >= 1 }, time.Second, 5*time.Millisecond)
	// A second identical SetDesired inside the per-device cooldown is ignored.
	third, err := svc.SetDesired(ctx, id, StateReq{State: StateDR{Desired: StateValue{"color": "red"}}})
	require.NoError(t, err)
	require.Equal(t, first.Version, third.Version)
	// Manual send + the complete 30s/90s/270s cadence (shortened in test).
	require.Eventually(t, func() bool { return calls.Load() == 4 }, time.Second, 5*time.Millisecond)
	require.Eventually(t, func() bool { return svc.retryPendingCount() == 0 }, time.Second, 5*time.Millisecond)
	time.Sleep(80 * time.Millisecond)
	require.Equal(t, int32(4), calls.Load())
	svc.retryMu.Lock()
	require.Empty(t, svc.retryLastManual)
	svc.retryMu.Unlock()
}

func TestDeltaRetryManualResyncIgnoresConvergedPatchKeys(t *testing.T) {
	ctx := t.Context()
	conn := &retryTestConnector{}
	svc, _ := newRetryTestSvc(t, conn)
	svc.retryCfg.delays = []time.Duration{10 * time.Second, 10 * time.Second, 10 * time.Second}
	svc.retryCfg.manualCooldown = 50 * time.Millisecond
	svc.Init(ctx)

	var mu sync.Mutex
	got := map[string][]DeltaRetryMsg{}
	svc.SubscribeDeltaRetry(func(_ context.Context, thingId string, msg DeltaRetryMsg) RetryPublishResult {
		mu.Lock()
		got[thingId] = append(got[thingId], msg)
		mu.Unlock()
		return RetryResultSent
	})

	// Top-level converged key must not trigger immediate manual resync for unrelated delta key.
	const id = "retry-manual-top"
	_, err := svc.Create(ctx, id)
	require.NoError(t, err)
	_, err = svc.SetDesired(ctx, id, StateReq{State: StateDR{Desired: StateValue{"color": "blue", "brightness": 50}}})
	require.NoError(t, err)
	_, err = svc.SetReported(ctx, id, StateReq{State: StateDR{Reported: StateValue{"color": "blue"}}})
	require.NoError(t, err)
	// No-op patch touching only already-converged "color".
	_, err = svc.SetDesired(ctx, id, StateReq{State: StateDR{Desired: StateValue{"color": "blue"}}})
	require.NoError(t, err)
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	require.Empty(t, got[id], "converged top-level patch must not trigger manual resync")
	mu.Unlock()
	require.Equal(t, 1, svc.retryPendingCount(), "pending timer for brightness must remain")

	// No-op patch touching unconverged "brightness" must trigger immediate manual resync.
	_, err = svc.SetDesired(ctx, id, StateReq{State: StateDR{Desired: StateValue{"brightness": 50}}})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got[id]) == 1
	}, time.Second, 10*time.Millisecond)

	// Nested map: converged leaf must not trigger resync, unconverged leaf must.
	const nestedID = "retry-manual-nested"
	_, err = svc.Create(ctx, nestedID)
	require.NoError(t, err)
	_, err = svc.SetDesired(ctx, nestedID, StateReq{State: StateDR{Desired: StateValue{"cfg": map[string]any{"a": 1, "b": 2}}}})
	require.NoError(t, err)
	_, err = svc.SetReported(ctx, nestedID, StateReq{State: StateDR{Reported: StateValue{"cfg": map[string]any{"a": 1, "b": 0}}}})
	require.NoError(t, err)
	_, err = svc.SetDesired(ctx, nestedID, StateReq{State: StateDR{Desired: StateValue{"cfg": map[string]any{"a": 1}}}})
	require.NoError(t, err)
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	require.Empty(t, got[nestedID], "converged nested leaf patch must not trigger manual resync")
	mu.Unlock()

	_, err = svc.SetDesired(ctx, nestedID, StateReq{State: StateDR{Desired: StateValue{"cfg": map[string]any{"b": 2}}}})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got[nestedID]) == 1
	}, time.Second, 10*time.Millisecond)
}

func TestDeltaRetryInFlightCancelDoesNotResurrect(t *testing.T) {
	ctx := t.Context()
	conn := &retryTestConnector{}
	svc, repo := newRetryTestSvc(t, conn)
	release := make(chan struct{})
	repo.getStarted = make(chan struct{}, 1)
	repo.releaseGet = release
	svc.retryCfg.delays = []time.Duration{20 * time.Millisecond, 30 * time.Millisecond, 40 * time.Millisecond}
	svc.Init(ctx)

	var calls atomic.Int32
	svc.SubscribeDeltaRetry(func(_ context.Context, _ string, _ DeltaRetryMsg) RetryPublishResult {
		calls.Add(1)
		return RetryResultSent
	})

	const id = "retry-inflight-cancel"
	_, err := svc.Create(ctx, id)
	require.NoError(t, err)
	_, err = svc.SetDesired(ctx, id, StateReq{State: StateDR{Desired: StateValue{"color": "red"}}})
	require.NoError(t, err)
	select {
	case <-repo.getStarted:
	case <-time.After(time.Second):
		t.Fatal("retry did not reach repo.Get in time")
	}
	// The entry is now in-flight (popped from pending). Cancel via delete while it is blocked.
	svc.NotifyDeleted(id)
	require.Equal(t, 0, svc.retryPendingCount())
	close(release)
	time.Sleep(150 * time.Millisecond)
	require.Equal(t, 0, svc.retryPendingCount(), "cancelled in-flight retry must not be rescheduled")
	require.Equal(t, int32(0), calls.Load(), "cancelled in-flight retry must not publish")
}

func TestDeltaRetryNewDesiredCancelsInFlightStaleRetry(t *testing.T) {
	ctx := t.Context()
	conn := &retryTestConnector{}
	svc, repo := newRetryTestSvc(t, conn)
	release := make(chan struct{})
	repo.getStarted = make(chan struct{}, 2)
	repo.releaseGet = release
	svc.retryCfg.delays = []time.Duration{20 * time.Millisecond, 30 * time.Millisecond, 40 * time.Millisecond}
	svc.Init(ctx)

	var mu sync.Mutex
	var got []DeltaRetryMsg
	svc.SubscribeDeltaRetry(func(_ context.Context, _ string, msg DeltaRetryMsg) RetryPublishResult {
		mu.Lock()
		got = append(got, msg)
		mu.Unlock()
		return RetryResultSent
	})

	const id = "retry-inflight-new-desired"
	_, err := svc.Create(ctx, id)
	require.NoError(t, err)
	v2, err := svc.SetDesired(ctx, id, StateReq{State: StateDR{Desired: StateValue{"color": "red"}}})
	require.NoError(t, err)
	select {
	case <-repo.getStarted:
	case <-time.After(time.Second):
		t.Fatal("stale retry did not reach repo.Get in time")
	}
	// A newer SetDesired arrives while the v2 retry is in-flight; it must cancel the stale in-flight attempt.
	// Push v3's first retry far out so any immediate publish can only come from the uncancelled v2 attempt.
	svc.retryMu.Lock()
	svc.retryCfg.delays = []time.Duration{500 * time.Millisecond, 500 * time.Millisecond, 500 * time.Millisecond}
	svc.retryMu.Unlock()
	v3, err := svc.SetDesired(ctx, id, StateReq{State: StateDR{Desired: StateValue{"color": "blue"}}})
	require.NoError(t, err)
	require.Greater(t, v3.Version, v2.Version)
	close(release)

	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	require.Empty(t, got, "cancelled in-flight v2 retry must not publish after v3 arrived")
	mu.Unlock()
	require.Equal(t, 1, svc.retryPendingCount(), "v3 pending must remain scheduled")
}

func TestDeltaRetryOfflineManualResyncHonorsCooldown(t *testing.T) {
	ctx := t.Context()
	conn := &retryTestConnector{online: map[string]bool{"offline-manual": false}}
	svc, _ := newRetryTestSvc(t, conn)
	svc.retryCfg.delays = []time.Duration{300 * time.Millisecond, 300 * time.Millisecond, 300 * time.Millisecond}
	svc.retryCfg.manualCooldown = 200 * time.Millisecond
	svc.Init(ctx)

	svc.SubscribeDeltaRetry(func(_ context.Context, _ string, _ DeltaRetryMsg) RetryPublishResult {
		return RetryResultSent
	})

	const id = "offline-manual"
	_, err := svc.Create(ctx, id)
	require.NoError(t, err)
	_, err = svc.SetDesired(ctx, id, StateReq{State: StateDR{Desired: StateValue{"color": "red"}}})
	require.NoError(t, err)
	// First manual resync runs immediately and sees offline.
	_, err = svc.SetDesired(ctx, id, StateReq{State: StateDR{Desired: StateValue{"color": "red"}}})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return conn.isConnCalls.Load() == 1 && svc.retryPendingCount() == 0
	}, time.Second, 5*time.Millisecond)
	// Second identical SetDesired within cooldown must not trigger another IsConnected check.
	_, err = svc.SetDesired(ctx, id, StateReq{State: StateDR{Desired: StateValue{"color": "red"}}})
	require.NoError(t, err)
	time.Sleep(50 * time.Millisecond)
	require.Equal(t, int32(1), conn.isConnCalls.Load())
	require.Equal(t, 0, svc.retryPendingCount())
}

func TestDeltaRetryDisabledByConfig(t *testing.T) {
	ctx := t.Context()
	conn := &retryTestConnector{cluster: true}
	db := dbmock.NewSqliteConnTest()
	require.NoError(t, db.AutoMigrate(&Entity{}, &ConnStatusEntity{}))
	repo := &countingRetryRepo{Repo: NewShadowRepo(db)}
	disabled := false
	svc := NewTestSvc(repo, conn, Config{DeltaRetryEnabled: &disabled}).(*shadowSvc)
	svc.Init(ctx)

	var calls atomic.Int32
	svc.SubscribeDeltaRetry(func(_ context.Context, _ string, _ DeltaRetryMsg) RetryPublishResult {
		calls.Add(1)
		return RetryResultSent
	})

	const id = "retry-disabled"
	_, err := svc.Create(ctx, id)
	require.NoError(t, err)
	_, err = svc.SetDesired(ctx, id, StateReq{State: StateDR{Desired: StateValue{"color": "red"}}})
	require.NoError(t, err)
	_, err = svc.SetDesired(ctx, id, StateReq{State: StateDR{Desired: StateValue{"color": "red"}}})
	require.NoError(t, err)
	_, err = svc.SetReported(ctx, id, StateReq{State: StateDR{Reported: StateValue{"color": "red"}}})
	require.NoError(t, err)

	require.False(t, svc.retryStarted)
	require.Empty(t, conn.clearTopic)
	require.Equal(t, 0, svc.retryPendingCount())
	require.Equal(t, int32(0), calls.Load())
	conn.mu.Lock()
	require.Empty(t, conn.published)
	conn.mu.Unlock()
}

func TestDeltaRetryDefaultDelays(t *testing.T) {
	cfg := defaultDeltaRetryConfig()
	require.Equal(t, []time.Duration{30 * time.Second, 90 * time.Second, 270 * time.Second}, cfg.delays)
	require.True(t, (Config{}).IsDeltaRetryEnabled())
}

func TestDeltaRetryDelayBoundsAndJitter(t *testing.T) {
	db := dbmock.NewSqliteConnTest()
	require.NoError(t, db.AutoMigrate(&Entity{}, &ConnStatusEntity{}))
	svc := NewTestSvc(NewShadowRepo(db), &retryTestConnector{}, Config{}).(*shadowSvc)
	svc.retryCfg.jitter = 0

	cases := []struct {
		attempt int
		want    time.Duration
	}{
		{attempt: -1, want: 30 * time.Second},
		{attempt: 0, want: 30 * time.Second},
		{attempt: 1, want: 90 * time.Second},
		{attempt: 2, want: 270 * time.Second},
		{attempt: 3, want: 270 * time.Second},
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, svc.retryDelay(tc.attempt), "attempt=%d", tc.attempt)
	}

	svc.retryCfg.jitter = 0.2
	for _, tc := range cases {
		minDelay := time.Duration(float64(tc.want) * 0.8)
		maxDelay := time.Duration(float64(tc.want) * 1.2)
		for range 50 {
			got := svc.retryDelay(tc.attempt)
			require.GreaterOrEqual(t, got, minDelay, "attempt=%d", tc.attempt)
			require.LessOrEqual(t, got, maxDelay, "attempt=%d", tc.attempt)
		}
	}
}

func TestShadowRepoGetHonorsContextAndDoesNotHideErrors(t *testing.T) {
	db := dbmock.NewSqliteConnTest()
	require.NoError(t, db.AutoMigrate(&Entity{}, &ConnStatusEntity{}))
	repo := NewShadowRepo(db)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := repo.Get(ctx, "missing")
	require.ErrorIs(t, err, context.Canceled)
	_, err = repo.GetWithStatus(ctx, "missing")
	require.ErrorIs(t, err, context.Canceled)
}
