# Dependency patches

Temporary dependency patches that must be removed once upstream ships the fix.

The `go.mod` replacement pins `github.com/ogofly/comqtt/v2` at `v2.6.7-tio.2`.

## comqtt #197 — recursive RLock in `Clients.GetByListener`

- Upstream issue: https://github.com/wind-c/comqtt/issues/197
- Upstream version: `v2.6.7`
- Patched fork: `github.com/ogofly/comqtt`, branch `tio/issue-197`, tag `v2.6.7-tio.1`
- Patch: in `mqtt/clients.go`, use `len(cl.internal)` instead of `cl.Len()` while
  already holding `RLock`. `Len()` takes `RLock` again and can deadlock against a
  waiting `Delete()` writer.
- Regression test: `connector/mqtt/embed/clients_deadlock_197_test.go`

## comqtt retained replay with a trailing wildcard

- Patch: in `mqtt/topics.go`, match the current trie node and its descendants
  for a trailing `/#`. A subscription to `plant/#` receives retained packets
  for both `plant` and `plant/device`.
- Regression test: `TestRetainedStoreReadOnlyAtStartup` in `connector/mqtt/embed`.

### Remove when upstream is fixed

1. Delete the `replace` directive in `go.mod`.
2. Upgrade: `go get github.com/wind-c/comqtt/v2@<fixed-version>` (or the fixed
   pseudo-version if no release exists yet).
3. Run `go test ./...` and both regression tests. Remove this file and the fork
   dependency once the tests pass on the upstream version.
