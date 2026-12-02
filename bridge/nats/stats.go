package nats

// BridgeStats returns a point-in-time snapshot for the monitoring API.
func (b *Bridge) BridgeStats() BridgeStats {
	mode := b.cfg.Mode
	if mode == "" {
		mode = "embedded"
	}
	st := BridgeStats{
		Mode:      mode,
		JetStream: b.cfg.JetStream.Enabled,
		Inflight:  b.inflight.Load(),
		Sent:      b.sent.Load(),
		Retried:   b.retried.Load(),
	}
	for _, queue := range []*memQueue{b.coreQueue, b.queue} {
		if queue == nil {
			continue
		}
		messages, bytes := queue.stats()
		st.QueueMessages += messages
		st.QueueBytes += bytes
		st.QueueMaxMessages += queue.maxMessages
		st.QueueMaxBytes += queue.maxBytes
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
