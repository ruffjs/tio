//go:build integration

package cluster_test

import (
	"bytes"
	"cmp"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"

	natsbridge "ruff.io/tio/bridge/nats"
	"ruff.io/tio/config"
	"ruff.io/tio/connector"
	"ruff.io/tio/connector/cluster"
	"ruff.io/tio/pkg/codec"
	"ruff.io/tio/pkg/protocol"
	"ruff.io/tio/shadow"
)

type haNodeProc struct {
	nodeID   string
	apiPort  int
	mqttPort int
	baseURL  string
	cmd      *exec.Cmd
	logBuf   *syncBuffer
	exited   chan struct{}
	exitErr  error
}

type syncBuffer struct {
	ch  chan struct{}
	buf bytes.Buffer
}

func newSyncBuffer() *syncBuffer {
	return &syncBuffer{ch: make(chan struct{}, 1)}
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.ch <- struct{}{}
	defer func() { <-b.ch }()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.ch <- struct{}{}
	defer func() { <-b.ch }()
	return b.buf.String()
}

func haFreePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := l.Addr().(*net.TCPAddr).Port
	require.NoError(t, l.Close())
	return port
}

func startThreeNodeNATSCluster(t *testing.T) ([]*natsbridge.NatsServer, string) {
	t.Helper()
	const n = 3
	clusterPorts := make([]int, n)
	clientPorts := make([]int, n)
	for i := range n {
		clusterPorts[i] = haFreePort(t)
		clientPorts[i] = haFreePort(t)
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
				ServerName:  fmt.Sprintf("nats-ha-%d", i+1),
				ClusterName: "tio-ha-test",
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
		}, 15*time.Second, 100*time.Millisecond, "nats node %d failed to connect routes", i+1)
	}

	// Wait until JetStream Raft meta leader is elected and ready.
	joinedURL := strings.Join(clientURLs, ",")
	nc, err := nats.Connect(joinedURL, nats.UserInfo(appClient.User, appClient.Password))
	require.NoError(t, err)
	defer nc.Close()
	js, err := nc.JetStream()
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, err := js.AccountInfo()
		return err == nil
	}, 15*time.Second, 150*time.Millisecond, "JetStream cluster did not become ready")

	return servers, joinedURL
}

func buildTioBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "tio-ha-test")
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/tio")
	cmd.Dir = repoRoot
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "build cmd/tio failed:\n%s", string(out))
	return bin
}

func buildDBConfigYAML(t *testing.T, sharedDir string) (yamlBlock string, dbDesc string) {
	t.Helper()
	if host := os.Getenv("TIO_TEST_MYSQL_HOST"); host != "" {
		port := cmp.Or(os.Getenv("TIO_TEST_MYSQL_PORT"), "3306")
		user := cmp.Or(os.Getenv("TIO_TEST_MYSQL_USER"), "tio")
		pass := cmp.Or(os.Getenv("TIO_TEST_MYSQL_PASSWORD"), "public")
		dbName := cmp.Or(os.Getenv("TIO_TEST_MYSQL_DB"), "tio")
		block := fmt.Sprintf(`db:
  type: mysql
  mysql:
    host: %q
    port: %q
    user: %q
    password: %q
    db: %q
    charset: utf8mb4
    timezone: UTC
    maxIdleConns: 4
    maxOpenConns: 20
    connMaxLifetime: 60
    showSql: false
`, host, port, user, pass, dbName)
		return block, fmt.Sprintf("mysql(%s:%s/%s)", host, port, dbName)
	}

	sqliteFile := filepath.Join(sharedDir, "tio-shared.sqlite")
	dsn := fmt.Sprintf("file:%s?_journal_mode=WAL&_busy_timeout=5000&_synchronous=NORMAL", sqliteFile)
	block := fmt.Sprintf(`db:
  type: sqlite
  sqlite:
    filePath: %q
    showSql: false
`, dsn)
	return block, "sqlite-wal"
}

func startTioProcFromYAML(t *testing.T, binPath, nodeID, cfgYAML string, apiPort, mqttPort int) *haNodeProc {
	t.Helper()
	workDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "config.yaml"), []byte(cfgYAML), 0o600))

	logBuf := newSyncBuffer()
	cmd := exec.Command(binPath)
	cmd.Dir = workDir
	cmd.Stdout = logBuf
	cmd.Stderr = logBuf
	require.NoError(t, cmd.Start())

	proc := &haNodeProc{
		nodeID:   nodeID,
		apiPort:  apiPort,
		mqttPort: mqttPort,
		baseURL:  fmt.Sprintf("http://127.0.0.1:%d", apiPort),
		cmd:      cmd,
		logBuf:   logBuf,
		exited:   make(chan struct{}),
	}
	go func() {
		proc.exitErr = cmd.Wait()
		close(proc.exited)
	}()

	t.Cleanup(func() {
		proc.stop(t)
	})
	return proc
}

func waitTioProcReady(t *testing.T, proc *haNodeProc, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	client := &http.Client{Timeout: 500 * time.Millisecond}
	for time.Now().Before(deadline) {
		select {
		case <-proc.exited:
			t.Fatalf("tio %s exited prematurely: %v\nlogs:\n%s", proc.nodeID, proc.exitErr, proc.logBuf.String())
		default:
		}
		req, _ := http.NewRequest(http.MethodGet, proc.baseURL+"/api/v1/config", nil)
		req.SetBasicAuth("admin", "public")
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	t.Fatalf("tio %s HTTP did not become ready within %s\nlogs:\n%s", proc.nodeID, timeout, proc.logBuf.String())
}

func startTioNodeProcess(t *testing.T, binPath, nodeID, natsURL, dbYAML string) *haNodeProc {
	t.Helper()
	apiPort := haFreePort(t)
	mqttPort := haFreePort(t)

	cfgYAML := fmt.Sprintf(`api:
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
`, apiPort, dbYAML, mqttPort, nodeID, natsURL)

	proc := startTioProcFromYAML(t, binPath, nodeID, cfgYAML, apiPort, mqttPort)
	waitTioProcReady(t, proc, 20*time.Second)
	return proc
}

func (p *haNodeProc) stop(t *testing.T) {
	t.Helper()
	select {
	case <-p.exited:
		return
	default:
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.exited:
		if p.exitErr != nil {
			t.Logf("tio %s exit status: %v", p.nodeID, p.exitErr)
		}
	case <-time.After(15 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.exited
		t.Errorf("tio %s did not exit cleanly on SIGTERM\nlogs:\n%s", p.nodeID, p.logBuf.String())
	}
}

func apiDoJSON(t *testing.T, method, url string, body any) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(t, err)
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, r)
	require.NoError(t, err)
	req.SetBasicAuth("admin", "public")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, data
}

func connectMQTTClient(t *testing.T, port int, clientID, username, password string) (paho.Client, error) {
	t.Helper()
	opts := paho.NewClientOptions().
		AddBroker(fmt.Sprintf("tcp://127.0.0.1:%d", port)).
		SetClientID(clientID).
		SetUsername(username).
		SetPassword(password).
		SetCleanSession(true).
		SetAutoReconnect(false).
		SetConnectTimeout(5 * time.Second)
	cl := paho.NewClient(opts)
	tok := cl.Connect()
	if !tok.WaitTimeout(5 * time.Second) {
		return nil, fmt.Errorf("mqtt connect timeout")
	}
	if err := tok.Error(); err != nil {
		return nil, err
	}
	t.Cleanup(func() { cl.Disconnect(50) })
	return cl, nil
}

func mustConnectMQTT(t *testing.T, port int, clientID, username, password string) paho.Client {
	t.Helper()
	cl, err := connectMQTTClient(t, port, clientID, username, password)
	require.NoError(t, err, "connect %q to port %d", clientID, port)
	return cl
}

func mustSubscribe(t *testing.T, cl paho.Client, topic string) <-chan []byte {
	t.Helper()
	ch := make(chan []byte, 16)
	tok := cl.Subscribe(topic, 1, func(_ paho.Client, m paho.Message) {
		ch <- bytes.Clone(m.Payload())
	})
	require.True(t, tok.WaitTimeout(5*time.Second))
	require.NoError(t, tok.Error())
	return ch
}

func getShadowConnected(t *testing.T, baseURL, thingID string) bool {
	t.Helper()
	code, data := apiDoJSON(t, http.MethodGet, baseURL+"/api/v1/things/"+thingID+"/shadows/default", nil)
	require.Equal(t, http.StatusOK, code, "get shadow %s: %s", thingID, string(data))
	var resp struct {
		Code int `json:"code"`
		Data struct {
			Connected *bool `json:"connected"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(data, &resp))
	return resp.Data.Connected != nil && *resp.Data.Connected
}

func TestHAPhase2_TwoNodeFullStackHTTPAndMQTT(t *testing.T) {
	_, natsURL := startThreeNodeNATSCluster(t)
	binPath := buildTioBinary(t)
	sharedDir := t.TempDir()
	dbYAML, dbDesc := buildDBConfigYAML(t, sharedDir)
	t.Logf("Running dual-node HA Phase 2 integration test with shared DB=%s and 3-node NATS Cluster", dbDesc)

	// Start Node A first (completes AutoMigrate), then Node B joins the live cluster.
	nodeA := startTioNodeProcess(t, binPath, "tio-node-a", natsURL, dbYAML)
	nodeB := startTioNodeProcess(t, binPath, "tio-node-b", natsURL, dbYAML)

	runHAFullStackChecks(t, []*haNodeProc{nodeA, nodeB}, natsURL)
}

func assertExternalPresenceJSONSchema(t *testing.T, raw []byte, expectThingID, expectEventType string) {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m), "presence payload must be valid JSON: %s", string(raw))
	require.Equal(t, expectEventType, m["eventType"], "payload=%s", string(raw))
	require.Equal(t, expectThingID, m["thingId"], "payload=%s", string(raw))
	for _, forbidden := range []string{
		"presenceRevision", "presenceEpoch", "claimVersion",
		"nodeId", "pending", "prevOwner", "restored", "epoch",
	} {
		_, present := m[forbidden]
		require.False(t, present, "internal field %q leaked into external presence payload: %s", forbidden, string(raw))
	}
}

func runHAFullStackChecks(t *testing.T, nodes []*haNodeProc, natsURL string) {
	t.Helper()
	require.GreaterOrEqual(t, len(nodes), 2)
	nodeA, nodeB := nodes[0], nodes[1]
	var nodeC *haNodeProc
	if len(nodes) >= 3 {
		nodeC = nodes[2]
	}

	suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1_000_000)
	legID := "ha-leg-" + suffix
	simID := "ha-sim-" + suffix
	cborID := "ha-cbor-" + suffix
	takeID := "ha-take-" + suffix
	cacheID := "ha-cache-" + suffix
	stayID := "ha-stay-" + suffix

	createThingHTTP := func(baseURL, id, proto, enc, pass string) {
		code, data := apiDoJSON(t, http.MethodPost, baseURL+"/api/v1/things", map[string]any{
			"thingId":         id,
			"password":        pass,
			"messageProtocol": proto,
			"payloadEncoding": enc,
		})
		require.Equal(t, http.StatusOK, code, "create thing %s: %s", id, string(data))
	}

	createThingHTTP(nodeA.baseURL, legID, "legacy", "json", "pw1")
	createThingHTTP(nodeA.baseURL, simID, "simple", "json", "pw1")
	createThingHTTP(nodeA.baseURL, cborID, "simple", "cbor", "pw1")
	createThingHTTP(nodeA.baseURL, takeID, "legacy", "json", "pw1")
	createThingHTTP(nodeA.baseURL, cacheID, "legacy", "json", "pw1")
	createThingHTTP(nodeA.baseURL, stayID, "legacy", "json", "pw1")

	jsonCodec, err := codec.New("json")
	require.NoError(t, err)
	cborCodec, err := codec.New("cbor")
	require.NoError(t, err)

	// Subscribe to external NATS presence subject to verify original NATS payload schema.
	var natsPresCh chan []byte
	if natsURL != "" {
		nc, err := nats.Connect(natsURL, nats.UserInfo("$biz", "public"), nats.Timeout(5*time.Second))
		require.NoError(t, err)
		t.Cleanup(nc.Close)
		natsPresCh = make(chan []byte, 16)
		sub, err := nc.Subscribe("tio."+takeID+".presence", func(m *nats.Msg) {
			natsPresCh <- bytes.Clone(m.Data)
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = sub.Unsubscribe() })
		require.NoError(t, nc.Flush())
	}

	// -------------------------------------------------------------------------
	// 1. Cross-node Shadow Downlink (HTTP on A -> MQTT device on B) - Legacy & Simple
	// -------------------------------------------------------------------------
	devLegB := mustConnectMQTT(t, nodeB.mqttPort, legID, legID, "pw1")
	legDeltaCh := mustSubscribe(t, devLegB, shadow.TopicDeltaStateOf(legID))

	devSimB := mustConnectMQTT(t, nodeB.mqttPort, simID, simID, "pw1")
	simDesiredCh := mustSubscribe(t, devSimB, protocol.TopicDown(simID, protocol.TypeShadowDesired))

	devCborB := mustConnectMQTT(t, nodeB.mqttPort, cborID, cborID, "pw1")

	require.Eventually(t, func() bool {
		return getShadowConnected(t, nodeA.baseURL, legID) &&
			getShadowConnected(t, nodeA.baseURL, simID) &&
			getShadowConnected(t, nodeA.baseURL, cborID)
	}, 10*time.Second, 100*time.Millisecond)

	code, body := apiDoJSON(t, http.MethodPut, nodeA.baseURL+"/api/v1/things/"+legID+"/shadows/default/state/desired", map[string]any{
		"clientToken": "ct-leg-1",
		"state":       map[string]any{"desired": map[string]any{"power": "on"}},
	})
	require.Equal(t, http.StatusOK, code, string(body))
	select {
	case msg := <-legDeltaCh:
		require.Contains(t, string(msg), `"power":"on"`)
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for cross-node legacy shadow delta on B")
	}

	code, body = apiDoJSON(t, http.MethodPut, nodeA.baseURL+"/api/v1/things/"+simID+"/shadows/default/state/desired", map[string]any{
		"clientToken": "ct-sim-1",
		"state":       map[string]any{"desired": map[string]any{"level": 75}},
	})
	require.Equal(t, http.StatusOK, code, string(body))
	select {
	case msg := <-simDesiredCh:
		require.Contains(t, string(msg), `"name":"level"`)
		require.Contains(t, string(msg), `"value":75`)
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for cross-node simple shadow_desired on B")
	}

	// -------------------------------------------------------------------------
	// 1b. Bidirectional downlink (HTTP on B -> MQTT device on A) verifying distinct nodeIds
	// -------------------------------------------------------------------------
	devStayA := mustConnectMQTT(t, nodeA.mqttPort, stayID, stayID, "pw1")
	stayDeltaCh := mustSubscribe(t, devStayA, shadow.TopicDeltaStateOf(stayID))
	require.Eventually(t, func() bool {
		return getShadowConnected(t, nodeB.baseURL, stayID)
	}, 10*time.Second, 100*time.Millisecond)
	code, body = apiDoJSON(t, http.MethodPut, nodeB.baseURL+"/api/v1/things/"+stayID+"/shadows/default/state/desired", map[string]any{
		"clientToken": "ct-stay-b2a",
		"state":       map[string]any{"desired": map[string]any{"dir": "b-to-a"}},
	})
	require.Equal(t, http.StatusOK, code, string(body))
	select {
	case msg := <-stayDeltaCh:
		require.Contains(t, string(msg), `"dir":"b-to-a"`)
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for cross-node B->A shadow delta on A")
	}

	// -------------------------------------------------------------------------
	// 2. Cross-node Direct Method (HTTP on A -> Device on B -> Reply to A) - Legacy, Simple JSON, Simple CBOR
	// -------------------------------------------------------------------------
	tok := devLegB.Subscribe(shadow.TopicMethodRequest(legID, "ping"), 1, func(cl paho.Client, m paho.Message) {
		var req shadow.MethodReq
		if jsonCodec.Unmarshal(m.Payload(), &req) == nil {
			b, _ := jsonCodec.Marshal(shadow.MethodResp{
				ClientToken: req.ClientToken,
				Code:        200,
				Data:        map[string]any{"pong": req.Data},
			})
			cl.Publish(shadow.TopicMethodResponse(legID, "ping"), 1, false, b)
		}
	})
	require.True(t, tok.WaitTimeout(5*time.Second))
	require.NoError(t, tok.Error())

	tok = devSimB.Subscribe(protocol.TopicDown(simID, protocol.TypeMethodReq), 1, func(cl paho.Client, m paho.Message) {
		var req protocol.MethodReq
		if jsonCodec.Unmarshal(m.Payload(), &req) == nil {
			b, _ := jsonCodec.Marshal(protocol.MethodResp{
				ID:   req.ID,
				Code: 200,
				Data: map[string]any{"unlocked": req.Data},
			})
			cl.Publish(protocol.TopicUp(simID, protocol.TypeMethodResp), 1, false, b)
		}
	})
	require.True(t, tok.WaitTimeout(5*time.Second))
	require.NoError(t, tok.Error())

	tok = devCborB.Subscribe(protocol.TopicDown(cborID, protocol.TypeMethodReq), 1, func(cl paho.Client, m paho.Message) {
		var req protocol.MethodReq
		if cborCodec.Unmarshal(m.Payload(), &req) == nil {
			b, _ := cborCodec.Marshal(protocol.MethodResp{
				ID:   req.ID,
				Code: 200,
				Data: map[string]any{"cborEcho": req.Data},
			})
			cl.Publish(protocol.TopicUp(cborID, protocol.TypeMethodResp), 1, false, b)
		}
	})
	require.True(t, tok.WaitTimeout(5*time.Second))
	require.NoError(t, tok.Error())

	// Cross-node Legacy Method via HTTP on A -> Device on B
	code, body = apiDoJSON(t, http.MethodPost, nodeA.baseURL+"/api/v1/things/"+legID+"/methods/ping", map[string]any{
		"respTimeout": 5,
		"data":        "hello-leg",
	})
	require.Equal(t, http.StatusOK, code, string(body))
	require.Contains(t, string(body), `"pong":"hello-leg"`)

	// Cross-node Simple JSON Method via HTTP on A -> Device on B
	code, body = apiDoJSON(t, http.MethodPost, nodeA.baseURL+"/api/v1/things/"+simID+"/methods/unlock", map[string]any{
		"respTimeout": 5,
		"data":        "door-1",
	})
	require.Equal(t, http.StatusOK, code, string(body))
	require.Contains(t, string(body), `"unlocked":"door-1"`)

	// Cross-node Simple CBOR Method via HTTP on A -> Device on B
	code, body = apiDoJSON(t, http.MethodPost, nodeA.baseURL+"/api/v1/things/"+cborID+"/methods/blink", map[string]any{
		"respTimeout": 5,
		"data":        "cbor-ok",
	})
	require.Equal(t, http.StatusOK, code, string(body))
	require.Contains(t, string(body), `"cborEcho":"cbor-ok"`)

	// Local Method via HTTP on B -> Device on B
	code, body = apiDoJSON(t, http.MethodPost, nodeB.baseURL+"/api/v1/things/"+legID+"/methods/ping", map[string]any{
		"respTimeout": 5,
		"data":        "local-b",
	})
	require.Equal(t, http.StatusOK, code, string(body))
	require.Contains(t, string(body), `"pong":"local-b"`)

	// -------------------------------------------------------------------------
	// 3. Cross-node Takeover (A -> B, same clientId): old closed, DB stays online, A downlink only to B
	// -------------------------------------------------------------------------
	devTakeA := mustConnectMQTT(t, nodeA.mqttPort, takeID, takeID, "pw1")
	subTakeA := mustSubscribe(t, devTakeA, shadow.TopicDeltaStateOf(takeID))
	require.Eventually(t, func() bool {
		return getShadowConnected(t, nodeB.baseURL, takeID)
	}, 5*time.Second, 100*time.Millisecond)

	devTakeB := mustConnectMQTT(t, nodeB.mqttPort, takeID, takeID, "pw1")
	subTakeB := mustSubscribe(t, devTakeB, shadow.TopicDeltaStateOf(takeID))
	require.Eventually(t, func() bool {
		return !devTakeA.IsConnectionOpen()
	}, 5*time.Second, 50*time.Millisecond)

	time.Sleep(250 * time.Millisecond)
	require.True(t, getShadowConnected(t, nodeA.baseURL, takeID), "DB must remain online after cross-node takeover")

	code, body = apiDoJSON(t, http.MethodPut, nodeA.baseURL+"/api/v1/things/"+takeID+"/shadows/default/state/desired", map[string]any{
		"clientToken": "ct-take-1",
		"state":       map[string]any{"desired": map[string]any{"mode": "auto"}},
	})
	require.Equal(t, http.StatusOK, code, string(body))
	select {
	case msg := <-subTakeB:
		require.Contains(t, string(msg), `"mode":"auto"`)
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for downlink on B after takeover")
	}
	select {
	case unexpected := <-subTakeA:
		t.Fatalf("old taken-over connection on A received downlink: %s", string(unexpected))
	case <-time.After(150 * time.Millisecond):
	}

	// -------------------------------------------------------------------------
	// 4. Cross-node Kick via HTTP DELETE /api/v1/mqttBroker/clients/{id} on A -> kicks device on B
	// -------------------------------------------------------------------------
	code, body = apiDoJSON(t, http.MethodDelete, nodeA.baseURL+"/api/v1/mqttBroker/clients/"+legID, nil)
	require.Equal(t, http.StatusOK, code, string(body))
	require.Eventually(t, func() bool {
		return !devLegB.IsConnectionOpen()
	}, 5*time.Second, 50*time.Millisecond)
	require.Eventually(t, func() bool {
		return !getShadowConnected(t, nodeA.baseURL, legID)
	}, 5*time.Second, 100*time.Millisecond)

	// Local embed stats endpoints remain node-local on both A and B.
	code, body = apiDoJSON(t, http.MethodGet, nodeA.baseURL+"/api/v1/mqttBroker/embed/stats", nil)
	require.Equal(t, http.StatusOK, code, string(body))
	code, body = apiDoJSON(t, http.MethodGet, nodeB.baseURL+"/api/v1/mqttBroker/embed/stats", nil)
	require.Equal(t, http.StatusOK, code, string(body))

	// -------------------------------------------------------------------------
	// 5. Cross-node Retained Sync & Delete (presence retained + custom retained)
	// -------------------------------------------------------------------------
	bizA := mustConnectMQTT(t, nodeA.mqttPort, "$biz-ha-a-"+suffix, "$biz", "public")
	// Retained presence snapshot of devTakeB (connected on B) must be readable from A
	// and preserve exact external MQTT presence JSON schema (no internal fields).
	presSnapCh := mustSubscribe(t, bizA, connector.TopicPresence(takeID))
	select {
	case msg := <-presSnapCh:
		assertExternalPresenceJSONSchema(t, msg, takeID, "connected")
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for synced retained presence on A")
	}

	if natsPresCh != nil {
		select {
		case msg := <-natsPresCh:
			assertExternalPresenceJSONSchema(t, msg, takeID, "connected")
		case <-time.After(5 * time.Second):
			t.Fatal("timeout waiting for external NATS presence event")
		}
	}

	// Extra 3-node checks when a 3rd node (C) is present: C->B downlink,
	// B->C takeover, A->C downlink, and B->C kick.
	if nodeC != nil {
		// HTTP on C -> device on B (simple downlink)
		code, body = apiDoJSON(t, http.MethodPut, nodeC.baseURL+"/api/v1/things/"+simID+"/shadows/default/state/desired", map[string]any{
			"clientToken": "ct-sim-c2b",
			"state":       map[string]any{"desired": map[string]any{"level": 91}},
		})
		require.Equal(t, http.StatusOK, code, string(body))
		select {
		case msg := <-simDesiredCh:
			require.Contains(t, string(msg), `"value":91`)
		case <-time.After(5 * time.Second):
			t.Fatal("timeout waiting for C->B downlink on B")
		}

		// Takeover B -> C on takeID, then HTTP on A -> device on C
		devTakeC := mustConnectMQTT(t, nodeC.mqttPort, takeID, takeID, "pw1")
		subTakeC := mustSubscribe(t, devTakeC, shadow.TopicDeltaStateOf(takeID))
		require.Eventually(t, func() bool {
			return !devTakeB.IsConnectionOpen()
		}, 5*time.Second, 50*time.Millisecond)
		code, body = apiDoJSON(t, http.MethodPut, nodeA.baseURL+"/api/v1/things/"+takeID+"/shadows/default/state/desired", map[string]any{
			"clientToken": "ct-take-c",
			"state":       map[string]any{"desired": map[string]any{"mode": "node-c"}},
		})
		require.Equal(t, http.StatusOK, code, string(body))
		select {
		case msg := <-subTakeC:
			require.Contains(t, string(msg), `"mode":"node-c"`)
		case <-time.After(5 * time.Second):
			t.Fatal("timeout waiting for A->C downlink after B->C takeover")
		}
		// HTTP on B kicks takeID on C
		code, body = apiDoJSON(t, http.MethodDelete, nodeB.baseURL+"/api/v1/mqttBroker/clients/"+takeID, nil)
		require.Equal(t, http.StatusOK, code, string(body))
		require.Eventually(t, func() bool {
			return !devTakeC.IsConnectionOpen()
		}, 5*time.Second, 50*time.Millisecond)
		// Reconnect devTakeB on B so step 7 (SIGTERM B) keeps verifying B's device offline persistence.
		devTakeB = mustConnectMQTT(t, nodeB.mqttPort, takeID, takeID, "pw1")
		require.Eventually(t, func() bool {
			return getShadowConnected(t, nodeC.baseURL, takeID)
		}, 5*time.Second, 100*time.Millisecond)
	}

	customRetTopic := "tio/" + simID + "/custom/banner"
	ptok := bizA.Publish(customRetTopic, 1, true, "banner-v1")
	require.True(t, ptok.WaitTimeout(5*time.Second))
	require.NoError(t, ptok.Error())
	time.Sleep(150 * time.Millisecond)

	bizB := mustConnectMQTT(t, nodeB.mqttPort, "$biz-ha-b-"+suffix, "$biz", "public")
	retChB := mustSubscribe(t, bizB, customRetTopic)
	select {
	case msg := <-retChB:
		require.Equal(t, "banner-v1", string(msg))
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for synced custom retained on B")
	}

	// Delete retained message on A -> removed on B.
	dtok := bizA.Publish(customRetTopic, 1, true, []byte{})
	require.True(t, dtok.WaitTimeout(5*time.Second))
	require.NoError(t, dtok.Error())
	time.Sleep(200 * time.Millisecond)

	bizB2 := mustConnectMQTT(t, nodeB.mqttPort, "$biz-ha-b2-"+suffix, "$biz", "public")
	retChB2 := mustSubscribe(t, bizB2, customRetTopic)
	select {
	case unexpected := <-retChB2:
		t.Fatalf("deleted retained message still delivered on B: %s", string(unexpected))
	case <-time.After(250 * time.Millisecond):
	}

	// -------------------------------------------------------------------------
	// 6. Cross-node Cache Invalidation (Thing disable on B immediately invalidates A's 30s cache)
	// -------------------------------------------------------------------------
	devCacheA := mustConnectMQTT(t, nodeA.mqttPort, cacheID, cacheID, "pw1")
	require.Eventually(t, func() bool {
		return getShadowConnected(t, nodeA.baseURL, cacheID)
	}, 5*time.Second, 100*time.Millisecond)
	devCacheA.Disconnect(50)
	require.Eventually(t, func() bool {
		return !getShadowConnected(t, nodeA.baseURL, cacheID)
	}, 5*time.Second, 100*time.Millisecond)

	// Disable cacheID via HTTP PATCH on Node B.
	code, body = apiDoJSON(t, http.MethodPatch, nodeB.baseURL+"/api/v1/things/"+cacheID, map[string]any{
		"enabled": false,
	})
	require.Equal(t, http.StatusOK, code, string(body))

	// Immediately attempt MQTT connect to Node A (well before 30s thingCache TTL) -> must be rejected!
	require.Eventually(t, func() bool {
		cl, err := connectMQTTClient(t, nodeA.mqttPort, cacheID, cacheID, "pw1")
		if err != nil {
			return true
		}
		cl.Disconnect(50)
		return false
	}, 5*time.Second, 100*time.Millisecond, "Node A did not invalidate thing cache after Node B disabled thing")

	// Re-enable on Node B -> Node A immediately allows reconnect!
	code, body = apiDoJSON(t, http.MethodPatch, nodeB.baseURL+"/api/v1/things/"+cacheID, map[string]any{
		"enabled": true,
	})
	require.Equal(t, http.StatusOK, code, string(body))
	require.Eventually(t, func() bool {
		cl, err := connectMQTTClient(t, nodeA.mqttPort, cacheID, cacheID, "pw1")
		if err != nil {
			return false
		}
		cl.Disconnect(50)
		return true
	}, 5*time.Second, 100*time.Millisecond, "Node A did not invalidate thing cache after Node B re-enabled thing")

	// -------------------------------------------------------------------------
	// 7. Graceful Shutdown Persistence: SIGTERM Node B persists B's devices offline, A's stay online
	// -------------------------------------------------------------------------
	require.True(t, devStayA.IsConnectionOpen())

	nodeB.stop(t)

	require.Eventually(t, func() bool {
		return !getShadowConnected(t, nodeA.baseURL, takeID) &&
			!getShadowConnected(t, nodeA.baseURL, simID) &&
			getShadowConnected(t, nodeA.baseURL, stayID)
	}, 10*time.Second, 100*time.Millisecond, "graceful shutdown of B must mark B's devices offline without affecting A's devices")
}

type embeddedNodeSpec struct {
	nodeID      string
	apiPort     int
	mqttPort    int
	natsPort    int
	clusterPort int
	storeDir    string
}

func buildEmbeddedClusterSpecs(t *testing.T, n int) ([]embeddedNodeSpec, []string) {
	t.Helper()
	specs := make([]embeddedNodeSpec, n)
	routeURLs := make([]string, n)
	for i := range n {
		specs[i] = embeddedNodeSpec{
			nodeID:      fmt.Sprintf("tio-emb-%d", i+1),
			apiPort:     haFreePort(t),
			mqttPort:    haFreePort(t),
			natsPort:    haFreePort(t),
			clusterPort: haFreePort(t),
			storeDir:    t.TempDir(),
		}
		routeURLs[i] = fmt.Sprintf("nats://127.0.0.1:%d", specs[i].clusterPort)
	}
	return specs, routeURLs
}

func renderEmbeddedTioYAML(spec embeddedNodeSpec, allRoutes []string, dbYAML string, replicas int, initTimeout string) string {
	var peerRoutes strings.Builder
	for _, r := range allRoutes {
		if r == fmt.Sprintf("nats://127.0.0.1:%d", spec.clusterPort) {
			continue
		}
		fmt.Fprintf(&peerRoutes, "      - %q\n", r)
	}
	initLine := ""
	if initTimeout != "" {
		initLine = fmt.Sprintf("    initTimeout: %s\n", initTimeout)
	}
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
  presenceReplicas: %d
  kickTimeout: 3s
  methodRespTTL: 60s
  broadcastDownlink: true

nats:
  enabled: true
  mode: embedded
  jetStream:
    enabled: true
    storeDir: %q
    replicas: %d
    maxMsgs: 100000
    maxBytes: 67108864
%s  server:
    serverName: %s
    clusterName: tio-emb-ha
    port: %d
    clusterPort: %d
    routes:
%s    clusterUser: $tio-route
    clusterPassword: public
  appClient:
    user: $tio-app
    password: public
  systemClient:
    user: $tio-sys
    password: public

log:
  level: info
`, spec.apiPort, dbYAML, spec.mqttPort, spec.nodeID, replicas, spec.storeDir, replicas, initLine,
		spec.nodeID, spec.natsPort, spec.clusterPort, peerRoutes.String())
}

func verifyEmbeddedClusterStreams(t *testing.T, natsURL string, wantReplicas int) {
	t.Helper()
	nc, err := nats.Connect(natsURL, nats.UserInfo("$tio-app", "public"), nats.Timeout(5*time.Second))
	require.NoError(t, err)
	defer nc.Close()

	js, err := nc.JetStream()
	require.NoError(t, err)

	wantStreams := []string{
		"TIO_MQTT",
		"KV_" + cluster.BucketPresence,
		"KV_" + cluster.BucketRetained,
		cluster.StreamPresenceSeq,
	}
	for _, name := range wantStreams {
		info, err := js.StreamInfo(name)
		require.NoError(t, err, "stream %s must exist", name)
		require.Equal(t, wantReplicas, info.Config.Replicas, "stream %s replicas", name)
		require.NotNil(t, info.Cluster, "stream %s must have cluster info", name)
		require.NotEmpty(t, info.Cluster.Leader, "stream %s must have an elected leader", name)
	}
}

func TestHAPhase2_ThreeNodeEmbeddedNATSCluster(t *testing.T) {
	if os.Getenv("TIO_TEST_MYSQL_HOST") == "" {
		t.Skip("embedded multi-node NATS routes require MySQL (set TIO_TEST_MYSQL_HOST/PORT/USER/PASSWORD/DB)")
	}
	binPath := buildTioBinary(t)

	t.Run("parallel_cold_start_and_full_stack", func(t *testing.T) {
		sharedDir := t.TempDir()
		dbYAML, dbDesc := buildDBConfigYAML(t, sharedDir)
		t.Logf("Running 3-node embedded NATS (R=3) cold-start + full-stack test with shared DB=%s", dbDesc)

		specs, routeURLs := buildEmbeddedClusterSpecs(t, 3)

		// Launch all 3 tio processes in parallel with empty JetStream storeDirs.
		procs := make([]*haNodeProc, 3)
		for i, sp := range specs {
			cfgYAML := renderEmbeddedTioYAML(sp, routeURLs, dbYAML, 3, "")
			procs[i] = startTioProcFromYAML(t, binPath, sp.nodeID, cfgYAML, sp.apiPort, sp.mqttPort)
		}
		for _, p := range procs {
			waitTioProcReady(t, p, 30*time.Second)
		}

		embeddedNatsURL := fmt.Sprintf("nats://127.0.0.1:%d,nats://127.0.0.1:%d,nats://127.0.0.1:%d",
			specs[0].natsPort, specs[1].natsPort, specs[2].natsPort)
		verifyEmbeddedClusterStreams(t, embeddedNatsURL, 3)

		runHAFullStackChecks(t, procs, embeddedNatsURL)
	})

	t.Run("delayed_third_node_join", func(t *testing.T) {
		sharedDir := t.TempDir()
		dbYAML, _ := buildDBConfigYAML(t, sharedDir)
		specs, routeURLs := buildEmbeddedClusterSpecs(t, 3)

		// Start nodes 1 and 2 first; keep node 3 down for 2.5s.
		p1 := startTioProcFromYAML(t, binPath, specs[0].nodeID, renderEmbeddedTioYAML(specs[0], routeURLs, dbYAML, 3, ""), specs[0].apiPort, specs[0].mqttPort)
		p2 := startTioProcFromYAML(t, binPath, specs[1].nodeID, renderEmbeddedTioYAML(specs[1], routeURLs, dbYAML, 3, ""), specs[1].apiPort, specs[1].mqttPort)

		time.Sleep(2500 * time.Millisecond)
		select {
		case <-p1.exited:
			t.Fatalf("node 1 exited prematurely while waiting for 3rd node: %v\nlogs:\n%s", p1.exitErr, p1.logBuf.String())
		case <-p2.exited:
			t.Fatalf("node 2 exited prematurely while waiting for 3rd node: %v\nlogs:\n%s", p2.exitErr, p2.logBuf.String())
		default:
		}

		// Now bring up the 3rd node.
		p3 := startTioProcFromYAML(t, binPath, specs[2].nodeID, renderEmbeddedTioYAML(specs[2], routeURLs, dbYAML, 3, ""), specs[2].apiPort, specs[2].mqttPort)
		waitTioProcReady(t, p1, 30*time.Second)
		waitTioProcReady(t, p2, 30*time.Second)
		waitTioProcReady(t, p3, 30*time.Second)

		embeddedNatsURL := fmt.Sprintf("nats://127.0.0.1:%d,nats://127.0.0.1:%d,nats://127.0.0.1:%d",
			specs[0].natsPort, specs[1].natsPort, specs[2].natsPort)
		verifyEmbeddedClusterStreams(t, embeddedNatsURL, 3)

		// Verify end-to-end cross-node downlink (node 3 HTTP -> device connected to node 1).
		id := fmt.Sprintf("emb-delay-%d", time.Now().UnixNano()%1_000_000)
		code, data := apiDoJSON(t, http.MethodPost, p1.baseURL+"/api/v1/things", map[string]any{
			"thingId":         id,
			"password":        "pw1",
			"messageProtocol": "legacy",
			"payloadEncoding": "json",
		})
		require.Equal(t, http.StatusOK, code, string(data))

		dev1 := mustConnectMQTT(t, p1.mqttPort, id, id, "pw1")
		deltaCh := mustSubscribe(t, dev1, shadow.TopicDeltaStateOf(id))
		require.Eventually(t, func() bool {
			return getShadowConnected(t, p3.baseURL, id)
		}, 10*time.Second, 100*time.Millisecond)

		code, body := apiDoJSON(t, http.MethodPut, p3.baseURL+"/api/v1/things/"+id+"/shadows/default/state/desired", map[string]any{
			"clientToken": "ct-delay-1",
			"state":       map[string]any{"desired": map[string]any{"joined": true}},
		})
		require.Equal(t, http.StatusOK, code, string(body))
		select {
		case msg := <-deltaCh:
			require.Contains(t, string(msg), `"joined":true`)
		case <-time.After(5 * time.Second):
			t.Fatal("timeout waiting for downlink from delayed node 3 to node 1")
		}
	})

	t.Run("missing_third_node_bounded_timeout_and_diagnostics", func(t *testing.T) {
		sharedDir := t.TempDir()
		dbYAML, _ := buildDBConfigYAML(t, sharedDir)
		specs, routeURLs := buildEmbeddedClusterSpecs(t, 3)

		// Start only 2 of 3 nodes with R=3 and a short bounded initTimeout (4s).
		start := time.Now()
		p1 := startTioProcFromYAML(t, binPath, specs[0].nodeID, renderEmbeddedTioYAML(specs[0], routeURLs, dbYAML, 3, "4s"), specs[0].apiPort, specs[0].mqttPort)
		p2 := startTioProcFromYAML(t, binPath, specs[1].nodeID, renderEmbeddedTioYAML(specs[1], routeURLs, dbYAML, 3, "4s"), specs[1].apiPort, specs[1].mqttPort)

		for _, p := range []*haNodeProc{p1, p2} {
			select {
			case <-p.exited:
				require.Error(t, p.exitErr, "node %s must fail when R=3 quorum/replicas cannot be satisfied", p.nodeID)
				logs := p.logBuf.String()
				require.Contains(t, logs, "TIO_MQTT", "diagnostic log should identify failing stream: %s", logs)
				require.Contains(t, logs, "replicas=3", "diagnostic log should report desired replicas: %s", logs)
				require.Contains(t, logs, "routes=", "diagnostic log should report cluster route count: %s", logs)
			case <-time.After(15 * time.Second):
				t.Fatalf("node %s hung instead of failing within bounded timeout\nlogs:\n%s", p.nodeID, p.logBuf.String())
			}
		}
		require.Less(t, time.Since(start), 12*time.Second, "bounded startup timeout should not hang")
	})
}
