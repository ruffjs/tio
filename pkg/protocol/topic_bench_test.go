package protocol

import "testing"

func BenchmarkParseTopic(b *testing.B) {
	const topic = "tio/dev-1/up/shadow_update"
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _, _, _ = ParseTopic(topic)
	}
}
