#!/usr/bin/env bash
# Beat 2: Injects a stuck `stock-count` Postgres transaction holding
# LOCK TABLE orders IN SHARE MODE, then waits until confirmed orders pile up
# in BOTH app RAM and Redis RAM while Postgres is blocked.
#
# Usage: ./demo/break.sh
set -euo pipefail
cd "$(dirname "$0")"
# shellcheck source=/dev/null
source ./.demo-env

# shellcheck disable=SC2016
vx machine exec "$DB_ID" --no-terminal -- bash -lc '
  pkill -f "^python3 /usr/local/bin/demo-app.py stock-count" 2>/dev/null || true
  rm -f /run/demo/stock-count.ready
  setsid -f python3 /usr/local/bin/demo-app.py stock-count 127.0.0.1 >/var/log/stock-count.log 2>&1 </dev/null
  for _ in $(seq 30); do [ -s /run/demo/stock-count.ready ] && exit 0; sleep 0.2; done
  tail -20 /var/log/stock-count.log >&2; exit 1
'

echo "Fault active: stock-count holds LOCK TABLE orders IN SHARE MODE on db."
echo "Waiting for confirmed orders to pile up in app RAM and Redis RAM..."
for _ in $(seq 40); do
  buf=$(vx machine exec "$APP_ID" --no-terminal -- sh -c 'cat /run/demo/intake.buffered 2>/dev/null || echo 0')
  qlen=$(vx machine exec "$REDIS_ID" --no-terminal -- redis-cli llen queue)
  if [ "$buf" -ge 30 ] && [ "$qlen" -ge 120 ]; then
    break
  fi
  sleep 0.5
done

confirmed=$(vx machine exec "$APP_ID" --no-terminal -- wc -l /run/demo/confirmed | awk '{print $1}')
stored=$(vx machine exec "$DB_ID" --no-terminal -- psql -U postgres -d shop -Atc 'SELECT count(*) FROM orders')
buf=$(vx machine exec "$APP_ID" --no-terminal -- sh -c 'cat /run/demo/intake.buffered 2>/dev/null || echo 0')
qlen=$(vx machine exec "$REDIS_ID" --no-terminal -- redis-cli llen queue)
echo "System stuck:"
echo "  confirmed orders:  $confirmed"
echo "  stored in db:      $stored"
echo "  in Redis RAM only: $qlen"
echo "  in app RAM only:   $buf"
