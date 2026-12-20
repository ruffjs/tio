//go:build integration

package cluster_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"

	"ruff.io/tio/config"
	"ruff.io/tio/connector"
	natsConn "ruff.io/tio/connector/nats"
	"ruff.io/tio/pkg/codec"
)

const jetStreamConsumerTestStream = "TIO_JS_CONSUMER_TEST"

func connectClusterSuper(t *testing.T, c *natsConn.Connector) (*nats.Conn, nats.JetStreamContext) {
	t.Helper()
	nc, err := nats.Connect(c.Server().ClientURL(),
		nats.UserInfo("$biz", "perf-biz"),
		nats.Name("jetstream-cluster-test"),
		nats.Timeout(5*time.Second),
	)
	require.NoError(t, err)
	js, err := nc.JetStream()
	require.NoError(t, err)
	t.Cleanup(nc.Close)
	return nc, js
}

func createJetStreamTestStream(t *testing.T, js nats.JetStreamContext) {
	t.Helper()
	_, err := js.AddStream(&nats.StreamConfig{
		Name:     jetStreamConsumerTestStream,
		Subjects: []string{"tio.*.event", "$iothub.events.things.*.presence"},
		Storage:  nats.FileStorage,
		Replicas: 3,
	})
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		info, err := js.StreamInfo(jetStreamConsumerTestStream)
		return err == nil && info.Cluster != nil && info.Cluster.Leader != ""
	}, 10*time.Second, 100*time.Millisecond, "R3 stream should elect a leader")
}

func waitStreamMessages(t *testing.T, js nats.JetStreamContext, atLeast uint64) {
	t.Helper()
	require.Eventually(t, func() bool {
		info, err := js.StreamInfo(jetStreamConsumerTestStream)
		return err == nil && info.State.Msgs >= atLeast
	}, 10*time.Second, 50*time.Millisecond, "stream should contain at least %d messages", atLeast)
}

func addDurableConsumer(t *testing.T, js nats.JetStreamContext, durable string, policy nats.DeliverPolicy, ackWait time.Duration) {
	t.Helper()
	_, err := js.AddConsumer(jetStreamConsumerTestStream, &nats.ConsumerConfig{
		Durable:       durable,
		AckPolicy:     nats.AckExplicitPolicy,
		DeliverPolicy: policy,
		AckWait:       ackWait,
	})
	require.NoError(t, err)
}

func bindDurableConsumer(t *testing.T, js nats.JetStreamContext, durable string) *nats.Subscription {
	t.Helper()
	sub, err := js.PullSubscribe(">", durable,
		nats.Bind(jetStreamConsumerTestStream, durable),
		nats.ManualAck(),
	)
	require.NoError(t, err)
	return sub
}

func fetchN(t *testing.T, sub *nats.Subscription, n int, timeout time.Duration) []*nats.Msg {
	t.Helper()
	deadline := time.Now().Add(timeout)
	out := make([]*nats.Msg, 0, n)
	for len(out) < n {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf("timed out fetching %d messages, got %d", n, len(out))
		}
		msgs, err := sub.Fetch(n-len(out), nats.MaxWait(remaining))
		out = append(out, msgs...)
		if err != nil {
			if errors.Is(err, nats.ErrTimeout) && len(out) >= n {
				break
			}
			t.Fatalf("fetch %d messages: got %d, err=%v", n, len(out), err)
		}
	}
	return out
}

func assertNoRedelivery(t *testing.T, sub *nats.Subscription, js nats.JetStreamContext, durable string) {
	t.Helper()
	require.Eventually(t, func() bool {
		info, err := js.ConsumerInfo(jetStreamConsumerTestStream, durable)
		return err == nil && info.NumAckPending == 0 && info.NumPending == 0
	}, 5*time.Second, 50*time.Millisecond, "consumer should have no pending or unacked messages")
	msgs, err := sub.Fetch(1, nats.MaxWait(700*time.Millisecond))
	require.Error(t, err, "acked messages must not be redelivered")
	require.Empty(t, msgs)
}

func publishDeviceEvent(t *testing.T, client mqtt.Client, thingID, payload string) {
	t.Helper()
	token := client.Publish("tio/"+thingID+"/event", 1, false, []byte(payload))
	require.True(t, token.WaitTimeout(5*time.Second))
	require.NoError(t, token.Error())
}

func TestClusterJetStreamDurableOfflineCatchup(t *testing.T) {
	cc := startConnectorClusterWithMode(t, 3, "dual")
	_, js := connectClusterSuper(t, cc.connectors[0])
	createJetStreamTestStream(t, js)
	addDurableConsumer(t, js, "offline-durable", nats.DeliverAllPolicy, 2*time.Second)

	const thingID = "js-offline-device"
	device := connectMqttSession(t, cc.mqttPorts[0], thingID, thingID, false)
	t.Cleanup(func() { device.Disconnect(100) })
	for i := range 3 {
		publishDeviceEvent(t, device, thingID, fmt.Sprintf("offline-event-%d", i))
	}
	device.Disconnect(100)
	waitStreamMessages(t, js, 5)

	sub := bindDurableConsumer(t, js, "offline-durable")
	msgs := fetchN(t, sub, 5, 10*time.Second)
	events := map[string]bool{}
	var presenceTypes []string
	for _, m := range msgs {
		switch m.Subject {
		case "tio." + thingID + ".event":
			events[string(m.Data)] = true
		case "$iothub.events.things." + thingID + ".presence":
			var evt connector.PresenceEvent
			require.NoError(t, json.Unmarshal(m.Data, &evt))
			presenceTypes = append(presenceTypes, evt.EventType)
		default:
			t.Fatalf("unexpected stream message subject %q", m.Subject)
		}
		require.NoError(t, m.AckSync())
	}
	require.Len(t, events, 3)
	for i := range 3 {
		require.True(t, events[fmt.Sprintf("offline-event-%d", i)])
	}
	require.ElementsMatch(t, []string{connector.EventConnected, connector.EventDisconnected}, presenceTypes)
	assertNoRedelivery(t, sub, js, "offline-durable")
}

func TestClusterJetStreamUnackedAndNakRedelivery(t *testing.T) {
	cc := startConnectorClusterWithMode(t, 3, "dual")
	_, js := connectClusterSuper(t, cc.connectors[0])
	createJetStreamTestStream(t, js)

	const thingID = "js-redeliver-device"
	device := connectMqttSession(t, cc.mqttPorts[0], thingID, thingID, false)
	t.Cleanup(func() { device.Disconnect(100) })
	waitStreamMessages(t, js, 1) // connected presence event before consumer start

	addDurableConsumer(t, js, "redeliver-durable", nats.DeliverNewPolicy, time.Second)
	publishDeviceEvent(t, device, thingID, "redeliver-payload")
	waitStreamMessages(t, js, 2)

	sub := bindDurableConsumer(t, js, "redeliver-durable")
	first := fetchN(t, sub, 1, 5*time.Second)[0]
	require.Equal(t, "redeliver-payload", string(first.Data))

	// Do not ack: AckWait expiry must redeliver the same stream message.
	second := fetchN(t, sub, 1, 5*time.Second)[0]
	require.Equal(t, "redeliver-payload", string(second.Data))
	require.NoError(t, second.Nak())

	third := fetchN(t, sub, 1, 5*time.Second)[0]
	require.Equal(t, "redeliver-payload", string(third.Data))
	require.NoError(t, third.AckSync())

	assertNoRedelivery(t, sub, js, "redeliver-durable")
}

func TestClusterJetStreamSurvivesNodeLossAndLeaderFailover(t *testing.T) {
	cc := startConnectorClusterWithMode(t, 3, "dual")
	nc, js := connectClusterSuper(t, cc.connectors[0])
	createJetStreamTestStream(t, js)

	info, err := js.StreamInfo(jetStreamConsumerTestStream)
	require.NoError(t, err)
	require.NotNil(t, info.Cluster)
	oldLeader := info.Cluster.Leader
	require.NotEmpty(t, oldLeader)
	leaderIdx := -1
	for i, c := range cc.connectors {
		if c.Server().Server().Name() == oldLeader {
			leaderIdx = i
			break
		}
	}
	require.NotEqual(t, -1, leaderIdx, "stream leader %q should map to a test node", oldLeader)
	survivorIdx := (leaderIdx + 1) % 3

	const thingID = "js-failover-device"
	device := connectMqttSession(t, cc.mqttPorts[survivorIdx], thingID, thingID, false)
	t.Cleanup(func() { device.Disconnect(100) })
	waitStreamMessages(t, js, 1)

	addDurableConsumer(t, js, "failover-durable", nats.DeliverNewPolicy, 2*time.Second)
	publishDeviceEvent(t, device, thingID, "pre-failover-acked")
	waitStreamMessages(t, js, 2)

	sub := bindDurableConsumer(t, js, "failover-durable")
	pre := fetchN(t, sub, 1, 5*time.Second)[0]
	require.Equal(t, "pre-failover-acked", string(pre.Data))
	require.NoError(t, pre.AckSync())
	require.Eventually(t, func() bool {
		ci, err := js.ConsumerInfo(jetStreamConsumerTestStream, "failover-durable")
		return err == nil && ci.NumAckPending == 0 && ci.NumPending == 0
	}, 5*time.Second, 50*time.Millisecond)
	require.NoError(t, sub.Unsubscribe())
	nc.Close()

	require.NoError(t, cc.connectors[leaderIdx].Shutdown())
	cc.connectors[leaderIdx] = nil

	// The stream must fail over to one of the two surviving nodes.
	_, survivorJS := connectClusterSuper(t, cc.connectors[survivorIdx])
	require.Eventually(t, func() bool {
		info, err := survivorJS.StreamInfo(jetStreamConsumerTestStream)
		return err == nil && info.Cluster != nil &&
			info.Cluster.Leader != "" && info.Cluster.Leader != oldLeader
	}, 20*time.Second, 200*time.Millisecond, "stream leader should move to a surviving node")

	publishDeviceEvent(t, device, thingID, "post-failover-event")
	const presenceThingID = "js-failover-presence"
	presenceDevice := connectMqttSession(t, cc.mqttPorts[survivorIdx], presenceThingID, presenceThingID, false)
	t.Cleanup(func() { presenceDevice.Disconnect(100) })
	waitStreamMessages(t, survivorJS, 4)

	postSub := bindDurableConsumer(t, survivorJS, "failover-durable")
	postMsgs := fetchN(t, postSub, 2, 10*time.Second)
	var gotEvent, gotPresence bool
	for _, m := range postMsgs {
		require.NotEqual(t, "pre-failover-acked", string(m.Data), "acked message must not replay after failover")
		switch m.Subject {
		case "tio." + thingID + ".event":
			require.Equal(t, "post-failover-event", string(m.Data))
			gotEvent = true
		case "$iothub.events.things." + presenceThingID + ".presence":
			var evt connector.PresenceEvent
			require.NoError(t, json.Unmarshal(m.Data, &evt))
			require.Equal(t, connector.EventConnected, evt.EventType)
			gotPresence = true
		default:
			t.Fatalf("unexpected failover message subject %q", m.Subject)
		}
		require.NoError(t, m.AckSync())
	}
	require.True(t, gotEvent)
	require.True(t, gotPresence)
	assertNoRedelivery(t, postSub, survivorJS, "failover-durable")
}

func TestClusterRouteAuthBootstrapsWithConfiguredUsers(t *testing.T) {
	const n = 3
	clusterPorts := make([]int, n)
	for i := range clusterPorts {
		clusterPorts[i] = freePort(t)
	}
	storeDirs := make([]string, n)
	for i := range storeDirs {
		storeDirs[i] = t.TempDir()
	}
	routeURLs := make([]string, n)
	for i := range routeURLs {
		// Deliberately no credentials in route URLs; parseRoutes should inject
		// ClusterUser/ClusterPassword for configured route authentication.
		routeURLs[i] = fmt.Sprintf("nats://127.0.0.1:%d", clusterPorts[i])
	}
	deviceCodec, err := codec.New("json")
	require.NoError(t, err)

	connectors := make([]*natsConn.Connector, n)
	for i := range n {
		var routes []string
		for j, u := range routeURLs {
			if j != i {
				routes = append(routes, u)
			}
		}
		cfg := config.NatsConfig{
			Server: config.NatsServerConfig{
				ServerName:         fmt.Sprintf("route-auth-node-%d", i+1),
				ClusterName:        "route-auth-cluster",
				Port:               -1,
				ClusterPort:        clusterPorts[i],
				MqttPort:           -1,
				Routes:             routes,
				StoreDir:           storeDirs[i],
				JetStreamMaxMemory: 64 * 1024 * 1024,
				JetStreamMaxStore:  128 * 1024 * 1024,
				// Route-auth startup test focuses on cluster bootstrap; R3 stream
				// replication is covered by the JetStream consumer tests above.
				MqttStreamReplicas: 1,
				PresenceReplicas:   1,
				ClusterUser:        "route-user",
				ClusterPassword:    "route-pass",
			},
			AppClient:     config.NatsClientConfig{User: "$tio-app", Password: "public"},
			SystemClient:  config.NatsClientConfig{User: "$tio-sys", Password: "public"},
			MqttPublisher: config.NatsClientConfig{User: "$tio-mqtt-publisher", Password: "public"},
		}
		c, err := natsConn.NewConnector(cfg, deviceCodec, "legacy")
		require.NoError(t, err)
		authzFn := func(authCtx connector.AuthContext) (connector.AuthResult, bool) {
			return connector.AuthResult{Principal: authCtx.Username, AuthMethod: "test"}, true
		}
		require.NoError(t, c.ConfigureAuth(authzFn, nil))
		connectors[i] = c
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	t.Cleanup(func() {
		for _, c := range connectors {
			_ = c.Shutdown()
		}
	})

	// Start the first two servers only, then start the third connector through
	// the full Start path (including waitForClusterReady), and finally attach
	// the remaining clients. This avoids racing first-time MQTT stream creation
	// from three MQTT gateways while still exercising waitForClusterReady with
	// configured route credentials.
	for i := range n - 1 {
		require.NoError(t, connectors[i].StartServerOnly(), "node %d StartServerOnly", i+1)
	}
	require.NoError(t, connectors[n-1].Start(ctx), "last node should start with configured route auth")
	for i := range n - 1 {
		require.NoError(t, connectors[i].StartClients(ctx), "node %d StartClients", i+1)
	}

	for i, c := range connectors {
		rz, err := c.Server().Server().Routez(nil)
		require.NoError(t, err)
		peers := map[string]bool{}
		for _, r := range rz.Routes {
			id := r.RemoteID
			if id == "" {
				id = r.RemoteName
			}
			peers[id] = true
		}
		require.Len(t, peers, 2, "node %d should have routes to both peers", i+1)
	}
}
