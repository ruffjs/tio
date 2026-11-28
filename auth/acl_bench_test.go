package auth

import (
	"io"
	"log/slog"
	"testing"
)

func BenchmarkTopicAclOwnPublish(b *testing.B) {
	acl := TopicAcl(nil, nil, "dual")
	b.ReportAllocs()
	for b.Loop() {
		acl("client", "dev-1", "$iothub/things/dev-1/shadows/name/default/update", true)
	}
}

func BenchmarkTopicAclCrossThing(b *testing.B) {
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer slog.SetDefault(old)
	acl := TopicAcl(nil, nil, "dual")
	b.ReportAllocs()
	for b.Loop() {
		acl("client", "dev-1", "$iothub/things/dev-2/shadows/name/default/update", true)
	}
}
