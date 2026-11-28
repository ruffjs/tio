package shadow

import (
	"context"
	"fmt"
	"testing"
	"time"

	"ruff.io/tio/connector"
)

func BenchmarkPresenceBatcherSubmit(b *testing.B) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	repo := &presenceRepoSpy{}
	batcher := newPresenceBatcher(ctx, repo, newCache(), time.Hour, 1_000_000)

	events := make([]connector.ClientInfo, 50_000)
	for i := range events {
		id := fmt.Sprintf("bench-dev-%d", i)
		events[i] = connector.ClientInfo{ClientId: id, Username: id, Connected: true}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		batcher.Submit(events[i%len(events)])
	}
}
