package auth_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"ruff.io/tio/auth"
	"ruff.io/tio/config"
)

func TestTopicAcl(t *testing.T) {
	cases := []struct {
		name   string
		mode   string
		supers []config.UserPassword
		user   string
		topic  string
		write  bool
		bound  []string
		want   bool
	}{
		// superuser and inline (empty username) are allow-all
		{"superuser publish all", "dual", []config.UserPassword{{Name: "a"}}, "a", "$SYS/x", true, nil, true},
		{"superuser subscribe all", "dual", []config.UserPassword{{Name: "a"}}, "a", "tio/other/y", false, nil, true},
		{"inline publish all", "dual", nil, "", "tio/+/x", true, nil, true},
		{"inline subscribe all", "dual", nil, "", "#", false, nil, true},

		// dual mode: simple topics under tio/{id}/#
		{"dual publish up", "dual", nil, "dev1", "tio/dev1/up/x", true, nil, true},
		{"dual publish down denied", "dual", nil, "dev1", "tio/dev1/down/x", true, nil, false},
		{"dual publish data", "dual", nil, "dev1", "tio/dev1/data", true, nil, true},
		{"dual publish custom", "dual", nil, "dev1", "tio/dev1/custom/a", true, nil, true},
		{"dual subscribe down", "dual", nil, "dev1", "tio/dev1/down/x", false, nil, true},
		{"dual subscribe up denied", "dual", nil, "dev1", "tio/dev1/up/x", false, nil, false},
		{"dual subscribe data", "dual", nil, "dev1", "tio/dev1/data", false, nil, true},
		{"dual subscribe custom", "dual", nil, "dev1", "tio/dev1/custom/a", false, nil, true},

		// dual mode: legacy topics under $iothub/{things,user/things}/{id}/#
		{"dual publish shadow", "dual", nil, "dev1", "$iothub/things/dev1/shadows/get", true, nil, true},
		{"dual subscribe shadow", "dual", nil, "dev1", "$iothub/things/dev1/shadows/get", false, nil, true},
		{"dual publish user thing", "dual", nil, "dev1", "$iothub/user/things/dev1/x", true, nil, true},
		{"dual subscribe user thing", "dual", nil, "dev1", "$iothub/user/things/dev1/x", false, nil, true},
		{"dual publish own gateway", "dual", nil, "dev1", "$iothub/user/gateways/dev1/pub", true, nil, true},
		{"legacy publish own gateway", "legacy", nil, "dev1", "$iothub/user/gateways/dev1/pub", true, nil, true},
		{"legacy publish other gateway denied", "legacy", nil, "dev1", "$iothub/user/gateways/dev2/pub", true, nil, false},
		{"simple denies gateway topic", "simple", nil, "dev1", "$iothub/user/gateways/dev1/pub", true, nil, false},
		{"dual subscribe presence event", "dual", nil, "dev1", "$iothub/events/things/dev1/presence", false, nil, true},
		{"dual publish presence event denied", "dual", nil, "dev1", "$iothub/events/things/dev1/presence", true, nil, false},

		// denied: root wildcard, $SYS, other things, wildcards at the thingId level
		{"deny root hash", "dual", nil, "dev1", "#", false, nil, false},
		{"deny sys", "dual", nil, "dev1", "$SYS/x", true, nil, false},
		{"deny other thing", "dual", nil, "dev1", "$iothub/things/dev2/x", true, nil, false},
		{"deny thing wildcard", "dual", nil, "dev1", "$iothub/things/+/x", false, nil, false},
		{"deny simple wildcard", "dual", nil, "dev1", "tio/+/x", false, nil, false},
		{"deny other simple thing", "dual", nil, "dev1", "tio/dev2/up/x", true, nil, false},

		// mode gating: legacy rejects simple topics and vice versa
		{"legacy denies simple", "legacy", nil, "dev1", "tio/dev1/up/x", true, nil, false},
		{"legacy allows legacy", "legacy", nil, "dev1", "$iothub/things/dev1/x", true, nil, true},
		{"simple denies legacy", "simple", nil, "dev1", "$iothub/things/dev1/x", false, nil, false},
		{"simple allows simple", "simple", nil, "dev1", "tio/dev1/up/x", true, nil, true},

		// wildcard subscriptions must not reach denied subtrees
		{"simple denies thing wildcard covering up", "simple", nil, "dev1", "tio/dev1/#", false, nil, false},
		{"simple denies single-level covering up", "simple", nil, "dev1", "tio/dev1/+", false, nil, false},
		{"simple denies up subtree", "simple", nil, "dev1", "tio/dev1/up/#", false, nil, false},
		{"simple allows down subtree", "simple", nil, "dev1", "tio/dev1/down/#", false, nil, true},
		{"simple allows event", "simple", nil, "dev1", "tio/dev1/event", false, nil, true},
		{"dual denies thing wildcard covering up", "dual", nil, "dev1", "tio/dev1/#", false, nil, false},
		{"legacy allows things wildcard", "legacy", nil, "dev1", "$iothub/things/dev1/#", false, nil, true},

		// gateway binding extends the ACL to bound things
		{"gateway bound thing", "dual", nil, "gw", "$iothub/things/dev2/x", true, []string{"dev2"}, true},
		{"gateway unbound thing", "dual", nil, "gw", "$iothub/things/dev3/x", true, []string{"dev2"}, false},

		// tio/{id}/presence is broker-published, superuser-only subscribe; devices & bound gateways denied
		{"superuser subscribe simple presence exact", "dual", []config.UserPassword{{Name: "$biz"}}, "$biz", "tio/dev1/presence", false, nil, true},
		{"superuser subscribe simple presence wildcard", "simple", []config.UserPassword{{Name: "$biz"}}, "$biz", "tio/+/presence", false, nil, true},
		{"dual device publish simple presence denied", "dual", nil, "dev1", "tio/dev1/presence", true, nil, false},
		{"simple device publish simple presence denied", "simple", nil, "dev1", "tio/dev1/presence", true, nil, false},
		{"dual device subscribe simple presence denied", "dual", nil, "dev1", "tio/dev1/presence", false, nil, false},
		{"simple device subscribe simple presence denied", "simple", nil, "dev1", "tio/dev1/presence", false, nil, false},
		{"simple device presence hash wildcard denied", "simple", nil, "dev1", "tio/dev1/presence/#", false, nil, false},
		{"simple device wildcard subscribe simple presence denied", "simple", nil, "dev1", "tio/+/presence", false, nil, false},
		{"gateway publish bound simple presence denied", "dual", nil, "gw", "tio/dev2/presence", true, []string{"dev2"}, false},
		{"gateway subscribe bound simple presence denied", "dual", nil, "gw", "tio/dev2/presence", false, []string{"dev2"}, false},
		{"gateway presence hash wildcard bound simple presence denied", "simple", nil, "gw", "tio/dev2/presence/#", false, []string{"dev2"}, false},
		{"gateway wildcard subscribe bound simple presence denied", "simple", nil, "gw", "tio/dev2/#", false, []string{"dev2"}, false},
		{"gateway single-level wildcard bound simple presence denied", "simple", nil, "gw", "tio/dev2/+", false, []string{"dev2"}, false},

		// deeper/sibling subpaths under presence remain allowed (exact deny is NOT a subtree deny)
		{"simple device publish presence detail allowed", "simple", nil, "dev1", "tio/dev1/presence/detail", true, nil, true},
		{"simple device subscribe presence detail allowed", "simple", nil, "dev1", "tio/dev1/presence/detail", false, nil, true},
		{"simple device subscribe presence child wildcard allowed", "simple", nil, "dev1", "tio/dev1/presence/detail/#", false, nil, true},
		{"simple device subscribe presence plus child allowed", "simple", nil, "dev1", "tio/dev1/presence/+", false, nil, true},
		{"dual device publish presence detail allowed", "dual", nil, "dev1", "tio/dev1/presence/detail", true, nil, true},
		{"dual device subscribe presence detail allowed", "dual", nil, "dev1", "tio/dev1/presence/detail", false, nil, true},
		{"gateway publish bound presence detail allowed", "dual", nil, "gw", "tio/dev2/presence/detail", true, []string{"dev2"}, true},
		{"gateway subscribe bound presence detail allowed", "dual", nil, "gw", "tio/dev2/presence/detail", false, []string{"dev2"}, true},

		// legacy retained presence snapshot cannot be spoofed by devices or bound gateways,
		// while deeper paths beneath presence remain publishable
		{"legacy device publish retained presence denied", "legacy", nil, "dev1", "$iothub/things/dev1/presence", true, nil, false},
		{"dual device publish retained presence denied", "dual", nil, "dev1", "$iothub/things/dev1/presence", true, nil, false},
		{"gateway publish bound retained presence denied", "dual", nil, "gw", "$iothub/things/dev2/presence", true, []string{"dev2"}, false},
		{"legacy device publish retained presence detail allowed", "legacy", nil, "dev1", "$iothub/things/dev1/presence/detail", true, nil, true},
		{"dual device publish retained presence detail allowed", "dual", nil, "dev1", "$iothub/things/dev1/presence/detail", true, nil, true},
		{"gateway publish bound retained presence detail allowed", "dual", nil, "gw", "$iothub/things/dev2/presence/detail", true, []string{"dev2"}, true},
		{"legacy device subscribe retained presence still allowed", "legacy", nil, "dev1", "$iothub/things/dev1/presence", false, nil, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bg := &stubBindingGetter{boundIds: c.bound}
			aclFn := auth.TopicAcl(bg, c.supers, c.mode)
			require.Equal(t, c.want, aclFn("cid", c.user, c.topic, c.write))
		})
	}
}

func TestTopicAclDual(t *testing.T) {
	bg := &stubBindingGetter{}
	aclFn := auth.TopicAcl(bg, nil, "dual")

	require.True(t, aclFn("c", "c", "tio/c/up/shadow_get", true), "dual mode must allow simple topics")
	require.False(t, aclFn("c", "c", "tio/c/down/shadow_get_reply", true), "device still cannot publish down")
	require.True(t, aclFn("c", "c", "$iothub/things/c/shadow/get", true), "dual mode must keep legacy topics")
	require.False(t, aclFn("c", "c", "#", false), "root wildcard is never allowed")
	require.False(t, aclFn("c", "c", "$iothub/things/other/x", true), "cannot access another thing")
}

func TestTopicAclSkipsBindingLookupForOwnThing(t *testing.T) {
	bg := &stubBindingGetter{}
	aclFn := auth.TopicAcl(bg, nil, "dual")

	own := []struct {
		topic string
		write bool
	}{
		{"tio/dev1/up/x", true},
		{"tio/dev1/down/x", false},
		{"$iothub/things/dev1/shadows/get", true},
		{"$iothub/user/things/dev1/x", true},
		{"$iothub/events/things/dev1/presence", false},
	}
	for _, c := range own {
		require.True(t, aclFn("cid", "dev1", c.topic, c.write), c.topic)
	}
	require.Equal(t, 0, bg.calls, "own-topic checks must not query bound things")

	// A concrete other thing still needs the binding lookup.
	require.False(t, aclFn("cid", "dev1", "$iothub/things/dev2/x", true))
	require.Equal(t, 1, bg.calls)

	// A wildcard target never triggers a lookup and stays denied.
	require.False(t, aclFn("cid", "dev1", "$iothub/things/+/x", false))
	require.Equal(t, 1, bg.calls, "wildcard target must not query bound things")
}

func TestTopicAclGatewayChecksOnlyTargetThing(t *testing.T) {
	bg := &stubBindingGetter{boundIds: []string{"sub-1", "sub-2", "sub-3"}}
	aclFn := auth.TopicAcl(bg, nil, "dual")

	require.True(t, aclFn("cid", "gw", "tio/sub-2/up/data", true))
	require.False(t, aclFn("cid", "gw", "tio/sub-2/down/cmd", true))
	require.True(t, aclFn("cid", "gw", "$iothub/things/sub-3/shadow/get", false))
	require.False(t, aclFn("cid", "gw", "$iothub/things/unbound/shadow/get", true))
	require.Equal(t, 4, bg.calls)
}

type stubBindingGetter struct {
	boundIds []string
	calls    int
}

func (s *stubBindingGetter) IsBoundGateway(_ context.Context, _, _ string) (bool, error) {
	return false, nil
}

func (s *stubBindingGetter) GetBoundThingIds(_ context.Context, _ string) ([]string, error) {
	s.calls++
	return s.boundIds, nil
}
