package embed

import (
	"testing"

	mqtt "github.com/wind-c/comqtt/v2/mqtt"
	"github.com/wind-c/comqtt/v2/mqtt/hooks/storage"
)

func TestStartupRetainedHookDisablesMergeAfterFirstRead(t *testing.T) {
	base := &retainedCountingHook{retained: []storage.Message{{TopicName: "a"}}}
	h := newStartupRetainedHook(base)

	if !h.Provides(mqtt.StoredRetainedMessages) {
		t.Fatal("StoredRetainedMessages should be available before the startup read")
	}
	if _, err := h.StoredRetainedMessages(); err != nil {
		t.Fatalf("startup read: %v", err)
	}
	if h.Provides(mqtt.StoredRetainedMessages) {
		t.Fatal("StoredRetainedMessages should be hidden after the startup read")
	}
	if got := base.calls.Load(); got != 1 {
		t.Fatalf("base loads = %d, want 1", got)
	}
}
