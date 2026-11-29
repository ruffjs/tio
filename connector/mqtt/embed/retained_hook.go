package embed

// Retained-message store hook for tio's single embedded broker.
//
// comqtt calls StoredRetainedMessages on every subscription: Redis does HGetAll
// of every retained message and Badger scans every retained row. tio runs one
// comqtt node per process, and readStore already loads the store at startup, so
// after that the local topic index is authoritative. Read the store once during
// startup and then hide StoredRetainedMessages from comqtt so subscriptions
// never touch the store.
//
// Do not use this when two tio processes share the same Redis keyPrefix: after
// startup this node no longer merges retained rows written by the other
// process. File/Badger locks its data directory, so it is single-writer.
// Upstream issue: https://github.com/wind-c/comqtt/issues/199

import (
	"log/slog"
	"sync/atomic"

	mqtt "github.com/wind-c/comqtt/v2/mqtt"
	"github.com/wind-c/comqtt/v2/mqtt/hooks/storage"
)

type startupRetainedHook struct {
	mqtt.Hook
	merge atomic.Bool
}

func newStartupRetainedHook(base mqtt.Hook) *startupRetainedHook {
	h := &startupRetainedHook{Hook: base}
	h.merge.Store(true)
	return h
}

// Provides hides the store from the per-subscribe merge after the startup read.
func (h *startupRetainedHook) Provides(b byte) bool {
	if b == mqtt.StoredRetainedMessages {
		return h.merge.Load()
	}
	return h.Hook.Provides(b)
}

func (h *startupRetainedHook) StoredRetainedMessages() ([]storage.Message, error) {
	h.merge.Store(false)
	msgs, err := h.Hook.StoredRetainedMessages()
	if err == nil {
		slog.Info("loaded retained messages from store on startup", "count", len(msgs))
	}
	return msgs, err
}
