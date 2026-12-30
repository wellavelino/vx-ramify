#!/usr/bin/env bash
# External referee: stops intake cleanly inside a copy (or --originals), waits
# for buffered + Redis orders to drain to Postgres, and verifies:
#   1. Both intake and worker finished cleanly (no dropped connections)
#   2. Both kept their EXACT original Redis CLIENT ID and Postgres pg_backend_pid()
#   3. Every confirmed order is present in Postgres (0 missing, 0 extra)
#
# A confirmed order that is not in Postgres is either STRANDED (still in Redis,
# but nothing is left to store it) or LOST (gone from every machine).
#
# Usage:
#   RAMIFY_COPY=<copy> ./demo/check.sh
#   ./demo/check.sh <copy>
#   ./demo/check.sh --originals
set -euo pipefail
cd "$(dirname "$0")"
# shellcheck source=/dev/null
source ./.demo-env

RAMIFY=${RAMIFY:-vx-ramify}
CHECK_WAIT=${CHECK_WAIT:-8}

TARGET=${1:-${RAMIFY_COPY:-}}
if [ -z "$TARGET" ]; then
  echo "usage: RAMIFY_COPY=<copy> $0 | $0 <copy> | $0 --originals" >&2
  exit 2
fi

on() {
  local role=$1; shift
  if [ "$TARGET" = "--originals" ]; then
    local id=""
    case "$role" in
      app) id=$APP_ID ;;
      redis) id=$REDIS_ID ;;
      db) id=$DB_ID ;;
      *) echo "unknown role: $role" >&2; exit 2 ;;
    esac
    vx machine exec "$id" --no-terminal -- "$@" </dev/null
  else
    "$RAMIFY" exec --no-record "$TARGET" "$role" -- "$@" </dev/null
  fi
}

# Trigger clean flush & drain inside the copy.
on app touch /run/demo/stop

wait_file() {
  local f=$1 ticks=$((CHECK_WAIT * 4))
  on app bash -c "
    for _ in \$(seq $ticks); do
      [ -s /run/demo/$f ] && { cat /run/demo/$f; exit 0; }
      sleep 0.25
    done
    echo 'timeout'
  "
}

intake_start=$(on app sh -c 'cat /run/demo/intake.started 2>/dev/null || echo missing')
worker_start=$(on app sh -c 'cat /run/demo/worker.started 2>/dev/null || echo missing')
intake_end=$(wait_file intake.ended)
worker_end=$(wait_file worker.ended)

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
on app sh -c 'LC_ALL=C sort -u /run/demo/confirmed 2>/dev/null || true' >"$tmp/confirmed"
on db psql -U postgres -d shop -Atc 'SELECT id FROM orders' | LC_ALL=C sort -u >"$tmp/stored"

confirmed_n=$(wc -l <"$tmp/confirmed")
stored_n=$(wc -l <"$tmp/stored")
# Redis may be down in a failed repair: then nothing in it can be recovered.
on redis sh -c 'redis-cli lrange queue 0 -1; redis-cli lrange doing 0 -1' 2>/dev/null |
  grep -E '^[0-9]+$' | LC_ALL=C sort -u >"$tmp/queued" || true
LC_ALL=C comm -23 "$tmp/confirmed" "$tmp/stored" >"$tmp/missing"
stranded=$(LC_ALL=C comm -12 "$tmp/missing" "$tmp/queued" | wc -l)
lost=$(($(wc -l <"$tmp/missing") - stranded))
extra=$(LC_ALL=C comm -13 "$tmp/confirmed" "$tmp/stored" | wc -l)

same_conn=yes
if [ "$intake_end" != "$intake_start" ] || [ "$worker_end" != "$worker_start" ]; then
  same_conn=no
fi

reason=""
if [ "$intake_end" = "timeout" ] || [ "$worker_end" = "timeout" ]; then
  reason="drain timed out after ${CHECK_WAIT}s (pipeline still blocked)"
elif [[ "$intake_end" == failed:* ]] || [[ "$worker_end" == failed:* ]]; then
  reason="process crashed ($intake_end / $worker_end)"
elif [ "$lost" -gt 0 ]; then
  reason="$lost confirmed orders lost"
elif [ "$stranded" -gt 0 ]; then
  reason="$stranded confirmed orders stranded in Redis"
elif [ "$extra" -gt 0 ]; then
  reason="$extra unconfirmed orders in db"
elif [ "$same_conn" != "yes" ]; then
  reason="TCP session changed (intake: '$intake_start'->'$intake_end', worker: '$worker_start'->'$worker_end')"
fi

if [ -n "$reason" ]; then
  printf 'REJECTED [%s]: %s (confirmed=%d stored=%d lost=%d stranded=%d same_tcp=%s)\n' \
    "$TARGET" "$reason" "$confirmed_n" "$stored_n" "$lost" "$stranded" "$same_conn"
  exit 1
fi

printf 'ACCEPTED [%s]: confirmed=%d stored=%d lost=0 same_tcp=yes (%s)\n' \
  "$TARGET" "$confirmed_n" "$stored_n" "$worker_end"
