# Local MySQL comparison

Tio was re-run against a local MySQL 8.0.23 instead of SQLite. This is a probe,
not a controlled benchmark: the MySQL container is reached through Docker
Desktop port forwarding, the host is shared, and load average was 16–20 during
the MySQL runs (vs ~8–12 earlier). Treat wall times as indicative only.

## Setup

- New database `tio_rmq_probe` (utf8mb4), user `tio`, same 5,000 things.
- Tio: MySQL, `maxOpenConns=100`, `maxIdleConns=20`, `timezone=Asia%2FShanghai`.
- Broker: RabbitMQ 4.4.1, same 5,000 devices, six QoS 1 filters, same client
  IDs, `-concurrency 128`, 8 s hold, 256-device downlink sample.
- Auth cache on or off (`auth_cache.cache_ttl=60000` vs plain HTTP backend).

## Results (MySQL)

Cache on (`rabbitmq_auth_backend_cache`):

| Round | OK | Failed | Wall | CONNACK p50/p99 | SUBACK p50/p99 |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 0 | 5,000 | 0 | 18.5 s | 39 ms / 345 ms | 356 ms / 986 ms |
| 1 | 5,000 | 0 | 15.7 s | 1.4 s / 2.6 s | 13.0 s / 14.7 s |
| 2 | 5,000 | 0 | 19.0 s | 2.9 s / 4.7 s | 14.0 s / 16.8 s |

Downlink 256/256. SQLite reference under lighter load: 13.1 s initial,
9.7/10.9/13.7 s reconnect, downlink 256/256.

Cache off:

| Round | OK | Failed | Wall | CONNACK p50/p99 | SUBACK p50/p99 |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 0 | 5,000 | 0 | 26.6 s | 45 ms / 1.0 s | 514 ms / 1.4 s |
| 1 | 4,906 | 94 | 28.4 s | 5.1 s / 17.9 s | 16.6 s / 23.9 s |
| 2 | 4,994 | 6 | 31.2 s | 5.3 s / 13.3 s | 20.0 s / 25.7 s |

SQLite cache-off reference: 6 / 20 / 224 failures, 35–54 s wall.

## What the MySQL run changed

1. **Cache on stays correct.** 5,000/5,000 every round, 256/256 downlink,
   presence drained to 0 after the run. No `database is locked`-style stalls.
2. **Cache off still fails, with a different error.**
   ```
   [mysql] packets.go:58 read tcp 127.0.0.1:56527->127.0.0.1:3306: i/o timeout
   Mqtt client not authorized: thing not found ... error="invalid connection"
   ```
   Tio maps any `thingSvc.Get` error to an auth denial, so transient MySQL
   read timeouts become CONNACK `bad user name or password`. The failures are
   DB-access failures under 5,000 simultaneous auth calls, not wrong
   credentials. The auth cache removes the calls and therefore the failures.
3. **MySQL did not improve the no-cache storm here.** It replaced SQLite lock
   contention with connection/read timeouts through the forwarded 3306 port.
   A real deployment with Tio next to MySQL may behave differently; this
   setup cannot prove that.
4. **Presence writes are one transaction per event.** At 5,000 devices the
   presence index lags behind the connection events and drains afterwards.
   It reached 0 after the run, but batching `conn_status` updates would reduce
   the lag and the DB round trips.

## Recommendations

- Keep the auth cache even with MySQL. The cache is what makes the storm
  stable; the DB choice does not replace it.
- For MySQL, batch presence updates (one transaction per batch, not per
  device) and let auth distinguish a transient DB error from "thing not
  found" (retry or fail closed with a different error), instead of turning
  both into `bad user name or password`.
- Do not read the wall-time difference as "MySQL is slower". It is confounded
  by host load and the Docker Desktop port-forward path. Re-run with Tio on
  the same Docker network as MySQL on a dedicated host before sizing.

## Reproduce

Config: `config.mysql.yaml` in the run directory. Database:

```sql
CREATE DATABASE tio_rmq_probe CHARACTER SET utf8mb4;
GRANT ALL PRIVILEGES ON tio_rmq_probe.* TO 'tio'@'%';
```

Seed 5,000 things through `POST /api/v1/things/batch` (1,000 per call), then
run `mqttload` as in the main README. For the no-cache variant, use
`deployments/rabbitmq/conf/rabbitmq.conf` with `auth_backends.2 = http` and
without `rabbitmq_auth_backend_cache` in `enabled_plugins`.
