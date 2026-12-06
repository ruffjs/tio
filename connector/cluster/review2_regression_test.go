package cluster_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"

	"ruff.io/tio/connector"
	"ruff.io/tio/connector/cluster"
	"ruff.io/tio/connector/mqtt/embed"
	"ruff.io/tio/pkg/codec"
)

type review2FailUpdateKV struct {
	nats.KeyValue
	calls       atomic.Int32
	failFrom    int32
	failThrough int32
}

func (kv *review2FailUpdateKV) Update(key string, data []byte, last uint64) (uint64, error) {
	n := kv.calls.Add(1)
	if n >= kv.failFrom && n <= kv.failThrough {
		return 0, errors.New("injected transient commit/restore error")
	}
	return kv.KeyValue.Update(key, data, last)
}

type ackLostOnCallKV struct {
	nats.KeyValue
	calls      atomic.Int32
	dropAckAt  int32
	droppedAck atomic.Bool
}

func (kv *ackLostOnCallKV) Update(key string, data []byte, last uint64) (uint64, error) {
	n := kv.calls.Add(1)
	rev, err := kv.KeyValue.Update(key, data, last)
	if err != nil {
		return 0, err
	}
	if n == kv.dropAckAt {
		kv.droppedAck.Store(true)
		return 0, context.DeadlineExceeded
	}
	return rev, nil
}

// =============================================================================
// Second Review Item 1: Same-node same-clientId commit failure must preserve
// existing owner and reject candidate cleanly; paused older candidate must
// never close a newer same-clientId winner on the same broker.
// =============================================================================

func TestSecondReview1_SameClientCommitFailurePreservesOwner(t *testing.T) {
	env := startTwoNodeEnv(t, "dual")
	nodeA, nodeB := env.nodes[0], env.nodes[1]
	const id = "second-review-same-id"
	seedThingRow(t, env.db, id)

	original := connectDevice(t, nodeA.mqttPort, id, id)
	subOrig := subscribeChan(t, original, "tio/"+id+"/down/ota_task")
	require.Eventually(t, func() bool {
		rec, _ := readPresenceKV(t, env.natsSrv.JetStream(), id)
		return rec.Connected && !rec.Pending && rec.NodeID == nodeA.nodeID && readConnStatusDB(t, env.db, id).Connected
	}, 5*time.Second, 20*time.Millisecond)

	kv, err := env.natsSrv.JetStream().KeyValue(cluster.BucketPresence)
	require.NoError(t, err)
	// Fail the authoritative KV commit on Node A (1st Update call).
	wrapped := &review2FailUpdateKV{KeyValue: kv, failFrom: 1, failThrough: 1}
	nodeA.conn.SetPresenceKVForTest(wrapped)
	defer nodeA.conn.SetPresenceKVForTest(kv)

	cand, cErr := tryConnectDevice(nodeA.mqttPort, id, id)
	if cand != nil {
		t.Cleanup(func() { cand.Disconnect(0) })
	}
	require.Error(t, cErr, "candidate must receive CONNACK failure rather than succeeding then dropping")
	require.GreaterOrEqual(t, wrapped.calls.Load(), int32(1))

	// Original session must stay open and keep receiving downlinks from A and B.
	require.Never(t, func() bool { return !original.IsConnectionOpen() }, 350*time.Millisecond, 10*time.Millisecond,
		"original same-ClientID connection was closed despite failed ownership commit")

	nodeA.conn.SetPresenceKVForTest(kv)
	rec, _ := readPresenceKV(t, env.natsSrv.JetStream(), id)
	require.True(t, rec.Connected && !rec.Pending && rec.NodeID == nodeA.nodeID)
	require.True(t, readConnStatusDB(t, env.db, id).Connected)

	for _, tc := range []struct {
		from *testClusterNode
		msg  string
	}{
		{nodeA, "still-alive-a"},
		{nodeB, "still-alive-b"},
	} {
		require.NoError(t, tc.from.conn.PublishReliable("tio/"+id+"/down/ota_task", []byte(tc.msg)))
		select {
		case got := <-subOrig:
			require.Equal(t, tc.msg, got)
		case <-time.After(5 * time.Second):
			t.Fatalf("original session missed downlink %q after failed candidate", tc.msg)
		}
	}
}

func TestSecondReview1_SameClientPausedOldCandidateCannotCloseNewWinner(t *testing.T) {
	env := startTwoNodeEnv(t, "dual")
	nodeA, nodeB := env.nodes[0], env.nodes[1]
	const id = "second-review-paused-same-cid"
	seedThingRow(t, env.db, id)

	oldEntered := make(chan struct{})
	releaseOld := make(chan struct{})
	var hookCalls atomic.Int32
	nodeA.local.SetPostPreConnectHookForTest(func(s embed.SessionInfo) {
		if s.Username == id && hookCalls.Add(1) == 1 {
			close(oldEntered)
			<-releaseOld
		}
	})
	t.Cleanup(func() { nodeA.local.SetPostPreConnectHookForTest(nil) })

	// Launch older candidate (pauses right after OnPreConnect before inheritClientSession).
	oldDone := make(chan struct{})
	var oldClient paho.Client
	var oldErr error
	go func() {
		defer close(oldDone)
		oldClient, oldErr = tryConnectDevice(nodeA.mqttPort, id, id)
	}()

	select {
	case <-oldEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("old candidate did not reach post-PreConnect hook")
	}

	// Launch newer candidate with the exact same clientId on the same broker.
	newDone := make(chan struct{})
	var newClient paho.Client
	var newErr error
	go func() {
		defer close(newDone)
		newClient, newErr = tryConnectDevice(nodeA.mqttPort, id, id)
	}()

	// Let new candidate queue on admission serializer briefly, then release old candidate.
	time.Sleep(100 * time.Millisecond)
	close(releaseOld)

	<-oldDone
	<-newDone
	require.NoError(t, oldErr)
	require.NoError(t, newErr)
	t.Cleanup(func() {
		oldClient.Disconnect(50)
		newClient.Disconnect(50)
	})

	// Per-clientId admission serialization guarantees old completes first, then
	// new cleanly takes over old — old can NEVER resume later and close new.
	require.Eventually(t, func() bool { return !oldClient.IsConnectionOpen() }, 5*time.Second, 20*time.Millisecond)
	require.True(t, newClient.IsConnectionOpen(), "new same-clientId winner must stay open")

	subNew := subscribeChan(t, newClient, "tio/"+id+"/down/ota_task")
	rec, _ := readPresenceKV(t, env.natsSrv.JetStream(), id)
	require.True(t, rec.Connected && !rec.Pending && rec.NodeID == nodeA.nodeID)
	require.True(t, readConnStatusDB(t, env.db, id).Connected)

	require.NoError(t, nodeB.conn.PublishReliable("tio/"+id+"/down/ota_task", []byte("winner-receives-downlink")))
	select {
	case got := <-subNew:
		require.Equal(t, "winner-receives-downlink", got)
	case <-time.After(5 * time.Second):
		t.Fatal("new same-clientId winner did not receive downlink from B")
	}
}

// =============================================================================
// Second Review Item 2: Transient Stage 2 + rollback failures must not strand
// Pending; ClaimVersion read-back must also detect ACK-lost commits and preserve
// strictly newer owners.
// =============================================================================

func TestSecondReview2_TransientRollbackFailureDoesNotStrandPending(t *testing.T) {
	t.Run("old_owner_disconnects_converges_offline", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		nodeA, nodeB := env.nodes[0], env.nodes[1]
		const id = "second-review-pending"
		seedThingRow(t, env.db, id)

		original := connectDevice(t, nodeA.mqttPort, id, id)
		require.Eventually(t, func() bool {
			rec, _ := readPresenceKV(t, env.natsSrv.JetStream(), id)
			return rec.Connected && !rec.Pending && rec.NodeID == nodeA.nodeID
		}, 5*time.Second, 10*time.Millisecond)

		kv, err := env.natsSrv.JetStream().KeyValue(cluster.BucketPresence)
		require.NoError(t, err)
		// Call 1 (Pending) succeeds; call 2 (Stage 2 commit) & call 3 (sync rollback) fail.
		wrapped := &review2FailUpdateKV{KeyValue: kv, failFrom: 2, failThrough: 3}
		nodeB.conn.SetPresenceKVForTest(wrapped)
		defer nodeB.conn.SetPresenceKVForTest(kv)

		candidate, _ := tryConnectDevice(nodeB.mqttPort, id, id)
		if candidate != nil {
			t.Cleanup(func() { candidate.Disconnect(0) })
		}
		require.Eventually(t, func() bool { return wrapped.calls.Load() >= 3 }, 5*time.Second, 10*time.Millisecond)

		// Restore KV on B and disconnect original on A -> async reconciliation
		// restores A (Restored=true) and A's watcher immediately releases KV & DB to offline.
		nodeB.conn.SetPresenceKVForTest(kv)
		original.Disconnect(0)

		require.Eventually(t, func() bool {
			rec, _ := readPresenceKV(t, env.natsSrv.JetStream(), id)
			return !rec.Pending && !rec.EffectiveOwner().Connected && !readConnStatusDB(t, env.db, id).Connected
		}, 5*time.Second, 20*time.Millisecond, "failed rollback stranded Pending or left dead owner online")
	})

	t.Run("newer_owner_preserved_when_async_rollback_retries", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		nodeA, nodeB := env.nodes[0], env.nodes[1]
		const id = "second-review-pending-newer-owner"
		seedThingRow(t, env.db, id)

		original := connectDevice(t, nodeA.mqttPort, id, id)
		require.Eventually(t, func() bool {
			rec, _ := readPresenceKV(t, env.natsSrv.JetStream(), id)
			return rec.Connected && !rec.Pending && rec.NodeID == nodeA.nodeID
		}, 5*time.Second, 10*time.Millisecond)

		kv, err := env.natsSrv.JetStream().KeyValue(cluster.BucketPresence)
		require.NoError(t, err)
		// Block rollback on B until a brand-new winner connects on A.
		wrapped := &review2FailUpdateKV{KeyValue: kv, failFrom: 2, failThrough: 100}
		nodeB.conn.SetPresenceKVForTest(wrapped)
		defer nodeB.conn.SetPresenceKVForTest(kv)

		candidate, _ := tryConnectDevice(nodeB.mqttPort, id, id)
		if candidate != nil {
			t.Cleanup(func() { candidate.Disconnect(0) })
		}
		require.Eventually(t, func() bool { return wrapped.calls.Load() >= 3 }, 5*time.Second, 10*time.Millisecond)

		// Newer session connects on A (different clientId, higher ClaimVersion).
		newer := connectDevice(t, nodeA.mqttPort, id+"-newer", id)
		subNewer := subscribeChan(t, newer, "tio/"+id+"/down/ota_task")
		require.Eventually(t, func() bool {
			rec, _ := readPresenceKV(t, env.natsSrv.JetStream(), id)
			return rec.Connected && !rec.Pending && rec.NodeID == nodeA.nodeID && rec.ClientID == id+"-newer"
		}, 5*time.Second, 20*time.Millisecond)
		_ = original

		// Now restore KV on B so B's async rollback wakes up: it must see
		// ClaimVersion advanced and NOT disturb the newer owner!
		nodeB.conn.SetPresenceKVForTest(kv)
		time.Sleep(250 * time.Millisecond)

		require.True(t, newer.IsConnectionOpen())
		rec, _ := readPresenceKV(t, env.natsSrv.JetStream(), id)
		require.True(t, rec.Connected && !rec.Pending && rec.ClientID == id+"-newer")
		require.NoError(t, nodeB.conn.PublishReliable("tio/"+id+"/down/ota_task", []byte("newer-intact")))
		select {
		case got := <-subNewer:
			require.Equal(t, "newer-intact", got)
		case <-time.After(5 * time.Second):
			t.Fatal("newer owner did not receive downlink after B rollback recovery")
		}
	})

	t.Run("stage2_committed_but_ack_lost_keeps_session", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		nodeA, nodeB := env.nodes[0], env.nodes[1]
		const id = "second-review-ack-lost"
		seedThingRow(t, env.db, id)

		origA := connectDevice(t, nodeA.mqttPort, id, id)
		require.Eventually(t, func() bool {
			rec, _ := readPresenceKV(t, env.natsSrv.JetStream(), id)
			return rec.Connected && !rec.Pending && rec.NodeID == nodeA.nodeID
		}, 5*time.Second, 10*time.Millisecond)

		kv, err := env.natsSrv.JetStream().KeyValue(cluster.BucketPresence)
		require.NoError(t, err)
		// Call 1 (Pending) succeeds; call 2 (Stage 2 commit) lands on server then returns DeadlineExceeded.
		ackLost := &ackLostOnCallKV{KeyValue: kv, dropAckAt: 2}
		nodeB.conn.SetPresenceKVForTest(ackLost)
		defer nodeB.conn.SetPresenceKVForTest(kv)

		candB := connectDevice(t, nodeB.mqttPort, id, id)
		subB := subscribeChan(t, candB, "tio/"+id+"/down/ota_task")

		require.Eventually(t, func() bool { return ackLost.droppedAck.Load() }, 5*time.Second, 10*time.Millisecond)
		require.Eventually(t, func() bool { return !origA.IsConnectionOpen() }, 5*time.Second, 20*time.Millisecond)

		// ClaimVersion read-back detected that Stage 2 actually committed: B stays alive and owned!
		require.True(t, candB.IsConnectionOpen(), "B session must remain established when Stage 2 landed despite lost ACK")
		rec, _ := readPresenceKV(t, env.natsSrv.JetStream(), id)
		require.True(t, rec.Connected && !rec.Pending && rec.NodeID == nodeB.nodeID)

		require.NoError(t, nodeA.conn.PublishReliable("tio/"+id+"/down/ota_task", []byte("ack-lost-still-owned")))
		select {
		case got := <-subB:
			require.Equal(t, "ack-lost-still-owned", got)
		case <-time.After(5 * time.Second):
			t.Fatal("B session did not receive downlink after ACK-lost Stage 2 commit")
		}
	})
}

// =============================================================================
// Second Review Item 3: Two different authenticated things sharing the same
// clientId on the same broker must release the evicted thing's KV & DB state
// to offline, while normal same-thing takeover still suppresses offline.
// =============================================================================

func TestSecondReview3_SameClientIDDifferentThingReleasesDisplacedOwner(t *testing.T) {
	env := startTwoNodeEnv(t, "dual")
	nodeA, nodeB := env.nodes[0], env.nodes[1]
	const first, second = "second-review-thing-a", "second-review-thing-b"
	const sharedCID = "second-review-shared-client-id"
	seedThingRow(t, env.db, first)
	seedThingRow(t, env.db, second)

	oldA := connectDevice(t, nodeA.mqttPort, sharedCID, first)
	require.Eventually(t, func() bool {
		rec, _ := readPresenceKV(t, env.natsSrv.JetStream(), first)
		return rec.Connected && !rec.Pending && readConnStatusDB(t, env.db, first).Connected
	}, 5*time.Second, 10*time.Millisecond)

	// Different authenticated thing connects with the same clientId on the same broker.
	newB := connectDevice(t, nodeA.mqttPort, sharedCID, second)
	subB := subscribeChan(t, newB, "tio/"+second+"/down/ota_task")

	require.Eventually(t, func() bool { return !oldA.IsConnectionOpen() }, 5*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		rec, _ := readPresenceKV(t, env.natsSrv.JetStream(), first)
		return !rec.Connected && !readConnStatusDB(t, env.db, first).Connected
	}, 5*time.Second, 20*time.Millisecond, "evicted distinct thing must transition to offline in KV and DB")

	// Second thing stays online and receives cross-node downlinks.
	recB, _ := readPresenceKV(t, env.natsSrv.JetStream(), second)
	require.True(t, recB.Connected && !recB.Pending && recB.NodeID == nodeA.nodeID)
	require.NoError(t, nodeB.conn.PublishReliable("tio/"+second+"/down/ota_task", []byte("for-second")))
	select {
	case got := <-subB:
		require.Equal(t, "for-second", got)
	case <-time.After(5 * time.Second):
		t.Fatal("second thing did not receive downlink")
	}

	// Regression check: same-thing same-clientId takeover still suppresses spurious offline.
	var secondOffline atomic.Int32
	nodeA.conn.OnLocalPresence(func(ci connector.ClientInfo) {
		if ci.Username == second && !ci.Connected {
			secondOffline.Add(1)
		}
	})
	newB2 := connectDevice(t, nodeA.mqttPort, sharedCID, second)
	require.Eventually(t, func() bool { return !newB.IsConnectionOpen() }, 5*time.Second, 10*time.Millisecond)
	time.Sleep(200 * time.Millisecond)
	require.True(t, newB2.IsConnectionOpen())
	require.Equal(t, int32(0), secondOffline.Load(), "same-thing takeover must not emit spurious offline")
	require.True(t, readConnStatusDB(t, env.db, second).Connected)
}

// =============================================================================
// Second Review Item 4: Client-originated retained writes & deletes serialize
// solely through TIO_RETAINED watcher (no comqtt/watcher overwrite race);
// local watcher apply failure must not advance appliedRev or report success.
// =============================================================================

func TestSecondReview4_ClientRetainedOrderingAndApplyFailure(t *testing.T) {
	t.Run("interleaved_writes_and_delete_converge_with_single_live_delivery", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		nodeA, nodeB := env.nodes[0], env.nodes[1]
		const topic = "tio/second-review-ret/custom/state"

		liveA := connectDevice(t, nodeA.mqttPort, "$biz-live-a", "$biz")
		chLiveA := subscribeChan(t, liveA, topic)
		liveB := connectDevice(t, nodeB.mqttPort, "$biz-live-b", "$biz")
		chLiveB := subscribeChan(t, liveB, topic)

		pubA := connectDevice(t, nodeA.mqttPort, "$biz-pub-a", "$biz")
		pubB := connectDevice(t, nodeB.mqttPort, "$biz-pub-b", "$biz")

		// Deterministically interleave two concurrent client retained writes (A and B)
		// while A's watcher is paused so both KV revisions commit before A applies.
		nodeA.conn.PauseRetainedWatcherForTest(true)
		var wg sync.WaitGroup
		wg.Go(func() {
			tok := pubA.Publish(topic, 1, true, "from-a-v1")
			_ = tok.WaitTimeout(5 * time.Second)
		})
		// Wait until A's write lands in TIO_RETAINED KV, then let B write newer revision.
		kv, err := env.natsSrv.JetStream().KeyValue(cluster.BucketRetained)
		require.NoError(t, err)
		key := cluster.EncodeRetainedKey(topic)
		var rev1 uint64
		require.Eventually(t, func() bool {
			e, err := kv.Get(key)
			if err == nil {
				rev1 = e.Revision()
				return true
			}
			return false
		}, 5*time.Second, 10*time.Millisecond)

		tokB := pubB.Publish(topic, 1, true, "from-b-v2")
		require.True(t, tokB.WaitTimeout(5*time.Second))
		require.NoError(t, tokB.Error())

		var rev2 uint64
		require.Eventually(t, func() bool {
			e, err := kv.Get(key)
			if err == nil && e.Revision() > rev1 {
				rev2 = e.Revision()
				return true
			}
			return false
		}, 5*time.Second, 10*time.Millisecond)

		// Now unpause A's watcher: A applies rev1 then rev2 in strict KV order,
		// and A's returning Publish MUST NOT overwrite rev2 with stale rev1!
		nodeA.conn.PauseRetainedWatcherForTest(false)
		wg.Wait()
		require.Eventually(t, func() bool {
			return nodeA.conn.RetainedAppliedRevForTest(topic) >= rev2 &&
				nodeB.conn.RetainedAppliedRevForTest(topic) >= rev2
		}, 5*time.Second, 10*time.Millisecond)

		// Late subscribers on BOTH A and B must replay the exact winning value "from-b-v2".
		lateA := connectDevice(t, nodeA.mqttPort, "$biz-late-a1", "$biz")
		select {
		case got := <-subscribeChan(t, lateA, topic):
			require.Equal(t, "from-b-v2", got)
		case <-time.After(3 * time.Second):
			t.Fatal("late subscriber on A missed winning retained value")
		}
		lateB := connectDevice(t, nodeB.mqttPort, "$biz-late-b1", "$biz")
		select {
		case got := <-subscribeChan(t, lateB, topic):
			require.Equal(t, "from-b-v2", got)
		case <-time.After(3 * time.Second):
			t.Fatal("late subscriber on B missed winning retained value")
		}

		// Drain live channels, then verify single live delivery for a clean write on A.
		for len(chLiveA) > 0 {
			<-chLiveA
		}
		for len(chLiveB) > 0 {
			<-chLiveB
		}
		tokSingle := pubA.Publish(topic, 1, true, "single-v3")
		require.True(t, tokSingle.WaitTimeout(5*time.Second))
		require.NoError(t, tokSingle.Error())
		select {
		case got := <-chLiveA:
			require.Equal(t, "single-v3", got)
		case <-time.After(3 * time.Second):
			t.Fatal("origin subscriber on A missed single live delivery")
		}
		select {
		case dup := <-chLiveA:
			t.Fatalf("origin subscriber on A received duplicate live delivery: %q", dup)
		case <-time.After(250 * time.Millisecond):
		}
		select {
		case got := <-chLiveB:
			require.Equal(t, "single-v3", got)
		case <-time.After(3 * time.Second):
			t.Fatal("peer subscriber on B missed live delivery")
		}
		select {
		case dup := <-chLiveB:
			t.Fatalf("peer subscriber on B received duplicate live delivery: %q", dup)
		case <-time.After(250 * time.Millisecond):
		}

		// Interleave write on A with delete on B -> delete wins on both A and B.
		tokDel := pubB.Publish(topic, 1, true, []byte{})
		require.True(t, tokDel.WaitTimeout(5*time.Second))
		require.NoError(t, tokDel.Error())
		time.Sleep(150 * time.Millisecond)

		lateA2 := connectDevice(t, nodeA.mqttPort, "$biz-late-a2", "$biz")
		select {
		case unexpected := <-subscribeChan(t, lateA2, topic):
			t.Fatalf("deleted retained message still replayed on A: %q", unexpected)
		case <-time.After(250 * time.Millisecond):
		}
		lateB2 := connectDevice(t, nodeB.mqttPort, "$biz-late-b2", "$biz")
		select {
		case unexpected := <-subscribeChan(t, lateB2, topic):
			t.Fatalf("deleted retained message still replayed on B: %q", unexpected)
		case <-time.After(250 * time.Millisecond):
		}
	})

	t.Run("watcher_local_apply_failure_does_not_advance_rev_or_return_success", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		nodeA := env.nodes[0]
		const topic = "tio/second-review-ret-fail/state"

		beforeRev := nodeA.conn.RetainedAppliedRevForTest(topic)
		nodeA.conn.SetLocalRetainedApplierForTest(func(string, []byte, bool) error {
			return errors.New("injected local retained apply error")
		})

		err := nodeA.conn.PublishRetained(topic, []byte("should-fail"))
		require.Error(t, err, "PublishRetained must fail when local watcher apply fails")
		require.Equal(t, beforeRev, nodeA.conn.RetainedAppliedRevForTest(topic),
			"appliedRev must NOT advance when local watcher apply fails")

		// Clear fault and verify subsequent write succeeds and advances appliedRev.
		nodeA.conn.SetLocalRetainedApplierForTest(nil)
		require.NoError(t, nodeA.conn.PublishRetained(topic, []byte("recovered-ok")))
		require.Greater(t, nodeA.conn.RetainedAppliedRevForTest(topic), beforeRev)
	})
}

// =============================================================================
// Second Review Item 5: Pre-existing R=1 stream/KV resources must be rejected
// when starting with R=3 (reporting resource name, expected, actual, and
// preserving existing data), and accepted when matching.
// =============================================================================

type staticNATSProvider struct {
	nc *nats.Conn
	js nats.JetStreamContext
}

func (p staticNATSProvider) AppConn() *nats.Conn            { return p.nc }
func (p staticNATSProvider) JetStream() nats.JetStreamContext { return p.js }

func newMinimalLocalBroker(t *testing.T) *embed.Broker {
	t.Helper()
	dc, err := codec.New("json")
	require.NoError(t, err)
	b := embed.InitBroker(embed.Options{Codec: dc, ProtocolMode: "dual"})
	require.NoError(t, b.ConfigureAuth(
		func(ctx connector.AuthContext) (connector.AuthResult, bool) {
			return connector.AuthResult{Principal: ctx.Username}, true
		},
		func(string, string, string, bool) bool { return true },
	))
	return b
}

func startTestThreeNodeNATS(t *testing.T) ([]*natsserver.Server, string) {
	t.Helper()
	const n = 3
	clusterPorts := make([]int, n)
	clientPorts := make([]int, n)
	routeURLs := make([]*url.URL, n)
	for i := range n {
		clusterPorts[i] = freePort(t)
		clientPorts[i] = freePort(t)
		u, err := url.Parse(fmt.Sprintf("nats-route://127.0.0.1:%d", clusterPorts[i]))
		require.NoError(t, err)
		routeURLs[i] = u
	}
	servers := make([]*natsserver.Server, n)
	urls := make([]string, n)
	for i := range n {
		opts := &natsserver.Options{
			ServerName: fmt.Sprintf("r2-nats-%d", i+1),
			Host:       "127.0.0.1",
			Port:       clientPorts[i],
			JetStream:  true,
			StoreDir:   t.TempDir(),
			Cluster: natsserver.ClusterOpts{
				Name: "r2-cluster",
				Host: "127.0.0.1",
				Port: clusterPorts[i],
			},
			Routes: routeURLs,
			NoSigs: true,
		}
		s, err := natsserver.NewServer(opts)
		require.NoError(t, err)
		go s.Start()
		servers[i] = s
		urls[i] = s.ClientURL()
	}
	t.Cleanup(func() {
		for _, s := range servers {
			s.Shutdown()
		}
	})
	for i, s := range servers {
		require.True(t, s.ReadyForConnections(10*time.Second), "nats-%d not ready", i+1)
	}
	joined := fmt.Sprintf("%s,%s,%s", urls[0], urls[1], urls[2])
	nc, err := nats.Connect(joined)
	require.NoError(t, err)
	defer nc.Close()
	js, err := nc.JetStream()
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, err := js.AccountInfo()
		return err == nil
	}, 15*time.Second, 100*time.Millisecond, "3-node JetStream cluster did not elect leader")
	return servers, joined
}

func TestSecondReview5_ExistingResourceReplicaMismatchFailsFastAndPreservesData(t *testing.T) {
	// Start a 3-node NATS Cluster so R=3 is structurally possible, then pre-create
	// streams/buckets at R=1 with existing data.
	_, natsURL := startTestThreeNodeNATS(t)
	nc, err := nats.Connect(natsURL)
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	js, err := nc.JetStream()
	require.NoError(t, err)

	// Step 1: Start a matching R=1 connector to create all 3 resources at R=1.
	c1, err := cluster.New(newMinimalLocalBroker(t), staticNATSProvider{nc: nc, js: js}, cluster.Options{
		NodeID:           "node-r1-match",
		PresenceReplicas: 1,
		InitTimeout:      5 * time.Second,
	})
	require.NoError(t, err)
	require.NoError(t, c1.Prepare(t.Context()))
	t.Cleanup(func() { _ = c1.Shutdown() })

	// Write existing data into TIO_PRESENCE and TIO_RETAINED to verify preservation.
	presKV, err := js.KeyValue(cluster.BucketPresence)
	require.NoError(t, err)
	seedRec, _ := json.Marshal(cluster.PresenceRecord{ThingID: "keep-me", NodeID: "old", Connected: true, Epoch: 1})
	_, err = presKV.Put("keep-me", seedRec)
	require.NoError(t, err)
	require.NoError(t, c1.PublishRetained("tio/keep-me/banner", []byte("preserved-data")))

	// Step 2: Start a connector requesting R=3 -> must fail fast with ErrResourceConfigMismatch!
	start := time.Now()
	c3, err := cluster.New(newMinimalLocalBroker(t), staticNATSProvider{nc: nc, js: js}, cluster.Options{
		NodeID:           "node-r3-mismatch",
		PresenceReplicas: 3,
		InitTimeout:      10 * time.Second,
	})
	require.NoError(t, err)
	err = c3.Prepare(t.Context())
	require.Error(t, err)
	require.ErrorIs(t, err, cluster.ErrResourceConfigMismatch)
	require.Contains(t, err.Error(), cluster.StreamPresenceSeq)
	require.Contains(t, err.Error(), "expected=3")
	require.Contains(t, err.Error(), "actual=1")
	require.Less(t, time.Since(start), 3*time.Second, "config mismatch must fail immediately without retrying")

	// Also verify TIO_PRESENCE mismatch specifically when TIO_PRESENCE_SEQ is R=3.
	require.NoError(t, js.DeleteStream(cluster.StreamPresenceSeq))
	_, err = js.AddStream(&nats.StreamConfig{
		Name:     cluster.StreamPresenceSeq,
		Subjects: []string{cluster.SubjectPresenceSeq},
		MaxMsgs:  1,
		Discard:  nats.DiscardOld,
		Replicas: 3,
	})
	require.NoError(t, err)
	c3b, err := cluster.New(newMinimalLocalBroker(t), staticNATSProvider{nc: nc, js: js}, cluster.Options{
		NodeID:           "node-r3-pres-mismatch",
		PresenceReplicas: 3,
		InitTimeout:      10 * time.Second,
	})
	require.NoError(t, err)
	err = c3b.Prepare(t.Context())
	require.Error(t, err)
	require.ErrorIs(t, err, cluster.ErrResourceConfigMismatch)
	require.Contains(t, err.Error(), cluster.BucketPresence)
	require.Contains(t, err.Error(), "expected=3")
	require.Contains(t, err.Error(), "actual=1")

	// Verify existing data in TIO_PRESENCE and TIO_RETAINED was preserved intact!
	entry, err := presKV.Get("keep-me")
	require.NoError(t, err)
	require.Contains(t, string(entry.Value()), "keep-me")
	retKV, err := js.KeyValue(cluster.BucketRetained)
	require.NoError(t, err)
	assertRetainedPayload := func(val []byte, want string) {
		var env struct {
			Payload []byte `json:"payload"`
		}
		require.NoError(t, json.Unmarshal(val, &env))
		require.Equal(t, want, string(env.Payload))
	}
	retEntry, err := retKV.Get(cluster.EncodeRetainedKey("tio/keep-me/banner"))
	require.NoError(t, err)
	assertRetainedPayload(retEntry.Value(), "preserved-data")

	// Also verify TIO_RETAINED mismatch specifically when the first two resources are R=3.
	require.NoError(t, js.DeleteKeyValue(cluster.BucketPresence))
	_, err = js.CreateKeyValue(&nats.KeyValueConfig{Bucket: cluster.BucketPresence, History: 1, Replicas: 3})
	require.NoError(t, err)
	c3c, err := cluster.New(newMinimalLocalBroker(t), staticNATSProvider{nc: nc, js: js}, cluster.Options{
		NodeID:           "node-r3-ret-mismatch",
		PresenceReplicas: 3,
		InitTimeout:      10 * time.Second,
	})
	require.NoError(t, err)
	err = c3c.Prepare(t.Context())
	require.Error(t, err)
	require.ErrorIs(t, err, cluster.ErrResourceConfigMismatch)
	require.Contains(t, err.Error(), cluster.BucketRetained)
	require.Contains(t, err.Error(), "expected=3")
	require.Contains(t, err.Error(), "actual=1")

	// TIO_RETAINED existing data still preserved after mismatch rejection.
	retEntry2, err := retKV.Get(cluster.EncodeRetainedKey("tio/keep-me/banner"))
	require.NoError(t, err)
	assertRetainedPayload(retEntry2.Value(), "preserved-data")
}

// =============================================================================
// Second Review Item 6: Shared init budget propagated to actual JetStream
// requests; unresponsive JetStream & context cancellation abort promptly.
// =============================================================================

func startNoJetStreamNATS(t *testing.T) *nats.Conn {
	t.Helper()
	opts := &natsserver.Options{
		Host:      "127.0.0.1",
		Port:      -1,
		JetStream: false,
		NoSigs:    true,
	}
	s, err := natsserver.NewServer(opts)
	require.NoError(t, err)
	go s.Start()
	require.True(t, s.ReadyForConnections(5*time.Second))
	t.Cleanup(s.Shutdown)

	nc, err := nats.Connect(s.ClientURL())
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	return nc
}

func TestSecondReview6_InitSharedBudgetAndCancellation(t *testing.T) {
	t.Run("unresponsive_jetstream_bounded_by_shared_init_timeout", func(t *testing.T) {
		nc := startNoJetStreamNATS(t)
		// Subscribe to $JS.API.> without ever responding so requests hang until ctx expires.
		sub, err := nc.Subscribe("$JS.API.>", func(_ *nats.Msg) {})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sub.Unsubscribe() })
		require.NoError(t, nc.Flush())

		js, err := nc.JetStream()
		require.NoError(t, err)

		c, err := cluster.New(newMinimalLocalBroker(t), staticNATSProvider{nc: nc, js: js}, cluster.Options{
			NodeID:           "node-unresponsive",
			PresenceReplicas: 1,
			InitTimeout:      450 * time.Millisecond,
		})
		require.NoError(t, err)

		start := time.Now()
		err = c.Prepare(t.Context())
		elapsed := time.Since(start)
		require.Error(t, err)
		require.Less(t, elapsed, 1500*time.Millisecond,
			fmt.Sprintf("Prepare ignored shared InitTimeout (took %s)", elapsed))
	})

	t.Run("context_cancellation_aborts_immediately", func(t *testing.T) {
		nc := startNoJetStreamNATS(t)
		sub, err := nc.Subscribe("$JS.API.>", func(_ *nats.Msg) {})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sub.Unsubscribe() })
		require.NoError(t, nc.Flush())

		js, err := nc.JetStream()
		require.NoError(t, err)

		c, err := cluster.New(newMinimalLocalBroker(t), staticNATSProvider{nc: nc, js: js}, cluster.Options{
			NodeID:           "node-cancel",
			PresenceReplicas: 1,
			InitTimeout:      10 * time.Second,
		})
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			time.Sleep(150 * time.Millisecond)
			cancel()
		}()

		start := time.Now()
		err = c.Prepare(ctx)
		elapsed := time.Since(start)
		require.Error(t, err)
		require.True(t, errors.Is(err, context.Canceled), "expected context.Canceled, got: %v", err)
		require.Less(t, elapsed, 1500*time.Millisecond,
			fmt.Sprintf("Prepare did not abort promptly on context cancel (took %s)", elapsed))
	})
}
