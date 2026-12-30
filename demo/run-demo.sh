#!/usr/bin/env bash
# Complete 5-beat end-to-end demo of vx-ramify:
#   Beat 1: Live uncommitted Postgres TX -> fork t1 t2 -> COMMIT vs ROLLBACK (same pg_backend_pid)
#   Beat 2: Inject stuck stock-count lock -> orders pile up in app RAM + Redis RAM
#   Beat 3: Fork prod ONCE -> zero-prod-pause `branch` into 4 parallel repair attempts
#           (restart-app, restart-redis, restart-db ALL REJECTED; surgical fix ACCEPTED)
#   Beat 4: `diff` + `extract-fix` (Zeller ddmin collapses 8 exploratory cmds -> 1 verified cmd)
#   Beat 5: `apply --fix-file fix.json --yes` heals live production -> 0 orders lost!
#
# Usage: ./demo/run-demo.sh
set -euo pipefail
cd "$(dirname "$0")"
# shellcheck source=/dev/null
source ./.demo-env

RAMIFY=${RAMIFY:-vx-ramify}
export CHECK_WAIT=${CHECK_WAIT:-5}

cleanup() {
  "$RAMIFY" destroy base try-restart-app try-restart-redis try-restart-db try-agent --yes >/dev/null 2>&1 || true
}
trap cleanup EXIT

# must_reject <copy> <lost|stranded>: the referee has to say why, not just fail.
must_reject() {
  local verdict
  if verdict=$(./check.sh "$1"); then echo "run-demo.sh: the referee accepted $1" >&2; exit 1; fi
  echo "$verdict"
  grep -qE "^REJECTED .* $2=[1-9]" <<<"$verdict" || { echo "run-demo.sh: expected $1 to be rejected for $2 orders" >&2; exit 1; }
}

echo "=================================================================="
echo "BEAT 1: Live TCP transaction across isolated Virtax networks"
echo "=================================================================="
./transaction.sh t1 t2

echo
echo "=================================================================="
echo "BEAT 2: Inject production fault (locked orders table)"
echo "=================================================================="
./break.sh

echo
echo "=================================================================="
echo "BEAT 3: Fork prod ONCE, branch 4 repair copies (0 ms prod pause)"
echo "=================================================================="
echo "\$ $RAMIFY fork base --network $NET_ID"
"$RAMIFY" fork base --network "$NET_ID"

echo
echo "\$ $RAMIFY branch base try-restart-app try-restart-redis try-restart-db try-agent"
"$RAMIFY" branch base try-restart-app try-restart-redis try-restart-db try-agent

echo
echo "--- Repair 1: Restart app (then clear lock — app RAM buffer is still lost) ---"
"$RAMIFY" exec try-restart-app app -- /usr/local/bin/start-app
"$RAMIFY" exec try-restart-app db -- psql -U postgres -d shop -Atc "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name = 'stock-count'" >/dev/null
must_reject try-restart-app lost

echo
echo "--- Repair 2: Restart Redis (then clear lock — Redis RAM queue is still lost) ---"
"$RAMIFY" exec try-restart-redis redis -- /usr/local/bin/start-redis
"$RAMIFY" exec try-restart-redis db -- psql -U postgres -d shop -Atc "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name = 'stock-count'" >/dev/null
must_reject try-restart-redis lost

echo
echo "--- Repair 3: Restart Postgres (cuts worker's connection — queued orders are stranded in Redis) ---"
# shellcheck disable=SC2016
"$RAMIFY" exec try-restart-db db -- bash -lc 'read -r v c _ < <(pg_lsclusters -h); setsid pg_ctlcluster "$v" "$c" restart </dev/null >/dev/null 2>&1'
must_reject try-restart-db stranded

echo
echo "--- Repair 4: Agent investigation (5 probes + 2 state-mutating red herrings + 1 surgical fix) ---"
"$RAMIFY" exec try-agent app -- ps -eo pid,comm,args >/dev/null
"$RAMIFY" exec try-agent redis -- redis-cli llen queue >/dev/null
"$RAMIFY" exec try-agent redis -- redis-cli config set tcp-keepalive 60 >/dev/null
"$RAMIFY" exec try-agent db -- psql -U postgres -d shop -c "SELECT pid, application_name, state, wait_event FROM pg_stat_activity WHERE datname='shop'" >/dev/null
"$RAMIFY" exec try-agent db -- psql -U postgres -d shop -c "CHECKPOINT" >/dev/null
"$RAMIFY" exec try-agent db -- psql -U postgres -d shop -c "SELECT relation::regclass, mode, granted, pid FROM pg_locks WHERE relation IS NOT NULL" >/dev/null
terminated=$("$RAMIFY" exec try-agent db -- psql -U postgres -d shop -Atc "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name = 'stock-count'")
echo "  pg_terminate_backend(stock-count) -> ${terminated:-none}"
"$RAMIFY" exec try-agent db -- psql -U postgres -d shop -Atc "SELECT count(*) FROM orders" >/dev/null

echo
echo "=================================================================="
echo "BEAT 4: Diff & Delta-Debugged Verified Fix Extraction (ddmin)"
echo "=================================================================="
echo "\$ $RAMIFY diff base try-agent"
"$RAMIFY" diff base try-agent

echo
echo "--- Grading repaired copy try-agent ---"
./check.sh try-agent

echo
echo "\$ $RAMIFY extract-fix try-agent --baseline base --out fix.sh --out-json fix.json -- ./check.sh"
"$RAMIFY" extract-fix try-agent --baseline base --out fix.sh --out-json fix.json -- ./check.sh
[ "$(jq '.minimal_steps | length' fix.json)" = 1 ] || { echo "run-demo.sh: expected a fix of 1 command" >&2; exit 1; }

echo
echo "--- Generated verified script (fix.sh) ---"
cat fix.sh

echo
echo "=================================================================="
echo "BEAT 5: Close the loop on live production (dry-run -> apply)"
echo "=================================================================="
echo "\$ $RAMIFY apply --fix-file fix.json"
"$RAMIFY" apply --fix-file fix.json

echo
echo "\$ $RAMIFY apply --fix-file fix.json --yes"
"$RAMIFY" apply --fix-file fix.json --yes

echo
echo "--- Verifying live original production system ---"
./check.sh --originals

echo
echo "ALL 5 BEATS PASSED."
