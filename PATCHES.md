# Dependency patches

Temporary dependency patches that must be removed once upstream ships the fixes.

The `go.mod` replacement pins `github.com/ogofly/comqtt/v2` at `v2.6.8-tio.1` (`branch tio/v2.6.8-tio.1`, based on upstream `v2.6.8`). Upstream already includes `#197` via PR `#198`, `#199` via PR `#200`, and the inline-subscription trie trim fix via PR `#229`.

## Upstream PR candidates (first batch)

### comqtt retained replay with a trailing wildcard

- Upstream PR: `wind-c/comqtt#235`
- Patch: in `mqtt/topics.go`, match the current trie node and its descendants
  for a trailing `/#`. A subscription to `plant/#` receives retained packets
  for both `plant` and `plant/device`.
- Regression test: `TestMessagesPattern` in `comqtt/mqtt`.

### comqtt `WritePacket` separate `writeMu` lock

- Upstream PR: `wind-c/comqtt#236`
- Patch: in `mqtt/clients.go`, add `writeMu sync.Mutex` to `Client` and hold it
  instead of `Client.RWMutex` around `nb.WriteTo(cl.Net.Conn)` in
  `WritePacket`. Otherwise a slow or half-open peer stalls `NextPacketID` and
  monitoring readers until the keepalive timeout.
- Regression tests: `TestClientWritePacketDoesNotHoldClientLock` in
  `comqtt/mqtt` and `TestBrokerSlowAndHalfOpenClientDoesNotBlockHealthyClient`
  in `connector/mqtt/embed`.

### comqtt QoS 2 hook rejection acknowledgement

- Upstream PR: `wind-c/comqtt#237`
- Patch: in `mqtt/server.go`, reply with `PUBREC` instead of `PUBACK` when an
  `OnPublish` hook rejects a QoS 2 PUBLISH in MQTT 5. Use
  `var code packets.Code; errors.As(err, &code)` so wrapped errors do not panic.
- Regression test: `TestOnPublishHookRejectionAckTypeByQoS` in `comqtt/mqtt`.

### comqtt retained expiry lifecycle

- Upstream PR: `wind-c/comqtt#238`
- Patch:
  - In `mqtt/topics.go`, add `TopicsIndex.DeleteRetainedIf` to re-check and
    delete a retained entry under the same lock as `RetainMessage`.
  - In `mqtt/server.go`, filter expired retained packets in inline `Subscribe`
    and `sendRetainedMessagesToClient`, drop expired live publishes in
    `PublishToSubscribers`, use `DeleteRetainedIf` in expired cleanup, and avoid
    inventing `MessageExpiryInterval` on replay.
  - In `mqtt/clients.go`, drop expired `Publish` packets only when they have an
    explicit `MessageExpiryInterval > 0`; never drop ACK packets whose internal
    `Expiry` is set. Delete only the outbound inflight entry on drop and restore
    send quota only when the caller had consumed it.
- Regression tests: `TestWritePacketExpiredPublishBoundary`,
  `TestDiscardExpiredPublishQuotaAndInflight`,
  `TestRetainedExpiryFiltersInlineAndLive`,
  `TestRetainedReplayDoesNotInventMessageExpiryInterval`, and
  `TestDeleteRetainedIfRechecksCurrentValue` in `comqtt/mqtt`; tio tests
  `TestWireRetained_ExpiryBoundaryAndConcurrentReplace`,
  `TestReview3_InlineSubscribeAndLiveExpiryBoundary`, and
  `TestReview3_MQTT5RetainedRejectAckByQoSAndMQTT311` in `connector/cluster`.

## Additional fork-only patches (stacked on retained expiry lifecycle)

### comqtt per-topic retained persistence lock

- Branch: `fix/retained-persistence-lock` (local, awaiting upstream PR after PR 238)
- Patch: in `mqtt/server.go`, add `retainMu keyedMutex` to `Server` and
  serialize `retainMessage` and `clearExpiredRetainedMessages` per topic around
  `Topics` updates plus storage hooks. Lock order is
  `retainMu -> Topics.root -> particle`; hooks `OnRetainMessage` and
  `OnRetainedExpired` must not synchronously re-enter
  `Server.Publish(..., retain=true)`.
- Regression test: `TestRetainMessageSerializesWithExpiredHook` in `comqtt/mqtt`.

### comqtt queued publish expiry

- Branch: `fix/queued-publish-expiry` (local, awaiting upstream PR after PR 238)
- Patch: preserve absolute `Expiry` for QoS 1/2 publishes queued behind the
  send quota via `packets.Mods.Immediate` instead of overwriting `Expiry` with
  `-1`. Add `Inflight.TakeSendQuota`, take quota before draining/writing queued
  publishes, and return it on oversized/expired/failed discard. Legacy `-1`
  sentinel remains supported for existing queued packets.
- Regression test: `TestQueuedPublishPreservesExpiryAndDropsWhenExpired` in
  `comqtt/mqtt`.

### comqtt outbound topic alias confirmation

- Branch: `fix/outbound-topic-alias-confirm` (local, awaiting upstream PR after PR 238)
- Patch: move outbound Topic Alias assignment from `publishToClient` to
  `Client.WritePacket` after expiry checks; add `Assign`/`Confirm` to
  `OutboundTopicAliases` and only mark an alias established after the socket
  write succeeds. Dropped or failed first publishes keep the full topic on the
  next packet.
- Regression tests: `TestTopicAliasDroppedFirstPublishInWritePacketDoesNotCorruptNext`,
  `TestTopicAliasOversizedFirstPublishDoesNotCorruptNext`, and updated
  `mqtt/topic_alias_inflight_test.go` in `comqtt/mqtt`.

## Upstream-merged regressions kept in tio

- `#229`: inline subscriptions are preserved when trimming trie nodes. The
  upstream fix is in `v2.6.8`; tio keeps
  `TestInlineSubscriptionSurvivesDescendantUnsubscribe` in
  `connector/mqtt/embed`.

### Remove when upstream is fixed

1. Delete the `replace` directive in `go.mod`.
2. Upgrade to upstream `github.com/wind-c/comqtt/v2` once the PRs above are merged.
3. Run `go test ./...` and the regression tests. Remove this file once the
   tests pass on the upstream version.
