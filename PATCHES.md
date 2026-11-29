# Dependency patches

Temporary dependency patches that must be removed once upstream ships the fix.

## comqtt #197 — recursive RLock in `Clients.GetByListener`

- Upstream issue: https://github.com/wind-c/comqtt/issues/197
- Upstream version: `v2.6.7`
- Patched fork: `github.com/ogofly/comqtt`, branch `tio/issue-197`, tag `v2.6.7-tio.1`
- Patch: in `mqtt/clients.go`, use `len(cl.internal)` instead of `cl.Len()` while
  already holding `RLock`. `Len()` takes `RLock` again and can deadlock against a
  waiting `Delete()` writer.
- Regression test: `connector/mqtt/embed/clients_deadlock_197_test.go`
- `go.mod` pins it with a `replace` directive with a comment.

### Remove when upstream is fixed

1. Delete the `replace` directive in `go.mod`.
2. Upgrade: `go get github.com/wind-c/comqtt/v2@<fixed-version>` (or the fixed
   pseudo-version if no release exists yet).
3. Run `go test ./...` and the regression test. Remove this file and the fork
   dependency once the test passes on the upstream version.
