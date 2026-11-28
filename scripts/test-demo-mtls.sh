#!/usr/bin/env bash
# Runs the mTLS demo test. Uses an existing Tio on :9000 + :8883 when one is
# ready; otherwise starts a temporary Tio with the mTLS demo config and cleans
# it up afterwards. Fails clearly when only one of the two ports is occupied.
set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
API_URL='http://127.0.0.1:9000/api/v1/things/?pageSize=1'
TLS_PORT=8883

api_ready() {
	curl --fail --silent --show-error --max-time 2 \
		--user admin:public "$API_URL" >/dev/null 2>&1
}

tls_ready() {
	nc -z -w 2 localhost "$TLS_PORT" >/dev/null 2>&1
}

api_ready && api_up=1 || api_up=0
tls_ready && tls_up=1 || tls_up=0

if [ "$api_up" -eq 1 ] && [ "$tls_up" -eq 1 ]; then
	echo "Using the running Tio on :9000 with MQTT TLS on :$TLS_PORT"
	cd "$ROOT"
	exec go test -tags=demo ./demos/mtls/device -count=1 "$@"
fi

if [ "$api_up" -eq 1 ] || [ "$tls_up" -eq 1 ]; then
	echo "error: only one demo port is in use (api=$api_up tls=$tls_up)" >&2
	echo "hint: stop the existing Tio, or start it with demos/mtls/config.mtls.yaml" >&2
	exit 1
fi

TMP=$(mktemp -d)
PID=""
cleanup() {
	if [ -n "$PID" ]; then
		kill "$PID" 2>/dev/null || true
		for _ in $(seq 1 50); do
			kill -0 "$PID" 2>/dev/null || break
			sleep 0.1
		done
		kill -9 "$PID" 2>/dev/null || true
		wait "$PID" 2>/dev/null || true
	fi
	rm -rf "$TMP"
}
trap cleanup EXIT

sed \
	-e "s|\"./demos/|\"$ROOT/demos/|g" \
	-e "s|filePath: ./data/mqtt/comqtt.db|filePath: $TMP/comqtt.db|" \
	-e "s|filePath: tio.sqlite|filePath: $TMP/tio.sqlite|" \
	"$ROOT/demos/mtls/config.mtls.yaml" >"$TMP/config.yaml"

cd "$ROOT"
go build -o "$TMP/tio" ./cmd/tio
( cd "$TMP" && exec ./tio >"$TMP/tio.log" 2>&1 ) &
PID=$!

ready=0
for _ in $(seq 1 100); do
	if ! kill -0 "$PID" 2>/dev/null; then
		echo "error: temporary Tio exited during startup" >&2
		tail -n 40 "$TMP/tio.log" >&2 || true
		exit 1
	fi
	if api_ready && tls_ready; then
		ready=1
		break
	fi
	sleep 0.2
done
if [ "$ready" -ne 1 ]; then
	echo "error: temporary Tio did not become ready on :9000/:$TLS_PORT" >&2
	tail -n 40 "$TMP/tio.log" >&2 || true
	exit 1
fi

go test -tags=demo ./demos/mtls/device -count=1 "$@"
