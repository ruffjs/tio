# Dependency patches

Temporary dependency patches that must be removed once upstream ships the fix.

The `go.mod` replacement pins `github.com/ogofly/comqtt/v2` at `v2.6.7-tio.4` (synced with `wind-c/comqtt` `main`, which includes `#197` via PR `#198` and `#199` via PR `#200`).

## comqtt retained replay with a trailing wildcard

- Branch: `github.com/ogofly/comqtt`, branch `tio/v2.6.7-tio.4`, tag `v2.6.7-tio.4`
- Patch: in `mqtt/topics.go`, match the current trie node and its descendants
  for a trailing `/#`. A subscription to `plant/#` receives retained packets
  for both `plant` and `plant/device`.
- Regression test: `TestRetainedStoreReadOnlyAtStartup` in `connector/mqtt/embed`.

### Remove when upstream is fixed

1. Delete the `replace` directive in `go.mod`.
2. Upgrade: `go get github.com/wind-c/comqtt/v2@<fixed-version>` (or the fixed
   pseudo-version if no release exists yet).
3. Run `go test ./...` and the regression test. Remove this file and the fork
   dependency once the test passes on the upstream version.
