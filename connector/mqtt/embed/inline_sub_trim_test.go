package embed

import (
	"context"
	"testing"
	"time"

	mqtt "github.com/eclipse/paho.mqtt.golang"
	"ruff.io/tio/connector"
)

// A normal subscriber unsubscribing a descendant of an inline filter must not
// prune the trie node that holds the inline subscription.
func TestInlineSubscriptionSurvivesDescendantUnsubscribe(t *testing.T) {
	b := newTestBroker(t)
	received := make(chan connector.Message, 1)
	if err := b.Subscribe(context.Background(), "$iothub/things/+/shadows/name/default/update", func(m connector.Message) {
		received <- m
	}); err != nil {
		t.Fatalf("inline Subscribe: %v", err)
	}

	sub := connectPaho(t, b.opt.TcpPort, "biz")
	tok := sub.Subscribe("$iothub/things/+/shadows/name/default/update/documents", 1, func(_ mqtt.Client, _ mqtt.Message) {})
	if !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatalf("subscribe descendant: %v", tok.Error())
	}
	tok = sub.Unsubscribe("$iothub/things/+/shadows/name/default/update/documents")
	if !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatalf("unsubscribe descendant: %v", tok.Error())
	}

	dev := connectPaho(t, b.opt.TcpPort, "dev1")
	tok = dev.Publish("$iothub/things/dev1/shadows/name/default/update", 0, false, "{}")
	if !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatalf("publish update: %v", tok.Error())
	}
	select {
	case m := <-received:
		if m.Topic() != "$iothub/things/dev1/shadows/name/default/update" {
			t.Fatalf("topic = %q", m.Topic())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("inline subscription lost after descendant unsubscribe")
	}
}
