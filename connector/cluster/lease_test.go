package cluster_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	natsbridge "ruff.io/tio/bridge/nats"
	"ruff.io/tio/config"
	"ruff.io/tio/connector"
	"ruff.io/tio/connector/cluster"
	"ruff.io/tio/connector/mqtt/embed"
	"ruff.io/tio/pkg/codec"
	"ruff.io/tio/shadow"
)

func startLeaseClusterNode(
	t *testing.T,
	natsURL string,
	db *gorm.DB,
	nodeID string,
	optMut func(*cluster.Options),
) *testClusterNode {
	t.Helper()
	return startLeaseClusterNodeWithContext(t, t.Context(), natsURL, db, nodeID, optMut)
}

func startLeaseClusterNodeWithContext(
	t *testing.T,
	ctx context.Context,
	natsURL string,
	db *gorm.DB,
	nodeID string,
	optMut func(*cluster.Options),
) *testClusterNode {
	t.Helper()
	brg, err := natsbridge.New(natsbridge.Config{
		Enabled:      true,
		Mode:         "external",
		URL:          natsURL,
		AppClient:    config.NatsClientConfig{User: "$tio-app", Password: "public"},
		SystemClient: config.NatsClientConfig{User: "$tio-sys", Password: "public"},
		JetStream: natsbridge.JetStreamOptions{
			Enabled:  true,
			Replicas: 1,
		},
	}, []config.UserPassword{{Name: "$biz", Password: "public"}})
	require.NoError(t, err)
	require.NoError(t, brg.Start(t.Context()))

	c, err := codec.New("json")
	require.NoError(t, err)

	port := freePort(t)
	local := embed.InitBroker(embed.Options{
		TcpPort:      port,
		Storage:      config.InnerMqttStorage{Type: "none"},
		Codec:        c,
		ProtocolMode: "dual",
		Bridge:       brg,
	})
	authz := func(a connector.AuthContext) (connector.AuthResult, bool) {
		principal := a.Username
		if principal == "" {
			principal = a.ClientIdentifier
		}
		return connector.AuthResult{Principal: principal, AuthMethod: "test"}, true
	}
	acl := func(clientID, username, topic string, write bool) bool { return true }
	require.NoError(t, local.ConfigureAuth(authz, acl))

	opts := cluster.Options{
		NodeID:            nodeID,
		PresenceReplicas:  1,
		KickTimeout:       2 * time.Second,
		MethodRespTTL:     30 * time.Second,
		BroadcastDownlink: true,
		HeartbeatInterval: 150 * time.Millisecond,
		LeaseTTL:          600 * time.Millisecond,
		ReconcileInterval: 100 * time.Millisecond,
		ReconcileWorkers:  8,
	}
	if optMut != nil {
		optMut(&opts)
	}
	cc, err := cluster.New(local, brg, opts)
	require.NoError(t, err)

	evts := make(chan connector.ClientInfo, 128)
	cc.OnLocalPresence(func(ci connector.ClientInfo) {
		evts <- ci
	})

	var sSvc shadow.Service
	if db != nil {
		sSvc = shadow.NewSvc(shadow.NewShadowRepo(db), cc, shadow.Config{})
		cc.OnLocalPresence(func(ci connector.ClientInfo) {
			sSvc.HandleLocalPresence(context.Background(), ci)
		})
		if sw, ok := sSvc.(interface {
			UpdateConnStatusBatchSync(context.Context, []connector.ClientInfo) error
		}); ok {
			cc.SetSyncPresenceWriter(sw.UpdateConnStatusBatchSync)
		}
	}

	require.NoError(t, cc.Prepare(ctx))
	require.NoError(t, cc.Start(ctx))

	node := &testClusterNode{
		nodeID:    nodeID,
		mqttPort:  port,
		bridge:    brg,
		local:     local,
		conn:      cc,
		presEvts:  evts,
		shadowSvc: sSvc,
	}
	t.Cleanup(func() {
		_ = cc.Shutdown()
		_ = brg.Shutdown()
	})
	return node
}

func assertNoInternalPresenceFields(t *testing.T, payload []byte) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(payload, &m))
	for _, forbidden := range []string{
		"instanceId", "claimVersion", "epoch", "revision",
		"nodeId", "pending", "restored", "prevOwner",
	} {
		_, exists := m[forbidden]
		require.False(t, exists, "external presence payload must not expose internal field %q: %s", forbidden, string(payload))
	}
	return m
}

func TestLease_BucketTTLValidationMismatch(t *testing.T) {
	hub, natsURL := startSharedNATS(t)
	jsAPI, err := jetstream.New(hub.AppConn())
	require.NoError(t, err)

	// Pre-create TIO_NODES with 2s TTL and seed a record to confirm data preservation.
	kv, err := jsAPI.CreateKeyValue(t.Context(), jetstream.KeyValueConfig{
		Bucket:   cluster.BucketNodes,
		Storage:  jetstream.FileStorage,
		History:  1,
		Replicas: 1,
		TTL:      2 * time.Second,
	})
	require.NoError(t, err)
	_, err = kv.Put(t.Context(), "keep-me", []byte(`{"nodeId":"keep-me","instanceId":"keep-inst"}`))
	require.NoError(t, err)

	// Attempt to start a node with mismatched LeaseTTL (600ms != 2s).
	brg, err := natsbridge.New(natsbridge.Config{
		Enabled:      true,
		Mode:         "external",
		URL:          natsURL,
		AppClient:    config.NatsClientConfig{User: "$tio-app", Password: "public"},
		SystemClient: config.NatsClientConfig{User: "$tio-sys", Password: "public"},
		JetStream:    natsbridge.JetStreamOptions{Enabled: true, Replicas: 1},
	}, nil)
	require.NoError(t, err)
	require.NoError(t, brg.Start(t.Context()))
	t.Cleanup(func() { _ = brg.Shutdown() })

	local := embed.InitBroker(embed.Options{
		TcpPort: freePort(t),
		Storage: config.InnerMqttStorage{Type: "none"},
		Bridge:  brg,
	})
	require.NoError(t, local.ConfigureAuth(
		func(a connector.AuthContext) (connector.AuthResult, bool) {
			return connector.AuthResult{Principal: a.ClientIdentifier, AuthMethod: "test"}, true
		},
		func(clientID, username, topic string, write bool) bool { return true },
	))
	cc, err := cluster.New(local, brg, cluster.Options{
		NodeID:            "node-mismatch",
		PresenceReplicas:  1,
		HeartbeatInterval: 150 * time.Millisecond,
		LeaseTTL:          600 * time.Millisecond,
		ReconcileInterval: 100 * time.Millisecond,
		ReconcileWorkers:  4,
	})
	require.NoError(t, err)

	err = cc.Prepare(t.Context())
	require.ErrorIs(t, err, cluster.ErrResourceConfigMismatch)

	// Existing data in TIO_NODES must remain intact.
	e, gErr := kv.Get(t.Context(), "keep-me")
	require.NoError(t, gErr)
	require.Contains(t, string(e.Value()), "keep-inst")
}

func TestLease_HeartbeatRenewalAndImmediateShutdownRelease(t *testing.T) {
	hub, natsURL := startSharedNATS(t)
	db := openTestDB(t)

	appCtx, cancelApp := context.WithCancel(t.Context())
	defer cancelApp()
	nodeA := startLeaseClusterNodeWithContext(t, appCtx, natsURL, db, "node-a", nil)
	gen1, inst1, rev1, active1 := nodeA.conn.LeaseStateForTest()
	require.True(t, active1)
	require.Equal(t, uint64(1), gen1)
	require.NotEmpty(t, inst1)
	require.Greater(t, rev1, uint64(0))

	// Wait for heartbeat renewals to advance the TIO_NODES/node-a revision.
	require.Eventually(t, func() bool {
		_, _, curRev, active := nodeA.conn.LeaseStateForTest()
		return active && curRev >= rev1+2
	}, 2*time.Second, 20*time.Millisecond, "node lease should renew periodically")

	// Also wait for nodeA to hold the reconciler leader lock.
	require.Eventually(t, func() bool {
		return nodeA.conn.IsReconcilerLeaderForTest()
	}, 2*time.Second, 20*time.Millisecond)

	jsAPI, err := jetstream.New(hub.AppConn())
	require.NoError(t, err)
	nodesKV, err := jsAPI.KeyValue(t.Context(), cluster.BucketNodes)
	require.NoError(t, err)
	locksKV, err := jsAPI.KeyValue(t.Context(), cluster.BucketLocks)
	require.NoError(t, err)

	// SIGTERM cancels the application context before its HTTP and MQTT shutdowns complete.
	cancelApp()
	_, _, beforeDrain, _ := nodeA.conn.LeaseStateForTest()
	require.Eventually(t, func() bool {
		_, inst, rev, active := nodeA.conn.LeaseStateForTest()
		return active && inst == inst1 && rev > beforeDrain+4
	}, 2*time.Second, 20*time.Millisecond, "the same node lease must survive a drain longer than its TTL")

	require.NoError(t, nodeA.conn.Shutdown())

	_, err = nodesKV.Get(t.Context(), "node-a")
	require.ErrorIs(t, err, jetstream.ErrKeyNotFound, "TIO_NODES/node-a must be deleted immediately on Shutdown")
	_, err = locksKV.Get(t.Context(), cluster.LockKeyReconciler)
	require.ErrorIs(t, err, jetstream.ErrKeyNotFound, "TIO_LOCKS/reconciler must be deleted immediately on Shutdown")
}

func TestLease_SameNodeIDExclusivityAndLateRenewIsolation(t *testing.T) {
	hub, natsURL := startSharedNATS(t)
	db := openTestDB(t)

	node1 := startLeaseClusterNode(t, natsURL, db, "dup-node", nil)
	_, inst1, rev1, active1 := node1.conn.LeaseStateForTest()
	require.True(t, active1)

	// Build a second node with the exact same nodeId and start Prepare concurrently.
	brg2, err := natsbridge.New(natsbridge.Config{
		Enabled:      true,
		Mode:         "external",
		URL:          natsURL,
		AppClient:    config.NatsClientConfig{User: "$tio-app", Password: "public"},
		SystemClient: config.NatsClientConfig{User: "$tio-sys", Password: "public"},
		JetStream:    natsbridge.JetStreamOptions{Enabled: true, Replicas: 1},
	}, nil)
	require.NoError(t, err)
	require.NoError(t, brg2.Start(t.Context()))
	t.Cleanup(func() { _ = brg2.Shutdown() })

	c2, err := codec.New("json")
	require.NoError(t, err)
	local2 := embed.InitBroker(embed.Options{
		TcpPort: freePort(t),
		Storage: config.InnerMqttStorage{Type: "none"},
		Codec:   c2,
		Bridge:  brg2,
	})
	require.NoError(t, local2.ConfigureAuth(
		func(a connector.AuthContext) (connector.AuthResult, bool) {
			return connector.AuthResult{Principal: a.ClientIdentifier, AuthMethod: "test"}, true
		},
		func(clientID, username, topic string, write bool) bool { return true },
	))
	cc2, err := cluster.New(local2, brg2, cluster.Options{
		NodeID:            "dup-node",
		PresenceReplicas:  1,
		HeartbeatInterval: 150 * time.Millisecond,
		LeaseTTL:          600 * time.Millisecond,
		ReconcileInterval: 100 * time.Millisecond,
		ReconcileWorkers:  4,
		InitTimeout:       5 * time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = cc2.Shutdown() })

	prepDone := make(chan error, 1)
	go func() {
		prepDone <- cc2.Prepare(t.Context())
	}()

	// While node1 is actively renewing, node2 must stay blocked and NOT become active.
	select {
	case err := <-prepDone:
		t.Fatalf("second same-nodeId instance should not acquire lease while first is alive (err=%v)", err)
	case <-time.After(450 * time.Millisecond):
	}
	_, _, _, active2 := cc2.LeaseStateForTest()
	require.False(t, active2)

	// Freeze node1's heartbeat renewal (simulating crash/freeze) and capture its latest rev.
	node1.conn.SetPauseLeaseRenewForTest(true)
	_, _, lastRev1, _ := node1.conn.LeaseStateForTest()

	// Once node1's lease expires (~600ms), node2 must take over cleanly.
	select {
	case err := <-prepDone:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for second same-nodeId instance to acquire lease after expiry")
	}
	_, inst2, rev2, active2 := cc2.LeaseStateForTest()
	require.True(t, active2)
	require.NotEqual(t, inst1, inst2)
	require.Greater(t, rev2, lastRev1)

	// A late renew or delete using node1's stale revision must fail CAS and not disturb node2.
	jsAPI, err := jetstream.New(hub.AppConn())
	require.NoError(t, err)
	nodesKV, err := jsAPI.KeyValue(t.Context(), cluster.BucketNodes)
	require.NoError(t, err)

	stalePayload, _ := json.Marshal(cluster.NodeLease{
		NodeID:        "dup-node",
		InstanceID:    inst1,
		HeartbeatAtUs: time.Now().UnixMicro(),
	})
	_, err = nodesKV.Update(t.Context(), "dup-node", stalePayload, rev1)
	require.Error(t, err)
	_, err = nodesKV.Update(t.Context(), "dup-node", stalePayload, lastRev1)
	require.Error(t, err)
	err = nodesKV.Delete(t.Context(), "dup-node", jetstream.LastRevision(lastRev1))
	require.Error(t, err)

	// Verify node2 still holds the lease intact.
	e, err := nodesKV.Get(t.Context(), "dup-node")
	require.NoError(t, err)
	var cur cluster.NodeLease
	require.NoError(t, json.Unmarshal(e.Value(), &cur))
	require.Equal(t, inst2, cur.InstanceID)
}

func TestLease_SelfFenceSilentCloseFencedHandshakeAndRecovery(t *testing.T) {
	hub, natsURL := startSharedNATS(t)
	db := openTestDB(t)

	nodeA := startLeaseClusterNode(t, natsURL, db, "fence-a", nil)
	nodeB := startLeaseClusterNode(t, natsURL, db, "fence-b", nil)
	_ = nodeB

	const liveThing = "dev-live-fence"
	const midThing = "dev-mid-fence"
	const rejectThing = "dev-reject-fence"
	const recoveredThing = "dev-recovered-fence"
	for _, id := range []string{liveThing, midThing, rejectThing, recoveredThing} {
		seedThingRow(t, db, id)
	}

	// Subscribe to external NATS presence subject for liveThing to verify node-lost & payload schema.
	natsPresCh := make(chan []byte, 16)
	sub, err := hub.AppConn().Subscribe("tio."+liveThing+".presence", func(m *nats.Msg) {
		natsPresCh <- append([]byte(nil), m.Data...)
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	require.NoError(t, hub.AppConn().Flush())

	// 1. Connect dev-live on nodeA and wait for online convergence.
	devLiveLost := make(chan struct{}, 1)
	liveOpts := paho.NewClientOptions().
		AddBroker(fmt.Sprintf("tcp://127.0.0.1:%d", nodeA.mqttPort)).
		SetClientID(liveThing).
		SetUsername(liveThing).
		SetPassword("public").
		SetAutoReconnect(false).
		SetConnectionLostHandler(func(_ paho.Client, _ error) {
			select {
			case devLiveLost <- struct{}{}:
			default:
			}
		})
	devLive := paho.NewClient(liveOpts)
	tok := devLive.Connect()
	require.True(t, tok.WaitTimeout(5*time.Second))
	require.NoError(t, tok.Error())
	t.Cleanup(func() { devLive.Disconnect(50) })

	require.Eventually(t, func() bool {
		var row shadow.ConnStatusEntity
		return db.Where("thing_id = ?", liveThing).First(&row).Error == nil && row.Connected
	}, 5*time.Second, 20*time.Millisecond)
	drainClientInfoChan(nodeA.presEvts)
	// Drain initial online NATS message.
	select {
	case <-natsPresCh:
	case <-time.After(2 * time.Second):
	}

	// 2. Pause a second handshake (dev-mid) between OnPreConnect and OnSessionEstablished.
	hookEntered := make(chan struct{})
	hookRelease := make(chan struct{})
	var hookOnce sync.Once
	nodeA.conn.SetPostPreConnectHookForTest(func(s embed.SessionInfo) {
		if s.Username != midThing {
			return
		}
		hookOnce.Do(func() {
			close(hookEntered)
			<-hookRelease
		})
	})

	midDone := make(chan error, 1)
	var midClient paho.Client
	go func() {
		opts := paho.NewClientOptions().
			AddBroker(fmt.Sprintf("tcp://127.0.0.1:%d", nodeA.mqttPort)).
			SetClientID(midThing).
			SetUsername(midThing).
			SetPassword("public").
			SetAutoReconnect(false).
			SetConnectTimeout(3 * time.Second)
		midClient = paho.NewClient(opts)
		t := midClient.Connect()
		t.WaitTimeout(4 * time.Second)
		midDone <- t.Error()
	}()

	select {
	case <-hookEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for dev-mid to reach post-PreConnect hook")
	}

	gen1, inst1, _, _ := nodeA.conn.LeaseStateForTest()
	require.Equal(t, uint64(1), gen1)

	// 3. Pause nodeA lease renewals so independent self-fence timer triggers at leaseTTL.
	nodeA.conn.SetPauseLeaseRenewForTest(true)

	require.Eventually(t, func() bool {
		_, _, _, active := nodeA.conn.LeaseStateForTest()
		return !active
	}, 3*time.Second, 20*time.Millisecond, "nodeA should self-fence after leaseTTL")

	// dev-live must be silently closed on nodeA with NO local disconnect event emitted by nodeA.
	select {
	case <-devLiveLost:
	case <-time.After(2 * time.Second):
		t.Fatal("dev-live should be closed when nodeA self-fences")
	}
	select {
	case ev := <-nodeA.presEvts:
		t.Fatalf("self-fence must close sessions silently without emitting local presence event, got %+v", ev)
	case <-time.After(150 * time.Millisecond):
	}

	// Release paused dev-mid handshake -> it must be fenced out and NOT stay connected as owner.
	nodeA.conn.SetPostPreConnectHookForTest(nil)
	close(hookRelease)
	<-midDone
	if midClient != nil {
		t.Cleanup(func() { midClient.Disconnect(50) })
	}
	require.Eventually(t, func() bool {
		ok, _ := nodeA.conn.IsConnected(midThing)
		return !ok
	}, 3*time.Second, 20*time.Millisecond, "fenced mid-handshake session must not become online owner")

	// New connection to fenced nodeA must be rejected by OnPreConnect.
	rejOpts := paho.NewClientOptions().
		AddBroker(fmt.Sprintf("tcp://127.0.0.1:%d", nodeA.mqttPort)).
		SetClientID(rejectThing).
		SetUsername(rejectThing).
		SetPassword("public").
		SetAutoReconnect(false).
		SetConnectTimeout(2 * time.Second)
	rejCli := paho.NewClient(rejOpts)
	rejTok := rejCli.Connect()
	rejTok.WaitTimeout(3 * time.Second)
	require.Error(t, rejTok.Error(), "fenced nodeA must reject new MQTT connections")

	// Wait for nodeB (reconciler) to converge dead inst1's dev-live to offline (DB + NATS node-lost).
	require.Eventually(t, func() bool {
		var row shadow.ConnStatusEntity
		return db.Where("thing_id = ?", liveThing).First(&row).Error == nil && !row.Connected
	}, 5*time.Second, 30*time.Millisecond, "reconciler + durable delivery should mark dev-live offline in DB")

	var gotNodeLost map[string]any
	deadline := time.After(5 * time.Second)
	for gotNodeLost == nil {
		select {
		case raw := <-natsPresCh:
			m := assertNoInternalPresenceFields(t, raw)
			if m["eventType"] == connector.EventDisconnected && m["disconnectReason"] == cluster.DisconnectReasonNodeLost {
				gotNodeLost = m
			}
		case <-deadline:
			t.Fatal("timeout waiting for external NATS node-lost event for dev-live")
		}
	}
	require.Equal(t, liveThing, gotNodeLost["thingId"])
	require.Equal(t, liveThing, gotNodeLost["clientId"])

	// 4. Resume nodeA -> must re-register with rotated instanceId and serve new connections cleanly.
	nodeA.conn.SetPauseLeaseRenewForTest(false)
	require.Eventually(t, func() bool {
		gen, inst, _, active := nodeA.conn.LeaseStateForTest()
		return active && gen > gen1 && inst != "" && inst != inst1
	}, 5*time.Second, 25*time.Millisecond, "nodeA should recover lease with new instanceId")

	devRec := connectDevice(t, nodeA.mqttPort, recoveredThing, recoveredThing)
	require.True(t, devRec.IsConnected())
	require.Eventually(t, func() bool {
		var row shadow.ConnStatusEntity
		return db.Where("thing_id = ?", recoveredThing).First(&row).Error == nil && row.Connected
	}, 5*time.Second, 20*time.Millisecond)

	// Confirm recovered device stays online across several reconcile rounds (immune to old inst1 cleanup).
	time.Sleep(400 * time.Millisecond)
	ok, err := nodeB.conn.IsConnected(recoveredThing)
	require.NoError(t, err)
	require.True(t, ok)
}

func TestReconciler_LeaderElectionExclusivityAndFailover(t *testing.T) {
	_, natsURL := startSharedNATS(t)
	db := openTestDB(t)

	nodeA := startLeaseClusterNode(t, natsURL, db, "ldr-a", nil)
	nodeB := startLeaseClusterNode(t, natsURL, db, "ldr-b", nil)

	var firstLeader, standby *testClusterNode
	require.Eventually(t, func() bool {
		a := nodeA.conn.IsReconcilerLeaderForTest()
		b := nodeB.conn.IsReconcilerLeaderForTest()
		if a && !b {
			firstLeader, standby = nodeA, nodeB
			return true
		}
		if b && !a {
			firstLeader, standby = nodeB, nodeA
			return true
		}
		return false
	}, 3*time.Second, 20*time.Millisecond, "strictly one node must hold reconciler leader lock")

	// Pause leader lock renewals -> firstLeader steps down and standby takes over.
	firstLeader.conn.SetPauseLeaderRenewForTest(true)
	require.Eventually(t, func() bool {
		return !firstLeader.conn.IsReconcilerLeaderForTest() && standby.conn.IsReconcilerLeaderForTest()
	}, 3*time.Second, 25*time.Millisecond, "standby node must acquire reconciler lock after leader fails to renew")
}

func TestReconciler_ConcurrentReconnectCASSkipStaleSnapshotAndLegacyCleanup(t *testing.T) {
	hub, natsURL := startSharedNATS(t)
	db := openTestDB(t)

	nodeB := startLeaseClusterNode(t, natsURL, db, "rec-b", nil)
	require.Eventually(t, func() bool {
		return nodeB.conn.IsReconcilerLeaderForTest()
	}, 3*time.Second, 20*time.Millisecond)

	const raceThing = "dev-recon-race"
	const legacyThing = "dev-legacy-phase2"
	seedThingRow(t, db, raceThing)
	seedThingRow(t, db, legacyThing)

	presKV, err := hub.JetStream().KeyValue(cluster.BucketPresence)
	require.NoError(t, err)

	// (a) Seed raceThing owned by a dead node, then reconnect raceThing to nodeB
	// right inside the reconciler's pre-check hook to simulate concurrent reconnect.
	var reconnected atomic.Bool
	nodeB.conn.SetReconcileBeforeHookForTest(func(thingID string) {
		if thingID != raceThing {
			return
		}
		if reconnected.CompareAndSwap(false, true) {
			connectDevice(t, nodeB.mqttPort, raceThing, raceThing)
		}
	})
	t.Cleanup(func() { nodeB.conn.SetReconcileBeforeHookForTest(nil) })

	deadClaimVer, err := nodeB.conn.AllocateClaimVersionForTest()
	require.NoError(t, err)
	deadRec := cluster.PresenceRecord{
		ThingID:       raceThing,
		NodeID:        "dead-node",
		InstanceID:    "dead-node-g1-1",
		ClientID:      raceThing,
		Connected:     true,
		ClaimVersion:  deadClaimVer,
		Epoch:         time.Now().UnixNano(),
		ConnectedAtUs: time.Now().UnixMicro(),
		UpdatedAtUs:   time.Now().UnixMicro(),
	}
	deadBytes, err := json.Marshal(deadRec)
	require.NoError(t, err)
	_, err = presKV.Put(raceThing, deadBytes)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		return reconnected.Load()
	}, 3*time.Second, 20*time.Millisecond)

	// Wait a couple reconcile rounds -> raceThing must stay online on nodeB!
	time.Sleep(350 * time.Millisecond)
	entry, err := presKV.Get(raceThing)
	require.NoError(t, err)
	var latest cluster.PresenceRecord
	require.NoError(t, json.Unmarshal(entry.Value(), &latest))
	require.True(t, latest.Connected)
	require.Equal(t, "rec-b", latest.NodeID)
	_, instB, _, _ := nodeB.conn.LeaseStateForTest()
	require.Equal(t, instB, latest.InstanceID)

	// (b) Stale lease snapshot vs newly registered instance: seed a record owned
	// by "fresh-node" before "fresh-node" exists in TIO_NODES, then register
	// "fresh-node/fresh-inst" right before reconciler worker checks it. The
	// worker MUST re-read TIO_NODES directly and keep fresh-node's device alive.
	const staleSnapThing = "dev-stale-snap"
	seedThingRow(t, db, staleSnapThing)
	jsAPI, err := jetstream.New(hub.AppConn())
	require.NoError(t, err)
	nodesKV, err := jsAPI.KeyValue(t.Context(), cluster.BucketNodes)
	require.NoError(t, err)

	var registeredFresh atomic.Bool
	nodeB.conn.SetReconcileBeforeHookForTest(func(thingID string) {
		if thingID != staleSnapThing {
			return
		}
		if registeredFresh.CompareAndSwap(false, true) {
			nlBytes, mErr := json.Marshal(cluster.NodeLease{
				NodeID:        "fresh-node",
				InstanceID:    "fresh-node-g2",
				StartedAtUs:   time.Now().UnixMicro(),
				HeartbeatAtUs: time.Now().UnixMicro(),
			})
			if mErr == nil {
				_, _ = nodesKV.Put(context.Background(), "fresh-node", nlBytes)
			}
		}
	})
	freshClaimVer, err := nodeB.conn.AllocateClaimVersionForTest()
	require.NoError(t, err)
	staleSnapRec := cluster.PresenceRecord{
		ThingID:       staleSnapThing,
		NodeID:        "fresh-node",
		InstanceID:    "fresh-node-g2",
		ClientID:      staleSnapThing,
		Connected:     true,
		ClaimVersion:  freshClaimVer,
		Epoch:         time.Now().UnixNano(),
		ConnectedAtUs: time.Now().UnixMicro(),
		UpdatedAtUs:   time.Now().UnixMicro(),
	}
	staleSnapBytes, err := json.Marshal(staleSnapRec)
	require.NoError(t, err)
	_, err = presKV.Put(staleSnapThing, staleSnapBytes)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		return registeredFresh.Load()
	}, 3*time.Second, 20*time.Millisecond)
	time.Sleep(250 * time.Millisecond)
	freshEntry, err := presKV.Get(staleSnapThing)
	require.NoError(t, err)
	var freshLatest cluster.PresenceRecord
	require.NoError(t, json.Unmarshal(freshEntry.Value(), &freshLatest))
	require.True(t, freshLatest.Connected, "reconciler worker must re-read TIO_NODES and not falsely kill newly registered instance")
	require.Equal(t, "fresh-node-g2", freshLatest.InstanceID)

	// (c) Seed a legacy Phase 2 online record with empty InstanceID -> must be cleaned to node-lost.
	legacyRec := cluster.PresenceRecord{
		ThingID:       legacyThing,
		NodeID:        "rec-b",
		InstanceID:    "", // legacy Phase 2 record
		ClientID:      legacyThing,
		Connected:     true,
		ClaimVersion:  1,
		Epoch:         time.Now().UnixNano(),
		ConnectedAtUs: time.Now().UnixMicro(),
		UpdatedAtUs:   time.Now().UnixMicro(),
	}
	legacyBytes, err := json.Marshal(legacyRec)
	require.NoError(t, err)
	_, err = presKV.Put(legacyThing, legacyBytes)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		e, gErr := presKV.Get(legacyThing)
		if gErr != nil {
			return false
		}
		var r cluster.PresenceRecord
		return json.Unmarshal(e.Value(), &r) == nil && !r.Connected && r.DisconnectReason == cluster.DisconnectReasonNodeLost
	}, 3*time.Second, 25*time.Millisecond, "legacy Phase 2 record without instanceId must be cleaned as node-lost")
}

func TestReconciler_PendingTransitionTable(t *testing.T) {
	hub, natsURL := startSharedNATS(t)
	db := openTestDB(t)

	nodeB := startLeaseClusterNode(t, natsURL, db, "pend-b", nil)
	require.Eventually(t, func() bool {
		return nodeB.conn.IsReconcilerLeaderForTest()
	}, 3*time.Second, 20*time.Millisecond)

	const (
		pRestoreThing = "dev-pend-restore"
		pBothDead     = "dev-pend-both-dead"
		pNoPrev       = "dev-pend-no-prev"
	)
	for _, id := range []string{pRestoreThing, pBothDead, pNoPrev} {
		seedThingRow(t, db, id)
	}

	presKV, err := hub.JetStream().KeyValue(cluster.BucketPresence)
	require.NoError(t, err)

	natsRestoreCh := make(chan []byte, 8)
	sub1, err := hub.AppConn().Subscribe("tio."+pRestoreThing+".presence", func(m *nats.Msg) {
		natsRestoreCh <- append([]byte(nil), m.Data...)
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub1.Unsubscribe() })

	natsBothDeadCh := make(chan []byte, 8)
	sub2, err := hub.AppConn().Subscribe("tio."+pBothDead+".presence", func(m *nats.Msg) {
		natsBothDeadCh <- append([]byte(nil), m.Data...)
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub2.Unsubscribe() })

	natsNoPrevCh := make(chan []byte, 8)
	sub3, err := hub.AppConn().Subscribe("tio."+pNoPrev+".presence", func(m *nats.Msg) {
		natsNoPrevCh <- append([]byte(nil), m.Data...)
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sub3.Unsubscribe() })
	require.NoError(t, hub.AppConn().Flush())

	// Case 1: Live device on nodeB overwritten by a Pending claim from a dead candidate -> must restore PrevOwner.
	devRestore := connectDevice(t, nodeB.mqttPort, pRestoreThing, pRestoreThing)
	require.Eventually(t, func() bool {
		var row shadow.ConnStatusEntity
		return db.Where("thing_id = ?", pRestoreThing).First(&row).Error == nil && row.Connected
	}, 5*time.Second, 20*time.Millisecond)
	// Drain initial online NATS message.
	select {
	case <-natsRestoreCh:
	case <-time.After(2 * time.Second):
	}

	_, instB, _, _ := nodeB.conn.LeaseStateForTest()
	curE, err := presKV.Get(pRestoreThing)
	require.NoError(t, err)
	var curRec cluster.PresenceRecord
	require.NoError(t, json.Unmarshal(curE.Value(), &curRec))

	pendingRestore := cluster.PresenceRecord{
		ThingID:      pRestoreThing,
		NodeID:       "dead-cand",
		InstanceID:   "dead-cand-g1-1",
		ClientID:     pRestoreThing,
		Connected:    true,
		Pending:      true,
		ClaimVersion: curRec.ClaimVersion + 10,
		Epoch:        curRec.Epoch + 10,
		PrevOwner: &cluster.OwnerSnapshot{
			NodeID:        "pend-b",
			InstanceID:    instB,
			ClientID:      curRec.ClientID,
			ClaimVersion:  curRec.ClaimVersion,
			Epoch:         curRec.Epoch,
			RemoteAddr:    curRec.RemoteAddr,
			ConnectedAtUs: curRec.ConnectedAtUs,
		},
		ConnectedAtUs: time.Now().UnixMicro(),
		UpdatedAtUs:   time.Now().UnixMicro(),
	}
	b1, err := json.Marshal(pendingRestore)
	require.NoError(t, err)
	_, err = presKV.Update(pRestoreThing, b1, curE.Revision())
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		e, gErr := presKV.Get(pRestoreThing)
		if gErr != nil {
			return false
		}
		var r cluster.PresenceRecord
		return json.Unmarshal(e.Value(), &r) == nil && r.Connected && !r.Pending && r.Restored && r.NodeID == "pend-b" && r.InstanceID == instB
	}, 3*time.Second, 25*time.Millisecond, "dead Pending candidate with live PrevOwner must restore PrevOwner")
	require.True(t, devRestore.IsConnected())
	select {
	case raw := <-natsRestoreCh:
		t.Fatalf("restoring live PrevOwner must not emit any offline event, got: %s", string(raw))
	case <-time.After(250 * time.Millisecond):
	}

	// Case 2: Pending candidate dead AND PrevOwner dead -> offline with node-lost in KV, DB, and NATS.
	// Seed DB row as connected so we can confirm durable delivery updates it to offline.
	require.NoError(t, db.Model(&shadow.ConnStatusEntity{}).Where("thing_id = ?", pBothDead).Update("connected", true).Error)
	pendingBothDead := cluster.PresenceRecord{
		ThingID:      pBothDead,
		NodeID:       "dead-cand-2",
		InstanceID:   "dead-cand-2-g1",
		ClientID:     "cid-cand-2",
		Connected:    true,
		Pending:      true,
		ClaimVersion: 5,
		Epoch:        time.Now().UnixNano(),
		PrevOwner: &cluster.OwnerSnapshot{
			NodeID:        "dead-prev-2",
			InstanceID:    "dead-prev-2-g1",
			ClientID:      "cid-prev-2",
			ClaimVersion:  4,
			Epoch:         time.Now().UnixNano() - 1000,
			ConnectedAtUs: time.Now().Add(-time.Minute).UnixMicro(),
		},
		ConnectedAtUs: time.Now().UnixMicro(),
		UpdatedAtUs:   time.Now().UnixMicro(),
	}
	b2, err := json.Marshal(pendingBothDead)
	require.NoError(t, err)
	_, err = presKV.Put(pBothDead, b2)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		var row shadow.ConnStatusEntity
		return db.Where("thing_id = ?", pBothDead).First(&row).Error == nil && !row.Connected
	}, 4*time.Second, 25*time.Millisecond, "dead candidate + dead PrevOwner must converge offline in DB")

	select {
	case raw := <-natsBothDeadCh:
		m := assertNoInternalPresenceFields(t, raw)
		require.Equal(t, connector.EventDisconnected, m["eventType"])
		require.Equal(t, cluster.DisconnectReasonNodeLost, m["disconnectReason"])
		require.Equal(t, pBothDead, m["thingId"])
		require.Equal(t, "cid-prev-2", m["clientId"])
	case <-time.After(4 * time.Second):
		t.Fatal("timeout waiting for node-lost NATS event for dead candidate + dead PrevOwner")
	}

	// Case 3: Pending candidate dead with nil PrevOwner -> clean KV without emitting node-lost / offline event.
	pendingNoPrev := cluster.PresenceRecord{
		ThingID:       pNoPrev,
		NodeID:        "dead-cand-3",
		InstanceID:    "dead-cand-3-g1",
		ClientID:      pNoPrev,
		Connected:     true,
		Pending:       true,
		ClaimVersion:  7,
		Epoch:         time.Now().UnixNano(),
		ConnectedAtUs: time.Now().UnixMicro(),
		UpdatedAtUs:   time.Now().UnixMicro(),
	}
	b3, err := json.Marshal(pendingNoPrev)
	require.NoError(t, err)
	_, err = presKV.Put(pNoPrev, b3)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		e, gErr := presKV.Get(pNoPrev)
		if gErr != nil {
			return false
		}
		var r cluster.PresenceRecord
		return json.Unmarshal(e.Value(), &r) == nil && !r.Connected && !r.Pending && r.DisconnectReason != cluster.DisconnectReasonNodeLost
	}, 3*time.Second, 25*time.Millisecond, "dead Pending candidate without PrevOwner must clean KV without node-lost")

	select {
	case raw := <-natsNoPrevCh:
		t.Fatalf("dead Pending candidate without PrevOwner must not emit spurious offline event, got: %s", string(raw))
	case <-time.After(300 * time.Millisecond):
	}
}

func TestDurableDelivery_RedeliveryOnDBFailureAndNatsPubAckLossWithMsgIDDedup(t *testing.T) {
	hub, natsURL := startSharedNATS(t)
	db := openTestDB(t)

	nodeA := startLeaseClusterNode(t, natsURL, db, "dur-a", nil)
	require.Eventually(t, func() bool {
		return nodeA.conn.IsReconcilerLeaderForTest()
	}, 3*time.Second, 20*time.Millisecond)

	const thingID = "dev-durable-fault"
	seedThingRow(t, db, thingID)
	require.NoError(t, db.Model(&shadow.ConnStatusEntity{}).Where("thing_id = ?", thingID).Update("connected", true).Error)

	// Inject 2 transient DB errors followed by real synchronous DB writes.
	var dbAttempts atomic.Int32
	realWriter := nodeA.shadowSvc.(interface {
		UpdateConnStatusBatchSync(context.Context, []connector.ClientInfo) error
	}).UpdateConnStatusBatchSync
	nodeA.conn.SetSyncPresenceWriter(func(ctx context.Context, cis []connector.ClientInfo) error {
		if dbAttempts.Add(1) <= 2 {
			return errors.New("injected transient mysql failure")
		}
		return realWriter(ctx, cis)
	})

	// Inject 2 transient NATS PubAck losses before allowing publish to succeed.
	var pubAttempts atomic.Int32
	var publishedRev atomic.Uint64
	nodeA.conn.SetNodeLostPublishHookForTest(func(tid string, rev uint64) error {
		if tid != thingID {
			return nil
		}
		publishedRev.Store(rev)
		if pubAttempts.Add(1) <= 2 {
			return errors.New("injected lost PubAck")
		}
		return nil
	})
	t.Cleanup(func() { nodeA.conn.SetNodeLostPublishHookForTest(nil) })

	// Create a durable consumer on TIO_MQTT for tio.dev-durable-fault.presence to verify delivery & dedup.
	jsAPI, err := jetstream.New(hub.AppConn())
	require.NoError(t, err)
	bizCons, err := jsAPI.CreateOrUpdateConsumer(t.Context(), "TIO_MQTT", jetstream.ConsumerConfig{
		Durable:       "test_biz_node_lost_verify",
		FilterSubject: "tio." + thingID + ".presence",
		AckPolicy:     jetstream.AckExplicitPolicy,
	})
	require.NoError(t, err)

	// Seed dead node record in TIO_PRESENCE to trigger reconciler -> node-lost -> durable delivery.
	presKV, err := hub.JetStream().KeyValue(cluster.BucketPresence)
	require.NoError(t, err)
	deadRec := cluster.PresenceRecord{
		ThingID:       thingID,
		NodeID:        "crashed-node",
		InstanceID:    "crashed-node-g1",
		ClientID:      "mqtt-cid-dur",
		Connected:     true,
		ClaimVersion:  3,
		Epoch:         time.Now().UnixNano(),
		ConnectedAtUs: time.Now().Add(-time.Minute).UnixMicro(),
		UpdatedAtUs:   time.Now().UnixMicro(),
	}
	raw, err := json.Marshal(deadRec)
	require.NoError(t, err)
	_, err = presKV.Put(thingID, raw)
	require.NoError(t, err)

	// Wait for DB + NATS retries to succeed and converge.
	require.Eventually(t, func() bool {
		var row shadow.ConnStatusEntity
		return db.Where("thing_id = ?", thingID).First(&row).Error == nil &&
			!row.Connected &&
			dbAttempts.Load() >= 3 &&
			pubAttempts.Load() >= 3
	}, 8*time.Second, 30*time.Millisecond, "durable consumer must retry past transient DB and PubAck failures")

	msg, err := bizCons.Next(jetstream.FetchMaxWait(5 * time.Second))
	require.NoError(t, err)
	m := assertNoInternalPresenceFields(t, msg.Data())
	require.Equal(t, connector.EventDisconnected, m["eventType"])
	require.Equal(t, cluster.DisconnectReasonNodeLost, m["disconnectReason"])
	require.Equal(t, thingID, m["thingId"])
	require.Equal(t, "mqtt-cid-dur", m["clientId"])
	require.NoError(t, msg.Ack())

	// Verify deterministic MsgID deduplication on TIO_MQTT: re-publishing with
	// the exact same MsgID must be flagged as Duplicate and not yield a second message.
	rev := publishedRev.Load()
	require.Greater(t, rev, uint64(0))
	dupAck, err := jsAPI.Publish(t.Context(), "tio."+thingID+".presence", msg.Data(),
		jetstream.WithMsgID(fmt.Sprintf("node-lost:%s:%d", thingID, rev)))
	require.NoError(t, err)
	require.True(t, dupAck.Duplicate, "re-publishing same thingId+kvRev MsgID must be deduplicated by JetStream")

	_, err = bizCons.Next(jetstream.FetchMaxWait(300 * time.Millisecond))
	require.Error(t, err, "deduplicated republish must not produce a duplicate message for northbound consumer")
}

type stageTwoGate struct {
	nats.KeyValue
	thingID string
	nodeID  string
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (g *stageTwoGate) Update(key string, data []byte, rev uint64) (uint64, error) {
	var rec cluster.PresenceRecord
	if key == g.thingID && json.Unmarshal(data, &rec) == nil &&
		rec.NodeID == g.nodeID && rec.Connected && !rec.Pending && !rec.Restored {
		g.once.Do(func() {
			close(g.entered)
			<-g.release
		})
		return 0, context.Canceled
	}
	return g.KeyValue.Update(key, data, rev)
}

func TestLease_SelfFenceClosesSocketDuringStageTwoCAS(t *testing.T) {
	hub, natsURL := startSharedNATS(t)
	db := openTestDB(t)
	oldNode := startLeaseClusterNode(t, natsURL, db, "stage-two-old", nil)
	newNode := startLeaseClusterNode(t, natsURL, db, "stage-two-new", nil)

	const thingID = "stage-two-device"
	seedThingRow(t, db, thingID)
	oldClient := connectDevice(t, oldNode.mqttPort, "old-client", thingID)
	defer oldClient.Disconnect(0)

	kv, err := hub.JetStream().KeyValue(cluster.BucketPresence)
	require.NoError(t, err)
	gate := &stageTwoGate{
		KeyValue: kv, thingID: thingID, nodeID: newNode.nodeID,
		entered: make(chan struct{}), release: make(chan struct{}),
	}
	release := sync.OnceFunc(func() { close(gate.release) })
	defer release()
	newNode.conn.SetPresenceKVForTest(gate)

	candidate := connectDevice(t, newNode.mqttPort, "candidate-client", thingID)
	defer candidate.Disconnect(0)
	select {
	case <-gate.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("candidate did not start the stage-two CAS")
	}
	newNode.conn.SetPauseLeaseRenewForTest(true)
	require.Eventually(t, func() bool {
		return !candidate.IsConnected()
	}, 3*time.Second, 20*time.Millisecond, "self-fence must close the candidate before its CAS returns")
	require.True(t, oldClient.IsConnected())
}

func TestDurableDelivery_FailedReconnectPreservesNodeLost(t *testing.T) {
	hub, natsURL := startSharedNATS(t)
	db := openTestDB(t)
	node := startLeaseClusterNode(t, natsURL, db, "retry", nil)
	const thingID = "retry-node-lost"
	seedThingRow(t, db, thingID)
	require.NoError(t, db.Model(&shadow.ConnStatusEntity{}).Where("thing_id = ?", thingID).Update("connected", true).Error)

	writer := node.shadowSvc.(interface {
		UpdateConnStatusBatchSync(context.Context, []connector.ClientInfo) error
	})
	var allowDB atomic.Bool
	var attemptedDB atomic.Bool
	node.conn.SetSyncPresenceWriter(func(ctx context.Context, cis []connector.ClientInfo) error {
		if !allowDB.Load() {
			attemptedDB.Store(true)
			return errors.New("database unavailable")
		}
		return writer.UpdateConnStatusBatchSync(ctx, cis)
	})

	now := time.Now()
	kv, err := hub.JetStream().KeyValue(cluster.BucketPresence)
	require.NoError(t, err)
	raw, err := json.Marshal(cluster.PresenceRecord{
		ThingID: thingID, ClientID: "lost-client", NodeID: "crashed", InstanceID: "old",
		ConnectedAtUs: now.Add(-time.Minute).UnixMicro(), DisconnectedAtUs: now.UnixMicro(),
		DisconnectReason: cluster.DisconnectReasonNodeLost, Epoch: now.UnixNano(),
	})
	require.NoError(t, err)
	rev, err := kv.Put(thingID, raw)
	require.NoError(t, err)
	require.Eventually(t, attemptedDB.Load, 2*time.Second, 20*time.Millisecond)

	for seq := range uint64(2) {
		candidate := embed.SessionInfo{Seq: seq + 1, Username: thingID, ClientID: "candidate", EventTime: time.Now()}
		require.True(t, node.conn.OnPreConnect(candidate))
		node.conn.OnCandidateAborted(candidate)
	}
	allowDB.Store(true)

	js, err := jetstream.New(hub.AppConn())
	require.NoError(t, err)
	consumer, err := js.CreateOrUpdateConsumer(t.Context(), "TIO_MQTT", jetstream.ConsumerConfig{
		FilterSubject: "tio." + thingID + ".presence",
		AckPolicy:     jetstream.AckExplicitPolicy,
	})
	require.NoError(t, err)
	msg, err := consumer.Next(jetstream.FetchMaxWait(5 * time.Second))
	require.NoError(t, err)
	fields := assertNoInternalPresenceFields(t, msg.Data())
	require.Equal(t, "lost-client", fields["clientId"])
	require.Equal(t, cluster.DisconnectReasonNodeLost, fields["disconnectReason"])
	require.Equal(t, fmt.Sprintf("node-lost:%s:%d", thingID, rev), msg.Headers().Get("Nats-Msg-Id"))
	require.False(t, readConnStatusDB(t, db, thingID).Connected)
	require.NoError(t, msg.Ack())
}

func drainClientInfoChan(ch chan connector.ClientInfo) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}
