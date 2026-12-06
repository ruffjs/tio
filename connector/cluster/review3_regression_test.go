package cluster_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"

	"ruff.io/tio/connector"
	"ruff.io/tio/connector/cluster"
	"ruff.io/tio/connector/mqtt/embed"
)

// Item 2: Retained delete live notification for server and device clears,
// origin deduplication, RETAIN/QoS/RAP fidelity, restart snapshot silence,
// and legacy empty KV DEL compatibility.
func TestReview3_RetainedDeleteLiveDeliveryAndSnapshot(t *testing.T) {
	t.Run("server_clear_delivers_live_empty_once_origin_and_peer_and_restart_silent", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		nodeA, nodeB := env.nodes[0], env.nodes[1]
		topic := "review3/ret-del/server"

		// MQTT 5 RAP=1 (0x08|0x01=0x09) and RAP=0 (0x01) on Node A (origin) and Node B (peer), plus MQTT 3.1.1 on Node B.
		subA5Rap1, rA5Rap1 := wireConnectMQTT5(t, nodeA.mqttPort, "srv-del-a-rap1")
		wireSubscribeMQTT5(t, subA5Rap1, rA5Rap1, topic, 0x09) // QoS 1 + RAP=1

		subB5Rap1, rB5Rap1 := wireConnectMQTT5(t, nodeB.mqttPort, "srv-del-b-rap1")
		wireSubscribeMQTT5(t, subB5Rap1, rB5Rap1, topic, 0x09) // QoS 1 + RAP=1

		subB5Rap0, rB5Rap0 := wireConnectMQTT5(t, nodeB.mqttPort, "srv-del-b-rap0")
		wireSubscribeMQTT5(t, subB5Rap0, rB5Rap0, topic, 0x01) // QoS 1 + RAP=0

		subB3 := connectDevice(t, nodeB.mqttPort, "srv-del-b-v3", "srv-del-b-v3")
		chB3 := subscribeChan(t, subB3, topic)

		require.NoError(t, nodeA.conn.PublishRetained(topic, []byte("before-delete")))
		require.Equal(t, "before-delete", string(wireReadMQTT5Publish(t, rA5Rap1).payload))
		require.Equal(t, "before-delete", string(wireReadMQTT5Publish(t, rB5Rap1).payload))
		require.Equal(t, "before-delete", string(wireReadMQTT5Publish(t, rB5Rap0).payload))
		select {
		case got := <-chB3:
			require.Equal(t, "before-delete", got)
		case <-time.After(2 * time.Second):
			t.Fatal("v3 subscriber did not receive initial retained publish")
		}

		// Server clear on Node A must deliver ONE live empty PUBLISH on BOTH A and B.
		require.NoError(t, nodeA.conn.PublishRetained(topic, nil))

		delA := wireReadMQTT5Publish(t, rA5Rap1)
		require.Empty(t, delA.payload)
		require.Equal(t, byte(1), delA.header&1, "MQTT 5 RAP=1 must preserve RETAIN=1 on live clear")
		wireExpectNoPacket(t, subA5Rap1, rA5Rap1, 200*time.Millisecond)

		delBRap1 := wireReadMQTT5Publish(t, rB5Rap1)
		require.Empty(t, delBRap1.payload)
		require.Equal(t, byte(1), delBRap1.header&1, "peer MQTT 5 RAP=1 must preserve RETAIN=1 on live clear")
		wireExpectNoPacket(t, subB5Rap1, rB5Rap1, 200*time.Millisecond)

		delBRap0 := wireReadMQTT5Publish(t, rB5Rap0)
		require.Empty(t, delBRap0.payload)
		require.Equal(t, byte(0), delBRap0.header&1, "peer MQTT 5 RAP=0 must clear RETAIN=0 on live clear")
		wireExpectNoPacket(t, subB5Rap0, rB5Rap0, 200*time.Millisecond)

		select {
		case got := <-chB3:
			require.Empty(t, got)
		case <-time.After(2 * time.Second):
			t.Fatal("v3 subscriber did not receive live empty PUBLISH")
		}

		// KV must still report ErrKeyNotFound.
		kv, err := env.natsSrv.JetStream().KeyValue(cluster.BucketRetained)
		require.NoError(t, err)
		_, err = kv.Get(cluster.EncodeRetainedKey(topic))
		require.ErrorIs(t, err, nats.ErrKeyNotFound)

		// Newly started Node C (restart snapshot) must neither replay old value nor historical clear.
		nodeC := startClusterNode(t, env.natsURL, env.db, "node-c-srv-del", "dual")
		subC, rC := wireConnectMQTT5(t, nodeC.mqttPort, "srv-del-c")
		wireSubscribeMQTT5(t, subC, rC, topic, 0x05)
		wireExpectNoPacket(t, subC, rC, 250*time.Millisecond)
	})

	t.Run("device_clear_dedups_origin_forwards_peer_with_qos_and_rap", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		nodeA, nodeB := env.nodes[0], env.nodes[1]
		topic := "review3/ret-del/device-q0"

		subA, rA := wireConnectMQTT5(t, nodeA.mqttPort, "dev-del-sub-a")
		wireSubscribeMQTT5(t, subA, rA, topic, 0x09) // QoS 1 + RAP=1

		subBRap1, rBRap1 := wireConnectMQTT5(t, nodeB.mqttPort, "dev-del-sub-b-rap1")
		wireSubscribeMQTT5(t, subBRap1, rBRap1, topic, 0x09) // QoS 1 + RAP=1

		subBRap0, rBRap0 := wireConnectMQTT5(t, nodeB.mqttPort, "dev-del-sub-b-rap0")
		wireSubscribeMQTT5(t, subBRap0, rBRap0, topic, 0x01) // QoS 1 + RAP=0

		pubA, prA := wireConnectMQTT5(t, nodeA.mqttPort, "dev-del-pub-a")
		wirePublishMQTT5(t, pubA, prA, topic, 0, true, 0, nil, []byte("val-q0"))
		require.Equal(t, "val-q0", string(wireReadMQTT5Publish(t, rA).payload))
		require.Equal(t, "val-q0", string(wireReadMQTT5Publish(t, rBRap1).payload))
		require.Equal(t, "val-q0", string(wireReadMQTT5Publish(t, rBRap0).payload))

		// Device publishes QoS 0 empty retained PUBLISH on Node A.
		wirePublishMQTT5(t, pubA, prA, topic, 0, true, 0, nil, nil)

		// Origin Node A subscriber must receive EXACTLY ONE empty PUBLISH (deduplicated!).
		gotA := wireReadMQTT5Publish(t, rA)
		require.Empty(t, gotA.payload)
		require.Equal(t, byte(0), (gotA.header>>1)&0x03, "origin clear must keep QoS 0")
		require.Equal(t, byte(1), gotA.header&1)
		wireExpectNoPacket(t, subA, rA, 250*time.Millisecond)

		// Peer Node B RAP=1 subscriber must receive EXACTLY ONE empty PUBLISH with QoS 0 and RETAIN=1.
		gotBRap1 := wireReadMQTT5Publish(t, rBRap1)
		require.Empty(t, gotBRap1.payload)
		require.Equal(t, byte(0), (gotBRap1.header>>1)&0x03, "peer clear must preserve original QoS 0")
		require.Equal(t, byte(1), gotBRap1.header&1)
		wireExpectNoPacket(t, subBRap1, rBRap1, 250*time.Millisecond)

		// Peer Node B RAP=0 subscriber must receive empty PUBLISH with QoS 0 and RETAIN=0.
		gotBRap0 := wireReadMQTT5Publish(t, rBRap0)
		require.Empty(t, gotBRap0.payload)
		require.Equal(t, byte(0), (gotBRap0.header>>1)&0x03)
		require.Equal(t, byte(0), gotBRap0.header&1)
		wireExpectNoPacket(t, subBRap0, rBRap0, 250*time.Millisecond)

		// Restarted Node C sees neither old value nor historical clear.
		nodeC := startClusterNode(t, env.natsURL, env.db, "node-c-dev-del", "dual")
		subC, rC := wireConnectMQTT5(t, nodeC.mqttPort, "dev-del-sub-c")
		wireSubscribeMQTT5(t, subC, rC, topic, 0x05)
		wireExpectNoPacket(t, subC, rC, 250*time.Millisecond)
	})

	t.Run("legacy_empty_kv_del_remains_index_only", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		nodeA, nodeB := env.nodes[0], env.nodes[1]
		topic := "review3/ret-del/legacy"

		require.NoError(t, nodeA.conn.PublishRetained(topic, []byte("legacy-v1")))
		kv, err := env.natsSrv.JetStream().KeyValue(cluster.BucketRetained)
		require.NoError(t, err)
		e1, err := kv.Get(cluster.EncodeRetainedKey(topic))
		require.NoError(t, err)

		subB, rB := wireConnectMQTT5(t, nodeB.mqttPort, "legacy-del-sub-b")
		wireSubscribeMQTT5(t, subB, rB, topic, 0x05)
		require.Equal(t, "legacy-v1", string(wireReadMQTT5Publish(t, rB).payload))

		// Native empty KV DEL (no envelope payload) clears index without spurious live delivery.
		require.NoError(t, kv.Delete(cluster.EncodeRetainedKey(topic)))
		require.Eventually(t, func() bool {
			return nodeB.conn.RetainedAppliedRevForTest(topic) > e1.Revision()
		}, 5*time.Second, 10*time.Millisecond)
		wireExpectNoPacket(t, subB, rB, 200*time.Millisecond)

		subB2, rB2 := wireConnectMQTT5(t, nodeB.mqttPort, "legacy-del-sub-b2")
		wireSubscribeMQTT5(t, subB2, rB2, topic, 0x05)
		wireExpectNoPacket(t, subB2, rB2, 200*time.Millisecond)
	})
}

// Item 3: MQTT 5 QoS 0/1/2 retained rejection ack type (QoS 1 -> PUBACK,
// QoS 2 -> PUBREC, QoS 0 -> no ack) and MQTT 3.1.1 compatibility.
func TestReview3_MQTT5RetainedRejectAckByQoSAndMQTT311(t *testing.T) {
	env := startTwoNodeEnv(t, "dual")
	node := env.nodes[0]

	kv, err := env.natsSrv.JetStream().KeyValue(cluster.BucketRetained)
	require.NoError(t, err)
	node.conn.SetRetainedKVForTest(nil)
	defer node.conn.SetRetainedKVForTest(kv)

	sub, rSub := wireConnectMQTT5(t, node.mqttPort, "rej-sub")
	wireSubscribeMQTT5(t, sub, rSub, "review3/reject/#", 0x01)

	// MQTT 5 QoS 0 retained: rejected without ACK, no delivery.
	c0, r0 := wireConnectMQTT5(t, node.mqttPort, "rej-v5-q0")
	body0 := append(wireUTF8("review3/reject/q0"), 0, 'a')
	wireSendPacket(t, c0, 0x31, body0) // QoS 0, RETAIN=1
	wireExpectNoPacket(t, c0, r0, 150*time.Millisecond)

	// MQTT 5 QoS 1 retained: rejected with error PUBACK (0x40).
	c1, r1 := wireConnectMQTT5(t, node.mqttPort, "rej-v5-q1")
	body1 := append(wireUTF8("review3/reject/q1"), 0, 1, 0, 'b')
	wireSendPacket(t, c1, 0x33, body1) // QoS 1, RETAIN=1
	require.Equal(t, byte(0x40), wireReadPacket(t, r1))

	// MQTT 5 QoS 2 retained: rejected with error PUBREC (0x50).
	c2, r2 := wireConnectMQTT5(t, node.mqttPort, "rej-v5-q2")
	body2 := append(wireUTF8("review3/reject/q2"), 0, 2, 0, 'c')
	wireSendPacket(t, c2, 0x35, body2) // QoS 2, RETAIN=1
	require.Equal(t, byte(0x50), wireReadPacket(t, r2))

	// MQTT 3.1.1 QoS 1 retained: rejected silently (no retained stored, no delivery).
	c311, r311 := wireConnectMQTT311(t, node.mqttPort, "rej-v311-q1")
	body311 := append(wireUTF8("review3/reject/v311"), 0, 3, 'd')
	wireSendPacket(t, c311, 0x33, body311)
	wireExpectNoPacket(t, c311, r311, 150*time.Millisecond)

	// None of the rejected publishes reached subscribers.
	wireExpectNoPacket(t, sub, rSub, 200*time.Millisecond)
}

// Item 4: Inline subscribe skips expired retained messages, and an MQTT 5
// retained publish that expires while waiting on KV/watch ACK is NOT delivered
// live with a stripped expiry property.
func TestReview3_InlineSubscribeAndLiveExpiryBoundary(t *testing.T) {
	t.Run("inline_subscribe_skips_expired_retained", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		nodeA := env.nodes[0]
		topicExp := "review3/inline/expired"
		topicLive := "review3/inline/valid"

		now := time.Now().Unix()
		require.NoError(t, nodeA.local.SetLocalRetainedOnlyWithMeta(topicExp, []byte("stale"), embed.RetainedMeta{
			Qos:           1,
			CreatedUnix:   now - 2,
			ExpiresAtUnix: now + 1,
		}))
		require.NoError(t, nodeA.local.SetLocalRetainedOnlyWithMeta(topicLive, []byte("fresh"), embed.RetainedMeta{
			Qos:           1,
			CreatedUnix:   now,
			ExpiresAtUnix: now + 60,
		}))

		// Wait until exact expiry boundary (now == ExpiresAtUnix).
		for time.Now().Unix() < now+1 {
			time.Sleep(15 * time.Millisecond)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var mu sync.Mutex
		got := map[string]string{}
		require.NoError(t, nodeA.local.Subscribe(ctx, "review3/inline/#", func(m connector.Message) {
			mu.Lock()
			got[m.Topic()] = string(m.Payload())
			mu.Unlock()
		}))

		mu.Lock()
		require.Equal(t, map[string]string{topicLive: "fresh"}, got)
		mu.Unlock()
	})

	t.Run("retained_expiring_while_waiting_watch_ack_not_delivered_live", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		nodeA := env.nodes[0]
		topic := "review3/live-expiry/delayed-watch"

		subA, rA := wireConnectMQTT5(t, nodeA.mqttPort, "live-exp-sub")
		wireSubscribeMQTT5(t, subA, rA, topic, 0x05)

		// Pause Node A's TIO_RETAINED watcher long enough for a 1s-TTL message to expire before OnPublished runs.
		nodeA.conn.PauseRetainedWatcherForTest(true)
		go func() {
			time.Sleep(1200 * time.Millisecond)
			nodeA.conn.PauseRetainedWatcherForTest(false)
		}()

		pubA, prA := wireConnectMQTT5(t, nodeA.mqttPort, "live-exp-pub")
		props := buildMQTT5PublishProps(1, "application/json", "", nil, nil, nil, 0)
		wirePublishMQTT5(t, pubA, prA, topic, 1, true, 1, props, []byte("expired-in-wait"))

		// Subscriber must NOT receive the already-expired message with stripped expiry!
		wireExpectNoPacket(t, subA, rA, 300*time.Millisecond)
	})
}

// Item 5: Same-node presence ordering per thing + non-blocking isolation for other devices.
func TestReview3_SameNodePresenceOrderAndCrossDeviceIsolation(t *testing.T) {
	env := startTwoNodeEnv(t, "dual")
	node := env.nodes[0]
	const idA = "review3-order-a"
	const idB = "review3-order-b"
	seedThingRow(t, env.db, idA)
	seedThingRow(t, env.db, idB)

	nc := env.natsSrv.AppConn()
	subA, err := nc.SubscribeSync("tio." + idA + ".presence")
	require.NoError(t, err)
	t.Cleanup(func() { _ = subA.Unsubscribe() })
	subB, err := nc.SubscribeSync("tio." + idB + ".presence")
	require.NoError(t, err)
	t.Cleanup(func() { _ = subB.Unsubscribe() })
	require.NoError(t, nc.FlushTimeout(time.Second))

	readEvent := func(sub *nats.Subscription) string {
		t.Helper()
		msg, err := sub.NextMsg(2 * time.Second)
		require.NoError(t, err)
		return string(msg.Data)
	}

	oldA := connectDevice(t, node.mqttPort, "order-a-old", idA)
	require.Contains(t, readEvent(subA), `"eventType":"connected"`)

	offlineStarted := make(chan struct{})
	allowOffline := make(chan struct{})
	var once sync.Once
	node.conn.OnLocalPresence(func(ci connector.ClientInfo) {
		if !ci.Connected && ci.Username == idA {
			once.Do(func() { close(offlineStarted) })
			<-allowOffline
		}
	})
	var release sync.Once
	defer release.Do(func() { close(allowOffline) })

	oldA.Disconnect(0)
	select {
	case <-offlineStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("old session did not enter presence handler")
	}

	// While thingA's offline handler is paused, unrelated thingB must emit immediately (no global lock!).
	clientB := connectDevice(t, node.mqttPort, "order-b-1", idB)
	require.True(t, clientB.IsConnectionOpen())
	require.Contains(t, readEvent(subB), `"eventType":"connected"`)

	// Reconnect thingA on the same node while old offline is paused.
	newA := connectDevice(t, node.mqttPort, "order-a-new", idA)
	require.True(t, newA.IsConnectionOpen())

	// New online must NOT overtake paused old offline on NATS.
	_, err = subA.NextMsg(300 * time.Millisecond)
	require.ErrorIs(t, err, nats.ErrTimeout)

	// Release old offline -> NATS observes disconnected FIRST, then connected!
	release.Do(func() { close(allowOffline) })
	evt1 := readEvent(subA)
	evt2 := readEvent(subA)
	require.Contains(t, evt1, `"eventType":"disconnected"`)
	require.Contains(t, evt2, `"eventType":"connected"`)
	require.True(t, readConnStatusDB(t, env.db, idA).Connected)
}

type failOnceWithoutCommitKV struct {
	nats.KeyValue
	failed atomic.Bool
}

func (kv *failOnceWithoutCommitKV) Update(key string, data []byte, last uint64) (uint64, error) {
	if kv.failed.CompareAndSwap(false, true) {
		return 0, errors.New("injected pre-commit transient KV error")
	}
	return kv.KeyValue.Update(key, data, last)
}

type lostAckDisconnectKV struct {
	nats.KeyValue
	once      sync.Once
	afterCommit func()
}

func (kv *lostAckDisconnectKV) Update(key string, data []byte, last uint64) (uint64, error) {
	rev, err := kv.KeyValue.Update(key, data, last)
	kv.once.Do(func() {
		if err == nil {
			if kv.afterCommit != nil {
				kv.afterCommit()
			}
			err = errors.New("injected lost disconnect ACK after commit")
		}
	})
	return rev, err
}

// Item 6: Disconnect KV failure retry, lost ACK after commit read-back,
// and concurrent new owner takeover after lost ACK.
func TestReview3_DisconnectKVFailureRetryLostACKAndTakeover(t *testing.T) {
	t.Run("transient_write_failure_retries_and_persists_offline", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		node := env.nodes[0]
		const id = "review3-disc-retry"
		seedThingRow(t, env.db, id)

		cl := connectDevice(t, node.mqttPort, id, id)
		require.Eventually(t, func() bool { return readConnStatusDB(t, env.db, id).Connected }, 2*time.Second, 10*time.Millisecond)

		kv, err := env.natsSrv.JetStream().KeyValue(cluster.BucketPresence)
		require.NoError(t, err)
		node.conn.SetPresenceKVForTest(&failOnceWithoutCommitKV{KeyValue: kv})
		defer node.conn.SetPresenceKVForTest(kv)

		cl.Disconnect(0)
		require.Eventually(t, func() bool {
			rec, rev := readPresenceKV(t, env.natsSrv.JetStream(), id)
			return rev > 0 && !rec.Connected
		}, 3*time.Second, 20*time.Millisecond)
		require.Eventually(t, func() bool {
			return !readConnStatusDB(t, env.db, id).Connected
		}, 3*time.Second, 20*time.Millisecond)
	})

	t.Run("lost_ack_after_commit_readback_finalizes_offline", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		node := env.nodes[0]
		const id = "review3-disc-lost-ack"
		seedThingRow(t, env.db, id)

		nc := env.natsSrv.AppConn()
		sub, err := nc.SubscribeSync("tio." + id + ".presence")
		require.NoError(t, err)
		t.Cleanup(func() { _ = sub.Unsubscribe() })
		require.NoError(t, nc.FlushTimeout(time.Second))

		cl := connectDevice(t, node.mqttPort, id, id)
		msg, err := sub.NextMsg(2 * time.Second)
		require.NoError(t, err)
		require.Contains(t, string(msg.Data), `"eventType":"connected"`)
		require.Eventually(t, func() bool { return readConnStatusDB(t, env.db, id).Connected }, 2*time.Second, 10*time.Millisecond)

		kv, err := env.natsSrv.JetStream().KeyValue(cluster.BucketPresence)
		require.NoError(t, err)
		node.conn.SetPresenceKVForTest(&lostAckDisconnectKV{KeyValue: kv})
		defer node.conn.SetPresenceKVForTest(kv)

		cl.Disconnect(0)
		require.Eventually(t, func() bool {
			rec, rev := readPresenceKV(t, env.natsSrv.JetStream(), id)
			return rev > 0 && !rec.Connected
		}, 2*time.Second, 10*time.Millisecond)
		require.Eventually(t, func() bool {
			return !readConnStatusDB(t, env.db, id).Connected
		}, 2*time.Second, 10*time.Millisecond)
		msg, err = sub.NextMsg(2 * time.Second)
		require.NoError(t, err)
		require.Contains(t, string(msg.Data), `"eventType":"disconnected"`)
	})

	t.Run("lost_ack_concurrent_new_owner_suppresses_old_offline", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		nodeA, nodeB := env.nodes[0], env.nodes[1]
		const id = "review3-disc-lost-ack-takeover"
		seedThingRow(t, env.db, id)

		oldA := connectDevice(t, nodeA.mqttPort, "old-a", id)
		require.Eventually(t, func() bool { return readConnStatusDB(t, env.db, id).Connected }, 2*time.Second, 10*time.Millisecond)

		kv, err := env.natsSrv.JetStream().KeyValue(cluster.BucketPresence)
		require.NoError(t, err)
		var newOwner atomic.Pointer[struct{}]
		nodeA.conn.SetPresenceKVForTest(&lostAckDisconnectKV{
			KeyValue: kv,
			afterCommit: func() {
				// Before nodeA reads back KV, a new owner connects on nodeB!
				cB := connectDevice(t, nodeB.mqttPort, "new-b", id)
				require.True(t, cB.IsConnectionOpen())
				newOwner.Store(&struct{}{})
			},
		})
		defer nodeA.conn.SetPresenceKVForTest(kv)

		oldA.Disconnect(0)
		require.Eventually(t, func() bool { return newOwner.Load() != nil }, 3*time.Second, 10*time.Millisecond)
		time.Sleep(250 * time.Millisecond)

		rec, rev := readPresenceKV(t, env.natsSrv.JetStream(), id)
		require.Greater(t, rev, uint64(0))
		require.True(t, rec.Connected)
		require.Equal(t, "node-b", rec.NodeID)
		require.True(t, readConnStatusDB(t, env.db, id).Connected)
	})

	t.Run("lost_ack_plus_cas_conflict_and_transient_readback_failure_recovers", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		node := env.nodes[0]
		const id = "review3-disc-combined-fault"
		seedThingRow(t, env.db, id)

		nc := env.natsSrv.AppConn()
		sub, err := nc.SubscribeSync("tio." + id + ".presence")
		require.NoError(t, err)
		t.Cleanup(func() { _ = sub.Unsubscribe() })
		require.NoError(t, nc.FlushTimeout(time.Second))

		cl := connectDevice(t, node.mqttPort, id, id)
		msg, err := sub.NextMsg(2 * time.Second)
		require.NoError(t, err)
		require.Contains(t, string(msg.Data), `"eventType":"connected"`)
		require.Eventually(t, func() bool { return readConnStatusDB(t, env.db, id).Connected }, 2*time.Second, 10*time.Millisecond)

		kv, err := env.natsSrv.JetStream().KeyValue(cluster.BucketPresence)
		require.NoError(t, err)
		faultKV := &combinedLostAckAndReadFailKV{
			KeyValue:      kv,
			failGetBudget: 2, // fail 1st Get (commitDisconnect) AND 2nd Get (after CAS conflict in async retry!)
		}
		node.conn.SetPresenceKVForTest(faultKV)
		defer node.conn.SetPresenceKVForTest(kv)

		cl.Disconnect(0)

		// Verify all three layers converge offline: DB, NATS presence, and TIO_RETAINED.
		require.Eventually(t, func() bool {
			return !readConnStatusDB(t, env.db, id).Connected
		}, 5*time.Second, 20*time.Millisecond)

		msg, err = sub.NextMsg(3 * time.Second)
		require.NoError(t, err)
		require.Contains(t, string(msg.Data), `"eventType":"disconnected"`)

		retKV, err := env.natsSrv.JetStream().KeyValue(cluster.BucketRetained)
		require.NoError(t, err)
		presKey := cluster.EncodeRetainedKey(connector.TopicPresence(id))
		require.Eventually(t, func() bool {
			e, err := retKV.Get(presKey)
			if err != nil {
				return false
			}
			var retEnv struct {
				Payload           []byte `json:"payload"`
				PresenceConnected bool   `json:"presenceConnected"`
			}
			if err := json.Unmarshal(e.Value(), &retEnv); err != nil {
				return false
			}
			return !retEnv.PresenceConnected && strings.Contains(string(retEnv.Payload), `"eventType":"disconnected"`)
		}, 3*time.Second, 20*time.Millisecond)

		// Confirm we actually exercised >= 2 failed Gets AND >= 1 CAS conflict retry.
		require.GreaterOrEqual(t, faultKV.getFailures.Load(), int32(2))
		require.GreaterOrEqual(t, faultKV.updateCalls.Load(), int32(3))
	})
}

type combinedLostAckAndReadFailKV struct {
	nats.KeyValue
	failGetBudget int32
	updateCalls   atomic.Int32
	getFailures   atomic.Int32
}

func (kv *combinedLostAckAndReadFailKV) Update(key string, data []byte, last uint64) (uint64, error) {
	n := kv.updateCalls.Add(1)
	rev, err := kv.KeyValue.Update(key, data, last)
	if n == 1 && err == nil {
		return 0, errors.New("injected lost disconnect ACK after commit")
	}
	return rev, err
}

func (kv *combinedLostAckAndReadFailKV) Get(key string) (nats.KeyValueEntry, error) {
	if kv.getFailures.Add(1) <= kv.failGetBudget {
		return nil, errors.New("injected transient KV read-back error")
	}
	return kv.KeyValue.Get(key)
}

// Item 7: Remove must preserve authoritative route & retained when remote Kick
// fails over control channel while KV is online, allow retry after recovery,
// and never delete a concurrently connected new owner.
func TestReview3_RemoveKickFailurePreservesRouteAndRetrySucceeds(t *testing.T) {
	t.Run("control_channel_failure_preserves_route_and_retained_until_recovery", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		nodeA, nodeB := env.nodes[0], env.nodes[1]
		const id = "review3-remove-kick-fail"
		seedThingRow(t, env.db, id)

		devB := connectDevice(t, nodeB.mqttPort, id, id)
		require.True(t, devB.IsConnectionOpen())

		presTopic := connector.TopicPresence(id)
		presKV, err := env.natsSrv.JetStream().KeyValue(cluster.BucketPresence)
		require.NoError(t, err)
		retKV, err := env.natsSrv.JetStream().KeyValue(cluster.BucketRetained)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			rec, rev := readPresenceKV(t, env.natsSrv.JetStream(), id)
			if rev == 0 || !rec.Connected || rec.NodeID != "node-b" {
				return false
			}
			_, rErr := retKV.Get(cluster.EncodeRetainedKey(presTopic))
			return rErr == nil
		}, 3*time.Second, 20*time.Millisecond)

		// Simulate transient control-channel outage from Node A while KV stays up.
		nodeA.conn.SetDropKickRPCForTest(true)
		err = nodeA.conn.Remove(id)
		require.Error(t, err, "Remove must fail when remote kick is unconfirmed and session is online")
		require.True(t, strings.Contains(err.Error(), "kick") || strings.Contains(err.Error(), "no responders"))

		// Authoritative route in TIO_PRESENCE and retained presence MUST still be intact!
		rec, rev := readPresenceKV(t, env.natsSrv.JetStream(), id)
		require.Greater(t, rev, uint64(0))
		require.True(t, rec.Connected)
		require.Equal(t, "node-b", rec.NodeID)
		_, err = retKV.Get(cluster.EncodeRetainedKey(presTopic))
		require.NoError(t, err)
		require.True(t, devB.IsConnectionOpen())

		// Control channel recovers -> retrying Remove succeeds, kicks device, and cleans KV + retained!
		nodeA.conn.SetDropKickRPCForTest(false)
		require.NoError(t, nodeA.conn.Remove(id))
		require.Eventually(t, func() bool { return !devB.IsConnectionOpen() }, 3*time.Second, 20*time.Millisecond)
		require.Eventually(t, func() bool {
			_, pErr := presKV.Get(id)
			_, rErr := retKV.Get(cluster.EncodeRetainedKey(presTopic))
			return errors.Is(pErr, nats.ErrKeyNotFound) && errors.Is(rErr, nats.ErrKeyNotFound)
		}, 3*time.Second, 20*time.Millisecond)
	})

	t.Run("concurrent_new_owner_not_cleaned_by_remove", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		nodeA, nodeB := env.nodes[0], env.nodes[1]
		const id = "review3-remove-new-owner"
		seedThingRow(t, env.db, id)

		devA := connectDevice(t, nodeA.mqttPort, "rem-old", id)
		require.Eventually(t, func() bool {
			rec, rev := readPresenceKV(t, env.natsSrv.JetStream(), id)
			return rev > 0 && rec.Connected && rec.NodeID == "node-a"
		}, 3*time.Second, 20*time.Millisecond)

		require.NoError(t, nodeA.conn.Remove(id))
		require.Eventually(t, func() bool { return !devA.IsConnectionOpen() }, 3*time.Second, 20*time.Millisecond)

		// Immediately reconnect a brand-new owner on Node B BEFORE the 300ms follow-up runs!
		devB := connectDevice(t, nodeB.mqttPort, "rem-new", id)
		require.True(t, devB.IsConnectionOpen())

		// Wait past the 300ms follow-up cleanup timer.
		time.Sleep(500 * time.Millisecond)

		rec, rev := readPresenceKV(t, env.natsSrv.JetStream(), id)
		require.Greater(t, rev, uint64(0))
		require.True(t, rec.Connected)
		require.Equal(t, "node-b", rec.NodeID)
		require.True(t, devB.IsConnectionOpen())
	})

	t.Run("cross_node_remove_during_post_preconnect_preserves_route_and_retries", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		caller, owner := env.nodes[0], env.nodes[1]
		const id = "review3-remove-post-preconnect-cross"
		seedThingRow(t, env.db, id)

		paused, resume := make(chan struct{}), make(chan struct{})
		var release sync.Once
		defer release.Do(func() { close(resume) })
		owner.local.SetPostPreConnectHookForTest(func(info embed.SessionInfo) {
			if info.Username == id {
				close(paused)
				<-resume
			}
		})
		t.Cleanup(func() { owner.local.SetPostPreConnectHookForTest(nil) })

		type connectRes struct {
			cl  paho.Client
			err error
		}
		done := make(chan connectRes, 1)
		go func() {
			cl, err := tryConnectDevice(owner.mqttPort, id, id)
			done <- connectRes{cl, err}
		}()

		select {
		case <-paused:
		case <-time.After(2 * time.Second):
			t.Fatal("candidate did not reach post-OnPreConnect hook")
		}

		// Owner committed KV, caller sees it online, but physical session is not registered yet.
		require.Eventually(t, func() bool {
			on, _ := caller.conn.IsConnected(id)
			return on
		}, 2*time.Second, 10*time.Millisecond)

		// Remove must NOT delete the route when remote kick returns Found:false!
		err := caller.conn.Remove(id)
		require.Error(t, err)

		rec, rev := readPresenceKV(t, env.natsSrv.JetStream(), id)
		require.Greater(t, rev, uint64(0))
		require.True(t, rec.Connected)
		require.Equal(t, "node-b", rec.NodeID)

		// Resume handshake -> device finishes connecting and remains routable.
		release.Do(func() { close(resume) })
		res := <-done
		require.NoError(t, res.err)
		t.Cleanup(func() { res.cl.Disconnect(0) })
		require.True(t, res.cl.IsConnectionOpen())

		// Retry Remove now that physical session is live -> succeeds and cleans KV!
		require.NoError(t, caller.conn.Remove(id))
		require.Eventually(t, func() bool { return !res.cl.IsConnectionOpen() }, 3*time.Second, 20*time.Millisecond)
		presKV, err := env.natsSrv.JetStream().KeyValue(cluster.BucketPresence)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			_, gErr := presKV.Get(id)
			return errors.Is(gErr, nats.ErrKeyNotFound)
		}, 3*time.Second, 20*time.Millisecond)
	})

	t.Run("same_node_remove_during_post_preconnect_preserves_route_and_retries", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		owner := env.nodes[0]
		const id = "review3-remove-post-preconnect-local"
		seedThingRow(t, env.db, id)

		paused, resume := make(chan struct{}), make(chan struct{})
		var release sync.Once
		defer release.Do(func() { close(resume) })
		owner.local.SetPostPreConnectHookForTest(func(info embed.SessionInfo) {
			if info.Username == id {
				close(paused)
				<-resume
			}
		})
		t.Cleanup(func() { owner.local.SetPostPreConnectHookForTest(nil) })

		type connectRes struct {
			cl  paho.Client
			err error
		}
		done := make(chan connectRes, 1)
		go func() {
			cl, err := tryConnectDevice(owner.mqttPort, id, id)
			done <- connectRes{cl, err}
		}()

		select {
		case <-paused:
		case <-time.After(2 * time.Second):
			t.Fatal("candidate did not reach post-OnPreConnect hook")
		}

		// Local Remove while physical session is not registered yet must fail and preserve route!
		err := owner.conn.Remove(id)
		require.Error(t, err)
		rec, rev := readPresenceKV(t, env.natsSrv.JetStream(), id)
		require.Greater(t, rev, uint64(0))
		require.True(t, rec.Connected)

		// Resume handshake, then retry Remove -> kicks physical session and cleans KV!
		release.Do(func() { close(resume) })
		res := <-done
		require.NoError(t, res.err)
		t.Cleanup(func() { res.cl.Disconnect(0) })
		require.True(t, res.cl.IsConnectionOpen())

		require.NoError(t, owner.conn.Remove(id))
		require.Eventually(t, func() bool { return !res.cl.IsConnectionOpen() }, 3*time.Second, 20*time.Millisecond)
		presKV, err := env.natsSrv.JetStream().KeyValue(cluster.BucketPresence)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			_, gErr := presKV.Get(id)
			return errors.Is(gErr, nats.ErrKeyNotFound)
		}, 3*time.Second, 20*time.Millisecond)
	})
}

func TestReview3_CloseAllRequiresPositiveCloseOrOffline(t *testing.T) {
	t.Run("cross_node_closeall_during_post_preconnect_errors_then_retries", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		caller, owner := env.nodes[0], env.nodes[1]
		const id = "review3-closeall-post-preconnect-cross"
		seedThingRow(t, env.db, id)

		paused, resume := make(chan struct{}), make(chan struct{})
		var release sync.Once
		defer release.Do(func() { close(resume) })
		owner.local.SetPostPreConnectHookForTest(func(info embed.SessionInfo) {
			if info.Username == id {
				close(paused)
				<-resume
			}
		})
		t.Cleanup(func() { owner.local.SetPostPreConnectHookForTest(nil) })

		type connectRes struct {
			cl  paho.Client
			err error
		}
		done := make(chan connectRes, 1)
		go func() {
			cl, err := tryConnectDevice(owner.mqttPort, id, id)
			done <- connectRes{cl, err}
		}()

		select {
		case <-paused:
		case <-time.After(2 * time.Second):
			t.Fatal("candidate did not reach post-OnPreConnect hook")
		}
		require.Eventually(t, func() bool {
			on, _ := caller.conn.IsConnected(id)
			return on
		}, 2*time.Second, 10*time.Millisecond)

		// Unconfirmed kick while KV shows online/pending must return a retryable error.
		require.Error(t, caller.conn.CloseAll(id))

		// Resume handshake -> retry CloseAll -> positively closes physical session.
		release.Do(func() { close(resume) })
		res := <-done
		require.NoError(t, res.err)
		t.Cleanup(func() { res.cl.Disconnect(0) })
		require.True(t, res.cl.IsConnectionOpen())

		require.NoError(t, caller.conn.CloseAll(id))
		require.Eventually(t, func() bool { return !res.cl.IsConnectionOpen() }, 3*time.Second, 20*time.Millisecond)
		require.Eventually(t, func() bool {
			rec, _ := readPresenceKV(t, env.natsSrv.JetStream(), id)
			return !rec.Connected
		}, 3*time.Second, 20*time.Millisecond)

		// Confirmed offline -> repeated CloseAll succeeds idempotently.
		require.NoError(t, caller.conn.CloseAll(id))

		// Device may reconnect normally afterward.
		owner.local.SetPostPreConnectHookForTest(nil)
		reconn := connectDevice(t, owner.mqttPort, id, id)
		require.True(t, reconn.IsConnectionOpen())
	})

	t.Run("same_node_closeall_during_post_preconnect_errors_then_retries", func(t *testing.T) {
		env := startTwoNodeEnv(t, "dual")
		owner := env.nodes[0]
		const id = "review3-closeall-post-preconnect-local"
		seedThingRow(t, env.db, id)

		paused, resume := make(chan struct{}), make(chan struct{})
		var release sync.Once
		defer release.Do(func() { close(resume) })
		owner.local.SetPostPreConnectHookForTest(func(info embed.SessionInfo) {
			if info.Username == id {
				close(paused)
				<-resume
			}
		})
		t.Cleanup(func() { owner.local.SetPostPreConnectHookForTest(nil) })

		type connectRes struct {
			cl  paho.Client
			err error
		}
		done := make(chan connectRes, 1)
		go func() {
			cl, err := tryConnectDevice(owner.mqttPort, id, id)
			done <- connectRes{cl, err}
		}()

		select {
		case <-paused:
		case <-time.After(2 * time.Second):
			t.Fatal("candidate did not reach post-OnPreConnect hook")
		}

		// Local CloseAll while physical session is not registered yet must error.
		require.Error(t, owner.conn.CloseAll(id))

		// Resume handshake -> retry CloseAll succeeds and closes physical session.
		release.Do(func() { close(resume) })
		res := <-done
		require.NoError(t, res.err)
		t.Cleanup(func() { res.cl.Disconnect(0) })
		require.True(t, res.cl.IsConnectionOpen())

		require.NoError(t, owner.conn.CloseAll(id))
		require.Eventually(t, func() bool { return !res.cl.IsConnectionOpen() }, 3*time.Second, 20*time.Millisecond)
	})
}
