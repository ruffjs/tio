package nats

// BridgeStats returns a point-in-time snapshot for the monitoring API.
// Counters are atomics; the queue read takes one short lock.
func (b *Bridge) BridgeStats() BridgeStats {
	msgs, bytes := 0, int64(0)
	if b.queue != nil {
		m, by := b.queue.stats()
		msgs += m
		bytes += by
	}
	if b.coreQueue != nil {
		m, by := b.coreQueue.stats()
		msgs += m
		bytes += by
	}
	mode := b.cfg.Mode
	if mode == "" {
		mode = "embedded"
	}
	st := BridgeStats{
		Mode:             mode,
		JetStream:        b.cfg.JetStream.Enabled,
		QueueMessages:    msgs,
		QueueBytes:       bytes,
		QueueMaxMessages: b.cfg.Queue.MaxMessages,
		QueueMaxBytes:    b.cfg.Queue.MaxBytes,
		Inflight:         b.inflight.Load(),
		Sent:             b.sent.Load(),
		Retried:          b.retried.Load(),
	}
	b.dropMu.Lock()
	st.DroppedByReason = make(map[string]uint64, len(b.dropped))
	for reason, n := range b.dropped {
		st.DroppedByReason[reason] = n
		st.Dropped += n
	}
	b.dropMu.Unlock()
	return st
}
