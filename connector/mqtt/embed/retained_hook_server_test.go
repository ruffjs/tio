package embed

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	mqtt "github.com/wind-c/comqtt/v2/mqtt"
	"github.com/wind-c/comqtt/v2/mqtt/hooks/storage"
	"github.com/wind-c/comqtt/v2/mqtt/listeners"
	"github.com/wind-c/comqtt/v2/mqtt/packets"
)

// retainedCountingHook isolates the server's per-subscribe store lookup from
// Redis/Badger. The real hooks scan every retained message inside this call.
type retainedCountingHook struct {
	mqtt.HookBase
	calls     atomic.Int64
	retained  []storage.Message
	onRetain  atomic.Int64
	onExpired atomic.Int64
}

func (h *retainedCountingHook) ID() string { return "retained-counting" }

func (h *retainedCountingHook) Provides(b byte) bool {
	switch b {
	case mqtt.StoredRetainedMessages, mqtt.OnRetainMessage, mqtt.OnRetainedExpired,
		mqtt.OnConnectAuthenticate, mqtt.OnACLCheck:
		return true
	default:
		return false
	}
}

func (h *retainedCountingHook) OnConnectAuthenticate(*mqtt.Client, packets.Packet) bool {
	return true
}

func (h *retainedCountingHook) OnACLCheck(*mqtt.Client, string, bool) bool { return true }

func (h *retainedCountingHook) StoredRetainedMessages() ([]storage.Message, error) {
	h.calls.Add(1)
	return h.retained, nil
}

func (h *retainedCountingHook) OnRetainMessage(*mqtt.Client, packets.Packet, int64) {
	h.onRetain.Add(1)
}

func (h *retainedCountingHook) OnRetainedExpired(string) {
	h.onExpired.Add(1)
}

func startCountingServer(t *testing.T, hook mqtt.Hook) int {
	t.Helper()
	port := freePort(t)
	svr := mqtt.New(&mqtt.Options{InlineClient: true})
	if err := svr.AddHook(hook, nil); err != nil {
		t.Fatalf("add hook: %v", err)
	}
	if err := svr.AddListener(listeners.NewTCP("counting", fmt.Sprintf(":%d", port), nil)); err != nil {
		t.Fatalf("add listener: %v", err)
	}
	if err := svr.Serve(); err != nil {
		t.Fatalf("serve: %v", err)
	}
	t.Cleanup(func() { _ = svr.Close() })
	return port
}

func TestRetainedStoreCalledPerSubscription(t *testing.T) {
	base := new(retainedCountingHook)
	port := startCountingServer(t, base)
	startCalls := base.calls.Load()
	if startCalls == 0 {
		t.Fatal("base hook was never queried during startup")
	}

	const clients = 5
	const subsPerClient = 2
	for i := 0; i < clients; i++ {
		c := connectPaho(t, port, fmt.Sprintf("uncached-%d", i))
		for j := 0; j < subsPerClient; j++ {
			subscribePaho(t, c, fmt.Sprintf("uncached/%d/%d", i, j))
		}
	}

	want := startCalls + clients*subsPerClient
	waitStoreCalls(t, &base.calls, want)
}

func TestRetainedStoreReadOnlyAtStartup(t *testing.T) {
	base := &retainedCountingHook{
		retained: []storage.Message{
			{TopicName: "plant", Payload: []byte("parent"), Created: time.Now().Unix(), FixedHeader: packets.FixedHeader{Type: packets.Publish, Retain: true}},
			{TopicName: "plant/device", Payload: []byte("child"), Created: time.Now().Unix(), FixedHeader: packets.FixedHeader{Type: packets.Publish, Retain: true}},
		},
	}
	hook := newStartupRetainedHook(base)
	port := startCountingServer(t, hook)
	startCalls := base.calls.Load()
	if startCalls != 1 {
		t.Fatalf("startup loads = %d, want 1", startCalls)
	}
	if hook.Provides(mqtt.StoredRetainedMessages) {
		t.Fatal("StoredRetainedMessages should be hidden after startup")
	}

	const clients = 5
	const subsPerClient = 2
	for i := 0; i < clients; i++ {
		c := connectPaho(t, port, fmt.Sprintf("cached-%d", i))
		for j := 0; j < subsPerClient; j++ {
			ch := subscribePaho(t, c, "plant/#")
			want := map[string]bool{"parent": true, "child": true}
			timeout := time.After(5 * time.Second)
			for range 2 {
				select {
				case payload := <-ch:
					if !want[payload] {
						t.Fatalf("unexpected retained payload %q", payload)
					}
					delete(want, payload)
				case <-timeout:
					t.Fatalf("missing retained payloads: %v", want)
				}
			}
		}
	}

	if got := base.calls.Load(); got != startCalls {
		t.Fatalf("store calls = %d, want %d (store is read only at startup)", got, startCalls)
	}
}

func TestStartupRetainedMessageAndLocalUpdates(t *testing.T) {
	base := &retainedCountingHook{
		retained: []storage.Message{{
			T:           storage.RetainedKey,
			ID:          "test/startup",
			TopicName:   "test/startup",
			Payload:     []byte("hello"),
			FixedHeader: packets.FixedHeader{Type: packets.Publish, Retain: true},
		}},
	}
	hook := newStartupRetainedHook(base)
	port := startCountingServer(t, hook)
	if got := base.calls.Load(); got != 1 {
		t.Fatalf("startup loads = %d, want 1", got)
	}

	sub := connectPaho(t, port, "startup-retained")
	ch := subscribePaho(t, sub, "test/startup")
	select {
	case got := <-ch:
		if got != "hello" {
			t.Fatalf("retained payload = %q, want hello", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for startup retained message")
	}

	// Runtime retained writes must stay in the local trie; no store reload.
	pub := connectPaho(t, port, "runtime-retained-pub")
	tok := pub.Publish("test/runtime", 1, true, "v1")
	if !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatalf("publish runtime retained: %v", tok.Error())
	}
	sub1 := connectPaho(t, port, "runtime-retained-sub-1")
	ch1 := subscribePaho(t, sub1, "test/runtime")
	select {
	case got := <-ch1:
		if got != "v1" {
			t.Fatalf("runtime retained payload = %q, want v1", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for runtime retained message")
	}

	// Deleting a retained message must remove it from local delivery too.
	// Subscribe first, then publish v2: a leftover v1 would arrive first.
	tok = pub.Publish("test/runtime", 1, true, []byte{})
	if !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatalf("delete runtime retained: %v", tok.Error())
	}
	sub2 := connectPaho(t, port, "runtime-retained-sub-2")
	ch2 := subscribePaho(t, sub2, "test/runtime")
	// The server finishes processing SUBSCRIBE before reading this publish.
	tok = sub2.Publish("test/runtime", 1, true, "v2")
	if !tok.WaitTimeout(5*time.Second) || tok.Error() != nil {
		t.Fatalf("publish after delete: %v", tok.Error())
	}
	select {
	case got := <-ch2:
		if got != "v2" {
			t.Fatalf("deleted retained message was delivered: %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for retained message after delete")
	}

	if got := base.calls.Load(); got != 1 {
		t.Fatalf("store loads after runtime updates = %d, want 1", got)
	}
	if got := base.onRetain.Load(); got == 0 {
		t.Fatal("storage hook did not observe retained writes")
	}
}

func waitStoreCalls(t *testing.T, calls *atomic.Int64, want int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for calls.Load() != want && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := calls.Load(); got != want {
		t.Fatalf("store calls = %d, want %d", got, want)
	}
}
