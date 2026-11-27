package rabbitmq

import "testing"

func TestTopicConversion(t *testing.T) {
	cases := []struct {
		mqtt, key string
	}{
		{"$iothub/things/d1/messages/property", "$iothub.things.d1.messages.property"},
		{"$iothub/things/+/messages/#", "$iothub.things.*.messages.#"},
		{"tio/d1/up", "tio.d1.up"},
	}
	for _, c := range cases {
		key, err := MqttFilterToRoutingKey(c.mqtt)
		if err != nil {
			t.Fatalf("%s: %v", c.mqtt, err)
		}
		if key != c.key {
			t.Fatalf("%s: got %q want %q", c.mqtt, key, c.key)
		}
		back, err := RoutingKeyToMqttTopic(key)
		if err != nil {
			t.Fatalf("%s: %v", key, err)
		}
		if back != c.mqtt {
			t.Fatalf("%s: round trip got %q", c.mqtt, back)
		}
	}
}

func TestTopicRejectsAmbiguousDots(t *testing.T) {
	if _, err := MqttPublishTopicToRoutingKey("a.b/c"); err == nil {
		t.Fatal("expected dot to be rejected")
	}
	if _, err := MqttFilterToRoutingKey("a/+/b"); err != nil {
		t.Fatalf("wildcard rejected: %v", err)
	}
}

func TestQueueNameStable(t *testing.T) {
	a := queueName("tio-shadow", "$iothub/things/+/messages")
	b := queueName("tio-shadow", "$iothub/things/+/messages")
	if a != b {
		t.Fatalf("queue name not stable: %q %q", a, b)
	}
	if a == queueName("tio-shadow", "$iothub/things/+/presence") {
		t.Fatal("different filters must use different queues")
	}
}
