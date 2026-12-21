# Dependency patches

Temporary dependency patches that must be removed once upstream ships the fix.

The `go.mod` replacement pins `github.com/ogofly/comqtt/v2` at `v2.6.7-tio.8` (`branch tio/v2.6.7-tio.8`, synced with `wind-c/comqtt` `main`, which includes `#197` via PR `#198` and `#199` via PR `#200`).

## comqtt retained replay with a trailing wildcard

- Branch: `github.com/ogofly/comqtt`, branch `tio/v2.6.7-tio.5`, tag `v2.6.7-tio.5`
- Patch: in `mqtt/topics.go`, match the current trie node and its descendants
  for a trailing `/#`. A subscription to `plant/#` receives retained packets
  for both `plant` and `plant/device`.
- Regression test: `TestRetainedStoreReadOnlyAtStartup` in `connector/mqtt/embed`.

## comqtt `WritePacket` separate `writeMu` lock

- Branch: `github.com/ogofly/comqtt`, branch `tio/v2.6.7-tio.5`, tag `v2.6.7-tio.5`
- Patch: in `mqtt/clients.go`, add `writeMu sync.Mutex` to `Client` and hold it
  instead of `cl.Lock()` around `nb.WriteTo(cl.Net.Conn)` in `WritePacket`.
  Previously, holding `Client.RWMutex` across a blocked TCP write stalled
  `NextPacketID()` in `PublishToSubscribers` and `clientSummary()` in `ClientsPage`
  for up to `1.5 * Keepalive` whenever a single client socket stopped reading.
- Regression test: `TestBrokerSlowAndHalfOpenClientDoesNotBlockHealthyClient` in
  `connector/mqtt/embed`.

## comqtt atomic retained expiry cleanup and replay-path expiry filtering

- Branch: `github.com/ogofly/comqtt`, branch `tio/v2.6.7-tio.6`, tag `v2.6.7-tio.6`
- Patch:
  - In `mqtt/topics.go` and `mqtt/server.go`, add `TopicsIndex.DeleteRetainedIf`
    sharing `Topics.root.Lock()` with `RetainMessage` so `clearExpiredRetainedMessages`
    atomically re-verifies expiry before deleting, cleans `particle.retainPath`/trims
    trie nodes, updates `Info.Retained`, and invokes `OnRetainedExpired` only when
    an entry is actually removed (preventing stale timer snapshots from deleting a
    concurrently written newer value). Also lock `particle` around `retainPath` reads
    in `scanMessages`.
  - In `mqtt/server.go` and `mqtt/clients.go`, filter expired retained packets
    per-packet in `sendRetainedMessagesToClient`, populate `Expiry` on `retainMessage`
    / `loadRetained` when `MessageExpiryInterval > 0`, and clamp negative remaining
    expiry in `WritePacket` to avoid `uint32` underflow.
- Regression tests: `TestClearExpiredRetainedMessagesAtomicAgainstConcurrentReplace`,
  `TestPublishRetainedToClientFiltersExpiredPacketsAtReplay`,
  `TestWritePacketClampsExpiredMessageExpiryWithoutUnderflow` in `comqtt/mqtt`, and
  `TestWireRetained_ExpiryBoundaryAndConcurrentReplace` in `connector/cluster`.

## comqtt trie trim preserves inline subscriptions

- Branch: `github.com/ogofly/comqtt`, branch `tio/v2.6.7-tio.8`, tag `v2.6.7-tio.8`
- Patch: in `mqtt/topics.go`, count `inlineSubscriptions` in
  `TopicsIndex.trim()`. Removing a normal subscription on a descendant topic
  (for example lamppost-svc unsubscribing
  `$iothub/things/+/shadows/name/default/update/documents`) trimmed the parent
  `/update` node and deleted the broker's own inline subscription for
  `$iothub/things/+/shadows/name/default/update`, silently dropping all legacy
  shadow updates until broker restart.
- Regression test: `TestInlineSubscriptionSurvivesDescendantUnsubscribe` in
  `connector/mqtt/embed`, plus `TestIndexTrimKeepsInlineSubscription` in the
  comqtt fork.

## comqtt versioned retained persistence, QoS 2 rejection PUBREC, inline/queued expiry, topic alias, and bounded version state

- Branch: `github.com/ogofly/comqtt`, branch `tio/v2.6.7-tio.7`, tag `v2.6.7-tio.7`
- Patch:
  - In `mqtt/topics.go`, `mqtt/hooks.go`, `mqtt/server.go`, and storage hooks
    (`mqtt/hooks/storage/{storage.go,badger,bolt,redis}`), assign monotonic per-topic
    versions with in-flight reference counting (`TopicsIndex.retainedGen` ->
    `OnRetainMessageVersioned` / `OnRetainedExpiredVersioned` / `OnRetainedSettled`),
    guarded by `storage.RetainedGuard` so late expiry persistence callbacks cannot
    delete concurrently written newer values and version entries are pruned once
    in-flight operations settle.
  - In `mqtt/server.go`, reply with `PUBREC` (instead of `PUBACK`) when `OnPublish`
    rejects an MQTT 5 QoS 2 `PUBLISH`, and filter expired retained messages in
    inline `Subscribe` and `PublishToSubscribers`.
  - In `mqtt/packets/packets.go`, `mqtt/inflight.go`, `mqtt/server.go`, `mqtt/clients.go`,
    and `mqtt/topics.go`, queue Receive-Maximum-throttled outbound packets via
    `Mods.Immediate` (preserving absolute `Expiry`), drop expired or
    `ErrPacketTooLarge` queued packets without consuming quota or spinning, return
    promptly on connection write errors, retain sent QoS 1/2 packets in `Inflight`
    until real `PUBACK` / `PUBCOMP`, and defer outbound Topic Alias confirmation
    until `nb.WriteTo(cl.Net.Conn)` succeeds under `cl.writeMu`.
- Regression tests: `TestRetainedExpiryPersistenceDoesNotDeleteConcurrentNewBadgerAndReopen`,
  `TestRetainedExpiryPersistenceDoesNotDeleteConcurrentNewBolt`,
  `TestRetainedVersionStateBoundedAfterRepeatedWriteAndDelete`,
  `TestRetainedVersionStateReclaimsAfterConcurrentExpirySettles`,
  `TestMQTT5OnPublishHookRejectionAckTypeByQoS`,
  `TestInlineSubscribeSkipsExpiredAndReplaysValidRetained`,
  `TestReceiveMaximumQueuedExpiredPacketDroppedAndTopicAliasSafe`,
  `TestReceiveMaximumQueuedQoS2HandshakeAndNextDelivery`,
  `TestQueuedWriteErrorsDoNotSpin`, and
  `TestTopicAliasDroppedFirstPublishInWritePacketDoesNotCorruptNext` in `comqtt/mqtt`.

### Remove when upstream is fixed

1. Delete the `replace` directive in `go.mod`.
2. Upgrade: `go get github.com/wind-c/comqtt/v2@<fixed-version>` (or the fixed
   pseudo-version if no release exists yet).
3. Run `go test ./...` and the regression tests. Remove this file and the fork
   dependency once the tests pass on the upstream version.
