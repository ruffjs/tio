package cluster_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"testing"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"

	"ruff.io/tio/connector"
	"ruff.io/tio/connector/cluster"
	"ruff.io/tio/pkg/codec"
	"ruff.io/tio/pkg/protocol"
	"ruff.io/tio/pkg/uuid"
	"ruff.io/tio/shadow"
	"ruff.io/tio/thing"
)

func wireNodeCacheInvalidation(cc *cluster.Connector, sSvc shadow.Service, tSvc thing.Service) {
	if s, ok := sSvc.(interface{ SetCacheInvalidator(func(string)) }); ok {
		s.SetCacheInvalidator(func(thingID string) {
			cc.PublishCacheInvalidate("shadow", thingID, "")
		})
	}
	if t, ok := tSvc.(interface{ SetCacheInvalidator(func(string, string)) }); ok {
		t.SetCacheInvalidator(func(thingID, gatewayThingID string) {
			cc.PublishCacheInvalidate("thing", thingID, gatewayThingID)
		})
	}
	cc.OnCacheInvalidate(func(scope, thingID, gatewayThingID string) {
		switch scope {
		case "shadow":
			if s, ok := sSvc.(interface{ InvalidateLocalCache(string) }); ok {
				s.InvalidateLocalCache(thingID)
			}
		case "thing":
			if t, ok := tSvc.(interface{ InvalidateLocalCache(string, string) }); ok {
				t.InvalidateLocalCache(thingID, gatewayThingID)
			}
		case "all":
			if s, ok := sSvc.(interface{ InvalidateLocalCache(string) }); ok {
				s.InvalidateLocalCache(thingID)
			}
			if t, ok := tSvc.(interface{ InvalidateLocalCache(string, string) }); ok {
				t.InvalidateLocalCache(thingID, gatewayThingID)
			}
		}
	})
}

func TestStep2_CrossNodeKickRemoveAndStaleProtection(t *testing.T) {
	env := startTwoNodeEnv(t, "dual")
	nodeA, nodeB := env.nodes[0], env.nodes[1]

	const thingID = "lamp-kick-1"
	seedThingRow(t, env.db, thingID)

	// Connect on B, kick from A via Close.
	devB := connectDevice(t, nodeB.mqttPort, thingID, thingID)
	require.Eventually(t, func() bool {
		ok, _ := nodeA.conn.IsConnected(thingID)
		return ok
	}, 5*time.Second, 20*time.Millisecond)

	_, rev1 := readPresenceKV(t, env.natsSrv.JetStream(), thingID)

	require.NoError(t, nodeA.conn.Close(thingID))
	require.Eventually(t, func() bool {
		return !devB.IsConnectionOpen()
	}, 5*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool {
		okA, _ := nodeA.conn.IsConnected(thingID)
		okB, _ := nodeB.conn.IsConnected(thingID)
		return !okA && !okB && !readConnStatusDB(t, env.db, thingID).Connected
	}, 5*time.Second, 20*time.Millisecond)

	// Closing again returns ErrConnectionNotFound; CloseAll is idempotent.
	require.ErrorIs(t, nodeA.conn.Close(thingID), connector.ErrConnectionNotFound)
	require.NoError(t, nodeA.conn.CloseAll(thingID))

	// Reconnect on B (rev2 > rev1). A stale/retried kick targeting rev1 must NOT kill devB2!
	devB2 := connectDevice(t, nodeB.mqttPort, thingID, thingID)
	require.Eventually(t, func() bool {
		rec, rev := readPresenceKV(t, env.natsSrv.JetStream(), thingID)
		return rec.Connected && rec.NodeID == "node-b" && rev > rev1
	}, 5*time.Second, 20*time.Millisecond)

	staleKick, err := json.Marshal(map[string]any{
		"action":     "kick",
		"thingId":    thingID,
		"originNode": "node-a",
		"rev":        rev1,
		"closeAll":   true,
	})
	require.NoError(t, err)
	rep, err := nodeA.bridge.AppConn().Request("$tio.node.node-b.ctrl", staleKick, 2*time.Second)
	require.NoError(t, err)
	var kr struct {
		Found bool `json:"found"`
	}
	require.NoError(t, json.Unmarshal(rep.Data, &kr))
	require.False(t, kr.Found, "stale kick with obsolete rev must not kick newer owner")
	time.Sleep(150 * time.Millisecond)
	require.True(t, devB2.IsConnectionOpen(), "newer owner must stay connected after stale kick")

	// Cross-node Remove cleans up connection and TIO_PRESENCE (no presence retained in TIO_RETAINED).
	require.NoError(t, nodeA.conn.Remove(thingID))
	require.Eventually(t, func() bool {
		return !devB2.IsConnectionOpen()
	}, 5*time.Second, 20*time.Millisecond)

	kvPres, err := env.natsSrv.JetStream().KeyValue(cluster.BucketPresence)
	require.NoError(t, err)
	kvRet, err := env.natsSrv.JetStream().KeyValue(cluster.BucketRetained)
	require.NoError(t, err)
	presRetKey := cluster.EncodeRetainedKey(connector.TopicPresence(thingID))

	require.Eventually(t, func() bool {
		_, errP := kvPres.Get(thingID)
		return errors.Is(errP, nats.ErrKeyNotFound)
	}, 5*time.Second, 50*time.Millisecond)
	_, errR := kvRet.Get(presRetKey)
	require.ErrorIs(t, errR, nats.ErrKeyNotFound, "cluster mode must not store presence in TIO_RETAINED")

	// Guarded Remove cleanup: if a thing immediately reconnects after Remove,
	// the delayed cleanup pass must NOT wipe the new owner's TIO_PRESENCE!
	const fastID = "lamp-remove-reconnect"
	seedThingRow(t, env.db, fastID)
	devOld := connectDevice(t, nodeB.mqttPort, fastID, fastID)
	require.Eventually(t, func() bool {
		ok, _ := nodeA.conn.IsConnected(fastID)
		return ok
	}, 5*time.Second, 20*time.Millisecond)

	require.NoError(t, nodeA.conn.Remove(fastID))
	require.Eventually(t, func() bool { return !devOld.IsConnectionOpen() }, 5*time.Second, 20*time.Millisecond)

	// Reconnect immediately (within the 300ms follow-up cleanup window).
	devNew := connectDevice(t, nodeB.mqttPort, fastID, fastID)
	require.Eventually(t, func() bool {
		rec, err := kvPres.Get(fastID)
		if err != nil {
			return false
		}
		var pr cluster.PresenceRecord
		return json.Unmarshal(rec.Value(), &pr) == nil && pr.Connected && pr.NodeID == "node-b"
	}, 5*time.Second, 20*time.Millisecond)

	// Wait past the follow-up cleanup delay and assert new owner is intact!
	time.Sleep(500 * time.Millisecond)
	require.True(t, devNew.IsConnectionOpen())
	rec, _ := readPresenceKV(t, env.natsSrv.JetStream(), fastID)
	require.True(t, rec.Connected)
	require.Equal(t, "node-b", rec.NodeID)
	_, err = kvRet.Get(cluster.EncodeRetainedKey(connector.TopicPresence(fastID)))
	require.ErrorIs(t, err, nats.ErrKeyNotFound, "cluster mode must not write presence to TIO_RETAINED")
}

func TestStep2_CrossNodeDirectMethod_LegacyAndSimple_JSONAndCBOR(t *testing.T) {
	env := startTwoNodeEnv(t, "dual")
	nodeA, nodeB := env.nodes[0], env.nodes[1]

	jsonCodec, err := codec.New("json")
	require.NoError(t, err)
	cborCodec, err := codec.New("cbor")
	require.NoError(t, err)

	baseSubsA := nodeA.bridge.AppConn().NumSubscriptions()
	baseSubsB := nodeB.bridge.AppConn().NumSubscriptions()

	thingSvcA := thing.NewSvc(thing.NewThingRepo(env.db), uuid.New(), nodeA.shadowSvc, nodeA.conn)
	thingSvcB := thing.NewSvc(thing.NewThingRepo(env.db), uuid.New(), nodeB.shadowSvc, nodeB.conn)
	profilesA := thing.DeviceProfiles{Service: thingSvcA, DefaultCodec: "json", Mode: "dual"}
	profilesB := thing.DeviceProfiles{Service: thingSvcB, DefaultCodec: "json", Mode: "dual"}

	legA := shadow.NewMethodHandler(nodeA.conn, jsonCodec, profilesA)
	legB := shadow.NewMethodHandler(nodeB.conn, jsonCodec, profilesB)
	require.NoError(t, legA.InitMethodHandler(t.Context()))
	require.NoError(t, legB.InitMethodHandler(t.Context()))

	simA, err := protocol.NewSimpleHandler(nodeA.conn, jsonCodec, nodeA.shadowSvc, profilesA)
	require.NoError(t, err)
	t.Cleanup(simA.Stop)
	require.NoError(t, simA.Start(t.Context()))

	simB, err := protocol.NewSimpleHandler(nodeB.conn, jsonCodec, nodeB.shadowSvc, profilesB)
	require.NoError(t, err)
	t.Cleanup(simB.Stop)
	require.NoError(t, simB.Start(t.Context()))

	routerA := &protocol.MethodRouter{Profiles: profilesA, Legacy: legA, Simple: simA}
	routerB := &protocol.MethodRouter{Profiles: profilesB, Legacy: legB, Simple: simB}

	cases := []struct {
		name     string
		thingID  string
		proto    string
		encoding string
		c        codec.Codec
	}{
		{"legacy_json", "m-leg-json", "legacy", "json", jsonCodec},
		{"legacy_cbor", "m-leg-cbor", "legacy", "cbor", cborCodec},
		{"simple_json", "m-sim-json", "simple", "json", jsonCodec},
		{"simple_cbor", "m-sim-cbor", "simple", "cbor", cborCodec},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			thing.ResetDeviceProfileCache()
			_, err := thingSvcA.Create(t.Context(), thing.Thing{
				Id:              tc.thingID,
				Enabled:         true,
				AuthType:        "password",
				AuthValue:       "public",
				MessageProtocol: tc.proto,
				PayloadEncoding: tc.encoding,
			}, nil, false)
			require.NoError(t, err)

			// Device connects to node B.
			devB := connectDevice(t, nodeB.mqttPort, tc.thingID, tc.thingID)
			if tc.proto == "legacy" {
				reqTopic := shadow.TopicMethodRequest(tc.thingID, "echo")
				respTopic := shadow.TopicMethodResponse(tc.thingID, "echo")
				tok := devB.Subscribe(reqTopic, 1, func(cl paho.Client, m paho.Message) {
					var req shadow.MethodReq
					if err := tc.c.Unmarshal(m.Payload(), &req); err != nil {
						return
					}
					respBytes, err := tc.c.Marshal(shadow.MethodResp{
						ClientToken: req.ClientToken,
						Code:        200,
						Data:        map[string]any{"echo": req.Data, "proto": "legacy"},
					})
					if err != nil {
						return
					}
					// Also publish a duplicate response (simulating QoS 1 retry) and a stale unknown token!
					cl.Publish(respTopic, 1, false, respBytes)
					cl.Publish(respTopic, 1, false, respBytes)
					staleBytes, _ := tc.c.Marshal(shadow.MethodResp{ClientToken: "stale-old-token", Code: 200})
					cl.Publish(respTopic, 1, false, staleBytes)
				})
				require.True(t, tok.WaitTimeout(5*time.Second))
				require.NoError(t, tok.Error())
			} else {
				reqTopic := protocol.TopicDown(tc.thingID, protocol.TypeMethodReq)
				respTopic := protocol.TopicUp(tc.thingID, protocol.TypeMethodResp)
				tok := devB.Subscribe(reqTopic, 1, func(cl paho.Client, m paho.Message) {
					var req protocol.MethodReq
					if err := tc.c.Unmarshal(m.Payload(), &req); err != nil {
						return
					}
					respBytes, err := tc.c.Marshal(protocol.MethodResp{
						ID:   req.ID,
						Code: 200,
						Data: map[string]any{"echo": req.Data, "proto": "simple"},
					})
					if err != nil {
						return
					}
					cl.Publish(respTopic, 1, false, respBytes)
					cl.Publish(respTopic, 1, false, respBytes)
					staleBytes, _ := tc.c.Marshal(protocol.MethodResp{ID: "stale-old-token", Code: 200})
					cl.Publish(respTopic, 1, false, staleBytes)
				})
				require.True(t, tok.WaitTimeout(5*time.Second))
				require.NoError(t, tok.Error())
			}

			require.Eventually(t, func() bool {
				okA, _ := nodeA.conn.IsConnected(tc.thingID)
				okB, _ := nodeB.conn.IsConnected(tc.thingID)
				return okA && okB
			}, 5*time.Second, 20*time.Millisecond)

			// 1. Cross-node call: HTTP hits node A -> forwarded to device on node B -> directed reply via $tio.node.node-a.mresp!
			respA, err := routerA.InvokeMethod(t.Context(), shadow.MethodReqMsg{
				ThingId:     tc.thingID,
				Method:      "echo",
				RespTimeout: 5,
				Req:         shadow.MethodReq{ClientToken: shadow.NewClientToken(), Data: "from-A"},
			})
			require.NoError(t, err)
			require.Equal(t, 200, respA.Code)
			mA, ok := respA.Data.(map[string]any)
			require.True(t, ok)
			require.Equal(t, "from-A", mA["echo"])
			require.Equal(t, tc.proto, mA["proto"])

			// 2. Local call on node B still works directly without remote hops!
			respB, err := routerB.InvokeMethod(t.Context(), shadow.MethodReqMsg{
				ThingId:     tc.thingID,
				Method:      "echo",
				RespTimeout: 5,
				Req:         shadow.MethodReq{ClientToken: shadow.NewClientToken(), Data: "from-B"},
			})
			require.NoError(t, err)
			require.Equal(t, 200, respB.Code)
			mB, ok := respB.Data.(map[string]any)
			require.True(t, ok)
			require.Equal(t, "from-B", mB["echo"])
		})
	}

	require.Equal(t, baseSubsA, nodeA.bridge.AppConn().NumSubscriptions())
	require.Equal(t, baseSubsB, nodeB.bridge.AppConn().NumSubscriptions())
}

func TestStep2_ShadowAndThingCacheInvalidationAcrossNodes(t *testing.T) {
	env := startTwoNodeEnv(t, "dual")
	nodeA, nodeB := env.nodes[0], env.nodes[1]

	thingSvcA := thing.NewSvc(thing.NewThingRepo(env.db), uuid.New(), nodeA.shadowSvc, nodeA.conn)
	thingSvcB := thing.NewSvc(thing.NewThingRepo(env.db), uuid.New(), nodeB.shadowSvc, nodeB.conn)
	wireNodeCacheInvalidation(nodeA.conn, nodeA.shadowSvc, thingSvcA)
	wireNodeCacheInvalidation(nodeB.conn, nodeB.shadowSvc, thingSvcB)

	const thingID = "cache-inv-1"
	_, err := thingSvcA.Create(t.Context(), thing.Thing{
		Id:        thingID,
		Enabled:   true,
		AuthType:  "password",
		AuthValue: "pass-v1",
	}, shadow.TagsValue{"zone": "a"}, false)
	require.NoError(t, err)

	// Populate both shadow cache and thing cache on node A.
	sA1, ok := nodeA.shadowSvc.GetFromCache(thingID)
	require.True(t, ok)
	require.True(t, sA1.Enabled)
	require.Equal(t, "a", sA1.Tags["zone"])
	thA1, err := thingSvcA.Get(t.Context(), thingID)
	require.NoError(t, err)
	require.Equal(t, "pass-v1", thA1.AuthValue)

	// Mutate shadow desired & tags on node B -> node A's shadow cache must invalidate!
	_, err = nodeB.shadowSvc.SetDesired(t.Context(), thingID, shadow.StateReq{
		State: shadow.StateDR{Desired: shadow.StateValue{"brightness": 88}},
	})
	require.NoError(t, err)
	require.NoError(t, nodeB.shadowSvc.SetTag(t.Context(), thingID, shadow.TagsReq{
		Tags: shadow.TagsValue{"zone": "b"},
	}))

	require.Eventually(t, func() bool {
		sA, ok := nodeA.shadowSvc.GetFromCache(thingID)
		if !ok {
			return false
		}
		return sA.Tags["zone"] == "b" && fmt.Sprint(sA.State.Desired["brightness"]) == "88"
	}, 5*time.Second, 20*time.Millisecond)

	// Disable thing & change password on node B -> node A's thingCache and shadowCache must invalidate!
	require.NoError(t, thingSvcB.UpdateAuthValue(t.Context(), thingID, "pass-v2"))
	require.NoError(t, thingSvcB.Update(t.Context(), thingID, thing.ThingPatch{Enabled: new(false)}))

	require.Eventually(t, func() bool {
		thA, err := thingSvcA.Get(context.Background(), thingID)
		if err != nil || thA.AuthValue != "pass-v2" || thA.Enabled {
			return false
		}
		sA, ok := nodeA.shadowSvc.GetFromCache(thingID)
		return ok && !sA.Enabled
	}, 5*time.Second, 20*time.Millisecond)
}

func TestStep2_RetainedSyncDeleteAndStartupReplay(t *testing.T) {
	hub, natsURL := startSharedNATS(t)
	db := openTestDB(t)
	nodeA := startClusterNode(t, natsURL, db, "node-a", "dual")
	nodeB := startClusterNode(t, natsURL, db, "node-b", "dual")

	// 1. Server PublishRetained on A -> mirrored to B.
	const topicSrv = "custom/retained/status"
	require.NoError(t, nodeA.conn.PublishRetained(topicSrv, []byte("hello-v1")))

	// Wait until KV has it and B mirrors it, then subscribe on B.
	kvRet, err := hub.JetStream().KeyValue(cluster.BucketRetained)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		_, err := kvRet.Get(cluster.EncodeRetainedKey(topicSrv))
		return err == nil
	}, 5*time.Second, 20*time.Millisecond)
	time.Sleep(100 * time.Millisecond)

	subClientB := connectDevice(t, nodeB.mqttPort, "$biz-ret-1", "$biz")
	chB := subscribeChan(t, subClientB, topicSrv)
	select {
	case got := <-chB:
		require.Equal(t, "hello-v1", got)
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for synced retained message on B")
	}

	// 2. Delete retained on A (empty payload) -> removed from B too!
	require.NoError(t, nodeA.conn.PublishRetained(topicSrv, nil))
	require.Eventually(t, func() bool {
		_, err := kvRet.Get(cluster.EncodeRetainedKey(topicSrv))
		return errors.Is(err, nats.ErrKeyNotFound)
	}, 5*time.Second, 20*time.Millisecond)
	time.Sleep(100 * time.Millisecond)

	subClientB2 := connectDevice(t, nodeB.mqttPort, "$biz-ret-2", "$biz")
	chB2 := subscribeChan(t, subClientB2, topicSrv)
	select {
	case unexpected := <-chB2:
		t.Fatalf("deleted retained message was still delivered on B: %q", unexpected)
	case <-time.After(200 * time.Millisecond):
	}

	// 3. MQTT client retained publish on A -> synced to B and replayed on newly joining node C!
	const topicClient = "tio/lamp-ret/custom/cfg"
	pubA := connectDevice(t, nodeA.mqttPort, "$biz-pub-a", "$biz")
	ptok := pubA.Publish(topicClient, 1, true, "cfg-v2")
	require.True(t, ptok.WaitTimeout(5*time.Second))
	require.NoError(t, ptok.Error())

	// Also connect a regular thing on A and confirm cluster mode does NOT write
	// presence retained into TIO_RETAINED (online snapshots live in TIO_PRESENCE).
	seedThingRow(t, db, "lamp-ret")
	_ = connectDevice(t, nodeA.mqttPort, "lamp-ret", "lamp-ret")

	require.Eventually(t, func() bool {
		_, err1 := kvRet.Get(cluster.EncodeRetainedKey(topicClient))
		ok, _ := nodeB.conn.IsConnected("lamp-ret")
		return err1 == nil && ok
	}, 5*time.Second, 20*time.Millisecond)
	_, errPresRet := kvRet.Get(cluster.EncodeRetainedKey(connector.TopicPresence("lamp-ret")))
	require.ErrorIs(t, errPresRet, nats.ErrKeyNotFound, "cluster mode must not store presence in TIO_RETAINED")

	// Start node C AFTER retained messages exist -> must replay business retained
	// immediately on startup and NOT replay any legacy presence retained!
	nodeC := startClusterNode(t, natsURL, db, "node-c", "dual")
	subC := connectDevice(t, nodeC.mqttPort, "$biz-ret-c", "$biz")
	chCfgC := subscribeChan(t, subC, topicClient)
	chPresC := subscribeChan(t, subC, connector.TopicPresence("lamp-ret"))

	select {
	case got := <-chCfgC:
		require.Equal(t, "cfg-v2", got)
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for startup replayed client retained message on C")
	}
	select {
	case unexpected := <-chPresC:
		t.Fatalf("unexpected legacy retained presence replayed on C: %q", unexpected)
	case <-time.After(200 * time.Millisecond):
	}

	// Delete client retained message via MQTT on A -> deleted on C too.
	dtok := pubA.Publish(topicClient, 1, true, []byte{})
	require.True(t, dtok.WaitTimeout(5*time.Second))
	require.NoError(t, dtok.Error())
	require.Eventually(t, func() bool {
		_, err := kvRet.Get(cluster.EncodeRetainedKey(topicClient))
		return errors.Is(err, nats.ErrKeyNotFound)
	}, 5*time.Second, 20*time.Millisecond)
	time.Sleep(100 * time.Millisecond)

	subC2 := connectDevice(t, nodeC.mqttPort, "$biz-ret-c2", "$biz")
	chCfgC2 := subscribeChan(t, subC2, topicClient)
	select {
	case unexpected := <-chCfgC2:
		t.Fatalf("deleted client retained message was still delivered on C: %q", unexpected)
	case <-time.After(200 * time.Millisecond):
	}
}
