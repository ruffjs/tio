#!/usr/bin/env bash
# Runs the simple-protocol device probe. Uses an existing Tio on :9000 + :1883
# when one is ready; otherwise starts a temporary simple/JSON Tio, creates a
# throwaway device, runs the probe, and cleans everything up.
set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
API_URL='http://127.0.0.1:9000/api/v1/things/?pageSize=1'
MQTT_PORT=1883
THING_ID=${TIO_THING_ID:-test}
DEVICE_PASSWORD=${TIO_DEVICE_PASSWORD:-test-password}

api_ready() {
	curl --fail --silent --show-error --max-time 2 \
		--user admin:public "$API_URL" >/dev/null 2>&1
}

mqtt_ready() {
	nc -z -w 2 localhost "$MQTT_PORT" >/dev/null 2>&1
}

run_probe() {
	cd "$ROOT"
	TIO_THING_ID="$THING_ID" go run ./demos/simple
}

thing_status() {
	curl --silent --output /dev/null --write-out '%{http_code}' \
		--user admin:public "http://127.0.0.1:9000/api/v1/things/$THING_ID" 2>/dev/null || true
}

server_mode() {
	curl --silent --user admin:public http://127.0.0.1:9000/private/api/config 2>/dev/null |
		python3 -c 'import sys,json; print(json.load(sys.stdin).get("data",{}).get("protocol",{}).get("mode",""))' 2>/dev/null || true
}

ensure_thing() {
	if [ "$(thing_status)" = 200 ]; then
		# Existing device: keep TIO_DEVICE_PASSWORD when set, otherwise the
		# probe reads the password from TIO_SQLITE / tio.sqlite.
		return 0
	fi
	echo "device $THING_ID not found on the running Tio; creating it"
	code=$(curl --silent --output /dev/null --write-out '%{http_code}' \
		--user admin:public --header 'Content-Type: application/json' \
		--request POST --data "{\"thingId\":\"$THING_ID\",\"password\":\"$DEVICE_PASSWORD\",\"authType\":\"password\",\"messageProtocol\":\"simple\"}" \
		http://127.0.0.1:9000/api/v1/things 2>/dev/null || true)
	case "$code" in
	200 | 409)
		export TIO_DEVICE_PASSWORD="$DEVICE_PASSWORD"
		return 0
		;;
	esac
	echo "error: failed to create probe device $THING_ID (HTTP $code)" >&2
	return 1
}

api_ready && api_up=1 || api_up=0
mqtt_ready && mqtt_up=1 || mqtt_up=0

if [ "$api_up" -eq 1 ] && [ "$mqtt_up" -eq 1 ]; then
	echo "Using the running Tio on :9000 with MQTT on :$MQTT_PORT"
	mode=$(server_mode)
	if [ "$mode" = "legacy" ]; then
		echo "error: the running Tio is in legacy mode; the simple probe needs simple or dual mode." >&2
		echo "hint: stop it to let this target start a temporary simple/JSON server." >&2
		exit 1
	fi
	ensure_thing
	if ! run_probe; then
		echo "hint: the running Tio must use protocol.mode=simple (or dual with a simple thing)." >&2
		echo "hint: for an existing device, set TIO_DEVICE_PASSWORD or TIO_SQLITE to match the server." >&2
		echo "hint: stop it to let this target start a temporary simple/JSON server." >&2
		exit 1
	fi
	exit 0
fi

if [ "$api_up" -eq 1 ] || [ "$mqtt_up" -eq 1 ]; then
	echo "error: only one demo port is in use (api=$api_up mqtt=$mqtt_up)" >&2
	echo "hint: stop the existing Tio, or start it with admin/public, simple mode and MQTT :1883" >&2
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
  mode: simple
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

created=0
for _ in $(seq 1 10); do
	code=$(curl --silent --output /dev/null --write-out '%{http_code}' \
		--user admin:public --header 'Content-Type: application/json' \
		--request POST --data "{\"thingId\":\"$THING_ID\",\"password\":\"$DEVICE_PASSWORD\",\"authType\":\"password\",\"messageProtocol\":\"simple\"}" \
		http://127.0.0.1:9000/api/v1/things || true)
	case "$code" in
	200) created=1; break ;;
	409) created=1; break ;;
	*) sleep 0.2 ;;
	esac
done
if [ "$created" -ne 1 ]; then
	echo "error: failed to create probe device $THING_ID" >&2
	tail -n 40 "$TMP/tio.log" >&2 || true
	exit 1
fi
export TIO_DEVICE_PASSWORD="$DEVICE_PASSWORD"

run_probe
