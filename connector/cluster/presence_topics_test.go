package cluster_test

import (
	"bytes"
	"context"
	"testing"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"

	"ruff.io/tio/auth"
	natsbridge "ruff.io/tio/bridge/nats"
	"ruff.io/tio/config"
	"ruff.io/tio/connector"
	"ruff.io/tio/connector/cluster"
	"ruff.io/tio/connector/mqtt/embed"
	"ruff.io/tio/pkg/codec"
	"ruff.io/tio/shadow"
)

type staticBindingGetter struct {
	bound map[string][]string
}

func (g staticBindingGetter) IsBoundGateway(_ context.Context, thingId, gatewayThingId string) (bool, error) {
	for _, id := range g.bound[gatewayThingId] {
		if id == thingId {
			return true, nil
		}
	}
	return false, nil
}

func (g staticBindingGetter) GetBoundThingIds(_ context.Context, gatewayThingId string) ([]string, error) {
	return g.bound[gatewayThingId], nil
}

func TestStep1_ClusterPresenceTopicsPolicyAndACL(t *testing.T) {
	t.Run("cluster_auto_disables_mqtt_presence_keeps_nats_db_kv", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		nodeA, nodeB := env.nodes[0], env.nodes[1]
		const id = "step1-cluster-auto"
		seedThingRow(t, env.db, id)

		natsCh := make(chan []byte, 4)
		sub, err := env.natsSrv.AppConn().Subscribe("tio."+id+".presence", func(m *nats.Msg) {
			natsCh <- bytes.Clone(m.Data)
		})
		require.NoError(t, err)
		defer sub.Unsubscribe()
		require.NoError(t, env.natsSrv.AppConn().Flush())

		bizA := connectDevice(t, nodeA.mqttPort, "$biz-auto-a", "$biz")
		legacyRetCh := subscribeChan(t, bizA, connector.TopicPresence(id))
		legacyEvtCh := subscribeChan(t, bizA, connector.TopicPresenceEvent(id))
		simpleEvtCh := subscribeChan(t, bizA, connector.TopicSimplePresence(id))

		devA := connectDevice(t, nodeA.mqttPort, id, id)
		defer devA.Disconnect(0)

		// NATS presence, DB, and TIO_PRESENCE KV all record online.
		select {
		case raw := <-natsCh:
			require.Contains(t, string(raw), `"eventType":"connected"`)
		case <-time.After(3 * time.Second):
			t.Fatal("missing NATS presence event")
		}
		require.Eventually(t, func() bool {
			okB, _ := nodeB.conn.IsConnected(id)
			return okB && readConnStatusDB(t, env.db, id).Connected
		}, 3*time.Second, 20*time.Millisecond)

		// No MQTT presence topics emitted and no presence entry in TIO_RETAINED.
		select {
		case got := <-legacyRetCh:
			t.Fatalf("unexpected legacy retained presence: %s", got)
		case got := <-legacyEvtCh:
			t.Fatalf("unexpected legacy presence event: %s", got)
		case got := <-simpleEvtCh:
			t.Fatalf("unexpected simple presence event: %s", got)
		case <-time.After(200 * time.Millisecond):
		}

		retKV, err := env.natsSrv.JetStream().KeyValue(cluster.BucketRetained)
		require.NoError(t, err)
		_, rErr := retKV.Get(cluster.EncodeRetainedKey(connector.TopicPresence(id)))
		require.ErrorIs(t, rErr, nats.ErrKeyNotFound)
	})

	t.Run("cluster_event_emits_local_non_retained_superuser_only_and_blocks_device_spoof", func(t *testing.T) {
		hub, natsURL := startSharedNATS(t)
		db := openTestDB(t)
		c, err := codec.New("json")
		require.NoError(t, err)

		supers := []config.UserPassword{{Name: "$biz", Password: "public"}}
		bg := staticBindingGetter{bound: map[string][]string{"gw-1": {"dev-1"}}}
		aclFn := auth.TopicAcl(bg, supers, "dual")

		startNode := func(nodeID, presenceTopics string) *testClusterNode {
			brg, err := natsbridge.New(natsbridge.Config{
				Enabled:      true,
				Mode:         "external",
				URL:          natsURL,
				AppClient:    config.NatsClientConfig{User: "$tio-app", Password: "public"},
				SystemClient: config.NatsClientConfig{User: "$tio-sys", Password: "public"},
				JetStream:    natsbridge.JetStreamOptions{Enabled: true, Replicas: 1},
			}, supers)
			require.NoError(t, err)
			require.NoError(t, brg.Start(t.Context()))

			port := freePort(t)
			local := embed.InitBroker(embed.Options{
				TcpPort:        port,
				Storage:        config.InnerMqttStorage{Type: "none"},
				Codec:          c,
				ProtocolMode:   "dual",
				PresenceTopics: presenceTopics,
				Bridge:         brg,
			})
			require.NoError(t, local.ConfigureAuth(
				func(a connector.AuthContext) (connector.AuthResult, bool) {
					return connector.AuthResult{Principal: a.Username, AuthMethod: "test"}, true
				},
				aclFn,
			))
			cc, err := cluster.New(local, brg, cluster.Options{
				NodeID:           nodeID,
				PresenceReplicas: 1,
			})
			require.NoError(t, err)
			shadowSvc := shadow.NewSvc(shadow.NewShadowRepo(db), cc, config.Config{}.Shadow)
			cc.OnLocalPresence(func(ci connector.ClientInfo) {
				shadowSvc.HandleLocalPresence(context.Background(), ci)
			})
			require.NoError(t, cc.Prepare(t.Context()))
			require.NoError(t, cc.Start(t.Context()))
			t.Cleanup(func() {
				_ = cc.Shutdown()
				_ = brg.Shutdown()
			})
			return &testClusterNode{nodeID: nodeID, mqttPort: port, bridge: brg, local: local, conn: cc}
		}

		nodeA := startNode("ev-node-a", config.PresenceTopicsEvent)
		nodeB := startNode("ev-node-b", config.PresenceTopicsAuto)
		seedThingRow(t, db, "dev-1")
		seedThingRow(t, db, "gw-1")

		// Superuser on nodeA subscribes to tio/+/presence -> receives local event.
		bizA := connectDevice(t, nodeA.mqttPort, "$biz-ev-a", "$biz")
		bizEvtCh := make(chan paho.Message, 8)
		tok := bizA.Subscribe(connector.TopicSimplePresenceAll, 1, func(_ paho.Client, m paho.Message) {
			bizEvtCh <- m
		})
		require.True(t, tok.WaitTimeout(3*time.Second))
		require.NoError(t, tok.Error())

		// Bound gateway must NOT receive tio/dev-1/presence (neither direct nor wildcard).
		gwA := connectDevice(t, nodeA.mqttPort, "gw-1", "gw-1")
		gwEvtCh := make(chan paho.Message, 4)
		gwTok := gwA.Subscribe(connector.TopicSimplePresence("dev-1"), 1, func(_ paho.Client, m paho.Message) {
			gwEvtCh <- m
		})
		require.True(t, gwTok.WaitTimeout(3*time.Second))
		gwWildTok := gwA.Subscribe("tio/dev-1/#", 1, func(_ paho.Client, m paho.Message) {
			gwEvtCh <- m
		})
		require.True(t, gwWildTok.WaitTimeout(3*time.Second))

		// Connect dev-1 on nodeA -> superuser gets non-retained tio/dev-1/presence; gw-1 gets nothing.
		dev1 := connectDevice(t, nodeA.mqttPort, "dev-1", "dev-1")
		defer dev1.Disconnect(0)

		var gotDev1 bool
		deadline := time.After(3 * time.Second)
		for !gotDev1 {
			select {
			case m := <-bizEvtCh:
				if m.Topic() == connector.TopicSimplePresence("dev-1") {
					require.False(t, m.Retained(), "tio/{id}/presence must be non-retained")
					require.Contains(t, string(m.Payload()), `"eventType":"connected"`)
					gotDev1 = true
				}
			case <-deadline:
				t.Fatal("superuser did not receive tio/dev-1/presence on nodeA")
			}
		}
		select {
		case m := <-gwEvtCh:
			t.Fatalf("gateway must not receive tio/dev-1/presence, got topic=%s", m.Topic())
		case <-time.After(150 * time.Millisecond):
		}

		// Device attempting to spoof legacy retained presence ($iothub/things/dev-1/presence)
		// or tio/dev-1/presence must be blocked by ACL and never enter TIO_RETAINED.
		spoof1 := dev1.Publish(connector.TopicPresence("dev-1"), 1, true, `{"eventType":"disconnected"}`)
		_ = spoof1.WaitTimeout(time.Second)
		spoof2 := dev1.Publish(connector.TopicSimplePresence("dev-1"), 1, false, `{"eventType":"disconnected"}`)
		_ = spoof2.WaitTimeout(time.Second)

		retKV, err := hub.JetStream().KeyValue(cluster.BucketRetained)
		require.NoError(t, err)
		_, rErr := retKV.Get(cluster.EncodeRetainedKey(connector.TopicPresence("dev-1")))
		require.ErrorIs(t, rErr, nats.ErrKeyNotFound, "forged legacy retained presence must not enter TIO_RETAINED")

		// Business retained message still syncs cleanly from nodeA to nodeB!
		const bizTopic = "tio/dev-1/custom/step1-ret"
		pTok := bizA.Publish(bizTopic, 1, true, "biz-retained-ok")
		require.True(t, pTok.WaitTimeout(3*time.Second))
		require.NoError(t, pTok.Error())

		bizB := connectDevice(t, nodeB.mqttPort, "$biz-ev-b", "$biz")
		bizRetCh := subscribeChan(t, bizB, bizTopic)
		select {
		case got := <-bizRetCh:
			require.Equal(t, "biz-retained-ok", got)
		case <-time.After(3 * time.Second):
			t.Fatal("business retained message did not sync across cluster")
		}
	})

	t.Run("cluster_new_rejects_legacy_presence_topics", func(t *testing.T) {
		hub, natsURL := startSharedNATS(t)
		_ = hub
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
		defer brg.Shutdown()

		local := embed.InitBroker(embed.Options{
			Storage:        config.InnerMqttStorage{Type: "none"},
			PresenceTopics: config.PresenceTopicsLegacy,
		})
		_, err = cluster.New(local, brg, cluster.Options{NodeID: "bad-node", PresenceReplicas: 1})
		require.ErrorContains(t, err, "presenceTopics")
	})
}
