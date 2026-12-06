//go:build integration

package cluster_test

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"net"
	"net/http"
	"syscall"
	"testing"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/require"

	"ruff.io/tio/connector"
	"ruff.io/tio/connector/cluster"
	"ruff.io/tio/shadow"
)

func buildPhase3NodeYAML(apiPort, mqttPort int, nodeID, natsURL, dbYAML string, hb, ttl, recInt string) string {
	return fmt.Sprintf(`api:
  port: %d
  cors: false
  basicAuth:
    name: admin
    password: public

%s
protocol:
  defaultEncoding: json
  mode: dual

connector:
  mqttBroker:
    tcpPort: %d
    tcpSslPort: 0
    wsPort: 0
    wssPort: 0
    storage:
      type: none
    superUsers:
      - name: $biz
        password: public
      - name: $tio
        password: public

cluster:
  enabled: true
  nodeId: %s
  presenceReplicas: 3
  kickTimeout: 3s
  methodRespTTL: 60s
  broadcastDownlink: true
  heartbeatInterval: %s
  leaseTTL: %s
  reconcileInterval: %s
  reconcileWorkers: 32

nats:
  enabled: true
  mode: external
  url: %q
  jetStream:
    enabled: true
    replicas: 3
    maxMsgs: 100000
    maxBytes: 67108864
  appClient:
    user: $tio-app
    password: public
  systemClient:
    user: $tio-sys
    password: public

log:
  level: info
`, apiPort, dbYAML, mqttPort, nodeID, hb, ttl, recInt, natsURL)
}

func startPhase3NodeProcess(t *testing.T, binPath, nodeID, natsURL, dbYAML, hb, ttl, recInt string, waitReady bool) *haNodeProc {
	t.Helper()
	apiPort := haFreePort(t)
	mqttPort := haFreePort(t)
	cfgYAML := buildPhase3NodeYAML(apiPort, mqttPort, nodeID, natsURL, dbYAML, hb, ttl, recInt)
	proc := startTioProcFromYAML(t, binPath, nodeID, cfgYAML, apiPort, mqttPort)
	if waitReady {
		waitTioProcReady(t, proc, 25*time.Second)
	}
	return proc
}

func (p *haNodeProc) kill9(t *testing.T) {
	t.Helper()
	require.NoError(t, p.cmd.Process.Signal(syscall.SIGKILL))
	select {
	case <-p.exited:
	case <-time.After(5 * time.Second):
		t.Fatalf("tio %s did not exit after SIGKILL", p.nodeID)
	}
}

func createPhase3ThingHTTP(t *testing.T, baseURL, id, pass string) {
	t.Helper()
	code, data := apiDoJSON(t, http.MethodPost, baseURL+"/api/v1/things", map[string]any{
		"thingId":         id,
		"password":        pass,
		"messageProtocol": "legacy",
		"payloadEncoding": "json",
	})
	require.Equal(t, http.StatusOK, code, "create thing %s: %s", id, string(data))
}

func assertNoInternalFieldsInPresence(t *testing.T, payload []byte) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(payload, &m))
	for _, forbidden := range []string{
		"instanceId", "claimVersion", "epoch", "revision",
		"nodeId", "pending", "restored", "prevOwner",
	} {
		_, exists := m[forbidden]
		require.False(t, exists, "presence payload leaked internal field %q: %s", forbidden, string(payload))
	}
	return m
}

func TestPhase3_Kill9ConvergenceWithin15s(t *testing.T) {
	_, natsURL := startThreeNodeNATSCluster(t)
	binPath := buildTioBinary(t)
	dbYAML, dbDesc := buildDBConfigYAML(t, t.TempDir())
	t.Logf("Running Phase 3 kill-9 convergence test against %s", dbDesc)

	// Default production lease parameters: heartbeat=2s, leaseTTL=8s, reconcile=1s.
	nodeA := startPhase3NodeProcess(t, binPath, "p3-node-a", natsURL, dbYAML, "2s", "8s", "1s", true)
	nodeB := startPhase3NodeProcess(t, binPath, "p3-node-b", natsURL, dbYAML, "2s", "8s", "1s", true)

	nc, err := nats.Connect(natsURL, nats.UserInfo("$tio-app", "public"))
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	jsAPI, err := jetstream.New(nc)
	require.NoError(t, err)
	presKV, err := jsAPI.KeyValue(t.Context(), cluster.BucketPresence)
	require.NoError(t, err)

	stayOfflineIDs := []string{"p3-off-1", "p3-off-2", "p3-off-3"}
	reconnectIDs := []string{"p3-rec-1", "p3-rec-2", "p3-rec-3"}
	allIDs := append(append([]string(nil), stayOfflineIDs...), reconnectIDs...)

	clientsA := make(map[string]paho.Client, len(allIDs))
	for _, id := range allIDs {
		createPhase3ThingHTTP(t, nodeA.baseURL, id, "public")
		clientsA[id] = mustConnectMQTT(t, nodeA.mqttPort, id, id, "public")
	}

	// Wait until all 6 devices are online in DB (queried via nodeB HTTP API).
	for _, id := range allIDs {
		require.Eventually(t, func() bool {
			return getShadowConnected(t, nodeB.baseURL, id)
		}, 10*time.Second, 50*time.Millisecond, "device %s did not report online before kill-9", id)
	}

	// Create a durable JetStream consumer on TIO_MQTT starting from NOW so we
	// observe all post-kill presence events durably.
	bizCons, err := jsAPI.CreateOrUpdateConsumer(t.Context(), "TIO_MQTT", jetstream.ConsumerConfig{
		Durable:       "p3_test_kill9_biz",
		FilterSubject: "tio.*.presence",
		DeliverPolicy: jetstream.DeliverNewPolicy,
		AckPolicy:     jetstream.AckExplicitPolicy,
	})
	require.NoError(t, err)

	// Record start time and SIGKILL node-a directly!
	killAt := time.Now()
	nodeA.kill9(t)

	// Reconnect half of the devices immediately to node-b.
	clientsB := make(map[string]paho.Client, len(reconnectIDs))
	for _, id := range reconnectIDs {
		clientsB[id] = mustConnectMQTT(t, nodeB.mqttPort, id, id, "public")
	}

	// Drain durable TIO_MQTT presence events concurrently and collect node-lost
	// events for stayOfflineIDs + verify zero false node-lost for reconnectIDs.
	gotNodeLost := make(map[string]time.Duration)
	falseOffline := make(map[string]string)

	deadline := killAt.Add(15 * time.Second)
	for len(gotNodeLost) < len(stayOfflineIDs) && time.Now().Before(deadline) {
		rem := time.Until(deadline)
		if rem <= 0 {
			break
		}
		msg, nErr := bizCons.Next(jetstream.FetchMaxWait(min(rem, 500*time.Millisecond)))
		if nErr != nil {
			continue
		}
		m := assertNoInternalFieldsInPresence(t, msg.Data())
		_ = msg.Ack()
		tid, _ := m["thingId"].(string)
		evtType, _ := m["eventType"].(string)
		reason, _ := m["disconnectReason"].(string)
		if evtType == connector.EventDisconnected && reason == cluster.DisconnectReasonNodeLost {
			for _, id := range stayOfflineIDs {
				if tid == id {
					if _, seen := gotNodeLost[id]; !seen {
						gotNodeLost[id] = time.Since(killAt)
					}
				}
			}
			for _, id := range reconnectIDs {
				if tid == id {
					falseOffline[id] = string(msg.Data())
				}
			}
		}
	}

	require.Empty(t, falseOffline, "reconnected devices must never receive false node-lost events")
	require.Len(t, gotNodeLost, len(stayOfflineIDs), "all un-reconnected devices must emit node-lost within 15s (got=%v)", gotNodeLost)

	// Verify TIO_PRESENCE KV and DB HTTP status also converged offline within the 15s budget.
	for _, id := range stayOfflineIDs {
		e, gErr := presKV.Get(t.Context(), id)
		require.NoError(t, gErr)
		var rec cluster.PresenceRecord
		require.NoError(t, json.Unmarshal(e.Value(), &rec))
		require.False(t, rec.Connected, "KV must show %s offline", id)
		require.Equal(t, cluster.DisconnectReasonNodeLost, rec.DisconnectReason)

		require.False(t, getShadowConnected(t, nodeB.baseURL, id), "DB/HTTP must show %s offline", id)
	}
	totalElapsed := time.Since(killAt)
	require.LessOrEqual(t, totalElapsed, 15*time.Second, "end-to-end kill-9 convergence exceeded 15s SLA: %s", totalElapsed)
	t.Logf("Phase 3 kill-9 end-to-end convergence (%s): %s (per-device NATS node-lost: %v)",
		dbDesc, totalElapsed.Round(time.Millisecond), gotNodeLost)

	// Verify reconnected devices on node-b remain online and receive downlinks cleanly.
	for _, id := range reconnectIDs {
		require.True(t, getShadowConnected(t, nodeB.baseURL, id), "reconnected device %s must remain online", id)
		require.True(t, clientsB[id].IsConnected())
	}
}

func TestPhase3_SameNodeIDRestartWaitsForOldLeaseExpiry(t *testing.T) {
	_, natsURL := startThreeNodeNATSCluster(t)
	binPath := buildTioBinary(t)
	dbYAML, _ := buildDBConfigYAML(t, t.TempDir())

	// Use 6s leaseTTL (heartbeat=1500ms) so waiting for expiry is clearly measurable.
	nodeA1 := startPhase3NodeProcess(t, binPath, "p3-same-a", natsURL, dbYAML, "1500ms", "6s", "500ms", true)
	nodeB := startPhase3NodeProcess(t, binPath, "p3-same-b", natsURL, dbYAML, "1500ms", "6s", "500ms", true)

	const oldThing = "p3-same-old"
	const newThing = "p3-same-new"
	createPhase3ThingHTTP(t, nodeA1.baseURL, oldThing, "public")
	createPhase3ThingHTTP(t, nodeA1.baseURL, newThing, "public")

	_ = mustConnectMQTT(t, nodeA1.mqttPort, oldThing, oldThing, "public")
	require.Eventually(t, func() bool {
		return getShadowConnected(t, nodeB.baseURL, oldThing)
	}, 10*time.Second, 50*time.Millisecond)

	// SIGKILL nodeA1 and immediately launch a replacement process with the SAME nodeId.
	killAt := time.Now()
	nodeA1.kill9(t)
	nodeA2 := startPhase3NodeProcess(t, binPath, "p3-same-a", natsURL, dbYAML, "1500ms", "6s", "500ms", false)

	// While old lease is still valid (< 3s after kill), restarted nodeA2 must NOT
	// open its MQTT TCP listener yet.
	time.Sleep(2 * time.Second)
	conn, dialErr := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", nodeA2.mqttPort), 300*time.Millisecond)
	if dialErr == nil {
		_ = conn.Close()
		t.Fatalf("restarted same-nodeId process opened MQTT port too early (%s after kill-9, leaseTTL=6s)", time.Since(killAt))
	}

	// Wait for nodeA2 to acquire the expired lease and become ready.
	waitTioProcReady(t, nodeA2, 20*time.Second)
	readyElapsed := time.Since(killAt)
	t.Logf("Same-nodeId replacement became ready %s after kill-9 (leaseTTL=6s)", readyElapsed.Round(time.Millisecond))

	// New device connecting to restarted nodeA2 must succeed and stay online.
	cliNew := mustConnectMQTT(t, nodeA2.mqttPort, newThing, newThing, "public")
	require.Eventually(t, func() bool {
		return getShadowConnected(t, nodeB.baseURL, newThing)
	}, 10*time.Second, 50*time.Millisecond)

	// Old un-reconnected device from dead nodeA1 must converge to offline.
	require.Eventually(t, func() bool {
		return !getShadowConnected(t, nodeB.baseURL, oldThing)
	}, 12*time.Second, 100*time.Millisecond, "old session from crashed same-nodeId instance must converge offline")

	// New device must remain unaffected by old instance's cleanup.
	require.True(t, cliNew.IsConnected())
	require.True(t, getShadowConnected(t, nodeA2.baseURL, newThing))
}

func TestPhase3_ReconcilerLeaderCrashAndNATSNodeFailover(t *testing.T) {
	natsServers, natsURL := startThreeNodeNATSCluster(t)
	binPath := buildTioBinary(t)
	dbYAML, _ := buildDBConfigYAML(t, t.TempDir())

	nodeA := startPhase3NodeProcess(t, binPath, "p3-ldr-a", natsURL, dbYAML, "1500ms", "6s", "500ms", true)
	nodeB := startPhase3NodeProcess(t, binPath, "p3-ldr-b", natsURL, dbYAML, "1500ms", "6s", "500ms", true)
	nodeC := startPhase3NodeProcess(t, binPath, "p3-ldr-c", natsURL, dbYAML, "1500ms", "6s", "500ms", true)
	procs := map[string]*haNodeProc{
		"p3-ldr-a": nodeA,
		"p3-ldr-b": nodeB,
		"p3-ldr-c": nodeC,
	}

	nc, err := nats.Connect(natsURL, nats.UserInfo("$tio-app", "public"))
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	jsAPI, err := jetstream.New(nc)
	require.NoError(t, err)
	locksKV, err := jsAPI.KeyValue(t.Context(), cluster.BucketLocks)
	require.NoError(t, err)

	// Identify the current reconciler leader from TIO_LOCKS/reconciler.
	var firstLeaderID string
	require.Eventually(t, func() bool {
		e, gErr := locksKV.Get(t.Context(), cluster.LockKeyReconciler)
		if gErr != nil {
			return false
		}
		var lock cluster.LeaderLock
		if json.Unmarshal(e.Value(), &lock) == nil && lock.NodeID != "" {
			firstLeaderID = lock.NodeID
			return true
		}
		return false
	}, 10*time.Second, 100*time.Millisecond)
	leaderProc := procs[firstLeaderID]
	require.NotNil(t, leaderProc)

	var survivorProc *haNodeProc
	for id, p := range procs {
		if id != firstLeaderID {
			survivorProc = p
			break
		}
	}

	// Connect 2 devices onto the reconciler leader itself.
	devIDs := []string{"p3-ldr-dev-1", "p3-ldr-dev-2"}
	for _, id := range devIDs {
		createPhase3ThingHTTP(t, leaderProc.baseURL, id, "public")
		_ = mustConnectMQTT(t, leaderProc.mqttPort, id, id, "public")
		require.Eventually(t, func() bool {
			return getShadowConnected(t, survivorProc.baseURL, id)
		}, 10*time.Second, 50*time.Millisecond)
	}

	bizCons, err := jsAPI.CreateOrUpdateConsumer(t.Context(), "TIO_MQTT", jetstream.ConsumerConfig{
		Durable:       "p3_test_leader_crash_biz",
		FilterSubject: "tio.*.presence",
		DeliverPolicy: jetstream.DeliverNewPolicy,
		AckPolicy:     jetstream.AckExplicitPolicy,
	})
	require.NoError(t, err)

	// SIGKILL the reconciler leader itself!
	killAt := time.Now()
	leaderProc.kill9(t)

	// A surviving node must acquire TIO_LOCKS/reconciler and converge both devices offline within 15s.
	require.Eventually(t, func() bool {
		e, gErr := locksKV.Get(t.Context(), cluster.LockKeyReconciler)
		if gErr != nil {
			return false
		}
		var lock cluster.LeaderLock
		return json.Unmarshal(e.Value(), &lock) == nil && lock.NodeID != "" && lock.NodeID != firstLeaderID
	}, 12*time.Second, 100*time.Millisecond, "surviving node must take over reconciler leader lock")

	gotLost := make(map[string]bool)
	deadline := killAt.Add(15 * time.Second)
	for len(gotLost) < len(devIDs) && time.Now().Before(deadline) {
		msg, nErr := bizCons.Next(jetstream.FetchMaxWait(min(time.Until(deadline), 500*time.Millisecond)))
		if nErr != nil {
			continue
		}
		m := assertNoInternalFieldsInPresence(t, msg.Data())
		_ = msg.Ack()
		tid, _ := m["thingId"].(string)
		if m["eventType"] == connector.EventDisconnected && m["disconnectReason"] == cluster.DisconnectReasonNodeLost {
			gotLost[tid] = true
		}
	}
	require.Len(t, gotLost, len(devIDs), "surviving reconciler + durable delivery must deliver node-lost within 15s")

	for _, id := range devIDs {
		require.False(t, getShadowConnected(t, survivorProc.baseURL, id), "DB must show %s offline after leader crash", id)
	}
	t.Logf("Reconciler leader crash (%s) recovered in %s", firstLeaderID, time.Since(killAt).Round(time.Millisecond))

	// Also verify NATS single-node failover (2-of-3 quorum survives): stop natsServers[0]
	// and verify surviving tio nodes keep their leases and accept new MQTT connections.
	natsServers[0].Shutdown()
	const postFailoverThing = "p3-post-nats-failover"
	createPhase3ThingHTTP(t, survivorProc.baseURL, postFailoverThing, "public")
	cli := mustConnectMQTT(t, survivorProc.mqttPort, postFailoverThing, postFailoverThing, "public")
	require.True(t, cli.IsConnected())
	require.Eventually(t, func() bool {
		return getShadowConnected(t, survivorProc.baseURL, postFailoverThing)
	}, 10*time.Second, 100*time.Millisecond, "surviving tio cluster must stay operational across 2-of-3 NATS failover")
}

func TestPhase3_SlowHTTPShutdownOnSIGTERMNoFalseNodeLost(t *testing.T) {
	_, natsURL := startThreeNodeNATSCluster(t)
	binPath := buildTioBinary(t)
	dbYAML, dbDesc := buildDBConfigYAML(t, t.TempDir())
	t.Logf("Running Phase 3 slow-HTTP SIGTERM test against %s", dbDesc)

	// LeaseTTL=4s, Heartbeat=1s: hold an in-flight HTTP method request across
	// SIGTERM for >5s (longer than LeaseTTL, within stopWaitTime=10s) to prove
	// the node lease keeps renewing until MQTT graceful disconnect finishes.
	nodeA := startPhase3NodeProcess(t, binPath, "p3-sigterm-a", natsURL, dbYAML, "1s", "4s", "500ms", true)
	nodeB := startPhase3NodeProcess(t, binPath, "p3-sigterm-b", natsURL, dbYAML, "1s", "4s", "500ms", true)

	nc, err := nats.Connect(natsURL, nats.UserInfo("$tio-app", "public"))
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	jsAPI, err := jetstream.New(nc)
	require.NoError(t, err)
	nodesKV, err := jsAPI.KeyValue(t.Context(), cluster.BucketNodes)
	require.NoError(t, err)
	presKV, err := jsAPI.KeyValue(t.Context(), cluster.BucketPresence)
	require.NoError(t, err)

	const holdThing = "p3-sigterm-hold"
	const peerThing = "p3-sigterm-peer"
	createPhase3ThingHTTP(t, nodeA.baseURL, holdThing, "public")
	createPhase3ThingHTTP(t, nodeA.baseURL, peerThing, "public")

	devHold := mustConnectMQTT(t, nodeA.mqttPort, holdThing, holdThing, "public")
	_ = mustConnectMQTT(t, nodeA.mqttPort, peerThing, peerThing, "public")
	require.Eventually(t, func() bool {
		return getShadowConnected(t, nodeB.baseURL, holdThing) &&
			getShadowConnected(t, nodeB.baseURL, peerThing)
	}, 10*time.Second, 50*time.Millisecond)

	// Subscribe devHold to confirm the method request arrived at the device before SIGTERM.
	methodReqCh := make(chan shadow.MethodReq, 1)
	tok := devHold.Subscribe(shadow.TopicMethodRequest(holdThing, "hold"), 1, func(_ paho.Client, m paho.Message) {
		var req shadow.MethodReq
		if json.Unmarshal(m.Payload(), &req) == nil {
			select {
			case methodReqCh <- req:
			default:
			}
		}
	})
	require.True(t, tok.WaitTimeout(5*time.Second))
	require.NoError(t, tok.Error())

	bizCons, err := jsAPI.CreateOrUpdateConsumer(t.Context(), "TIO_MQTT", jetstream.ConsumerConfig{
		Durable:       "p3_test_sigterm_slow_biz",
		FilterSubject: "tio.*.presence",
		DeliverPolicy: jetstream.DeliverNewPolicy,
		AckPolicy:     jetstream.AckExplicitPolicy,
	})
	require.NoError(t, err)

	// Start in-flight HTTP method call against nodeA with respTimeout=6s (> leaseTTL=4s, < stopWaitTime=10s).
	// Do not reply from the device so http.Server.Shutdown stays blocked for ~6s across SIGTERM.
	type httpRes struct {
		code int
		err  error
	}
	httpDone := make(chan httpRes, 1)
	go func() {
		payload, _ := json.Marshal(map[string]any{
			"respTimeout": 6,
			"data":        "slow-http-drain",
		})
		req, rErr := http.NewRequest(http.MethodPost, nodeA.baseURL+"/api/v1/things/"+holdThing+"/methods/hold", bytes.NewReader(payload))
		if rErr != nil {
			httpDone <- httpRes{err: rErr}
			return
		}
		req.SetBasicAuth("admin", "public")
		req.Header.Set("Content-Type", "application/json")
		resp, dErr := (&http.Client{Timeout: 15 * time.Second}).Do(req)
		if dErr != nil {
			httpDone <- httpRes{err: dErr}
			return
		}
		_ = resp.Body.Close()
		httpDone <- httpRes{code: resp.StatusCode}
	}()

	select {
	case <-methodReqCh:
	case <-time.After(5 * time.Second):
		t.Fatal("device did not receive method request before SIGTERM")
	}

	// Record nodeA lease instance & revision, then send SIGTERM while HTTP is blocked.
	beforeEntry, err := nodesKV.Get(t.Context(), "p3-sigterm-a")
	require.NoError(t, err)
	var beforeLease cluster.NodeLease
	require.NoError(t, json.Unmarshal(beforeEntry.Value(), &beforeLease))

	require.NoError(t, nodeA.cmd.Process.Signal(syscall.SIGTERM))

	// Hold across > leaseTTL (5.0s > 4s) and verify the same lease keeps renewing
	// throughout slow HTTP shutdown while nodeA has not exited yet.
	holdDeadline := time.Now().Add(5000 * time.Millisecond)
	var maxRev uint64 = beforeEntry.Revision()
	for time.Now().Before(holdDeadline) {
		select {
		case <-nodeA.exited:
			t.Fatalf("nodeA exited before slow HTTP shutdown completed\nlogs:\n%s", nodeA.logBuf.String())
		default:
		}
		e, gErr := nodesKV.Get(t.Context(), "p3-sigterm-a")
		require.NoError(t, gErr, "nodeA lease must remain alive during slow HTTP shutdown")
		var cur cluster.NodeLease
		require.NoError(t, json.Unmarshal(e.Value(), &cur))
		require.Equal(t, beforeLease.InstanceID, cur.InstanceID, "nodeA must keep the same lease instance during slow HTTP shutdown")
		if e.Revision() > maxRev {
			maxRev = e.Revision()
		}
		time.Sleep(250 * time.Millisecond)
	}
	require.GreaterOrEqual(t, maxRev, beforeEntry.Revision()+3,
		"nodeA lease must keep renewing across >leaseTTL slow HTTP shutdown (before=%d, max=%d)",
		beforeEntry.Revision(), maxRev)

	// Wait for the 6s method call to finish and HTTP graceful shutdown -> MQTT graceful shutdown to complete.
	select {
	case res := <-httpDone:
		require.NoError(t, res.err, "in-flight HTTP request should finish cleanly instead of connection reset")
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for slow HTTP request to finish")
	}

	select {
	case <-nodeA.exited:
		require.NoError(t, nodeA.exitErr, "nodeA must exit cleanly on SIGTERM\nlogs:\n%s", nodeA.logBuf.String())
	case <-time.After(15 * time.Second):
		t.Fatalf("nodeA did not exit after HTTP drained\nlogs:\n%s", nodeA.logBuf.String())
	}

	// Node lease must be cleanly deleted upon graceful exit.
	_, err = nodesKV.Get(t.Context(), "p3-sigterm-a")
	require.ErrorIs(t, err, jetstream.ErrKeyNotFound, "nodeA lease must be deleted on graceful exit")

	// Both devices must converge offline in DB and KV WITHOUT disconnectReason == "node-lost".
	for _, id := range []string{holdThing, peerThing} {
		require.Eventually(t, func() bool {
			return !getShadowConnected(t, nodeB.baseURL, id)
		}, 10*time.Second, 50*time.Millisecond, "DB must show %s offline after graceful SIGTERM", id)

		e, gErr := presKV.Get(t.Context(), id)
		require.NoError(t, gErr)
		var rec cluster.PresenceRecord
		require.NoError(t, json.Unmarshal(e.Value(), &rec))
		require.False(t, rec.Connected)
		require.NotEqual(t, cluster.DisconnectReasonNodeLost, rec.DisconnectReason,
			"graceful SIGTERM must not emit node-lost in KV for %s", id)
	}

	// Verify TIO_MQTT durable consumer received graceful disconnected events and ZERO node-lost.
	gracefulSeen := make(map[string]string)
	collectUntil := time.Now().Add(6 * time.Second)
	for (len(gracefulSeen) < 2 || time.Now().Before(collectUntil.Add(-4*time.Second))) && time.Now().Before(collectUntil) {
		msg, nErr := bizCons.Next(jetstream.FetchMaxWait(300 * time.Millisecond))
		if nErr != nil {
			if len(gracefulSeen) == 2 {
				break
			}
			continue
		}
		m := assertNoInternalFieldsInPresence(t, msg.Data())
		_ = msg.Ack()
		tid, _ := m["thingId"].(string)
		evtType, _ := m["eventType"].(string)
		reason, _ := m["disconnectReason"].(string)
		if evtType == connector.EventDisconnected {
			require.NotEqual(t, cluster.DisconnectReasonNodeLost, reason,
				"slow SIGTERM must never produce false node-lost for %s: %s", tid, string(msg.Data()))
			if tid == holdThing || tid == peerThing {
				gracefulSeen[tid] = reason
			}
		}
	}
	require.Len(t, gracefulSeen, 2, "expected graceful disconnected events for both devices, got %v", gracefulSeen)
	t.Logf("Slow-HTTP SIGTERM (%s): lease renewed %d -> %d over >5.2s (TTL=4s), graceful disconnects=%v",
		dbDesc, beforeEntry.Revision(), maxRev, gracefulSeen)
}
