package cluster_test

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"

	natsbridge "ruff.io/tio/bridge/nats"
	"ruff.io/tio/config"
	"ruff.io/tio/connector"
	"ruff.io/tio/connector/cluster"
	"ruff.io/tio/connector/mqtt/embed"
	"ruff.io/tio/pkg/codec"
)

type gatedReviewKV struct {
	nats.KeyValue
	claimStarted chan struct{}
	releaseClaim chan struct{}
	gate         sync.Once
}

func (kv *gatedReviewKV) Update(key string, value []byte, last uint64) (uint64, error) {
	kv.gate.Do(func() {
		close(kv.claimStarted)
		<-kv.releaseClaim
	})
	return kv.KeyValue.Update(key, value, last)
}

type failingUpdateKV struct {
	nats.KeyValue
	err error
}

func (kv *failingUpdateKV) Update(key string, value []byte, last uint64) (uint64, error) {
	return 0, kv.err
}

func tryConnectDevice(port int, clientID, username string) (paho.Client, error) {
	opts := paho.NewClientOptions().
		AddBroker(fmt.Sprintf("tcp://127.0.0.1:%d", port)).
		SetProtocolVersion(4).
		SetClientID(clientID).
		SetUsername(username).
		SetPassword("public").
		SetCleanSession(true).
		SetAutoReconnect(false).
		SetConnectTimeout(5 * time.Second)
	cl := paho.NewClient(opts)
	tok := cl.Connect()
	if !tok.WaitTimeout(5 * time.Second) {
		return nil, errors.New("connect timeout")
	}
	if err := tok.Error(); err != nil {
		return nil, err
	}
	return cl, nil
}

// Item 1 regression: an earlier connection whose CAS Update is paused and later
// retried must NOT allocate a higher version or replace a later owner.
func TestReview1_EarlierClaimRetryCannotReplaceLaterSession(t *testing.T) {
	env := startTwoNodeEnv(t, "dual")
	firstNode, laterNode := env.nodes[0], env.nodes[1]

	const id = "lamp-claim-order"
	seedThingRow(t, env.db, id)

	kv, err := env.natsSrv.JetStream().KeyValue(cluster.BucketPresence)
	require.NoError(t, err)
	_, err = kv.Create(id, []byte(`{"thingId":"lamp-claim-order","nodeId":"previous","connected":false,"epoch":1}`))
	require.NoError(t, err)

	gate := &gatedReviewKV{
		KeyValue:     kv,
		claimStarted: make(chan struct{}),
		releaseClaim: make(chan struct{}),
	}
	firstNode.conn.SetPresenceKVForTest(gate)
	released := false
	defer func() {
		if !released {
			close(gate.releaseClaim)
		}
	}()

	// Launch earlier connect on firstNode (blocks in OnPreConnect at gate.Update).
	firstResult := make(chan error, 1)
	var firstClient paho.Client
	go func() {
		cl, err := tryConnectDevice(firstNode.mqttPort, id, id)
		firstClient = cl
		firstResult <- err
	}()

	select {
	case <-gate.claimStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("earlier MQTT session did not reach CAS")
	}

	// Later session connects on laterNode and becomes owner.
	later := connectDevice(t, laterNode.mqttPort, id, id)
	laterSub := subscribeChan(t, later, "tio/"+id+"/down/ota_task")
	require.Eventually(t, func() bool {
		rec, _ := readPresenceKV(t, env.natsSrv.JetStream(), id)
		return rec.Connected && rec.NodeID == laterNode.nodeID
	}, 5*time.Second, 10*time.Millisecond)

	// Release earlier node's paused CAS: its retry must observe later's higher
	// claimVersion and abort without stealing ownership.
	close(gate.releaseClaim)
	released = true

	select {
	case err := <-firstResult:
		require.Error(t, err, "superseded earlier candidate should be rejected")
	case <-time.After(5 * time.Second):
		t.Fatal("earlier connect did not finish after gate release")
	}
	if firstClient != nil {
		firstClient.Disconnect(50)
	}

	require.Never(t, func() bool {
		rec, _ := readPresenceKV(t, env.natsSrv.JetStream(), id)
		return rec.NodeID != laterNode.nodeID || !rec.Connected || !later.IsConnectionOpen()
	}, 500*time.Millisecond, 15*time.Millisecond, "earlier connection replaced the later owner")

	// Downlink from firstNode must reach laterNode's active connection.
	require.NoError(t, firstNode.conn.PublishReliable("tio/"+id+"/down/ota_task", []byte("still-later")))
	select {
	case got := <-laterSub:
		require.Equal(t, "still-later", got)
	case <-time.After(5 * time.Second):
		t.Fatal("later owner did not receive downlink from firstNode")
	}
}

// Item 1 failover test: shared claim sequence (TIO_PRESENCE_SEQ, R=3) remains
// strictly monotonic after killing the stream leader in a 3-node NATS cluster.
func TestReview1_SharedClaimSeqMonotonicAcrossNATSLeaderFailover(t *testing.T) {
	const n = 3
	clusterPorts := make([]int, n)
	clientPorts := make([]int, n)
	for i := range n {
		clusterPorts[i] = freePort(t)
		clientPorts[i] = freePort(t)
	}
	routeURLs := make([]string, n)
	for i := range n {
		routeURLs[i] = fmt.Sprintf("nats://127.0.0.1:%d", clusterPorts[i])
	}

	appClient := config.NatsClientConfig{User: "$tio-app", Password: "public"}
	sysClient := config.NatsClientConfig{User: "$tio-sys", Password: "public"}
	superUsers := []config.UserPassword{{Name: "$biz", Password: "public"}}

	servers := make([]*natsbridge.NatsServer, n)
	clientURLs := make([]string, n)
	for i := range n {
		var routes []string
		for j, u := range routeURLs {
			if j != i {
				routes = append(routes, u)
			}
		}
		authn := natsbridge.NewNatsAuthenticator(superUsers, appClient, sysClient)
		srv, err := natsbridge.StartNatsServer(
			config.NatsServerConfig{
				ServerName:  fmt.Sprintf("nats-seq-%d", i+1),
				ClusterName: "tio-seq-failover",
				Port:        clientPorts[i],
				ClusterPort: clusterPorts[i],
				Routes:      routes,
			},
			natsbridge.JetStreamOptions{
				Enabled:   true,
				StoreDir:  t.TempDir(),
				MaxMemory: 64 << 20,
				MaxStore:  128 << 20,
			},
			authn,
		)
		require.NoError(t, err)
		appAcc, err := srv.Server().LookupAccount(natsbridge.AppAccountName)
		require.NoError(t, err)
		sysAcc, err := srv.Server().LookupAccount(natsbridge.SysAccountName)
		require.NoError(t, err)
		authn.SetAccounts(appAcc, sysAcc)
		servers[i] = srv
		clientURLs[i] = srv.ClientURL()
	}
	t.Cleanup(func() {
		for _, s := range servers {
			if s != nil {
				s.Shutdown()
			}
		}
	})

	for i, s := range servers {
		require.Eventually(t, func() bool {
			return s.Server().NumRoutes() >= n-1
		}, 15*time.Second, 100*time.Millisecond, "nats node %d routes", i+1)
	}
	joinedURL := strings.Join(clientURLs, ",")
	nc, err := nats.Connect(joinedURL, nats.UserInfo(appClient.User, appClient.Password))
	require.NoError(t, err)
	defer nc.Close()
	js, err := nc.JetStream()
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, err := js.AccountInfo()
		return err == nil
	}, 15*time.Second, 150*time.Millisecond)

	// Start a cluster node with PresenceReplicas=3 so TIO_PRESENCE_SEQ is R=3.
	brg, err := natsbridge.New(natsbridge.Config{
		Enabled:      true,
		Mode:         "external",
		URL:          joinedURL,
		AppClient:    appClient,
		SystemClient: sysClient,
		JetStream:    natsbridge.JetStreamOptions{Enabled: true, Replicas: 3},
	}, superUsers)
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
			return connector.AuthResult{Principal: a.Username, AuthMethod: "test"}, true
		},
		func(string, string, string, bool) bool { return true },
	))
	cc, err := cluster.New(local, brg, cluster.Options{
		NodeID:           "failover-node-1",
		PresenceReplicas: 3,
	})
	require.NoError(t, err)
	require.NoError(t, cc.Prepare(t.Context()))
	require.NoError(t, cc.Start(t.Context()))
	t.Cleanup(func() { _ = cc.Shutdown() })

	// Allocate sequences before leader failover.
	var lastSeq uint64
	for range 5 {
		seq, err := cc.AllocateClaimVersionForTest()
		require.NoError(t, err)
		require.Greater(t, seq, lastSeq)
		lastSeq = seq
	}

	// Identify and shut down the current TIO_PRESENCE_SEQ stream leader.
	info, err := js.StreamInfo(cluster.StreamPresenceSeq)
	require.NoError(t, err)
	require.NotNil(t, info.Cluster)
	oldLeader := info.Cluster.Leader
	require.NotEmpty(t, oldLeader)

	killed := false
	for i, s := range servers {
		if s.Server().Name() == oldLeader {
			s.Shutdown()
			servers[i] = nil
			killed = true
			break
		}
	}
	require.True(t, killed, "could not find stream leader %q", oldLeader)

	// Wait for new leader election and verify sequence strictly increases across failover.
	require.Eventually(t, func() bool {
		seq, err := cc.AllocateClaimVersionForTest()
		if err != nil {
			return false
		}
		require.Greater(t, seq, lastSeq, "sequence must stay strictly monotonic after NATS leader failover")
		lastSeq = seq
		return true
	}, 15*time.Second, 200*time.Millisecond)

	for range 5 {
		seq, err := cc.AllocateClaimVersionForTest()
		require.NoError(t, err)
		require.Greater(t, seq, lastSeq)
		lastSeq = seq
	}
}

// Item 2 regression: when KV is unavailable OR fails mid-CAS (after pre-check
// would have passed), BOTH same-clientId and different-clientId reconnects on
// the same node must preserve the existing valid owner, KV, and DB state.
func TestReview2_FailedClaimPreservesExistingLocalOwner_SameAndDiffClientID(t *testing.T) {
	for _, sameClientID := range []bool{false, true} {
		for _, failureMode := range []string{"kv_nil", "mid_cas_error"} {
			name := fmt.Sprintf("sameClientID=%v/%s", sameClientID, failureMode)
			t.Run(name, func(t *testing.T) {
				env := startTwoNodeEnv(t, "dual")
				nodeA, nodeB := env.nodes[0], env.nodes[1]

				id := fmt.Sprintf("lamp-keep-%v-%s", sameClientID, failureMode)
				seedThingRow(t, env.db, id)

				existingCID := id + "-existing"
				candidateCID := id + "-candidate"
				if sameClientID {
					existingCID = id
					candidateCID = id
				}

				existing := connectDevice(t, nodeA.mqttPort, existingCID, id)
				subExisting := subscribeChan(t, existing, "tio/"+id+"/down/ota_task")
				require.Eventually(t, func() bool {
					rec, _ := readPresenceKV(t, env.natsSrv.JetStream(), id)
					return rec.Connected && rec.NodeID == nodeA.nodeID && readConnStatusDB(t, env.db, id).Connected
				}, 5*time.Second, 15*time.Millisecond)

				kv, err := env.natsSrv.JetStream().KeyValue(cluster.BucketPresence)
				require.NoError(t, err)

				if failureMode == "kv_nil" {
					nodeA.conn.SetPresenceKVForTest(nil)
				} else {
					// kv.Get succeeds, but kv.Update fails mid-arbitration!
					nodeA.conn.SetPresenceKVForTest(&failingUpdateKV{KeyValue: kv, err: errors.New("injected mid-CAS KV failure")})
				}
				defer nodeA.conn.SetPresenceKVForTest(kv)

				// Candidate must be rejected BEFORE replacing existing session.
				cand, err := tryConnectDevice(nodeA.mqttPort, candidateCID, id)
				require.Error(t, err, "candidate must be rejected when KV arbitration fails")
				if cand != nil {
					cand.Disconnect(50)
				}

				// Existing valid session, KV, DB, and cross-node downlink must remain intact!
				time.Sleep(150 * time.Millisecond)
				require.True(t, existing.IsConnectionOpen(), "failed claim closed existing valid local session")
				rec, _ := readPresenceKV(t, env.natsSrv.JetStream(), id)
				require.True(t, rec.Connected)
				require.Equal(t, nodeA.nodeID, rec.NodeID)
				require.Equal(t, existingCID, rec.ClientID)
				require.True(t, readConnStatusDB(t, env.db, id).Connected)

				// Restore KV and verify cross-node downlink from B still reaches existing session on A.
				nodeA.conn.SetPresenceKVForTest(kv)
				require.NoError(t, nodeB.conn.PublishReliable("tio/"+id+"/down/ota_task", []byte("still-alive")))
				select {
				case got := <-subExisting:
					require.Equal(t, "still-alive", got)
				case <-time.After(5 * time.Second):
					t.Fatal("existing session did not receive downlink after failed candidate")
				}
			})
		}
	}
}

// Item 2 handshake failure cleanup: if a candidate passes OnPreConnect (wins KV
// CAS) but fails before OnSessionEstablished (e.g., broken TCP before CONNACK
// completes), OnCandidateAborted must either restore a still-live different-clientId
// owner or release KV back to offline so no ghost online entry leaks.
func TestReview2_AbortedCandidateHandshakeCleansUpState(t *testing.T) {
	t.Run("fresh_device_releases_kv_offline", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		nodeA := env.nodes[0]
		const id = "lamp-abort-fresh"
		seedThingRow(t, env.db, id)

		// Directly simulate OnPreConnect winning KV CAS followed by OnCandidateAborted.
		info := embed.SessionInfo{
			Seq:        99901,
			ClientID:   id,
			Username:   id,
			RemoteAddr: "127.0.0.1:12345",
			EventTime:  time.Now(),
		}
		require.True(t, nodeA.conn.OnPreConnect(info))
		rec, _ := readPresenceKV(t, env.natsSrv.JetStream(), id)
		require.True(t, rec.Connected)

		nodeA.conn.OnCandidateAborted(info)

		require.Eventually(t, func() bool {
			rec, _ := readPresenceKV(t, env.natsSrv.JetStream(), id)
			return !rec.Connected
		}, 5*time.Second, 20*time.Millisecond, "aborted candidate must release KV back to offline")
		require.False(t, readConnStatusDB(t, env.db, id).Connected)
	})

	t.Run("existing_different_clientid_restored_in_kv", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		nodeA, nodeB := env.nodes[0], env.nodes[1]
		const id = "lamp-abort-restore"
		seedThingRow(t, env.db, id)

		existing := connectDevice(t, nodeA.mqttPort, id+"-orig", id)
		subOrig := subscribeChan(t, existing, "tio/"+id+"/down/ota_task")
		require.Eventually(t, func() bool {
			rec, _ := readPresenceKV(t, env.natsSrv.JetStream(), id)
			return rec.Connected && rec.ClientID == id+"-orig"
		}, 5*time.Second, 20*time.Millisecond)

		// Simulate a second clientId winning OnPreConnect then aborting before OnSessionEstablished.
		candInfo := embed.SessionInfo{
			Seq:        99902,
			ClientID:   id+"-aborted",
			Username:   id,
			RemoteAddr: "127.0.0.1:54321",
			EventTime:  time.Now(),
		}
		require.True(t, nodeA.conn.OnPreConnect(candInfo))
		nodeA.conn.OnCandidateAborted(candInfo)

		require.Eventually(t, func() bool {
			rec, _ := readPresenceKV(t, env.natsSrv.JetStream(), id)
			return rec.Connected && rec.NodeID == nodeA.nodeID && rec.ClientID == id+"-orig"
		}, 5*time.Second, 20*time.Millisecond, "aborted candidate must restore still-live owner in KV")

		require.True(t, existing.IsConnectionOpen())
		require.NoError(t, nodeB.conn.PublishReliable("tio/"+id+"/down/ota_task", []byte("restored-ok")))
		select {
		case got := <-subOrig:
			require.Equal(t, "restored-ok", got)
		case <-time.After(5 * time.Second):
			t.Fatal("restored owner did not receive downlink")
		}
	})

	t.Run("raw_tcp_reset_before_connack", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		nodeA := env.nodes[0]
		const id = "lamp-tcp-abort"
		seedThingRow(t, env.db, id)

		// Send a minimal valid MQTT 3.1.1 CONNECT packet then immediately close TCP.
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", nodeA.mqttPort), 2*time.Second)
		require.NoError(t, err)
		pkt := buildMQTT311ConnectPacket(id, id, "public")
		_, err = conn.Write(pkt)
		require.NoError(t, err)
		_ = conn.Close()

		// Whether comqtt aborted before or after CONNACK, TIO_PRESENCE must end up offline/absent.
		require.Eventually(t, func() bool {
			kv, err := env.natsSrv.JetStream().KeyValue(cluster.BucketPresence)
			if err != nil {
				return false
			}
			entry, err := kv.Get(id)
			if errors.Is(err, nats.ErrKeyNotFound) {
				return true
			}
			if err != nil {
				return false
			}
			rec, _ := readPresenceKV(t, env.natsSrv.JetStream(), id)
			_ = entry
			return !rec.Connected
		}, 5*time.Second, 20*time.Millisecond)
	})
}

func buildMQTT311ConnectPacket(clientID, username, password string) []byte {
	encStr := func(s string) []byte {
		b := make([]byte, 2+len(s))
		b[0] = byte(len(s) >> 8)
		b[1] = byte(len(s))
		copy(b[2:], s)
		return b
	}
	var vh []byte
	vh = append(vh, encStr("MQTT")...)
	vh = append(vh, 0x04)       // protocol level 4 (3.1.1)
	vh = append(vh, 0xC2)       // CleanSession | Username | Password
	vh = append(vh, 0x00, 0x3C) // KeepAlive 60s
	var payload []byte
	payload = append(payload, encStr(clientID)...)
	payload = append(payload, encStr(username)...)
	payload = append(payload, encStr(password)...)
	body := append(vh, payload...)
	out := []byte{0x10}
	rem := len(body)
	for {
		d := byte(rem % 128)
		rem /= 128
		if rem > 0 {
			d |= 0x80
		}
		out = append(out, d)
		if rem == 0 {
			break
		}
	}
	return append(out, body...)
}

type postCommitReviewKV struct {
	nats.KeyValue
	committed chan error
	release   chan struct{}
}

func (kv *postCommitReviewKV) Update(key string, value []byte, last uint64) (uint64, error) {
	rev, err := kv.KeyValue.Update(key, value, last)
	kv.committed <- err
	<-kv.release
	return rev, err
}

// Item 3 regression: if node A commits offline in KV but its post-CAS callback
// is delayed until after node B commits and publishes online, node A must drop
// the stale offline callback across local handlers, MQTT events, and NATS.
func TestReview3_DelayedOfflineDoesNotFollowNewOnline(t *testing.T) {
	env := startTwoNodeEnv(t, "dual")
	nodeA, nodeB := env.nodes[0], env.nodes[1]

	const id = "lamp-delayed-offline"
	seedThingRow(t, env.db, id)

	// Subscribe to both MQTT event topic on nodeA and NATS business presence subject.
	bizA := connectDevice(t, nodeA.mqttPort, "$biz-pres-watch", "$biz")
	mqttEvtCh := make(chan []byte, 16)
	st := bizA.Subscribe(connector.TopicPresenceEvent(id), 1, func(_ paho.Client, m paho.Message) {
		mqttEvtCh <- bytes.Clone(m.Payload())
	})
	require.True(t, st.WaitTimeout(5*time.Second))
	require.NoError(t, st.Error())

	natsPresCh := make(chan []byte, 16)
	natsSub, err := env.natsSrv.AppConn().Subscribe("tio."+id+".presence", func(m *nats.Msg) {
		natsPresCh <- bytes.Clone(m.Data)
	})
	require.NoError(t, err)
	defer natsSub.Unsubscribe()
	require.NoError(t, env.natsSrv.AppConn().Flush())

	devA := connectDevice(t, nodeA.mqttPort, id, id)
	select {
	case ci := <-nodeA.presEvts:
		require.True(t, ci.Connected)
	case <-time.After(3 * time.Second):
		t.Fatal("node A did not publish its online event")
	}
	// Drain initial online events from MQTT & NATS.
	select {
	case <-mqttEvtCh:
	case <-time.After(3 * time.Second):
		t.Fatal("missing initial MQTT online presence event")
	}
	select {
	case <-natsPresCh:
	case <-time.After(3 * time.Second):
		t.Fatal("missing initial NATS online presence event")
	}

	kv, err := env.natsSrv.JetStream().KeyValue(cluster.BucketPresence)
	require.NoError(t, err)
	gate := &postCommitReviewKV{
		KeyValue:  kv,
		committed: make(chan error, 1),
		release:   make(chan struct{}),
	}
	nodeA.conn.SetPresenceKVForTest(gate)
	defer nodeA.conn.SetPresenceKVForTest(kv)
	released := false
	defer func() {
		if !released {
			close(gate.release)
		}
	}()

	devA.Disconnect(50)
	select {
	case err := <-gate.committed:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("node A did not commit offline in KV")
	}

	_ = connectDevice(t, nodeB.mqttPort, id, id)
	select {
	case ci := <-nodeB.presEvts:
		require.True(t, ci.Connected)
	case <-time.After(3 * time.Second):
		t.Fatal("node B did not publish its online event")
	}
	select {
	case bNats := <-natsPresCh:
		require.Contains(t, string(bNats), `"eventType":"connected"`)
	case <-time.After(3 * time.Second):
		t.Fatal("missing node B NATS online presence event")
	}

	// Ensure nodeA's watcher observed nodeB's newer online revision.
	require.Eventually(t, func() bool {
		ci, err := nodeA.conn.ClientInfo(id)
		return err == nil && ci.Connected
	}, 3*time.Second, 10*time.Millisecond)

	// Release nodeA's delayed offline callback: it must be suppressed everywhere!
	close(gate.release)
	released = true

	select {
	case ci := <-nodeA.presEvts:
		require.True(t, ci.Connected, "node A emitted stale offline to local handlers: %+v", ci)
	case <-time.After(300 * time.Millisecond):
	}
	select {
	case raw := <-mqttEvtCh:
		require.NotContains(t, string(raw), `"disconnected"`, "node A emitted stale offline to MQTT event topic")
	case <-time.After(150 * time.Millisecond):
	}
	select {
	case raw := <-natsPresCh:
		require.NotContains(t, string(raw), `"disconnected"`, "node A emitted stale offline to NATS presence subject")
	case <-time.After(150 * time.Millisecond):
	}
}

// Item 3 protocol compatibility regression: external MQTT retained presence,
// MQTT event presence, and NATS tio.{id}.presence must keep exact original
// fields and encoding (both JSON and CBOR) with zero internal metadata leaked.
func TestReview3_ExternalPresencePayloadFieldsAndEncodingUnchanged(t *testing.T) {
	allowedKeys := map[string]bool{
		"timestamp":        true,
		"timestampUs":      true,
		"eventType":        true,
		"thingId":          true,
		"clientId":         true,
		"remoteAddr":       true,
		"disconnectReason": true,
	}
	forbiddenKeys := []string{"presenceRevision", "presenceEpoch", "claimVersion", "nodeId", "epoch", "revision"}

	for _, enc := range []string{"json", "cbor"} {
		t.Run(enc, func(t *testing.T) {
			hub, natsURL := startSharedNATS(t)
			db := openTestDB(t)
			c, err := codec.New(enc)
			require.NoError(t, err)

			startWithCodec := func(nodeID string) *testClusterNode {
				brg, err := natsbridge.New(natsbridge.Config{
					Enabled:      true,
					Mode:         "external",
					URL:          natsURL,
					AppClient:    config.NatsClientConfig{User: "$tio-app", Password: "public"},
					SystemClient: config.NatsClientConfig{User: "$tio-sys", Password: "public"},
					JetStream:    natsbridge.JetStreamOptions{Enabled: true, Replicas: 1},
				}, []config.UserPassword{{Name: "$biz", Password: "public"}})
				require.NoError(t, err)
				require.NoError(t, brg.Start(t.Context()))

				port := freePort(t)
				local := embed.InitBroker(embed.Options{
					TcpPort:      port,
					Storage:      config.InnerMqttStorage{Type: "none"},
					Codec:        c,
					ProtocolMode: "dual",
					Bridge:       brg,
				})
				require.NoError(t, local.ConfigureAuth(
					func(a connector.AuthContext) (connector.AuthResult, bool) {
						return connector.AuthResult{Principal: a.Username, AuthMethod: "test"}, true
					},
					func(string, string, string, bool) bool { return true },
				))
				cc, err := cluster.New(local, brg, cluster.Options{
					NodeID:           nodeID,
					PresenceReplicas: 1,
				})
				require.NoError(t, err)
				require.NoError(t, cc.Prepare(t.Context()))
				require.NoError(t, cc.Start(t.Context()))
				t.Cleanup(func() {
					_ = cc.Shutdown()
					_ = brg.Shutdown()
				})
				return &testClusterNode{nodeID: nodeID, mqttPort: port, bridge: brg, local: local, conn: cc}
			}

			nodeA := startWithCodec("enc-node-a")
			nodeB := startWithCodec("enc-node-b")
			id := "lamp-enc-" + enc
			seedThingRow(t, db, id)

			natsCh := make(chan []byte, 8)
			sub, err := hub.AppConn().Subscribe("tio."+id+".presence", func(m *nats.Msg) {
				natsCh <- bytes.Clone(m.Data)
			})
			require.NoError(t, err)
			defer sub.Unsubscribe()
			require.NoError(t, hub.AppConn().Flush())

			bizA := connectDevice(t, nodeA.mqttPort, "$biz-evt-"+enc, "$biz")
			evtCh := make(chan []byte, 8)
			et := bizA.Subscribe(connector.TopicPresenceEvent(id), 1, func(_ paho.Client, m paho.Message) {
				evtCh <- bytes.Clone(m.Payload())
			})
			require.True(t, et.WaitTimeout(5*time.Second))
			require.NoError(t, et.Error())

			_ = connectDevice(t, nodeA.mqttPort, id, id)

			var mqttEvtRaw, natsRaw []byte
			select {
			case mqttEvtRaw = <-evtCh:
			case <-time.After(5 * time.Second):
				t.Fatal("timeout waiting for MQTT presence event")
			}
			select {
			case natsRaw = <-natsCh:
			case <-time.After(5 * time.Second):
				t.Fatal("timeout waiting for NATS presence event")
			}
			require.Equal(t, mqttEvtRaw, natsRaw, "MQTT and NATS presence payloads must match byte-for-byte")

			// Verify retained presence synced to nodeB also matches byte-for-byte!
			bizB := connectDevice(t, nodeB.mqttPort, "$biz-ret-"+enc, "$biz")
			var retRaw []byte
			require.Eventually(t, func() bool {
				ch := make(chan []byte, 4)
				st := bizB.Subscribe(connector.TopicPresence(id), 1, func(_ paho.Client, m paho.Message) {
					ch <- bytes.Clone(m.Payload())
				})
				if !st.WaitTimeout(2*time.Second) || st.Error() != nil {
					return false
				}
				select {
				case retRaw = <-ch:
					return len(retRaw) > 0
				case <-time.After(200 * time.Millisecond):
					return false
				}
			}, 5*time.Second, 50*time.Millisecond)
			require.Equal(t, mqttEvtRaw, retRaw, "synced retained presence payload must match byte-for-byte")

			// Decode with expected codec and verify exact field set (no internal metadata).
			var m map[string]any
			if enc == "json" {
				require.NoError(t, json.Unmarshal(mqttEvtRaw, &m))
			} else {
				require.NoError(t, c.Unmarshal(mqttEvtRaw, &m))
			}
			for k := range m {
				require.True(t, allowedKeys[k], "unexpected field %q in %s presence payload", k, enc)
			}
			for _, fk := range forbiddenKeys {
				_, exists := m[fk]
				require.False(t, exists, "internal field %q leaked into external presence payload", fk)
			}
			require.Equal(t, connector.EventConnected, m["eventType"])
			require.Equal(t, id, m["thingId"])
			require.Equal(t, id, m["clientId"])
			require.NotZero(t, m["timestamp"])
			require.NotZero(t, m["timestampUs"])
		})
	}
}

// Item 4 regression: when caller's route cache still points to previous owner A
// (or a vanished node with ErrNoResponders) after the device migrated to B,
// CloseAll / Close must re-read authoritative KV and retry kick on B; offline
// confirmed by KV stays idempotent; KV failure propagates error.
func TestReview4_KickStaleCacheRetriesAuthoritativeOwner(t *testing.T) {
	hub, natsURL := startSharedNATS(t)
	db := openTestDB(t)
	nodeA := startClusterNode(t, natsURL, db, "kick-node-a", "dual")
	nodeB := startClusterNode(t, natsURL, db, "kick-node-b", "dual")
	nodeC := startClusterNode(t, natsURL, db, "kick-node-c", "dual")

	const id = "lamp-stale-kick"
	seedThingRow(t, db, id)

	// Device connects on A first, then migrates to B.
	devA := connectDevice(t, nodeA.mqttPort, id, id)
	require.Eventually(t, func() bool {
		rec, _ := readPresenceKV(t, hub.JetStream(), id)
		return rec.Connected && rec.NodeID == nodeA.nodeID
	}, 5*time.Second, 15*time.Millisecond)
	recA, revA := readPresenceKV(t, hub.JetStream(), id)

	devB := connectDevice(t, nodeB.mqttPort, id, id)
	require.Eventually(t, func() bool {
		rec, _ := readPresenceKV(t, hub.JetStream(), id)
		return rec.Connected && rec.NodeID == nodeB.nodeID && !devA.IsConnectionOpen()
	}, 5*time.Second, 15*time.Millisecond)

	// Pin nodeC's route cache back to stale owner A (simulating lagging watcher).
	nodeC.conn.SeedRouteCacheForTest(id, recA, revA)

	// Calling CloseAll on nodeC hits A (not found), re-reads KV -> sees B -> kicks B!
	require.NoError(t, nodeC.conn.CloseAll(id))
	require.Eventually(t, func() bool {
		return !devB.IsConnectionOpen()
	}, 5*time.Second, 20*time.Millisecond, "stale kick cache must re-read KV and close current owner B")

	// Wait until KV confirms offline: repeated CloseAll is idempotent nil; Close returns ErrConnectionNotFound.
	require.Eventually(t, func() bool {
		rec, _ := readPresenceKV(t, hub.JetStream(), id)
		return !rec.Connected
	}, 5*time.Second, 20*time.Millisecond)
	require.NoError(t, nodeC.conn.CloseAll(id))
	require.ErrorIs(t, nodeC.conn.Close(id), connector.ErrConnectionNotFound)

	// Also test cached vanished node (ErrNoResponders) when device is live on B.
	devB2 := connectDevice(t, nodeB.mqttPort, id, id)
	require.Eventually(t, func() bool {
		rec, _ := readPresenceKV(t, hub.JetStream(), id)
		return rec.Connected && rec.NodeID == nodeB.nodeID
	}, 5*time.Second, 15*time.Millisecond)
	nodeC.conn.SeedRouteCacheForTest(id, cluster.PresenceRecord{
		ThingID:   id,
		NodeID:    "vanished-node-x",
		Connected: true,
		Epoch:     1,
	}, 1)
	require.NoError(t, nodeC.conn.Close(id))
	require.Eventually(t, func() bool {
		return !devB2.IsConnectionOpen()
	}, 5*time.Second, 20*time.Millisecond, "ErrNoResponders on vanished cached node must re-read KV and close B")

	// When KV is unavailable and caller cannot confirm offline, CloseAll must return an error.
	kv, err := hub.JetStream().KeyValue(cluster.BucketPresence)
	require.NoError(t, err)
	nodeC.conn.SetPresenceKVForTest(nil)
	defer nodeC.conn.SetPresenceKVForTest(kv)
	require.Error(t, nodeC.conn.CloseAll(id), "CloseAll must fail when KV cannot confirm offline state")
}

// Item 6 regressions:
// 1. KV put/delete errors propagate without mutating local retained state.
// 2. Concurrent writes across nodes converge to identical latest KV value.
// 3. Exact delete revision correlation + deleted retained does not return after restart.
// 4. Watcher apply timeout returns error and recovers cleanly on retry.
// 5. Client-originated MQTT retained delivers live message ONCE on origin node and once on peers.
func TestReview6_RetainedAuthoritativeKVSerialApplyAndSemantics(t *testing.T) {
	t.Run("kv_failure_propagates_without_local_write", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		nodeA := env.nodes[0]
		const topic = "custom/ret/fail"

		kv, err := env.natsSrv.JetStream().KeyValue(cluster.BucketRetained)
		require.NoError(t, err)

		// Put while KV unavailable must error and must NOT populate local comqtt.
		nodeA.conn.SetRetainedKVForTest(nil)
		require.Error(t, nodeA.conn.PublishRetained(topic, []byte("dirty")))

		sub1 := connectDevice(t, nodeA.mqttPort, "$biz-fail-1", "$biz")
		ch1 := subscribeChan(t, sub1, topic)
		select {
		case got := <-ch1:
			t.Fatalf("failed KV put should not write local retained, got %q", got)
		case <-time.After(150 * time.Millisecond):
		}

		// Restore KV and write "v1", then fail KV on delete: must error and preserve "v1".
		nodeA.conn.SetRetainedKVForTest(kv)
		require.NoError(t, nodeA.conn.PublishRetained(topic, []byte("v1")))

		nodeA.conn.SetRetainedKVForTest(nil)
		require.Error(t, nodeA.conn.PublishRetained(topic, nil))
		nodeA.conn.SetRetainedKVForTest(kv)

		sub2 := connectDevice(t, nodeA.mqttPort, "$biz-fail-2", "$biz")
		ch2 := subscribeChan(t, sub2, topic)
		select {
		case got := <-ch2:
			require.Equal(t, "v1", got)
		case <-time.After(3 * time.Second):
			t.Fatal("failed KV delete should not have erased local retained")
		}
	})

	t.Run("concurrent_writes_converge_without_rollback", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		nodeA, nodeB := env.nodes[0], env.nodes[1]
		const topic = "custom/ret/concurrent"

		var wg sync.WaitGroup
		for i := range 20 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				target := nodeA
				if idx%2 == 1 {
					target = nodeB
				}
				_ = target.conn.PublishRetained(topic, []byte(fmt.Sprintf("val-%02d", idx)))
			}(i)
		}
		wg.Wait()

		// Read authoritative latest value from TIO_RETAINED KV.
		kv, err := env.natsSrv.JetStream().KeyValue(cluster.BucketRetained)
		require.NoError(t, err)
		entry, err := kv.Get(cluster.EncodeRetainedKey(topic))
		require.NoError(t, err)
		var envRec struct {
			Payload []byte `json:"payload"`
		}
		require.NoError(t, json.Unmarshal(entry.Value(), &envRec))
		want := string(envRec.Payload)
		require.NotEmpty(t, want)

		// Both nodeA and nodeB must replay the exact same latest KV value!
		assertNodeReplays := func(name string, port int) {
			require.Eventually(t, func() bool {
				cl := connectDevice(t, port, "$biz-conc-"+name+"-"+fmt.Sprint(time.Now().UnixNano()), "$biz")
				ch := subscribeChan(t, cl, topic)
				select {
				case got := <-ch:
					cl.Disconnect(20)
					return got == want
				case <-time.After(500 * time.Millisecond):
					cl.Disconnect(20)
					return false
				}
			}, 5*time.Second, 50*time.Millisecond, "%s did not converge to latest retained value %q", name, want)
		}
		assertNodeReplays("nodeA", nodeA.mqttPort)
		assertNodeReplays("nodeB", nodeB.mqttPort)
	})

	t.Run("exact_delete_revision_and_restart_does_not_restore", func(t *testing.T) {
		hub, natsURL := startSharedNATS(t)
		db := openTestDB(t)
		nodeA := startClusterNode(t, natsURL, db, "ret-del-a", "dual")
		nodeB := startClusterNode(t, natsURL, db, "ret-del-b", "dual")
		const topic = "custom/ret/delete-restart"

		require.NoError(t, nodeA.conn.PublishRetained(topic, []byte("v-before-del")))
		require.NoError(t, nodeA.conn.PublishRetained(topic, nil))

		// Immediate local subscribe on A after delete returned must NOT see old value.
		subA := connectDevice(t, nodeA.mqttPort, "$biz-del-a", "$biz")
		chA := subscribeChan(t, subA, topic)
		select {
		case got := <-chA:
			t.Fatalf("nodeA still replayed deleted retained value: %q", got)
		case <-time.After(200 * time.Millisecond):
		}

		// Peer B must also have deleted it.
		time.Sleep(100 * time.Millisecond)
		subB := connectDevice(t, nodeB.mqttPort, "$biz-del-b", "$biz")
		chB := subscribeChan(t, subB, topic)
		select {
		case got := <-chB:
			t.Fatalf("nodeB still replayed deleted retained value: %q", got)
		case <-time.After(200 * time.Millisecond):
		}

		// Newly started node C (restart simulation) must NOT restore old value!
		kv, err := hub.JetStream().KeyValue(cluster.BucketRetained)
		require.NoError(t, err)
		_, err = kv.Get(cluster.EncodeRetainedKey(topic))
		require.ErrorIs(t, err, nats.ErrKeyNotFound)

		nodeC := startClusterNode(t, natsURL, db, "ret-del-c", "dual")
		subC := connectDevice(t, nodeC.mqttPort, "$biz-del-c", "$biz")
		chC := subscribeChan(t, subC, topic)
		select {
		case got := <-chC:
			t.Fatalf("restarted nodeC restored deleted retained value: %q", got)
		case <-time.After(200 * time.Millisecond):
		}
	})

	t.Run("watcher_wait_timeout_then_retry_put_and_delete", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		nodeA, nodeB := env.nodes[0], env.nodes[1]
		const topic = "custom/ret/timeout-retry"

		nodeA.conn.SetRetainedApplyTimeoutForTest(150 * time.Millisecond)
		nodeA.conn.PauseRetainedWatcherForTest(true)
		defer nodeA.conn.PauseRetainedWatcherForTest(false)

		// Put while watcher paused -> times out waiting for local apply.
		err := nodeA.conn.PublishRetained(topic, []byte("v-stalled"))
		require.ErrorIs(t, err, context.DeadlineExceeded)

		// Resume watcher and retry put -> succeeds and converges on both nodes.
		nodeA.conn.PauseRetainedWatcherForTest(false)
		nodeA.conn.SetRetainedApplyTimeoutForTest(3 * time.Second)
		require.NoError(t, nodeA.conn.PublishRetained(topic, []byte("v-recovered")))

		subA := connectDevice(t, nodeA.mqttPort, "$biz-tr-a", "$biz")
		chA := subscribeChan(t, subA, topic)
		select {
		case got := <-chA:
			require.Equal(t, "v-recovered", got)
		case <-time.After(3 * time.Second):
			t.Fatal("nodeA missing recovered retained value")
		}

		// Pause watcher again and test delete timeout -> retry delete.
		nodeA.conn.SetRetainedApplyTimeoutForTest(150 * time.Millisecond)
		nodeA.conn.PauseRetainedWatcherForTest(true)
		err = nodeA.conn.PublishRetained(topic, nil)
		require.ErrorIs(t, err, context.DeadlineExceeded)

		nodeA.conn.PauseRetainedWatcherForTest(false)
		nodeA.conn.SetRetainedApplyTimeoutForTest(3 * time.Second)
		require.NoError(t, nodeA.conn.PublishRetained(topic, nil))

		time.Sleep(100 * time.Millisecond)
		subB := connectDevice(t, nodeB.mqttPort, "$biz-tr-b", "$biz")
		chB := subscribeChan(t, subB, topic)
		select {
		case got := <-chB:
			t.Fatalf("nodeB still had retained after retry delete: %q", got)
		case <-time.After(200 * time.Millisecond):
		}
	})

	t.Run("client_direct_retained_single_live_delivery_on_origin", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		nodeA, nodeB := env.nodes[0], env.nodes[1]
		const topic = "tio/dev-ret-once/custom/cfg"

		// Active subscribers on BOTH origin node A and peer node B BEFORE client publishes.
		liveSubA := connectDevice(t, nodeA.mqttPort, "$biz-live-a", "$biz")
		chLiveA := subscribeChan(t, liveSubA, topic)
		liveSubB := connectDevice(t, nodeB.mqttPort, "$biz-live-b", "$biz")
		chLiveB := subscribeChan(t, liveSubB, topic)

		pubA := connectDevice(t, nodeA.mqttPort, "$biz-pub-once", "$biz")
		tok := pubA.Publish(topic, 1, true, "once-payload")
		require.True(t, tok.WaitTimeout(5*time.Second))
		require.NoError(t, tok.Error())

		// Origin subscriber on A must receive live message EXACTLY ONCE!
		select {
		case got := <-chLiveA:
			require.Equal(t, "once-payload", got)
		case <-time.After(3 * time.Second):
			t.Fatal("origin subscriber on A did not receive client retained live publish")
		}
		select {
		case dup := <-chLiveA:
			t.Fatalf("origin subscriber on A received duplicate live delivery: %q", dup)
		case <-time.After(300 * time.Millisecond):
		}

		// Peer subscriber on B must receive live message EXACTLY ONCE!
		select {
		case got := <-chLiveB:
			require.Equal(t, "once-payload", got)
		case <-time.After(3 * time.Second):
			t.Fatal("peer subscriber on B did not receive synced retained publish")
		}
		select {
		case dup := <-chLiveB:
			t.Fatalf("peer subscriber on B received duplicate live delivery: %q", dup)
		case <-time.After(250 * time.Millisecond):
		}

		// Late subscriber on both A and B replays retained value.
		lateA := connectDevice(t, nodeA.mqttPort, "$biz-late-a", "$biz")
		select {
		case got := <-subscribeChan(t, lateA, topic):
			require.Equal(t, "once-payload", got)
		case <-time.After(3 * time.Second):
			t.Fatal("late subscriber on A missed retained replay")
		}
		lateB := connectDevice(t, nodeB.mqttPort, "$biz-late-b", "$biz")
		select {
		case got := <-subscribeChan(t, lateB, topic):
			require.Equal(t, "once-payload", got)
		case <-time.After(3 * time.Second):
			t.Fatal("late subscriber on B missed retained replay")
		}
	})
}

// Cross-node handshake failure regression: device is originally connected on
// node A; a candidate on node B wins OnPreConnect (writes Pending claim with
// PrevOwner=A) and then fails before completing CONNACK (OnCandidateAborted).
// Node A's watcher must NOT close A while B is Pending; after B aborts, KV
// must be restored to A, DB must stay online without spurious offline events,
// downlinks from A and B must keep reaching A, and A's subsequent real
// disconnect must still cleanly release KV and DB to offline.
func TestCrossNode_AbortedCandidateHandshakePreservesOwnerOnA(t *testing.T) {
	t.Run("aborted_before_connack_preserves_A_and_restores_kv", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		nodeA, nodeB := env.nodes[0], env.nodes[1]
		const id = "lamp-xnode-abort-a"
		seedThingRow(t, env.db, id)

		var offlineEvents atomic.Int32
		nodeA.conn.OnLocalPresence(func(ci connector.ClientInfo) {
			if ci.Username == id && !ci.Connected {
				offlineEvents.Add(1)
			}
		})
		nodeB.conn.OnLocalPresence(func(ci connector.ClientInfo) {
			if ci.Username == id && !ci.Connected {
				offlineEvents.Add(1)
			}
		})

		existing := connectDevice(t, nodeA.mqttPort, id, id)
		subA := subscribeChan(t, existing, "tio/"+id+"/down/ota_task")
		require.Eventually(t, func() bool {
			rec, _ := readPresenceKV(t, env.natsSrv.JetStream(), id)
			return rec.Connected && !rec.Pending && rec.NodeID == nodeA.nodeID && readConnStatusDB(t, env.db, id).Connected
		}, 5*time.Second, 20*time.Millisecond)

		// Candidate on B wins OnPreConnect (writes Pending claim, PrevOwner=A)
		// before CONNACK has been sent.
		candInfo := embed.SessionInfo{
			Seq:        99911,
			ClientID:   id,
			Username:   id,
			RemoteAddr: "127.0.0.1:45678",
			EventTime:  time.Now(),
		}
		require.True(t, nodeB.conn.OnPreConnect(candInfo))

		pendingRec, pendingRev := readPresenceKV(t, env.natsSrv.JetStream(), id)
		require.True(t, pendingRec.Connected)
		require.True(t, pendingRec.Pending, "OnPreConnect must store a Pending record until CONNACK succeeds")
		require.Equal(t, nodeB.nodeID, pendingRec.NodeID)
		require.NotNil(t, pendingRec.PrevOwner)
		require.Equal(t, nodeA.nodeID, pendingRec.PrevOwner.NodeID)

		// Give A's TIO_PRESENCE watcher ample time to process the Pending entry:
		// A must NOT be closed prematurely while B's handshake is unestablished.
		time.Sleep(250 * time.Millisecond)
		require.True(t, existing.IsConnectionOpen(), "node A watcher prematurely closed A while B was Pending")
		require.Equal(t, int32(0), offlineEvents.Load(), "no offline event may be emitted while B is Pending")

		// Even during B's Pending window, downlinks from B must still reach A.
		require.NoError(t, nodeB.conn.PublishReliable("tio/"+id+"/down/ota_task", []byte("during-pending")))
		select {
		case got := <-subA:
			require.Equal(t, "during-pending", got)
		case <-time.After(5 * time.Second):
			t.Fatal("downlink during B pending window did not reach A")
		}

		// Now B fails before CONNACK completes -> OnCandidateAborted.
		nodeB.conn.OnCandidateAborted(candInfo)

		// Authoritative KV must be restored back to A (Pending=false, rev > pendingRev).
		var restoredRev uint64
		require.Eventually(t, func() bool {
			rec, rev := readPresenceKV(t, env.natsSrv.JetStream(), id)
			if rec.Connected && !rec.Pending && rec.NodeID == nodeA.nodeID && rec.ClientID == id && rev > pendingRev {
				restoredRev = rev
				return true
			}
			return false
		}, 5*time.Second, 20*time.Millisecond, "KV must restore ownership to A after B aborts")
		require.Greater(t, restoredRev, pendingRev)

		// A remains connected, DB remains online, zero spurious offline events,
		// and downlinks from both A and B continue delivering to A.
		require.True(t, existing.IsConnectionOpen(), "A must remain connected after B handshake aborts")
		require.True(t, readConnStatusDB(t, env.db, id).Connected, "DB conn_status must remain online")
		require.Equal(t, int32(0), offlineEvents.Load(), "aborted takeover on B must not emit offline")

		for _, tc := range []struct {
			name string
			from *testClusterNode
			body string
		}{
			{"from_A", nodeA, "after-abort-from-A"},
			{"from_B", nodeB, "after-abort-from-B"},
		} {
			require.NoError(t, tc.from.conn.PublishReliable("tio/"+id+"/down/ota_task", []byte(tc.body)))
			select {
			case got := <-subA:
				require.Equal(t, tc.body, got)
			case <-time.After(5 * time.Second):
				t.Fatalf("downlink %s failed to reach restored owner A", tc.name)
			}
		}

		// Give A's watcher a moment to adopt restoredRev, then genuinely disconnect A
		// and verify KV + DB cleanly transition to offline.
		time.Sleep(150 * time.Millisecond)
		existing.Disconnect(100)

		require.Eventually(t, func() bool {
			rec, _ := readPresenceKV(t, env.natsSrv.JetStream(), id)
			return !rec.Connected && !readConnStatusDB(t, env.db, id).Connected
		}, 5*time.Second, 20*time.Millisecond, "A's subsequent real disconnect must release restored KV & DB to offline")
	})

	t.Run("owner_A_disconnects_while_B_pending_then_B_aborts", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		nodeA, nodeB := env.nodes[0], env.nodes[1]
		const id = "lamp-xnode-abort-both-gone"
		seedThingRow(t, env.db, id)

		existing := connectDevice(t, nodeA.mqttPort, id, id)
		require.Eventually(t, func() bool {
			rec, _ := readPresenceKV(t, env.natsSrv.JetStream(), id)
			return rec.Connected && !rec.Pending && rec.NodeID == nodeA.nodeID && readConnStatusDB(t, env.db, id).Connected
		}, 5*time.Second, 20*time.Millisecond)

		// B writes Pending claim on top of A.
		candInfo := embed.SessionInfo{
			Seq:        99912,
			ClientID:   id,
			Username:   id,
			RemoteAddr: "127.0.0.1:45679",
			EventTime:  time.Now(),
		}
		require.True(t, nodeB.conn.OnPreConnect(candInfo))

		// While B is Pending, A genuinely disconnects.
		existing.Disconnect(100)
		require.Eventually(t, func() bool {
			ok, _ := nodeA.local.IsConnected(id)
			return !ok
		}, 5*time.Second, 20*time.Millisecond)

		// Then B's handshake aborts and restores A; A's watcher detects its
		// session is already gone and releases KV & DB cleanly to offline.
		nodeB.conn.OnCandidateAborted(candInfo)

		require.Eventually(t, func() bool {
			rec, _ := readPresenceKV(t, env.natsSrv.JetStream(), id)
			return !rec.Connected && !readConnStatusDB(t, env.db, id).Connected
		}, 5*time.Second, 20*time.Millisecond, "KV and DB must converge to offline when A disconnected during B's aborted pending claim")
	})
}
