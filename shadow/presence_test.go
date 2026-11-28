package shadow

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"ruff.io/tio/connector"
)

type presenceRepoSpy struct {
	Repo
	mu      sync.Mutex
	batches [][]connector.ClientInfo
	fail    int
}

func (r *presenceRepoSpy) UpdateConnStatus(_ context.Context, s []connector.ClientInfo, _ bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail > 0 {
		r.fail--
		return context.DeadlineExceeded
	}
	r.batches = append(r.batches, append([]connector.ClientInfo(nil), s...))
	return nil
}

func (r *presenceRepoSpy) snapshot() [][]connector.ClientInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]connector.ClientInfo(nil), r.batches...)
}

func TestPresenceBatcherCoalescesLatestState(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	repo := &presenceRepoSpy{}
	b := newPresenceBatcher(ctx, repo, newCache(), 10*time.Millisecond, 100)

	now := time.Now()
	b.Submit(connector.ClientInfo{ClientId: "dev-1", Username: "dev-1", Connected: true, ConnectedAt: &now})
	offlineAt := now.Add(time.Millisecond)
	b.Submit(connector.ClientInfo{ClientId: "dev-1", Username: "dev-1", Connected: false, DisconnectedAt: &offlineAt})

	require.Eventually(t, func() bool {
		batches := repo.snapshot()
		return len(batches) == 1 && len(batches[0]) == 1 && !batches[0][0].Connected
	}, time.Second, 5*time.Millisecond)

	cancel()
	b.Wait()
}

func TestPresenceBatcherFlushesOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	repo := &presenceRepoSpy{}
	b := newPresenceBatcher(ctx, repo, newCache(), time.Hour, 100)

	now := time.Now()
	b.Submit(connector.ClientInfo{ClientId: "dev-2", Username: "dev-2", Connected: true, ConnectedAt: &now})
	cancel()
	b.Wait()

	batches := repo.snapshot()
	require.Len(t, batches, 1)
	require.Len(t, batches[0], 1)
	require.True(t, batches[0][0].Connected)
}

func TestPresenceBatcherCapsBatchSize(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	repo := &presenceRepoSpy{}
	b := newPresenceBatcher(ctx, repo, newCache(), 5*time.Millisecond, 100)

	for i := 0; i < 250; i++ {
		b.Submit(connector.ClientInfo{
			ClientId:  fmt.Sprintf("cap-dev-%d", i),
			Username:  fmt.Sprintf("cap-dev-%d", i),
			Connected: true,
		})
	}

	require.Eventually(t, func() bool {
		return len(repo.snapshot()) >= 3
	}, 2*time.Second, 5*time.Millisecond)
	for _, batch := range repo.snapshot() {
		require.LessOrEqual(t, len(batch), 100)
	}

	cancel()
	b.Wait()
}

func TestPresenceBatcherRetriesFailedBatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	repo := &presenceRepoSpy{fail: 1}
	b := newPresenceBatcher(ctx, repo, newCache(), 10*time.Millisecond, 100)

	now := time.Now()
	b.Submit(connector.ClientInfo{ClientId: "dev-3", Username: "dev-3", Connected: true, ConnectedAt: &now})

	require.Eventually(t, func() bool {
		return len(repo.snapshot()) == 1
	}, 3*time.Second, 5*time.Millisecond)

	cancel()
	b.Wait()
}
