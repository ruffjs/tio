package auth

import (
	"context"
	"log/slog"
	"slices"
	"strings"

	"ruff.io/tio/config"
	"ruff.io/tio/connector"
	"ruff.io/tio/pkg/protocol"
	"ruff.io/tio/shadow"
)

type AclFn = func(clientId, username string, topic string, write bool) bool

// TODO Optimize: Prevent device connection if it has exceeded the maximum number of allowed operations without an Access Control List (ACL)
func TopicAcl(bg connector.BindingGetter, superUsers []config.UserPassword, protocolMode string) AclFn {
	return func(clientId, username string, topic string, write bool) bool {
		// Inline (server-side) clients and empty usernames are allow-all.
		if username == "" {
			slog.Warn("Unexpected username is empty", "clientId", clientId, "topic", topic, "write", write)
			return true
		}
		for _, u := range superUsers {
			if u.Name == username {
				return true
			}
		}

		pubAllow, pubDeny, subAllow, subDeny := thingTopicPermissions(protocolMode, username)
		// Only a gateway acting on another concrete thing needs the binding
		// lookup; own-topic traffic (the common case) must not hit the DB.
		if target, ok := topicThingId(topic); bg != nil && ok && target != username && !strings.ContainsAny(target, "+#") {
			boundIds, err := bg.GetBoundThingIds(context.Background(), username)
			if err != nil {
				slog.Error("get bound things for gateway ACL", "gateway", username, "error", err)
			} else if slices.Contains(boundIds, target) {
				pa, pd, sa, sd := thingTopicPermissions(protocolMode, target)
				pubAllow = append(pubAllow, pa...)
				pubDeny = append(pubDeny, pd...)
				subAllow = append(subAllow, sa...)
				subDeny = append(subDeny, sd...)
			}
		}

		op := aclOperation(write)
		if write && !filterAllowed(topic, pubAllow, pubDeny) {
			slog.Warn("MQTT ACL denied", "reason", "not in publish allow-list", "clientId", clientId, "username", username, "topic", topic, "operation", op)
			return false
		}
		if !write && !filterAllowed(topic, subAllow, subDeny) {
			slog.Warn("MQTT ACL denied", "reason", "not in subscribe allow-list", "clientId", clientId, "username", username, "topic", topic, "operation", op)
			return false
		}
		return true
	}
}

// thingTopicPermissions returns the device topics for one thing in the given
// mode, mirroring the NATS branch permission matrix. Dual mode is the union of
// legacy and simple topics.
func thingTopicPermissions(mode, thingId string) (pubAllow, pubDeny, subAllow, subDeny []string) {
	if mode == "simple" || mode == "dual" {
		prefix := protocol.TopicSimplePrefix + thingId
		simplePresence := connector.TopicSimplePresence(thingId)
		pubAllow = append(pubAllow, prefix+"/#")
		pubDeny = append(pubDeny, prefix+"/"+protocol.LevelDown+"/#", simplePresence)
		subAllow = append(subAllow, prefix+"/#")
		subDeny = append(subDeny, prefix+"/"+protocol.LevelUp+"/#", simplePresence)
	}
	if mode == "legacy" || mode == "dual" {
		thingPrefix := shadow.TopicThingsPrefix + thingId
		userPrefix := shadow.TopicUserThingsPrefix + thingId
		// Gateways publish their own vendor topic namespace.
		gatewayPrefix := "$iothub/user/gateways/" + thingId
		pubAllow = append(pubAllow, thingPrefix+"/#", userPrefix+"/#", gatewayPrefix+"/#")
		pubDeny = append(pubDeny, connector.TopicPresence(thingId))
		subAllow = append(subAllow, thingPrefix+"/#", userPrefix+"/#",
			connector.TopicPresenceEvent(thingId))
	}
	return
}

// topicThingId extracts the target thing id from a concrete or wildcard topic.
// Unknown shapes and the root $SYS tree have no target.
func topicThingId(topic string) (string, bool) {
	parts := strings.Split(topic, "/")
	switch {
	case len(parts) >= 3 && parts[0] == "tio":
		return parts[1], true
	case len(parts) >= 3 && parts[0] == "$iothub" && parts[1] == "things":
		return parts[2], true
	case len(parts) >= 4 && parts[0] == "$iothub" && parts[1] == "events" && parts[2] == "things":
		return parts[3], true
	case len(parts) >= 4 && parts[0] == "$iothub" && parts[1] == "user" && parts[2] == "things":
		return parts[3], true
	}
	return "", false
}

// filterAllowed reports whether filter is covered by an allow entry and not by
// any deny entry. A `+`/`#` in the filter only matches an entry with a wildcard
// at the same level, so a root `#` or a wildcard at the thingId position never
// matches a concrete allow prefix.
func filterAllowed(filter string, allow, deny []string) bool {
	for _, d := range deny {
		if filterMatches(filter, d) || filterOverlapsDeny(filter, d) {
			return false
		}
	}
	for _, a := range allow {
		if filterMatches(filter, a) {
			return true
		}
	}
	return false
}

// filterOverlapsDeny reports whether the filter can match any topic covered by
// deny. A deny entry ending in "/#" covers a whole subtree (e.g. tio/{id}/up/#
// matches tio/{id}/up and all descendants), whereas a deny entry without "/#"
// covers only that exact topic (so sibling or deeper paths like
// tio/{id}/presence/detail remain unaffected, while wildcards such as
// tio/{id}/#, tio/{id}/+, and tio/{id}/presence/# still overlap it).
func filterOverlapsDeny(filter, deny string) bool {
	isSubtree := strings.HasSuffix(deny, "/#")
	base := strings.TrimSuffix(deny, "/#")
	fp := strings.Split(filter, "/")
	dp := strings.Split(base, "/")
	for i := 0; i < len(fp); i++ {
		if fp[i] == "#" {
			return true
		}
		if i >= len(dp) {
			return isSubtree
		}
		if fp[i] == "+" {
			continue
		}
		if fp[i] != dp[i] {
			return false
		}
	}
	if isSubtree {
		return len(fp) >= len(dp)
	}
	return len(fp) == len(dp)
}

// filterMatches reports whether every topic matched by filter is also matched
// by pattern. Entries are concrete prefixes with an optional trailing `/#`.
func filterMatches(filter, pattern string) bool {
	fp := strings.Split(filter, "/")
	pp := strings.Split(pattern, "/")
	for i := 0; i < len(pp); i++ {
		if pp[i] == "#" {
			return true
		}
		if i >= len(fp) || fp[i] == "+" || fp[i] == "#" || fp[i] != pp[i] {
			return false
		}
	}
	return len(fp) == len(pp)
}

func aclOperation(write bool) string {
	if write {
		return "publish"
	}
	return "subscribe"
}
