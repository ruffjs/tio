#!/usr/bin/env bash
# Runs the light demo test. Uses an existing Tio on :9000 + :1883 when one is
# ready; otherwise starts a temporary Tio with a legacy/JSON config and cleans
# it up afterwards. Fails clearly when only one of the two ports is occupied.
set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
API_URL='http://127.0.0.1:9000/api/v1/things/?pageSize=1'
MQTT_PORT=1883

api_ready() {
	curl --fail --silent --show-error --max-time 2 \
		--user admin:public "$API_URL" >/dev/null 2>&1
}

mqtt_ready() {
	nc -z -w 2 localhost "$MQTT_PORT" >/dev/null 2>&1
}

api_ready && api_up=1 || api_up=0
mqtt_ready && mqtt_up=1 || mqtt_up=0

if [ "$api_up" -eq 1 ] && [ "$mqtt_up" -eq 1 ]; then
	echo "Using the running Tio on :9000 with MQTT on :$MQTT_PORT"
	cd "$ROOT"
	exec go test -tags=demo ./demos/light -count=1 "$@"
fi

if [ "$api_up" -eq 1 ] || [ "$mqtt_up" -eq 1 ]; then
	echo "error: only one demo port is in use (api=$api_up mqtt=$mqtt_up)" >&2
	echo "hint: stop the existing Tio, or start it with admin/public and legacy/JSON" >&2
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

cat >"$TMP/config.yaml" <<EOF
api:
  port: 9000
  basicAuth:
    name: admin
    password: public
db:
  type: sqlite
  sqlite:
    filePath: $TMP/tio.sqlite
    showSql: false
protocol:
  defaultEncoding: json
  mode: legacy
connector:
  mqttBroker:
    tcpPort: $MQTT_PORT
    wsPort: 0
    storage:
      type: file
      filePath: $TMP/comqtt.db
    superUsers:
      - name: \$biz
        password: public
      - name: \$tio
        password: public
nats:
  enabled: false
log:
  level: info
EOF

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
	if api_ready && mqtt_ready; then
		ready=1
		break
	fi
	sleep 0.2
done
if [ "$ready" -ne 1 ]; then
	echo "error: temporary Tio did not become ready on :9000/:$MQTT_PORT" >&2
	tail -n 40 "$TMP/tio.log" >&2 || true
	exit 1
fi

go test -tags=demo ./demos/light -count=1 "$@"
