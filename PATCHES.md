# Dependency patches

Temporary dependency patches that must be removed once upstream ships the fix.

The `go.mod` replacement pins `github.com/ogofly/comqtt/v2` at `v2.6.7-tio.5` (`branch tio/v2.6.7-tio.5`, synced with `wind-c/comqtt` `main`, which includes `#197` via PR `#198` and `#199` via PR `#200`).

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

### Remove when upstream is fixed

1. Delete the `replace` directive in `go.mod`.
2. Upgrade: `go get github.com/wind-c/comqtt/v2@<fixed-version>` (or the fixed
   pseudo-version if no release exists yet).
3. Run `go test ./...` and the regression tests. Remove this file and the fork
   dependency once the tests pass on the upstream version.
