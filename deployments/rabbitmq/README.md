# RabbitMQ as Tio's MQTT broker — integration probe

This worktree adds a `rabbitmq` connector to Tio and records what was actually
verified against RabbitMQ 4.4.1 (MQTT plugin). It is a probe, not a finished
production connector: TLS, clusters and multi-instance Tio were not exercised.

## What was added

| Path | Purpose |
| --- | --- |
| `connector/rabbitmq/` | AMQP pub/sub, MQTT topic ↔ routing-key mapping, presence, Management API client |
| `connector/rabbitmq/auth.go` | HTTP auth/ACL endpoints RabbitMQ calls |
| `connector/rabbitmq/presence.go` | `amq.rabbitmq.event` consumer + Management API reconciliation |
| `connector/rabbitmq/mqtt_publisher.go` | retained publishes (AMQP cannot set the retain flag) |
| `cmd/mqttload/` | 5,000-client connect/subscribe/reconnect load generator |
| `deployments/rabbitmq/` | docker-compose, `rabbitmq.conf`, plugins file |
| `config-rabbitmq.example.yaml` | Tio config example |

Wiring is in `cmd/tio/main.go`: `connector.type: rabbitmq` starts the connector,
the internal auth HTTP server and the presence loop. The NATS path is unchanged.

## Run it yourself

The compose file starts RabbitMQ 4.4.1 with the MQTT plugin, event exchange,
HTTP auth backend and auth cache. Ports: 1883 MQTT, 5672 AMQP,
15672 management, 15675 MQTT over WebSocket.

```bash
cd deployments/rabbitmq
docker compose up -d
docker compose ps
curl -s -u tio:tio http://127.0.0.1:15672/api/overview | head -c 80
```

Start Tio from a directory that contains `config.yaml` (the repo root has its
own NATS config, so do not overwrite it):

```bash
cd /Users/liuyc/code/tio/.worktrees/rabbitmq-probe
go build -o /tmp/tio-run-tio ./cmd/tio
mkdir -p /tmp/tio-run
cp config-rabbitmq.example.yaml /tmp/tio-run/config.yaml          # SQLite
# or: cp config-rabbitmq-mysql.example.yaml /tmp/tio-run/config.yaml  # MySQL
cd /tmp/tio-run && /tmp/tio-run-tio
```

- SQLite creates `/tmp/tio-run/tio.sqlite` and starts with no things.
- The MySQL example uses the local `tio_rmq_probe` database that already
  contains 5,000 test things (`dev0001`..`dev5000`, password `pw123`).
- Tio listens on API `:9001` and its auth backend on `:18080`. RabbitMQ reaches
  it as `host.docker.internal:18080`; change `TIO_AUTH_BASE` in the compose
  file and `authListen` if you move either side.

Verify:

```bash
curl -s -u admin:public 'http://127.0.0.1:9001/api/v1/things?pageSize=1'
mosquitto_pub -h 127.0.0.1 -p 1883 -u dev0001 -P pw123 -i dev0001 \
  -t '$iothub/things/dev0001/shadows/name/default/update' -q 1 \
  -m '{"state":{"reported":{"temp":21}}}'
```

Load generator (run it inside the broker network namespace to avoid Docker
Desktop port-forwarding limits):

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o /tmp/mqttload ./cmd/mqttload
docker exec -i tio-rabbitmq sh -c 'cat > /tmp/mqttload && chmod +x /tmp/mqttload' < /tmp/mqttload
docker exec tio-rabbitmq /tmp/mqttload -n 5000 -rounds 3 -hold 8s -downlink 256
```

Stop:

```bash
pkill -f /tmp/tio-run-tio
cd deployments/rabbitmq && docker compose down
```

## Verified behaviour

| Check | Result |
| --- | --- |
| Password auth through HTTP backend | pass (wrong password → `deny`, CONNACK 4) |
| Topic ACL: own topics | pass |
| Topic ACL: other thing's topic | pass (denied, connection closed) |
| Topic ACL: global `#` subscription | pass (denied) |
| Queue ACL (`mqtt-subscription-<id>qos*`) | pass, other IDs denied |
| Shadow update → accepted reply to device | pass (MQTT → AMQP → Tio → AMQP → MQTT) |
| Presence connect / disconnect / remote address | pass |
| Kick device (`DELETE /api/v1/mqttBroker/clients/{id}`) | pass |
| Tio restart while devices stay connected | presence recovers 100/100 from snapshot |
| Broker restart | presence drops to 0; subscriptions restore automatically |
| Device reconnect after broker restart | presence returns 100/100 |
| Presence at 5,000 devices | 5,000/5,000 connected rows while online, 0 after all disconnect, no update errors |
| Retained publish | pass, but only through the MQTT publisher |
| Downlink fan-out (256 sampled devices) | 256/256 |
| WebSocket connect / subscribe / publish | pass (`ws://host:15675/ws`) |
| WebSocket wrong password | pass (CONNACK 4) |
| WebSocket cross-thing subscribe | pass (denied, connection closed) |
| WebSocket presence and kick | pass (`protocol` is `Web MQTT 3-1-1`) |

Observed auth backend traffic per device connection with six QoS 1
subscriptions: one `user`, one `vhost`, one exchange + one queue `resource`
check, one `topic` check per filter. RabbitMQ sends form-encoded POST bodies
including `username`, `password`, `client_id`, `ip`, `routing_key` (dots),
`resource`, `name` and `permission`.

## MQTT over WebSocket

The compose file enables `rabbitmq_web_mqtt` on port 15675. Browser clients use
the same thing ID, password, topic ACL and presence handling as TCP devices:

```text
ws://<host>:15675/ws
```

No Tio config change is needed: RabbitMQ delegates Web MQTT authentication and
authorization to the same HTTP backend as TCP MQTT.

- Browser example: serve `deployments/rabbitmq/` and open
  `web-mqtt-example.html` (it loads mqtt.js from unpkg):
  `python3 -m http.server 8080` then <http://localhost:8080/web-mqtt-example.html>.
- CLI check without a browser:
  `go build -o /tmp/wsprobe ./cmd/wsprobe` then
  `/tmp/wsprobe -url ws://127.0.0.1:15675/ws -user dev0001 -pass pw123 -id web1 -sub '$iothub/things/dev0001/#'`.
- If the web app is served over HTTPS, browsers block `ws://`. Configure
  `web_mqtt.ssl.port/certfile/keyfile/cacertfile` and use `wss://`.

Presence for Web MQTT connections is supported: the management snapshot filter
accepts the `Web MQTT` protocol and connection status is keyed by thing ID (the
browser client ID may differ). A snapshot that lags one interval no longer
marks a live connection offline.

## Load test

Environment: macOS, 8 CPU, Docker Desktop, RabbitMQ 4.4.1 (management + MQTT +
event exchange + HTTP auth), Tio with SQLite, 5,000 devices, one MQTT 3.1.1
connection each with `CleanSession=true` and six QoS 1 subscriptions in one
SUBSCRIBE. Reconnects use the same client IDs immediately after all connections
close. Times are connect + all six SUBACKs.

With `rabbitmq_auth_backend_cache` enabled (`cache_ttl = 60000`):

| Round | OK | Failed | Wall | p50 | p95 | p99 |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 0 (128 concurrent) | 5,000 | 0 | 13.1 s | 303 ms | 579 ms | 731 ms |
| 1 | 5,000 | 0 | 9.7 s | 9.1 s | 9.6 s | 9.7 s |
| 2 | 5,000 | 0 | 10.9 s | 10.6 s | 10.8 s | 10.9 s |
| 3 | 5,000 | 0 | 13.7 s | 13.2 s | 13.7 s | 13.7 s |

Scaling of the reconnect cost (one round, same shape): 500 devices 0.5 s;
2,500 devices 3.5 s; 5,000 devices 9 s. A follow-up experiment
([reconnect-window-investigation.md](reconnect-window-investigation.md)) shows
the dominant cost is the broker processing 5,000 simultaneous CONNECTs plus six
SUBSCRIBE bindings each, not clean-session queue deletion. Queue deletion adds
at most ~1–3 s and is inside run-to-run noise on this host. CONNECT-only takes
~2 s; one filter ~3 s; six filters ~6–10 s.

Without the auth cache the same run was not stable: 6 / 20 / 224 reconnect
failures in rounds 1–3, with 35–54 s wall times and `bad user name or password`
/ `not Authorized` CONNACKs from auth requests that timed out while Tio was
writing 5,000 presence rows to SQLite. The HTTP handler alone does ~22k req/s
at 200 concurrency when idle, so the failure is contention with presence
writes, not handler throughput. Use the cache (or MySQL) before any storm test.

## Known limits

- **Retained messages are node-local.** A retained publish is visible only on
  the node that stored it, and wildcard subscriptions never receive retained
  messages. Keep authoritative state in Tio/MySQL and resync on reconnect.
- **AMQP cannot set retain.** `PublishRetained` uses a separate MQTT client
  (`mqttUrl`/`mqttUser`). Without those settings retained publishes fail.
- **Auth cache staleness.** A disabled device or changed password stays
  authorized for up to `auth_cache.cache_ttl`.
- **Presence is eventually consistent.** Live events are repaired by a
  Management API snapshot every `reconcileIntervalSeconds`. On broker loss all
  devices are marked offline after `reconcileFailureLimit` failed snapshots.
  `presenceGraceSeconds` prevents reconnect flapping.
- **Mass reconnect is CPU-bound in the broker.** 5,000 simultaneous CONNECTs
  with six QoS 1 filters each take roughly 6–10 s of broker CPU (3–5 cores) on
  this shared host. One filter takes ~3 s and CONNECT-only ~2 s. QoS 0 does not
  help (bindings are still registered) and old queue deletion is not the driver.
  Fewer, wider filters and reconnect jitter are the useful levers.
- **MySQL was probed locally** (single node, MySQL 8.0.23): see
  [mysql-comparison.md](mysql-comparison.md). It stayed stable with the auth
  cache and still failed without it, with a different error (MySQL read
  timeout → auth denial).
- **Not tested here:** RabbitMQ cluster, TLS/mTLS, proxy protocol, quorum
  queues, two Tio instances competing on the durable queues.
- Docker Desktop's port forwarding adds its own connection limits; run the
  load generator in the broker's network namespace for meaningful numbers.
