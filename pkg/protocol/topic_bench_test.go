package protocol

import "testing"

func BenchmarkParseTopic(b *testing.B) {
	const topic = "tio/dev-1/up/shadow_update"
	b.ReportAllocs()
	for b.Loop() {
		_, _, _, _ = ParseTopic(topic)
	}
}
