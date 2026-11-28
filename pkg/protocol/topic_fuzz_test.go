package protocol

import "testing"

func FuzzParseTopic(f *testing.F) {
	f.Add("tio/dev-1/up/shadow_update")
	f.Add("tio/dev-1/down/shadow_update_reply")
	f.Add("tio/dev-1/event")
	f.Add("tio/dev-1/data/extra")
	f.Add("")
	f.Add("tio//up/x")
	f.Add("tio/dev-1/up/")

	f.Fuzz(func(t *testing.T, topic string) {
		_, _, _, _ = ParseTopic(topic)
		_, _, _ = ParseTopicDir(topic)
	})
}
