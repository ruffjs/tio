package cluster_test

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"fmt"
	"net"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	natsbridge "ruff.io/tio/bridge/nats"
	"ruff.io/tio/config"
	"ruff.io/tio/connector"
	"ruff.io/tio/connector/cluster"
	"ruff.io/tio/connector/mqtt/embed"
	"ruff.io/tio/db/mysql"
	"ruff.io/tio/db/sqlite"
	"ruff.io/tio/pkg/codec"
	"ruff.io/tio/shadow"
	"ruff.io/tio/thing"
)

type testClusterNode struct {
	nodeID    string
	mqttPort  int
	bridge    *natsbridge.Bridge
	local     *embed.Broker
	conn      *cluster.Connector
	presEvts  chan connector.ClientInfo
	shadowSvc shadow.Service
}

type testClusterEnv struct {
	natsSrv *natsbridge.Bridge
	natsURL string
	db      *gorm.DB
	nodes   []*testClusterNode
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := l.Addr().(*net.TCPAddr).Port
	require.NoError(t, l.Close())
	return port
}

func startSharedNATS(t *testing.T) (*natsbridge.Bridge, string) {
	t.Helper()
	natsPort := freePort(t)
	cfg := natsbridge.Config{
		Enabled: true,
		Mode:    "embedded",
		Server: config.NatsServerConfig{
			ServerName:  "test-nats-hub",
			ClusterName: "test-cluster",
			Port:        natsPort,
		},
		AppClient:    config.NatsClientConfig{User: "$tio-app", Password: "public"},
		SystemClient: config.NatsClientConfig{User: "$tio-sys", Password: "public"},
		JetStream: natsbridge.JetStreamOptions{
			Enabled:   true,
			StoreDir:  t.TempDir(),
			MaxMemory: 64 << 20,
			MaxStore:  128 << 20,
			Replicas:  1,
		},
	}
	brg, err := natsbridge.New(cfg, []config.UserPassword{{Name: "$biz", Password: "public"}})
	require.NoError(t, err)
	require.NoError(t, brg.Start(t.Context()))
	t.Cleanup(func() { _ = brg.Shutdown() })
	return brg, brg.ClientURL()
}

func openTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	if host := os.Getenv("TIO_TEST_MYSQL_HOST"); host != "" {
		db, err := mysql.Connect(mysql.Config{
			Host:            host,
			Port:            cmp.Or(os.Getenv("TIO_TEST_MYSQL_PORT"), "3306"),
			User:            cmp.Or(os.Getenv("TIO_TEST_MYSQL_USER"), "tio"),
			Password:        cmp.Or(os.Getenv("TIO_TEST_MYSQL_PASSWORD"), "public"),
			DB:              cmp.Or(os.Getenv("TIO_TEST_MYSQL_DB"), "tio"),
			Charset:         "utf8mb4",
			Timezone:        "UTC",
			MaxIdleConns:    4,
			MaxOpenConns:    20,
			ConnMaxLifetime: 60,
			ShowSql:         false,
		})
		require.NoError(t, err)
		require.NoError(t, db.AutoMigrate(&thing.Entity{}, &shadow.Entity{}, &shadow.ConnStatusEntity{}))
		require.NoError(t, db.Exec("DELETE FROM conn_status").Error)
		require.NoError(t, db.Exec("DELETE FROM shadow").Error)
		require.NoError(t, db.Exec("DELETE FROM thing").Error)
		t.Cleanup(func() {
			if sqlDB, sErr := db.DB(); sErr == nil {
				_ = sqlDB.Close()
			}
		})
		return db
	}
	db, err := sqlite.Connect(sqlite.Config{FilePath: ":memory:"})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&thing.Entity{}, &shadow.Entity{}, &shadow.ConnStatusEntity{}))
	return db
}

func seedThingRow(t *testing.T, db *gorm.DB, thingID string) {
	t.Helper()
	require.NoError(t, db.Create(&thing.Entity{
		Id:        thingID,
		Enabled:   true,
		AuthType:  "password",
		AuthValue: "public",
	}).Error)
	require.NoError(t, db.Create(&shadow.Entity{ThingId: thingID, Version: 1}).Error)
	require.NoError(t, db.Create(&shadow.ConnStatusEntity{ThingId: thingID, Connected: false}).Error)
}

func startClusterNode(t *testing.T, natsURL string, db *gorm.DB, nodeID string, protocolMode string) *testClusterNode {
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
		ProtocolMode: protocolMode,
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

	cc, err := cluster.New(local, brg, cluster.Options{
		NodeID:            nodeID,
		PresenceReplicas:  1,
		KickTimeout:       2 * time.Second,
		MethodRespTTL:     30 * time.Second,
		BroadcastDownlink: true,
	})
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

	require.NoError(t, cc.Prepare(t.Context()))
	require.NoError(t, cc.Start(t.Context()))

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

func startTwoNodeEnv(t *testing.T, protocolMode string) *testClusterEnv {
	t.Helper()
	hub, natsURL := startSharedNATS(t)
	db := openTestDB(t)
	nodeA := startClusterNode(t, natsURL, db, "node-a", protocolMode)
	nodeB := startClusterNode(t, natsURL, db, "node-b", protocolMode)
	return &testClusterEnv{
		natsSrv: hub,
		natsURL: natsURL,
		db:      db,
		nodes:   []*testClusterNode{nodeA, nodeB},
	}
}

type gateConn struct {
	net.Conn
	mu     sync.Mutex
	frozen bool
}

func (c *gateConn) freeze() {
	c.mu.Lock()
	c.frozen = true
	c.mu.Unlock()
}

func (c *gateConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	frozen := c.frozen
	c.mu.Unlock()
	if frozen {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func connectDevice(t *testing.T, port int, clientID, username string) paho.Client {
	t.Helper()
	opts := paho.NewClientOptions().
		AddBroker(fmt.Sprintf("tcp://127.0.0.1:%d", port)).
		SetClientID(clientID).
		SetUsername(username).
		SetPassword("public").
		SetCleanSession(true).
		SetAutoReconnect(false).
		SetConnectTimeout(5 * time.Second)
	cl := paho.NewClient(opts)
	tok := cl.Connect()
	require.True(t, tok.WaitTimeout(5*time.Second), "connect %q timeout", clientID)
	require.NoError(t, tok.Error(), "connect %q", clientID)
	t.Cleanup(func() { cl.Disconnect(50) })
	return cl
}

func connectDeviceGated(t *testing.T, port int, clientID, username string) (paho.Client, *gateConn) {
	t.Helper()
	var gate *gateConn
	opts := paho.NewClientOptions().
		AddBroker(fmt.Sprintf("tcp://127.0.0.1:%d", port)).
		SetClientID(clientID).
		SetUsername(username).
		SetPassword("public").
		SetCleanSession(true).
		SetAutoReconnect(false).
		SetKeepAlive(2 * time.Second).
		SetCustomOpenConnectionFn(func(uri *url.URL, _ paho.ClientOptions) (net.Conn, error) {
			raw, err := net.Dial("tcp", uri.Host)
			if err != nil {
				return nil, err
			}
			gate = &gateConn{Conn: raw}
			return gate, nil
		})
	cl := paho.NewClient(opts)
	tok := cl.Connect()
	require.True(t, tok.WaitTimeout(5*time.Second))
	require.NoError(t, tok.Error())
	require.NotNil(t, gate)
	t.Cleanup(func() { cl.Disconnect(50) })
	return cl, gate
}

func subscribeChan(t *testing.T, cl paho.Client, topic string) <-chan string {
	t.Helper()
	ch := make(chan string, 16)
	tok := cl.Subscribe(topic, 1, func(_ paho.Client, m paho.Message) {
		ch <- string(m.Payload())
	})
	require.True(t, tok.WaitTimeout(5*time.Second))
	require.NoError(t, tok.Error())
	return ch
}

func readPresenceKV(t *testing.T, js nats.JetStreamContext, thingID string) (cluster.PresenceRecord, uint64) {
	t.Helper()
	kv, err := js.KeyValue(cluster.BucketPresence)
	require.NoError(t, err)
	entry, err := kv.Get(thingID)
	require.NoError(t, err)
	var rec cluster.PresenceRecord
	require.NoError(t, json.Unmarshal(entry.Value(), &rec))
	return rec, entry.Revision()
}

func readConnStatusDB(t *testing.T, db *gorm.DB, thingID string) shadow.ConnStatusEntity {
	t.Helper()
	var cs shadow.ConnStatusEntity
	require.NoError(t, db.Where("thing_id = ?", thingID).First(&cs).Error)
	return cs
}

func drainEvents(ch <-chan connector.ClientInfo, wait time.Duration) []connector.ClientInfo {
	var out []connector.ClientInfo
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case e := <-ch:
			out = append(out, e)
		case <-timer.C:
			return out
		}
	}
}

func TestStep1_DualNodePresenceDownlinkAndConstantSubs(t *testing.T) {
	env := startTwoNodeEnv(t, "dual")
	nodeA, nodeB := env.nodes[0], env.nodes[1]

	// Record baseline NATS subscription count on nodeA before connecting devices.
	baseSubsA := nodeA.bridge.AppConn().NumSubscriptions()
	baseSubsB := nodeB.bridge.AppConn().NumSubscriptions()

	const thingID = "lamp-dl-1"
	seedThingRow(t, env.db, thingID)

	devB := connectDevice(t, nodeB.mqttPort, thingID, thingID)
	legacyCh := subscribeChan(t, devB, "$iothub/things/"+thingID+"/shadows/name/default/update/delta")
	simpleCh := subscribeChan(t, devB, "tio/"+thingID+"/down/shadow_desired")

	// Both A and B observe device online via TIO_PRESENCE watcher/cache.
	require.Eventually(t, func() bool {
		okA, _ := nodeA.conn.IsConnected(thingID)
		okB, _ := nodeB.conn.IsConnected(thingID)
		return okA && okB
	}, 5*time.Second, 20*time.Millisecond)

	ciA, err := nodeA.conn.ClientInfo(thingID)
	require.NoError(t, err)
	require.True(t, ciA.Connected)
	require.Equal(t, thingID, ciA.Username)

	// Publish legacy & simple downlinks from A -> unicast forwarded to B.
	require.NoError(t, nodeA.conn.PublishReliable("$iothub/things/"+thingID+"/shadows/name/default/update/delta", []byte(`{"state":{"power":1}}`)))
	require.NoError(t, nodeA.conn.PublishReliable("tio/"+thingID+"/down/shadow_desired", []byte(`{"name":"power","value":1}`)))

	select {
	case got := <-legacyCh:
		require.Equal(t, `{"state":{"power":1}}`, got)
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for forwarded legacy downlink on B")
	}
	select {
	case got := <-simpleCh:
		require.Equal(t, `{"name":"power","value":1}`, got)
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for forwarded simple downlink on B")
	}

	// Connect 15 additional devices and verify NATS subscriptions stay constant (no per-device subs).
	for i := range 15 {
		id := fmt.Sprintf("lamp-scale-%02d", i)
		seedThingRow(t, env.db, id)
		port := nodeA.mqttPort
		if i%2 == 1 {
			port = nodeB.mqttPort
		}
		connectDevice(t, port, id, id)
	}
	require.Equal(t, baseSubsA, nodeA.bridge.AppConn().NumSubscriptions(), "no per-device NATS subscriptions allowed on A")
	require.Equal(t, baseSubsB, nodeB.bridge.AppConn().NumSubscriptions(), "no per-device NATS subscriptions allowed on B")
}

func TestStep1_CrossNodeTakeoverLateDisconnectAndStaleTakeover(t *testing.T) {
	env := startTwoNodeEnv(t, "dual")
	nodeA, nodeB := env.nodes[0], env.nodes[1]

	const thingID = "lamp-takeover-1"
	seedThingRow(t, env.db, thingID)

	// 1. Connect on A with a gated half-open socket.
	devA, gateA := connectDeviceGated(t, nodeA.mqttPort, thingID, thingID)
	subA := subscribeChan(t, devA, "tio/"+thingID+"/down/ota_task")

	require.Eventually(t, func() bool {
		return readConnStatusDB(t, env.db, thingID).Connected
	}, 5*time.Second, 20*time.Millisecond)
	_ = drainEvents(nodeA.presEvts, 100*time.Millisecond)

	// Freeze A's socket (simulating half-open) and reconnect same clientId on B.
	gateA.freeze()
	devB := connectDevice(t, nodeB.mqttPort, thingID, thingID)
	subB := subscribeChan(t, devB, "tio/"+thingID+"/down/ota_task")

	// B takes over: KV owner becomes node-b, devA is closed, NO false offline event on A!
	require.Eventually(t, func() bool {
		rec, _ := readPresenceKV(t, env.natsSrv.JetStream(), thingID)
		return rec.Connected && rec.NodeID == "node-b"
	}, 5*time.Second, 20*time.Millisecond)

	require.Eventually(t, func() bool {
		return !devA.IsConnectionOpen()
	}, 5*time.Second, 20*time.Millisecond)

	// Verify A emitted ZERO disconnect events and DB stayed online!
	for _, ev := range drainEvents(nodeA.presEvts, 300*time.Millisecond) {
		require.True(t, ev.Connected, "node A emitted false offline event during takeover: %+v", ev)
	}
	cs := readConnStatusDB(t, env.db, thingID)
	require.True(t, cs.Connected, "DB conn_status must stay connected after takeover")

	// Downlink issued on A must go ONLY to B's current connection (not A's closed/old one).
	require.NoError(t, nodeA.conn.PublishReliable("tio/"+thingID+"/down/ota_task", []byte("only-b")))
	select {
	case got := <-subB:
		require.Equal(t, "only-b", got)
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for downlink on B")
	}
	select {
	case unexpected := <-subA:
		t.Fatalf("stale connection on A received downlink: %q", unexpected)
	case <-time.After(150 * time.Millisecond):
	}

	// 2. Reconnect back to A (A -> B -> A) and test stale/duplicate takeover & delayed OnDisconnect.
	recB, revB := readPresenceKV(t, env.natsSrv.JetStream(), thingID)
	devA2 := connectDevice(t, nodeA.mqttPort, thingID, thingID)
	subA2 := subscribeChan(t, devA2, "tio/"+thingID+"/down/ota_task")

	require.Eventually(t, func() bool {
		rec, rev := readPresenceKV(t, env.natsSrv.JetStream(), thingID)
		return rec.Connected && rec.NodeID == "node-a" && rev > revB
	}, 5*time.Second, 20*time.Millisecond)

	// Inject stale/duplicate takeover notification for revB to nodeA -> must NOT kick devA2!
	staleCtrl, err := json.Marshal(map[string]any{
		"action":     "takeover",
		"thingId":    thingID,
		"clientId":   thingID,
		"originNode": "node-b",
		"epoch":      recB.Epoch,
		"rev":        revB,
	})
	require.NoError(t, err)
	require.NoError(t, nodeB.bridge.AppConn().Publish("$tio.node.node-a.ctrl", staleCtrl))
	require.NoError(t, nodeB.bridge.AppConn().Publish("$tio.node.node-a.ctrl", staleCtrl)) // duplicate
	require.NoError(t, nodeB.bridge.AppConn().Flush())

	// Inject a delayed old OnSessionDisconnected with an obsolete seq -> must NOT touch devA2 or DB!
	nodeA.conn.OnSessionDisconnected(embed.SessionInfo{
		Seq:       1,
		ClientID:  thingID,
		Username:  thingID,
		EventTime: time.Now(),
	}, fmt.Errorf("delayed read EOF"), false)

	time.Sleep(250 * time.Millisecond)
	require.True(t, devA2.IsConnectionOpen(), "stale takeover or delayed OnDisconnect kicked active connection")
	require.True(t, readConnStatusDB(t, env.db, thingID).Connected)

	// Downlink from B still reaches devA2 on A.
	require.NoError(t, nodeB.conn.PublishReliable("tio/"+thingID+"/down/ota_task", []byte("back-on-a")))
	select {
	case got := <-subA2:
		require.Equal(t, "back-on-a", got)
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for downlink on devA2")
	}
}

func TestStep1_ConcurrentConnectRaceSingleOwner(t *testing.T) {
	env := startTwoNodeEnv(t, "dual")
	nodeA, nodeB := env.nodes[0], env.nodes[1]

	for round := range 8 {
		thingID := fmt.Sprintf("lamp-race-%d", round)
		seedThingRow(t, env.db, thingID)

		var wg sync.WaitGroup
		start := make(chan struct{})
		var cA, cB paho.Client
		var subA, subB chan string
		subA = make(chan string, 4)
		subB = make(chan string, 4)

		connectRace := func(port int, dst *paho.Client, ch chan string) {
			defer wg.Done()
			<-start
			opts := paho.NewClientOptions().
				AddBroker(fmt.Sprintf("tcp://127.0.0.1:%d", port)).
				SetClientID(thingID).
				SetUsername(thingID).
				SetPassword("public").
				SetCleanSession(true).
				SetAutoReconnect(false).
				SetConnectTimeout(5 * time.Second)
			cl := paho.NewClient(opts)
			if tok := cl.Connect(); tok.WaitTimeout(5*time.Second) && tok.Error() == nil {
				*dst = cl
				sTok := cl.Subscribe("tio/"+thingID+"/down/ota_task", 1, func(_ paho.Client, m paho.Message) {
					ch <- string(m.Payload())
				})
				_ = sTok.WaitTimeout(2 * time.Second)
			}
		}

		wg.Add(2)
		go connectRace(nodeA.mqttPort, &cA, subA)
		go connectRace(nodeB.mqttPort, &cB, subB)
		close(start)
		wg.Wait()

		t.Cleanup(func() {
			if cA != nil {
				cA.Disconnect(50)
			}
			if cB != nil {
				cB.Disconnect(50)
			}
		})

		// Exactly one node must converge as the sole live owner.
		var winnerNode string
		require.Eventually(t, func() bool {
			rec, _ := readPresenceKV(t, env.natsSrv.JetStream(), thingID)
			if !rec.Connected {
				return false
			}
			openA := cA != nil && cA.IsConnectionOpen()
			openB := cB != nil && cB.IsConnectionOpen()
			if openA == openB {
				return false
			}
			if openA && rec.NodeID == "node-a" {
				winnerNode = "node-a"
				return true
			}
			if openB && rec.NodeID == "node-b" {
				winnerNode = "node-b"
				return true
			}
			return false
		}, 5*time.Second, 30*time.Millisecond, "round %d failed to converge to a single owner", round)

		// DB must remain connected.
		require.Eventually(t, func() bool {
			return readConnStatusDB(t, env.db, thingID).Connected
		}, 5*time.Second, 20*time.Millisecond)

		// Downlink sent from the non-owner node reaches ONLY the winner!
		payload := fmt.Sprintf("winner-%d", round)
		if winnerNode == "node-a" {
			require.NoError(t, nodeB.conn.PublishReliable("tio/"+thingID+"/down/ota_task", []byte(payload)))
			select {
			case got := <-subA:
				require.Equal(t, payload, got)
			case <-time.After(5 * time.Second):
				t.Fatalf("round %d: winner A did not receive downlink", round)
			}
		} else {
			require.NoError(t, nodeA.conn.PublishReliable("tio/"+thingID+"/down/ota_task", []byte(payload)))
			select {
			case got := <-subB:
				require.Equal(t, payload, got)
			case <-time.After(5 * time.Second):
				t.Fatalf("round %d: winner B did not receive downlink", round)
			}
		}
	}
}

func TestStep1_LostTakeoverNotificationRecoveredByWatcher(t *testing.T) {
	env := startTwoNodeEnv(t, "dual")
	nodeA, nodeB := env.nodes[0], env.nodes[1]

	const thingID = "lamp-lost-notify"
	seedThingRow(t, env.db, thingID)

	devA := connectDevice(t, nodeA.mqttPort, thingID, thingID)
	require.Eventually(t, func() bool {
		ok, _ := nodeB.conn.IsConnected(thingID)
		return ok
	}, 5*time.Second, 20*time.Millisecond)
	_ = drainEvents(nodeA.presEvts, 100*time.Millisecond)

	// Drop Core NATS takeover ctrl from B -> A so only TIO_PRESENCE watcher can recover!
	nodeB.conn.SetDropTakeoverSendForTest(true)
	devB := connectDevice(t, nodeB.mqttPort, thingID, thingID)
	subB := subscribeChan(t, devB, "tio/"+thingID+"/down/ota_task")

	// A's watcher must observe B's KV update and silently close devA without false offline!
	require.Eventually(t, func() bool {
		return !devA.IsConnectionOpen()
	}, 5*time.Second, 20*time.Millisecond)

	for _, ev := range drainEvents(nodeA.presEvts, 300*time.Millisecond) {
		require.True(t, ev.Connected, "watcher fallback emitted false offline event: %+v", ev)
	}
	require.True(t, readConnStatusDB(t, env.db, thingID).Connected)

	require.NoError(t, nodeA.conn.PublishReliable("tio/"+thingID+"/down/ota_task", []byte("after-watcher-takeover")))
	select {
	case got := <-subB:
		require.Equal(t, "after-watcher-takeover", got)
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for downlink on B after watcher takeover")
	}
}

func TestStep1_WatcherInitialSyncAndKVUnavailableFailClosed(t *testing.T) {
	hub, natsURL := startSharedNATS(t)
	db := openTestDB(t)

	// Start nodeA first and connect a device BEFORE nodeB even boots.
	nodeA := startClusterNode(t, natsURL, db, "node-a", "dual")
	const thingID = "lamp-preexisting"
	seedThingRow(t, db, thingID)
	devA := connectDevice(t, nodeA.mqttPort, thingID, thingID)
	subA := subscribeChan(t, devA, "tio/"+thingID+"/down/ota_task")

	require.Eventually(t, func() bool {
		rec, _ := readPresenceKV(t, hub.JetStream(), thingID)
		return rec.Connected && rec.NodeID == "node-a"
	}, 5*time.Second, 20*time.Millisecond)

	// Boot nodeB AFTER device is already online: Prepare() must complete initial
	// TIO_PRESENCE snapshot sync before returning.
	nodeB := startClusterNode(t, natsURL, db, "node-b", "dual")
	okB, err := nodeB.conn.IsConnected(thingID)
	require.NoError(t, err)
	require.True(t, okB, "nodeB must observe preexisting online device immediately after startup sync")

	// Downlink from newly booted nodeB reaches devA on nodeA.
	require.NoError(t, nodeB.conn.PublishReliable("tio/"+thingID+"/down/ota_task", []byte("from-new-node-b")))
	select {
	case got := <-subA:
		require.Equal(t, "from-new-node-b", got)
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for downlink from newly joined nodeB")
	}

	// Simulate KV unavailable on nodeB: new connection on B must fail closed
	// (closed without becoming owner, without false offline, and without disturbing A).
	nodeB.conn.SetPresenceKVForTest(nil)
	var bPresCount atomic.Int32
	nodeB.conn.OnLocalPresence(func(ci connector.ClientInfo) {
		bPresCount.Add(1)
	})

	opts := paho.NewClientOptions().
		AddBroker(fmt.Sprintf("tcp://127.0.0.1:%d", nodeB.mqttPort)).
		SetClientID("lamp-kv-down").
		SetUsername("lamp-kv-down").
		SetPassword("public").
		SetCleanSession(true).
		SetAutoReconnect(false)
	cDown := paho.NewClient(opts)
	if tok := cDown.Connect(); tok.WaitTimeout(5*time.Second) && tok.Error() == nil {
		// Staging connection must be closed by nodeB because KV claim failed.
		require.Eventually(t, func() bool {
			return !cDown.IsConnectionOpen()
		}, 5*time.Second, 20*time.Millisecond)
		cDown.Disconnect(50)
	}

	time.Sleep(150 * time.Millisecond)
	require.Equal(t, int32(0), bPresCount.Load(), "un-owned staging connection must not emit presence events")
	okDown, _ := nodeB.conn.IsConnected("lamp-kv-down")
	require.False(t, okDown)
	// Existing owner on nodeA is completely unaffected.
	require.True(t, devA.IsConnectionOpen())
}
