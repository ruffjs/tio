package auth

import (
	"io"
	"log/slog"
	"strings"
	"testing"
)

func FuzzTopicAcl(f *testing.F) {
	f.Add("dev-1", "$iothub/things/dev-1/shadows/name/default/update", true)
	f.Add("dev-1", "$iothub/things/dev-2/x", true)
	f.Add("dev-1", "tio/dev-1/up/shadow_update", true)
	f.Add("dev-1", "tio/dev-1/up/shadow_update", false)
	f.Add("dev-1", "$iothub/things/+/x", false)
	f.Add("dev-1", "#", false)

	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer slog.SetDefault(old)

	acl := TopicAcl(nil, nil, "dual")
	f.Fuzz(func(t *testing.T, username, topic string, write bool) {
		_ = acl("client", username, topic, write)

		if username == "" || strings.ContainsAny(username, "/+#") {
			return
		}
		other := username + "-other"
		if acl("client", username, "$iothub/things/"+other+"/x", true) {
			t.Fatalf("ACL allowed cross-thing publish: user=%q topic=%q", username, topic)
		}
		if acl("client", username, "$iothub/things/"+other+"/x", false) {
			t.Fatalf("ACL allowed cross-thing subscribe: user=%q topic=%q", username, topic)
		}
		if !acl("client", username, "$iothub/things/"+username+"/shadows/name/default/update", true) {
			t.Fatalf("ACL denied own shadow publish: user=%q", username)
		}
	})
}
