package embed

import (
	"fmt"
	"testing"
)

func BenchmarkIsConnected50k(b *testing.B) {
	br := &Broker{liveByUser: make(map[string]map[string]struct{}, 50_000)}
	for i := 0; i < 50_000; i++ {
		user := fmt.Sprintf("bench-user-%d", i)
		br.liveByUser[user] = map[string]struct{}{"bench-client": {}}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		br.anyLiveClient("bench-user-25000")
	}
}
