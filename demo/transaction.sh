#!/usr/bin/env bash
# Beat 1: Live uncommitted Postgres transaction survives `vx-ramify fork`
# across isolated Virtax networks with different IPs — same pg_backend_pid()
# COMMITs in t1, ROLLBACKs in t2, and stays untouched in original.
#
# Usage: ./demo/transaction.sh [copy1] [copy2]
set -euo pipefail
cd "$(dirname "$0")"
# shellcheck source=/dev/null
source ./.demo-env

RAMIFY=${RAMIFY:-vx-ramify}
c1=${1:-t1}
c2=${2:-t2}
order_id=$((9000000 + RANDOM))

die() { echo "transaction.sh: $*" >&2; exit 1; }

in_app() {
  if [ -n "$1" ]; then "$RAMIFY" exec --no-record "$1" app -- "${@:2}"; else vx machine exec "$APP_ID" --no-terminal -- "${@:2}"; fi </dev/null
}
in_db() {
  if [ -n "$1" ]; then "$RAMIFY" exec --no-record "$1" db -- "${@:2}"; else vx machine exec "$DB_ID" --no-terminal -- "${@:2}"; fi </dev/null
}

vx machine exec "$APP_ID" --no-terminal --input -- bash -s <<'SETUP'
set -euo pipefail
cat >/usr/local/bin/open-psql <<'SH'
#!/bin/bash
echo $$ >/run/open-psql.pid
exec 3<>/run/open-psql.in
exec psql -h db -U postgres -d shop -At <&3 >/run/open-psql.out 2>&1
SH
cat >/usr/local/bin/type-sql <<'SH'
#!/bin/bash
alive() { kill -0 "$(cat /run/open-psql.pid)" 2>/dev/null; }
mark=$(date +%s%N)
alive && printf '\\echo begin-%s\n%s;\n\\echo end-%s\n' "$mark" "$1" "$mark" 1<>/run/open-psql.in
for _ in $(seq 100); do
  alive || break
  if grep -qx "end-$mark" /run/open-psql.out; then
    sed "0,/^begin-$mark$/d; /^end-$mark$/,\$d" /run/open-psql.out
    exit
  fi
  sleep 0.1
done
echo "no answer on open psql connection:" >&2
tail -n 5 /run/open-psql.out >&2
exit 1
SH
chmod +x /usr/local/bin/open-psql /usr/local/bin/type-sql
[ ! -e /run/open-psql.pid ] || pkill -x psql -F /run/open-psql.pid 2>/dev/null || true
rm -f /run/open-psql.*
mkfifo /run/open-psql.in
setsid -f open-psql </dev/null >/dev/null 2>&1
for _ in $(seq 50); do [ -s /run/open-psql.pid ] && exit 0; sleep 0.1; done
exit 1
SETUP

cleanup() {
  in_app "" pkill -x psql -F /run/open-psql.pid 2>/dev/null || true
  "$RAMIFY" destroy "$c1" "$c2" --yes >/dev/null 2>&1 || true
}
trap cleanup EXIT

expect_sql() {
  local want=$1 copy=$2 sql=$3 got
  got=$(in_app "$copy" type-sql "$sql")
  [ "$got" = "$want" ] || die "${copy:-original} answered '$got' to '$sql' (want '$want')"
}

row() {
  local label=$1 copy=$2 action=$3 want=$4 now count stored
  [ -z "$action" ] || expect_sql "$action" "$copy" "$action"
  now=$(in_app "$copy" type-sql 'SELECT pg_backend_pid()')
  [ "$now" = "$session" ] || die "$label has pg_backend_pid=$now, want $session"
  count=$(in_db "$copy" psql -U postgres -d shop -Atc "SELECT count(*) FROM orders WHERE id = $order_id")
  [ "$count" = 1 ] && stored=yes || stored=no
  printf '%-10s %-12s %-10s %s\n' "$label" "${action:--}" "$now" "$stored"
  [ "$stored" = "$want" ] || die "$label: order stored is '$stored', want '$want'"
}

echo "Opening a Postgres transaction from app -> db (order $order_id) and pausing mid-transaction..."
expect_sql BEGIN "" BEGIN
expect_sql "INSERT 0 1" "" "INSERT INTO orders (id) VALUES ($order_id)"
session=$(in_app "" type-sql 'SELECT pg_backend_pid()')

echo
printf '%-10s %-12s %-10s %s\n' "TARGET" "THE APP SAYS" "PG SESSION" "ORDER STORED"
row original "" "" no

echo
echo "\$ $RAMIFY fork $c1 $c2 --network $NET_ID"
"$RAMIFY" fork "$c1" "$c2" --network "$NET_ID"

echo
row "$c1" "$c1" COMMIT yes
row "$c2" "$c2" ROLLBACK no
row original "" "" no
echo
echo "PASS: identical Postgres session ($session) committed in $c1, rolled back in $c2, untouched in original."
