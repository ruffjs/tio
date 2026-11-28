package embed

import (
	"fmt"
	"testing"
)

func BenchmarkIsConnected50k(b *testing.B) {
	br := &Broker{liveByUser: make(map[string]map[string]struct{}, 50_000)}
	for i := range 50_000 {
		user := fmt.Sprintf("bench-user-%d", i)
		br.liveByUser[user] = map[string]struct{}{"bench-client": {}}
	}
	b.ReportAllocs()
	for b.Loop() {
		br.anyLiveClient("bench-user-25000")
	}
}
