# Where does the 5,000-device reconnect window come from?

Follow-up to the first probe. The earlier note blamed clean-session queue
deletion. That was wrong. This document lists the experiments that changed the
conclusion.

## Method

All runs: 5,000 MQTT 3.1.1 clients, `CleanSession=true` unless stated, six QoS 1
filters in one SUBSCRIBE unless stated, same client IDs on reconnect, all
connections launched at once, `mqttload` in a separate container sharing the
broker's network namespace. Broker: RabbitMQ 4.4.1, `backlog=4096`,
`+P 2000000`, `ERL_MAX_PORTS=2000000`. Host: macOS, 8 vCPU, **shared and
loaded** (load average 8–10 during the runs); this inflates absolute numbers
and adds run-to-run variance.

The Tio process was stopped for broker-only runs. Auth was either the broker's
internal backend (5,000 imported users with `.*` permissions, no HTTP at all)
or the HTTP backend, warm or cold cache.

## Results

| # | Setup | CONNACK p50 | SUBACK p50 | Wall |
| ---: | --- | ---: | ---: | ---: |
| A | Fresh broker, no old queues, HTTP cache warm | 0.6–0.9 s | 4.8–7.2 s | 6–9 s |
| B | Fresh broker, HTTP cache cold | 2.0 s | 8.3 s | 21.4 s |
| C | 30 s gap so old queues are gone, HTTP cache warm | 0.9–2.5 s | 3.4–9.5 s | 5.1–13.0 s |
| D | Immediate reconnect, old queues still deleting | 0.9–2.9 s | 7.4–10.0 s | 9–14 s |
| E | **Internal auth only** (no HTTP, no cache) | 0.5–1.2 s | 5.7–7.9 s | 7.3–9.7 s |
| F | Connect only, 0 filters, internal auth | 0.7 s | — | 1.9 s |
| G | 1 filter, internal auth | 0.8 s | 1.5–3.0 s | 4.2 s |
| H | 6 QoS 0 filters (no per-device queue) | 0.7 s | 10.1 s | 12.1 s |
| I | 6 short 3-level filters instead of 7-level Tio topics | 1.6 s | 13.6 s | 20.9 s |
| J | Full stack: Tio + presence + HTTP cache | 0.8–2.1 s | 7.4–13.2 s | 9.2–14.3 s |

Queue count after a 5,000-device disconnect was back to 0–3 within seconds
(sampled with `rabbitmqctl eval 'length(rabbit_amqqueue:list()).'`). During
reconnect the count stayed near 5,000 because new queues replace old ones; it
never showed a multi-second backlog of 5,000 old queues.

Broker CPU during the storm was 300–560 % (3–5 cores) in `docker stats`, so the
work is CPU-bound, not a single lock or an idle wait.

## Hypotheses

| Hypothesis | Verdict | Evidence |
| --- | --- | --- |
| Old clean-session queues/bindings are the gate | **Rejected as the main cause** | A (fresh broker) and C (30 s gap) are not faster than D; queue count returns to baseline within seconds |
| Auth backend / ACL calls are the gate | Rejected | E (internal auth, no HTTP) is the same as A; B shows the separate cost of *uncached* HTTP auth |
| Topic length / trie depth is the gate | Rejected | I (short topics) is not faster |
| Per-device queue process creation is the gate | Rejected | H (QoS 0, virtual queue) is not faster |
| Broker processing of 5,000 simultaneous CONNECTs + 6 SUBSCRIBE bindings each is the gate | **Supported** | F (CONNECT only) ~2 s; G (1 filter) ~3–4 s; six filters ~6–11 s; scales with filter count |
| Tio presence/management is a large part | Minor | J vs E differs by ~1–3 s, within host noise |

## Revised conclusion

The 9–14 s reconnect window measured on this host is mostly the broker's
CPU-bound work for **5,000 simultaneous CONNECTs plus 5,000 × 6 subscription
bindings**, not clean-session queue cleanup. Approximate breakdown at this
scale: ~2 s for CONNECTs, ~1 s per additional filter per device at p50, so six
filters land around 6–10 s; a shared/loaded host pushes the tail to 14 s.
Tio's presence/reconcile path adds a few seconds. Uncached HTTP auth at this
concurrency is a separate failure mode (~21 s and CONNACK failures).

Practical consequences:

- Fewer subscriptions per device (wider filters) is the largest lever; six
  filters cost roughly twice one filter.
- QoS 0 does not help; bindings are still registered.
- Admission control (reconnect jitter / per-second accept limit) trades total
  drain time for low per-device CONNACK/SUBACK latency. Without jitter, every
  device waits in the same queue, so p50 ≈ wall.
- Do not size the production budget from this Mac. Re-run on a dedicated Linux
  host; the same shape should scale with cores, subject to the topic exchange
  binding path.

## Reproduce

```bash
# broker with internal users (no HTTP auth)
python3 - <<'PY'
import json
users=[{"name":f"dev{i:04d}","password":"pw123","tags":""} for i in range(1,5001)]
perms=[{"user":u["name"],"vhost":"/","configure":".*","write":".*","read":".*"} for u in users]
json.dump({"users":users,"permissions":perms},open("/tmp/defs.json","w"))
PY
curl -u tio:tio -H 'content-type: application/json' --data-binary @/tmp/defs.json \
  http://127.0.0.1:15672/api/definitions

# load from a container that shares the broker network and mounts the binary
docker run --rm --network container:tio-rabbitmq-probe -v /tmp:/data rabbitmq:4-management \
  /data/mqttload-linux -n 5000 -rounds 1 -hold 5s -concurrency 0 -topics 6
```

Useful `mqttload` flags for this investigation: `-topics N` (0 = connect only),
`-qos 0|1`, `-short` (short filters), `-gap` (wait after disconnect), `-clean`.
