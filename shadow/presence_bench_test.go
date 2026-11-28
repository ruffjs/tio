package shadow

import (
	"fmt"
	"testing"
	"time"

	"ruff.io/tio/connector"
)

func BenchmarkPresenceBatcherSubmit(b *testing.B) {
	ctx := b.Context()
	repo := &presenceRepoSpy{}
	batcher := newPresenceBatcher(ctx, repo, newCache(), time.Hour, 1_000_000)

	events := make([]connector.ClientInfo, 50_000)
	for i := range events {
		id := fmt.Sprintf("bench-dev-%d", i)
		events[i] = connector.ClientInfo{ClientId: id, Username: id, Connected: true}
	}

	b.ReportAllocs()
	i := 0
	for b.Loop() {
		batcher.Submit(events[i%len(events)])
		i++
	}
}
