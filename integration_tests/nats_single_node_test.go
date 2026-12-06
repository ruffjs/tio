//go:build integration

package integration_tests

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/nats-io/nats.go"
	"github.com/stretchr/testify/require"

	"ruff.io/tio/auth"
	"ruff.io/tio/config"
	tioconnector "ruff.io/tio/connector"
	"ruff.io/tio/connector/mqtt/embed"
	mq "ruff.io/tio/internal/mqtttest"
	"ruff.io/tio/pkg/model"
	"ruff.io/tio/pkg/protocol"
	rest "ruff.io/tio/pkg/restapi"
	"ruff.io/tio/shadow"
)

func newSuperClient(ctx context.Context, name string) *mq.DeviceClient {
	return mq.NewDeviceClient(
		fmt.Sprintf("tcp://127.0.0.1:%d", mqttPort()),
		name,
		cfg.Connector.MqttBroker.SuperUsers[0].Name,
		cfg.Connector.MqttBroker.SuperUsers[0].Password,
	)
}

func deviceDownTopic(thingId, legacySuffix string) string {
	if cfg.Protocol.Mode == "simple" {
		return protocol.TopicDown(thingId, protocol.TypeShadowDesired)
	}
	return "$iothub/things/" + thingId + "/" + legacySuffix
}

func TestPasswordAuth(t *testing.T) {
	thingId := ID()
	crateThing(thingId)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client := newThingMqttClient(ctx, thingId, "test-password")
	err := client.Connect(ctx)
	require.NoError(t, err, "device with valid password should connect")
	client.Disconnect()
}

func TestInvalidPasswordRejected(t *testing.T) {
	thingId := ID()
	crateThing(thingId)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client := newThingMqttClient(ctx, thingId, "wrong-password")
	err := client.Connect(ctx)
	require.Error(t, err, "device with wrong password should be rejected")
}

func TestCrossThingAccessDenied(t *testing.T) {
	thingA := ID()
	thingB := ID()
	crateThing(thingA)
	crateThing(thingB)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	clientA := newThingMqttClient(ctx, thingA, "test-password")
	err := clientA.Connect(ctx)
	require.NoError(t, err)
	defer clientA.Disconnect()

	received := int32(0)
	topic := shadow.TopicDeltaStateOf(thingB)
	if cfg.Protocol.Mode == "simple" {
		topic = protocol.TopicDown(thingB, protocol.TypeShadowDesired)
	}
	err = clientA.Subscribe(topic, 0, func(_ mqtt.Client, m mqtt.Message) {
		atomic.AddInt32(&received, 1)
	})
	require.NoError(t, err)

	payload, _ := json.Marshal(shadow.DeltaStateNotice{
		Version: 1,
		State:   shadow.StateValue{"on": true},
	}, json.Deterministic(true), json.FormatNilMapAsNull(true), json.FormatNilSliceAsNull(true))
	require.NoError(t, mqttBroker.PublishReliable(topic, payload))

	time.Sleep(500 * time.Millisecond)
	require.Equal(t, int32(0), atomic.LoadInt32(&received), "thing A should not receive thing B's messages")
}

func TestQoS1Delivery(t *testing.T) {
	thingId := ID()
	crateThing(thingId)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client := newThingMqttClient(ctx, thingId, "test-password")
	err := client.Connect(ctx)
	require.NoError(t, err)
	defer client.Disconnect()

	received := make(chan []byte, 1)
	topic := deviceDownTopic(thingId, "test/delivery")
	err = client.Subscribe(topic, 1, func(_ mqtt.Client, m mqtt.Message) {
		received <- m.Payload()
	})
	require.NoError(t, err)

	time.Sleep(100 * time.Millisecond)

	payload := []byte(`{"hello":"qos1"}`)
	require.NoError(t, mqttBroker.PublishReliable(topic, payload))

	select {
	case msg := <-received:
		require.Equal(t, payload, msg)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for QoS 1 message")
	}
}

func TestRetainedDelivery(t *testing.T) {
	thingId := ID()
	crateThing(thingId)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	topic := deviceDownTopic(thingId, "test/retained")
	payload := []byte(`{"retained":true}`)
	require.NoError(t, mqttBroker.PublishRetained(topic, payload))

	time.Sleep(200 * time.Millisecond)

	client := newThingMqttClient(ctx, thingId, "test-password")
	err := client.Connect(ctx)
	require.NoError(t, err)
	defer client.Disconnect()

	received := make(chan []byte, 1)
	err = client.Subscribe(topic, 1, func(_ mqtt.Client, m mqtt.Message) {
		received <- m.Payload()
	})
	require.NoError(t, err)

	select {
	case msg := <-received:
		require.Equal(t, payload, msg)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for retained message")
	}
}

func TestRetainedClear(t *testing.T) {
	thingId := ID()
	crateThing(thingId)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	topic := deviceDownTopic(thingId, "test/retained-clear")
	payload := []byte(`{"retained":true}`)
	require.NoError(t, mqttBroker.PublishRetained(topic, payload))
	time.Sleep(100 * time.Millisecond)

	require.NoError(t, mqttBroker.PublishRetained(topic, []byte{}))
	time.Sleep(200 * time.Millisecond)

	client := newThingMqttClient(ctx, thingId, "test-password")
	err := client.Connect(ctx)
	require.NoError(t, err)
	defer client.Disconnect()

	received := int32(0)
	err = client.Subscribe(topic, 1, func(_ mqtt.Client, m mqtt.Message) {
		if len(m.Payload()) > 0 {
			atomic.AddInt32(&received, 1)
		}
	})
	require.NoError(t, err)

	time.Sleep(500 * time.Millisecond)
	require.Equal(t, int32(0), atomic.LoadInt32(&received), "retained message should have been cleared")
}

func TestBroadcastSubscribe(t *testing.T) {
	thingId := ID()
	crateThing(thingId)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	obsA := ID()
	obsB := ID()
	crateThing(obsA)
	crateThing(obsB)

	clientA := newSuperClient(ctx, obsA+"-obs")
	err := clientA.Connect(ctx)
	require.NoError(t, err)
	defer clientA.Disconnect()

	clientB := newSuperClient(ctx, obsB+"-obs")
	err = clientB.Connect(ctx)
	require.NoError(t, err)
	defer clientB.Disconnect()

	topic := deviceDownTopic(thingId, "test/broadcast")

	var receivedA, receivedB int32
	err = clientA.Subscribe(topic, 0, func(_ mqtt.Client, m mqtt.Message) {
		atomic.AddInt32(&receivedA, 1)
	})
	require.NoError(t, err)
	err = clientB.Subscribe(topic, 0, func(_ mqtt.Client, m mqtt.Message) {
		atomic.AddInt32(&receivedB, 1)
	})
	require.NoError(t, err)

	time.Sleep(100 * time.Millisecond)

	payload := []byte(`{"broadcast":true}`)
	require.NoError(t, mqttBroker.PublishReliable(topic, payload))

	require.Eventually(t, func() bool {
		return atomic.LoadInt32(&receivedA) >= 1
	}, 5*time.Second, 50*time.Millisecond, "subscriber A should receive broadcast")
	require.Eventually(t, func() bool {
		return atomic.LoadInt32(&receivedB) >= 1
	}, 5*time.Second, 50*time.Millisecond, "subscriber B should receive broadcast")
}

func TestQueueSubscribe(t *testing.T) {
	thingId := ID()
	crateThing(thingId)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client := newThingMqttClient(ctx, thingId, "test-password")
	err := client.Connect(ctx)
	require.NoError(t, err)
	defer client.Disconnect()

	topic := deviceDownTopic(thingId, "test/queue")

	received := int32(0)
	err = client.Subscribe(topic, 0, func(_ mqtt.Client, m mqtt.Message) {
		atomic.AddInt32(&received, 1)
	})
	require.NoError(t, err)

	time.Sleep(100 * time.Millisecond)

	for i := range 5 {
		payload := []byte(fmt.Sprintf(`{"msg":%d}`, i))
		require.NoError(t, mqttBroker.PublishReliable(topic, payload))
	}

	require.Eventually(t, func() bool {
		return atomic.LoadInt32(&received) >= 5
	}, 5*time.Second, 50*time.Millisecond, "all messages should be received")
}

func TestShadowSetDesiredAcceptance(t *testing.T) {
	skipIfNotLegacy(t)
	thingId := ID()
	crateThing(thingId)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	client := newThingMqttClient(ctx, thingId, "test-password")
	err := client.Connect(ctx)
	require.NoError(t, err)
	defer client.Disconnect()

	deltaReceived := make(chan struct{}, 1)
	err = client.Subscribe(shadow.TopicDeltaStateOf(thingId), 0, func(_ mqtt.Client, m mqtt.Message) {
		var notice shadow.DeltaStateNotice
		err := testCodec.Unmarshal(m.Payload(), &notice)
		if err == nil && notice.State["color"] == "blue" {
			select {
			case deltaReceived <- struct{}{}:
			default:
			}
		}
	})
	require.NoError(t, err)

	time.Sleep(100 * time.Millisecond)

	body := strings.NewReader(`{
		"clientToken": "test-token-desired",
		"state": {
			"desired": {
				"color": "blue"
			}
		}
	}`)
	req, _ := http.NewRequest(http.MethodPut,
		fmt.Sprintf("%s/api/v1/things/%s/shadows/default/state/desired", httpSvr.URL, thingId), body)
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpSvr.Client().Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var respBody rest.Resp[any]
	err = json.UnmarshalRead(resp.Body, &respBody)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, respBody.Code)

	select {
	case <-deltaReceived:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for delta state notification")
	}
}

func TestShadowSetReportedAcceptance(t *testing.T) {
	skipIfNotLegacy(t)
	thingId := ID()
	crateThing(thingId)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	client := newThingMqttClient(ctx, thingId, "test-password")
	err := client.Connect(ctx)
	require.NoError(t, err)
	defer client.Disconnect()

	acceptedReceived := make(chan struct{}, 1)
	err = client.Subscribe(shadow.TopicUpdateAcceptedOf(thingId), 1, func(_ mqtt.Client, m mqtt.Message) {
		var resp shadow.StateAcceptedResp
		err := testCodec.Unmarshal(m.Payload(), &resp)
		if err == nil && resp.ClientToken == "test-token-reported" {
			select {
			case acceptedReceived <- struct{}{}:
			default:
			}
		}
	})
	require.NoError(t, err)

	time.Sleep(100 * time.Millisecond)

	stateReq := shadow.StateReq{
		ClientToken: "test-token-reported",
		State: shadow.StateDR{
			Reported: shadow.StateValue{"temperature": 25},
		},
	}
	stateReqBytes, _ := testCodec.Marshal(stateReq)
	err = client.Publish(shadow.TopicUpdateOf(thingId), 1, false, stateReqBytes)
	require.NoError(t, err)

	select {
	case <-acceptedReceived:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for accepted notification")
	}
}

func TestPresenceConnectDisconnect(t *testing.T) {
	thingId := ID()
	crateThing(thingId)
	assertConnected := func(connected bool) {
		t.Helper()
		require.Eventually(t, func() bool {
			page, err := shadowSvc.Query(context.Background(), model.PageQuery{PageIndex: 1, PageSize: 20},
				"select thingId, connected from shadow where thingId = '"+thingId+"'")
			return err == nil && len(page.Content) == 1 &&
				page.Content[0].(map[string]any)["connected"] == connected
		}, 2*time.Second, 20*time.Millisecond, "shadow query connected=%v", connected)

		resp, err := httpSvr.Client().Get(httpSvr.URL + "/api/v1/things/" + thingId + "/shadows/default")
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var body rest.Resp[shadow.ShadowWithStatus]
		require.NoError(t, json.UnmarshalRead(resp.Body, &body, json.RejectUnknownMembers(true)))
		require.NotNil(t, body.Data.Connected)
		require.Equal(t, connected, *body.Data.Connected)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	connectReceived := make(chan struct{}, 1)
	disconnectReceived := make(chan struct{}, 1)
	handlePresencePayload := func(payload []byte) {
		var evt tioconnector.PresenceEvent
		if err := testCodec.Unmarshal(payload, &evt); err != nil {
			return
		}
		if evt.EventType == tioconnector.EventConnected {
			select {
			case connectReceived <- struct{}{}:
			default:
			}
		} else if evt.EventType == tioconnector.EventDisconnected {
			select {
			case disconnectReceived <- struct{}{}:
			default:
			}
		}
	}

	if mqttBroker.PresenceTopicsPolicy() == config.PresenceTopicsLegacy {
		observerId := ID()
		crateThing(observerId)
		observer := newSuperClient(ctx, observerId+"-obs")
		err := observer.Connect(ctx)
		require.NoError(t, err)
		defer observer.Disconnect()

		presenceTopic := tioconnector.TopicPresenceEvent(thingId)
		err = observer.Subscribe(presenceTopic, 1, func(_ mqtt.Client, m mqtt.Message) {
			handlePresencePayload(m.Payload())
		})
		require.NoError(t, err)
		time.Sleep(100 * time.Millisecond)
	} else {
		// In simple auto mode, MQTT presence topics are disabled; observe via NATS tio.{id}.presence.
		nc := bridgeAppConn(t)
		sub, err := nc.Subscribe("tio."+thingId+".presence", func(m *nats.Msg) {
			handlePresencePayload(m.Data)
		})
		require.NoError(t, err)
		defer sub.Unsubscribe()
		require.NoError(t, nc.Flush())
	}

	device := newThingMqttClient(ctx, thingId, "test-password")
	err := device.Connect(ctx)
	require.NoError(t, err)

	select {
	case <-connectReceived:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for connect presence event")
	}
	assertConnected(true)

	device.Disconnect()

	select {
	case <-disconnectReceived:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for disconnect presence event")
	}
	assertConnected(false)
}

func TestMultiplePresenceSubscribers(t *testing.T) {
	thingId := ID()
	crateThing(thingId)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	obsA := ID()
	obsB := ID()
	crateThing(obsA)
	crateThing(obsB)

	brokerPort := mqttPort()
	presenceTopic := tioconnector.TopicPresenceEvent(thingId)
	if mqttBroker.PresenceTopicsPolicy() != config.PresenceTopicsLegacy {
		// In simple mode, opt into PresenceTopics="event" on a dedicated broker
		// to verify multiple superuser MQTT subscribers on tio/{id}/presence.
		brokerPort = freePort()
		evBroker := embed.InitBroker(embed.Options{
			TcpPort:        brokerPort,
			Storage:        config.InnerMqttStorage{Type: "none"},
			Codec:          testCodec,
			ProtocolMode:   cfg.Protocol.Mode,
			PresenceTopics: config.PresenceTopicsEvent,
		})
		authzFn := auth.AuthzMqttClient(ctx, cfg.Connector.MqttBroker.SuperUsers, thingSvc, nil,
			cfg.Auth.AllowPasswordBootstrap)
		aclFn := auth.TopicAcl(thingSvc, cfg.Connector.MqttBroker.SuperUsers, cfg.Protocol.Mode)
		require.NoError(t, evBroker.ConfigureAuth(authzFn, aclFn))
		require.NoError(t, evBroker.Prepare(ctx))
		require.NoError(t, evBroker.Start(ctx))
		defer evBroker.Shutdown()
		presenceTopic = tioconnector.TopicSimplePresence(thingId)
	}

	brokerURL := fmt.Sprintf("tcp://127.0.0.1:%d", brokerPort)
	clientA := mq.NewDeviceClient(brokerURL, obsA+"-obsA",
		cfg.Connector.MqttBroker.SuperUsers[0].Name, cfg.Connector.MqttBroker.SuperUsers[0].Password)
	err := clientA.Connect(ctx)
	require.NoError(t, err)
	defer clientA.Disconnect()

	clientB := mq.NewDeviceClient(brokerURL, obsB+"-obsB",
		cfg.Connector.MqttBroker.SuperUsers[0].Name, cfg.Connector.MqttBroker.SuperUsers[0].Password)
	err = clientB.Connect(ctx)
	require.NoError(t, err)
	defer clientB.Disconnect()

	var receivedA, receivedB int32

	err = clientA.Subscribe(presenceTopic, 1, func(_ mqtt.Client, m mqtt.Message) {
		if m.Retained() {
			return
		}
		atomic.AddInt32(&receivedA, 1)
	})
	require.NoError(t, err)
	err = clientB.Subscribe(presenceTopic, 1, func(_ mqtt.Client, m mqtt.Message) {
		if m.Retained() {
			return
		}
		atomic.AddInt32(&receivedB, 1)
	})
	require.NoError(t, err)

	time.Sleep(100 * time.Millisecond)

	device := mq.NewDeviceClient(brokerURL, thingId, thingId, "test-password")
	err = device.Connect(ctx)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		return atomic.LoadInt32(&receivedA) >= 1
	}, 5*time.Second, 50*time.Millisecond, "subscriber A should receive presence event")
	require.Eventually(t, func() bool {
		return atomic.LoadInt32(&receivedB) >= 1
	}, 5*time.Second, 50*time.Millisecond, "subscriber B should receive presence event")

	device.Disconnect()
}

func TestWildcardSubscription(t *testing.T) {
	if cfg.Protocol.Mode == "simple" {
		t.Skip("simple protocol intentionally rejects device wildcard subscriptions")
	}
	thingId := ID()
	crateThing(thingId)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client := newThingMqttClient(ctx, thingId, "test-password")
	err := client.Connect(ctx)
	require.NoError(t, err)
	defer client.Disconnect()

	var mu sync.Mutex
	receivedTopics := make(map[string]bool)

	err = client.Subscribe("$iothub/things/"+thingId+"/wildcard-test/#", 0, func(_ mqtt.Client, m mqtt.Message) {
		mu.Lock()
		receivedTopics[m.Topic()] = true
		mu.Unlock()
	})
	require.NoError(t, err)

	time.Sleep(100 * time.Millisecond)

	payload := []byte(`{"test":true}`)
	require.NoError(t, mqttBroker.Publish("$iothub/things/"+thingId+"/wildcard-test", payload))
	require.NoError(t, mqttBroker.Publish("$iothub/things/"+thingId+"/wildcard-test/sub", payload))

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return receivedTopics["$iothub/things/"+thingId+"/wildcard-test"] &&
			receivedTopics["$iothub/things/"+thingId+"/wildcard-test/sub"]
	}, 5*time.Second, 50*time.Millisecond, "wildcard subscription should receive both exact and sub-level messages")
}

func TestInvalidPublishTopic(t *testing.T) {
	err := mqttBroker.Publish("foo/#/bar", []byte("test"))
	require.Error(t, err, "publishing with wildcard # should return error")

	err = mqttBroker.Publish("foo/+/bar", []byte("test"))
	require.Error(t, err, "publishing with wildcard + should return error")
}

func TestJobApiAbsent(t *testing.T) {
	req, _ := http.NewRequest(http.MethodGet, httpSvr.URL+"/api/v1/jobs", nil)
	resp, err := httpSvr.Client().Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusNotFound, resp.StatusCode, "Job endpoint should return 404")
}

func TestInvokeRouteNotExposed(t *testing.T) {
	thingId := ID()
	crateThing(thingId)

	body := strings.NewReader(`{
		"method": "testMethod",
		"params": {"key": "value"},
		"timeout": 1
	}`)
	req, _ := http.NewRequest(http.MethodPost,
		fmt.Sprintf("%s/api/v1/things/%s/invoke", httpSvr.URL, thingId), body)
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpSvr.Client().Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusNotFound, resp.StatusCode,
		"invoke route should not be registered in %s mode", cfg.Protocol.Mode)
	resp.Body.Close()
}
