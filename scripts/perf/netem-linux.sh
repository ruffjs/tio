#!/usr/bin/env bash
set -euo pipefail

# Simulate public-network latency, jitter, and packet loss on Linux using tc netem.
# Usage:
#   ./scripts/perf/netem-linux.sh apply [iface] [delay] [jitter] [loss]
#   ./scripts/perf/netem-linux.sh status [iface]
#   ./scripts/perf/netem-linux.sh clear [iface]
#
# Defaults: iface=eth0, delay=200ms, jitter=50ms, loss=2%

if [[ "$(uname -s)" != "Linux" ]]; then
  echo "error: tc netem is only supported on Linux (detected $(uname -s))." >&2
  exit 1
fi

if ! command -v tc >/dev/null 2>&1; then
  echo "error: 'tc' command not found (install iproute2)." >&2
  exit 1
fi

cmd="${1:-}"
iface="${2:-eth0}"
delay="${3:-200ms}"
jitter="${4:-50ms}"
loss="${5:-2%}"

case "$cmd" in
  apply)
    if [[ "${EUID:-$(id -u)}" -ne 0 ]]; then
      echo "hint: run as root or via sudo (tc qdisc replace requires CAP_NET_ADMIN)." >&2
    fi
    tc qdisc replace dev "$iface" root netem delay "$delay" "$jitter" distribution normal loss "$loss"
    echo "applied netem on $iface: delay=$delay jitter=$jitter loss=$loss"
    ;;
  clear)
    if [[ "${EUID:-$(id -u)}" -ne 0 ]]; then
      echo "hint: run as root or via sudo (tc qdisc del requires CAP_NET_ADMIN)." >&2
    fi
    tc qdisc del dev "$iface" root 2>/dev/null || true
    echo "cleared netem on $iface"
    ;;
  status)
    tc qdisc show dev "$iface"
    ;;
  *)
    echo "usage: $0 {apply|clear|status} [iface=eth0] [delay=200ms] [jitter=50ms] [loss=2%]" >&2
    exit 2
    ;;
esac
