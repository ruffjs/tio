package nats

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nkeys"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"ruff.io/tio/broker"
	"ruff.io/tio/config"
	"ruff.io/tio/connector"
)

type standaloneNatsCluster struct {
	servers    []*server.Server
	clientURLs []string
	mqttURLs   []string
	issuerSeed string
}

func reserveTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	return port
}

func startStandaloneNatsCluster(t *testing.T, nodeCount int) *standaloneNatsCluster {
	t.Helper()
	issuerKP, err := nkeys.CreateAccount()
	require.NoError(t, err)
	issuerSeed, err := issuerKP.Seed()
	require.NoError(t, err)
	issuerPub, err := issuerKP.PublicKey()
	require.NoError(t, err)

	clientPorts := make([]int, nodeCount)
	clusterPorts := make([]int, nodeCount)
	mqttPorts := make([]int, nodeCount)
	for i := range nodeCount {
		clientPorts[i] = reserveTCPPort(t)
		clusterPorts[i] = reserveTCPPort(t)
		mqttPorts[i] = reserveTCPPort(t)
	}

	cluster := &standaloneNatsCluster{
		issuerSeed: string(issuerSeed),
	}

	for i := range nodeCount {
		var routeLines []string
		for j := range nodeCount {
			if j == i {
				continue
			}
			routeLines = append(routeLines, fmt.Sprintf("    nats://127.0.0.1:%d", clusterPorts[j]))
		}
		conf := fmt.Sprintf(`
server_name: "ext-nats-%d"
host: "127.0.0.1"
port: %d

jetstream {
  store_dir: %q
  max_mem_store: 128MB
  max_file_store: 256MB
}

cluster {
  name: "ext-tio-cluster"
  host: "127.0.0.1"
  port: %d
  advertise: "127.0.0.1:%d"
  routes: [
%s
  ]
}

mqtt {
  host: "127.0.0.1"
  port: %d
  stream_replicas: %d
}

accounts {
  TIO_APP {
    jetstream: enabled
    users: [
      {
        user: "$tio-app"
        password: "app-password"
        permissions {
          publish: ["$iothub.>", "$tio.>", "$JS.API.>", "$JS.FC.>", "$KV.>", "_INBOX.>", "tio.>"]
          subscribe: ["$iothub.>", "$tio.>", "$JS.API.>", "_INBOX.>", "$KV.>", "tio.>"]
        }
      }
      {
        user: "$tio-mqtt-publisher"
        password: "pub-password"
        permissions {
          publish: ["$iothub.>", "tio.>"]
          subscribe: { deny: ">" }
        }
      }
    ]
  }
  TIO_SYS {
    users: [
      {
        user: "$tio-sys"
        password: "sys-password"
        permissions {
          publish: ["$SYS.>", "$tio.>", "$iothub.>", "_INBOX.>"]
          subscribe: ["$SYS.>", "$tio.>", "_INBOX.>"]
        }
      }
    ]
  }
  TIO_AUTH {
    users: [
      {
        user: "$tio-auth"
        password: "auth-password"
        permissions {
          publish: ["$SYS._INBOX.>"]
          subscribe: ["$SYS.REQ.USER.AUTH"]
        }
      }
    ]
  }
}

system_account: TIO_SYS

authorization {
  timeout: 2s
  auth_callout {
    issuer: %q
    account: TIO_AUTH
    auth_users: ["$tio-auth", "$tio-app", "$tio-sys", "$tio-mqtt-publisher"]
    allowed_accounts: ["TIO_APP"]
  }
}
`, i, clientPorts[i], t.TempDir(), clusterPorts[i], clusterPorts[i], strings.Join(routeLines, "\n"), mqttPorts[i], nodeCount, issuerPub)

		confPath := filepath.Join(t.TempDir(), fmt.Sprintf("nats-%d.conf", i))
		require.NoError(t, os.WriteFile(confPath, []byte(conf), 0600))
		opts, err := server.ProcessConfigFile(confPath)
		require.NoError(t, err)

		s, err := server.NewServer(opts)
		require.NoError(t, err)
		s.Start()
		require.True(t, s.ReadyForConnections(10*time.Second))

		cluster.servers = append(cluster.servers, s)
		cluster.clientURLs = append(cluster.clientURLs, fmt.Sprintf("nats://127.0.0.1:%d", clientPorts[i]))
		cluster.mqttURLs = append(cluster.mqttURLs, fmt.Sprintf("tcp://127.0.0.1:%d", mqttPorts[i]))
	}

	t.Cleanup(func() {
		for _, s := range cluster.servers {
			s.Shutdown()
		}
		for _, s := range cluster.servers {
			s.WaitForShutdown()
		}
	})

	require.Eventually(t, func() bool {
		for _, s := range cluster.servers {
			if countConnectedRoutePeers(s) != nodeCount-1 || !jetStreamClusterReady(s) {
				return false
			}
		}
		return true
	}, 20*time.Second, 100*time.Millisecond)

	return cluster
}

func newExternalTestConnector(t *testing.T, cl *standaloneNatsCluster, instanceID string, authFn connector.AuthzFn) *Connector {
	t.Helper()
	cfg := config.NatsConfig{
		Mode: config.NatsModeExternal,
		External: config.NatsExternalConfig{
			URLs:                         cl.clientURLs,
			MqttURL:                      cl.mqttURLs[0],
			AuthIssuerSeed:               cl.issuerSeed,
			PresenceReplicas:             len(cl.servers),
			JetStreamDefaultMaxConsumers: 80000,
			InstanceID:                   instanceID,
		},
		AppClient:     config.NatsClientConfig{User: "$tio-app", Password: "app-password"},
		SystemClient:  config.NatsClientConfig{User: "$tio-sys", Password: "sys-password"},
		AuthClient:    config.NatsClientConfig{User: "$tio-auth", Password: "auth-password"},
		MqttPublisher: config.NatsClientConfig{User: "$tio-mqtt-publisher", Password: "pub-password"},
		SuperUsers:    []config.UserPassword{{Name: "$biz", Password: "biz-password"}},
	}
	c, err := NewConnector(cfg, testDeviceCodec(t), "dual")
	require.NoError(t, err)
	require.NoError(t, c.ConfigureAuth(authFn, nil))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	require.NoError(t, c.Start(ctx))
	return c
}

func deviceAuthFn(valid map[string]string, superUsers map[string]string) connector.AuthzFn {
	return func(ctx connector.AuthContext) (connector.AuthResult, bool) {
		if pw, ok := superUsers[ctx.Username]; ok && pw == ctx.Password {
			return connector.AuthResult{Principal: ctx.Username, AuthMethod: "superuser-password"}, true
		}
		if pw, ok := valid[ctx.Username]; ok && pw == ctx.Password {
			return connector.AuthResult{Principal: ctx.Username, AuthMethod: "password"}, true
		}
		return connector.AuthResult{}, false
	}
}

func connectExtMQTT(t *testing.T, brokerURL, clientID, user, pass string, onLost func(error)) mqtt.Client {
	t.Helper()
	opts := mqtt.NewClientOptions().
		AddBroker(brokerURL).
		SetClientID(clientID).
		SetUsername(user).
		SetPassword(pass).
		SetCleanSession(true).
		SetProtocolVersion(4).
		SetConnectTimeout(5 * time.Second).
		SetAutoReconnect(false)
	if onLost != nil {
		opts.SetConnectionLostHandler(func(_ mqtt.Client, err error) { onLost(err) })
	}
	client := mqtt.NewClient(opts)
	tok := client.Connect()
	require.True(t, tok.WaitTimeout(6*time.Second), "connect timeout for %s", clientID)
	require.NoError(t, tok.Error())
	t.Cleanup(func() {
		if client.IsConnected() {
			client.Disconnect(100)
		}
	})
	return client
}

func TestExternalNatsAuthCalloutRestartPresenceKickAndMonitor(t *testing.T) {
	cl := startStandaloneNatsCluster(t, 3)
	authFn := deviceAuthFn(
		map[string]string{
			"dev-1": "pw-1",
			"dev-2": "pw-2",
			"dev-3": "pw-3",
		},
		map[string]string{"$biz": "biz-password"},
	)

	c1 := newExternalTestConnector(t, cl, "tio-stateless-1", authFn)
	var presenceEvents sync.Map
	c1.OnLocalPresence(func(ci connector.ClientInfo) {
		presenceEvents.Store(ci.Username, ci)
	})

	// 1. Invalid password must be rejected via Auth Callout.
	badClient := mqtt.NewClient(mqtt.NewClientOptions().
		AddBroker(cl.mqttURLs[0]).
		SetClientID("bad-dev").
		SetUsername("dev-1").
		SetPassword("wrong").
		SetProtocolVersion(4).
		SetConnectTimeout(4 * time.Second))
	tok := badClient.Connect()
	require.True(t, tok.WaitTimeout(5*time.Second))
	require.Error(t, tok.Error())

	// 2. Connect 3 devices across the 3 different standalone NATS nodes.
	var dev1Lost atomic.Int32
	d1 := connectExtMQTT(t, cl.mqttURLs[0], "dev-1", "dev-1", "pw-1", func(error) { dev1Lost.Add(1) })
	d2 := connectExtMQTT(t, cl.mqttURLs[1], "dev-2", "dev-2", "pw-2", nil)
	d3 := connectExtMQTT(t, cl.mqttURLs[2], "dev-3", "dev-3", "pw-3", nil)

	// Subscribe dev-2 with QoS 0 so Monitor subscription detail can verify it.
	subTok := d2.Subscribe("tio/dev-2/down/+", 0, nil)
	require.True(t, subTok.WaitTimeout(5*time.Second))
	require.NoError(t, subTok.Error())

	// 3. Superuser ($biz) can connect via Auth Callout and subscribe to ">".
	bizConn, err := nats.Connect(strings.Join(cl.clientURLs, ","), nats.UserInfo("$biz", "biz-password"))
	require.NoError(t, err)
	t.Cleanup(bizConn.Close)
	bizSub, err := bizConn.SubscribeSync("tio.*.event")
	require.NoError(t, err)
	require.NoError(t, bizConn.FlushTimeout(2*time.Second))

	// 4. Device ACL: dev-1 can publish its own event; publishing other device's topic is denied silently/not delivered.
	pubTok := d1.Publish("tio/dev-1/event", 1, false, []byte(`{"id":"e1"}`))
	require.True(t, pubTok.WaitTimeout(5*time.Second))
	require.NoError(t, pubTok.Error())
	msg, err := bizSub.NextMsg(3 * time.Second)
	require.NoError(t, err)
	require.Equal(t, "tio.dev-1.event", msg.Subject)

	_ = d1.Publish("tio/dev-2/event", 0, false, []byte(`{"id":"spoof"}`))
	_, err = bizSub.NextMsg(250 * time.Millisecond)
	require.ErrorIs(t, err, nats.ErrTimeout)

	// 5. Presence tracking across standalone cluster.
	require.Eventually(t, func() bool {
		ok1, _ := c1.IsConnected("dev-1")
		ok2, _ := c1.IsConnected("dev-2")
		ok3, _ := c1.IsConnected("dev-3")
		return ok1 && ok2 && ok3
	}, 5*time.Second, 100*time.Millisecond)
	ci, err := c1.ClientInfo("dev-1")
	require.NoError(t, err)
	require.True(t, ci.Connected)
	require.NotEmpty(t, ci.RemoteAddr)

	// 6. Cluster-wide Broker Monitor reads all 3 standalone NATS nodes.
	mon := broker.New(c1.MonitorServer(), c1.JetStream(), broker.Options{
		ClusterVarz:  c1,
		ClusterConnz: c1,
		External:     true,
	})
	mon.Start(t.Context())
	ov := mon.Overview("")
	require.Equal(t, broker.ModeExternalCluster, ov.Mode)
	require.Equal(t, "cluster", ov.Scope)
	require.NotNil(t, ov.Cluster)
	require.Equal(t, 3, ov.Cluster.NodeCount)
	require.GreaterOrEqual(t, ov.Cluster.Connections, 3)
	for _, n := range ov.Cluster.Nodes {
		require.False(t, n.Local)
		require.Greater(t, n.Mem, int64(0))
		require.NotEmpty(t, n.Uptime)
	}

	page, err := mon.Connections(broker.ConnQuery{ClientID: "dev-2", Page: 1, PageSize: 10})
	require.NoError(t, err)
	require.Equal(t, 1, page.Total)
	require.Equal(t, "dev-2", page.Items[0].ClientID)
	require.NotEmpty(t, page.Items[0].Node)

	ownerNode := page.Items[0].Node
	ownerCID := page.Items[0].CID

	nodeOv := mon.Overview(ownerNode)
	require.Equal(t, ownerNode, nodeOv.SelectedNode)
	require.Equal(t, "node", nodeOv.Scope)

	mqttPage, err := mon.Connections(broker.ConnQuery{Type: "mqtt", Page: 1, PageSize: 20})
	require.NoError(t, err)
	require.GreaterOrEqual(t, mqttPage.Total, 3)
	mqttIDs := make([]string, 0, len(mqttPage.Items))
	for _, item := range mqttPage.Items {
		require.Equal(t, "mqtt", item.Type)
		require.NotEmpty(t, item.Node)
		mqttIDs = append(mqttIDs, item.ClientID)
	}
	require.Contains(t, mqttIDs, "dev-1")
	require.Contains(t, mqttIDs, "dev-2")
	require.Contains(t, mqttIDs, "dev-3")

	nodePage, err := mon.Connections(broker.ConnQuery{Node: ownerNode, Page: 1, PageSize: 20})
	require.NoError(t, err)
	require.GreaterOrEqual(t, nodePage.Total, 1)
	for _, item := range nodePage.Items {
		require.Equal(t, ownerNode, item.Node)
	}

	detail, err := mon.Connection(ownerCID, ownerNode)
	require.NoError(t, err)
	require.Equal(t, "dev-2", detail.ClientID)
	require.Equal(t, ownerNode, detail.Node)
	require.NotEmpty(t, detail.Subscriptions)
	require.NotEmpty(t, detail.SubscriptionQoS, "MQTT QoS should be resolved from $MQTT_sess")
	for _, q := range detail.SubscriptionQoS {
		require.Equal(t, 0, q)
	}

	// Querying another node for dev-2's CID must not return dev-2.
	for _, n := range ov.Cluster.Nodes {
		if n.Node == ownerNode {
			continue
		}
		other, otherErr := mon.Connection(ownerCID, n.Node)
		if otherErr == nil {
			require.NotEqual(t, "dev-2", other.ClientID)
			require.Equal(t, n.Node, other.Node)
		} else {
			require.ErrorIs(t, otherErr, broker.ErrConnectionNotFound)
		}
		break
	}

	// 7. Stateless tio full restart: device MUST stay connected (zero disconnect)!
	require.NoError(t, c1.Shutdown())
	c2 := newExternalTestConnector(t, cl, "tio-stateless-2", authFn)
	t.Cleanup(func() { _ = c2.Shutdown() })

	require.Zero(t, dev1Lost.Load(), "MQTT device must NOT disconnect during stateless tio restart")
	require.True(t, d1.IsConnected())
	require.True(t, d2.IsConnected())
	require.True(t, d3.IsConnected())

	pubTok2 := d1.Publish("tio/dev-1/event", 1, false, []byte(`{"id":"e2-after-restart"}`))
	require.True(t, pubTok2.WaitTimeout(5*time.Second))
	require.NoError(t, pubTok2.Error())
	msg2, err := bizSub.NextMsg(3 * time.Second)
	require.NoError(t, err)
	require.Equal(t, `{"id":"e2-after-restart"}`, string(msg2.Data))

	// 8. Reconcile heals a missed-online presence record while device stays connected.
	require.NoError(t, c2.kv.Purge(presenceKeyPrefix+"dev-2"))
	ok2, err := c2.IsConnected("dev-2")
	require.NoError(t, err)
	require.False(t, ok2)
	c2.reconcileExternal()
	require.Eventually(t, func() bool {
		ok, err := c2.IsConnected("dev-2")
		return err == nil && ok
	}, 3*time.Second, 50*time.Millisecond)

	// 9. Remote kick via $SYS.REQ.SERVER.<id>.KICK.
	require.NoError(t, c2.Close("dev-1"))
	require.Eventually(t, func() bool {
		return dev1Lost.Load() >= 1 && !d1.IsConnected()
	}, 5*time.Second, 50*time.Millisecond)
	require.Eventually(t, func() bool {
		ok, err := c2.IsConnected("dev-1")
		return err == nil && !ok
	}, 5*time.Second, 100*time.Millisecond)

	// 10. Paginated sysFetchServerConnz fetches every connection across small pages.
	varzList, err := sysPingVarz(t.Context(), c2.sysConn)
	require.NoError(t, err)
	totalFetched := 0
	for _, v := range varzList {
		sc := sysFetchServerConnz(t.Context(), c2.sysConn, v.ID, v.Name, &server.ConnzOptions{Account: AppAccountName, Username: true}, 1)
		require.True(t, sc.Complete)
		totalFetched += len(sc.Conns)
	}
	require.GreaterOrEqual(t, totalFetched, 2)

	// 11. Reconcile KV lease allows only one instance until expiry.
	require.True(t, c2.tryAcquireExternalReconcileLease(c2.kv, 200*time.Millisecond))
	other := &Connector{instanceID: "tio-stateless-other"}
	require.False(t, other.tryAcquireExternalReconcileLease(c2.kv, 200*time.Millisecond))
	time.Sleep(250 * time.Millisecond)
	require.True(t, other.tryAcquireExternalReconcileLease(c2.kv, 200*time.Millisecond))

	// 12. Auth Callout Prometheus metrics recorded allow & deny.
	mfs, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	var allowCnt, denyCnt float64
	for _, mf := range mfs {
		if mf.GetName() != "tio_auth_callout_requests_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "result" && lp.GetValue() == "allow" {
					allowCnt += m.GetCounter().GetValue()
				}
				if lp.GetName() == "result" && lp.GetValue() == "deny" {
					denyCnt += m.GetCounter().GetValue()
				}
			}
		}
	}
	require.GreaterOrEqual(t, allowCnt, float64(3))
	require.GreaterOrEqual(t, denyCnt, float64(1))

	// 13. Remove actively connected dev-3: purges KV key and history/tombstone,
	// and delayed async $SYS disconnect must not resurrect it.
	require.True(t, d3.IsConnected())
	require.NoError(t, c2.Remove("dev-3"))
	require.Eventually(t, func() bool {
		return !d3.IsConnected()
	}, 5*time.Second, 50*time.Millisecond)
	time.Sleep(300 * time.Millisecond)

	_, err = c2.kv.Get(presenceKeyPrefix + "dev-3")
	require.ErrorIs(t, err, nats.ErrKeyNotFound)
	_, err = c2.js.GetLastMsg("KV_"+presenceKVBucket, "$KV."+presenceKVBucket+"."+presenceKeyPrefix+"dev-3")
	require.ErrorIs(t, err, nats.ErrMsgNotFound)
}

func TestExtractPEMCertCNRequiresVerifiedChain(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "spoofed-device"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	certPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))

	require.Empty(t, extractPEMCertCN(&jwt.ClientTLS{Certs: []string{certPEM}}))
	require.Equal(t, "spoofed-device", extractPEMCertCN(&jwt.ClientTLS{
		Certs:          jwt.StringList{certPEM},
		VerifiedChains: []jwt.StringList{{certPEM}},
	}))
}
