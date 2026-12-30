#!/usr/bin/env bash
# Creates a 3-VM demo topology (app, redis, db) on plain Virtax — zero Tailscale,
# zero YAML config, zero SSH keys — and starts live order traffic.
#
# Usage: ./demo/up.sh
set -euo pipefail
cd "$(dirname "$0")"

IMAGE=${DEMO_IMAGE:-docker.io/library/debian:13}
MEM=${DEMO_MEM:-512M}
CPUS=${DEMO_CPUS:-1}
LABEL="vx-ramify-demo=shop"
ENV_FILE="$(pwd)/.demo-env"

die() { echo "demo/up.sh: $*" >&2; exit 1; }
command -v vx >/dev/null || die "vx is not on PATH"
command -v jq >/dev/null || die "jq is not on PATH"

if [ -f "$ENV_FILE" ]; then
  echo "Cleaning up previous demo state first..."
  ./down.sh >/dev/null 2>&1 || true
fi

echo "== 1/4 Creating Virtax network"
NET_ID=$(vx network create --name vx-ramify-demo --label "$LABEL" --json | jq -er .id)
echo "   network: $NET_ID"

create_vm() {
  local role=$1 disk_id vm_id
  disk_id=$(vx disk from-image "$IMAGE" --name "demo-$role-boot" --label "$LABEL" --json | jq -er .id)
  vx disk wait "$disk_id" >/dev/null 2>&1
  vm_id=$(vx machine create "$disk_id" \
    --name "$role" \
    --label "$LABEL" \
    --cpus "$CPUS" \
    --memory "$MEM" \
    --net "eth0=$NET_ID" \
    --known-as "eth0=$role" \
    --json -- /bin/sleep infinity | jq -er .id)
  local ready=0
  for _ in $(seq 60); do
    if vx machine exec "$vm_id" --no-terminal -- true >/dev/null 2>&1; then
      ready=1
      break
    fi
    sleep 0.5
  done
  [ "$ready" -eq 1 ] || die "VM $role ($vm_id) guest agent did not become ready"
  echo "$vm_id"
}

echo "== 2/4 Booting 3 plain Virtax VMs (app, redis, db) in parallel"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
pids=()
for role in app redis db; do
  create_vm "$role" >"$tmp/$role" &
  pids+=($!)
done
for pid in "${pids[@]}"; do wait "$pid"; done
APP_ID=$(cat "$tmp/app")
REDIS_ID=$(cat "$tmp/redis")
DB_ID=$(cat "$tmp/db")

cat >"$ENV_FILE" <<EOF
NET_ID=$NET_ID
APP_ID=$APP_ID
REDIS_ID=$REDIS_ID
DB_ID=$DB_ID
EOF
echo "   app=$APP_ID  redis=$REDIS_ID  db=$DB_ID"

install_vm() {
  local id=$1; shift
  vx machine exec "$id" --no-terminal --input -- bash -s <<EOF
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
{ apt-get update -q && apt-get install -y -q iproute2 nftables procps $*; } </dev/null >/tmp/setup.log 2>&1 || { tail -20 /tmp/setup.log >&2; exit 1; }
EOF
}

echo "== 3/4 Installing Postgres, Redis, and guest tools (iproute2 + nftables) in parallel"
install_vm "$REDIS_ID" redis-server & p1=$!
install_vm "$DB_ID" postgresql python3 python3-psycopg2 & p2=$!
install_vm "$APP_ID" python3 python3-psycopg2 postgresql-client redis-tools & p3=$!
for pid in "$p1" "$p2" "$p3"; do wait "$pid"; done

echo "== 4/4 Configuring Redis (RAM-only), Postgres, and live order pipeline"
vx machine exec "$REDIS_ID" --no-terminal --input -- bash -s <<'EOF'
set -euo pipefail
cat >/usr/local/bin/start-redis <<'SH'
#!/bin/sh
pkill -x redis-server 2>/dev/null && sleep 1 || true
exec setsid -f redis-server --bind 0.0.0.0 --protected-mode no --save "" --appendonly no >/var/log/redis.log 2>&1 </dev/null
SH
chmod +x /usr/local/bin/start-redis
start-redis
for _ in $(seq 20); do [ "$(redis-cli ping 2>/dev/null)" = PONG ] && exit 0; sleep 0.5; done
tail -20 /var/log/redis.log >&2; exit 1
EOF

vx machine exec "$DB_ID" --no-terminal --input -- bash -s <<'EOF'
set -euo pipefail
read -r version cluster _ < <(pg_lsclusters -h)
conf="/etc/postgresql/$version/$cluster"
echo "listen_addresses = '*'" >"$conf/conf.d/demo.conf"
printf '%s\n' 'local all all trust' 'host all postgres 127.0.0.1/32 trust' 'host shop postgres 10.0.0.0/8 trust' >"$conf/pg_hba.conf"
chown postgres: "$conf/conf.d/demo.conf" "$conf/pg_hba.conf"
setsid pg_ctlcluster "$version" "$cluster" restart </dev/null >/dev/null 2>&1
for _ in $(seq 30); do pg_isready -q && break; sleep 0.5; done
psql -q -U postgres -c 'DROP DATABASE IF EXISTS shop WITH (FORCE)' -c 'CREATE DATABASE shop'
psql -q -U postgres -d shop -c 'CREATE TABLE orders (id bigint PRIMARY KEY)'
EOF

vx machine exec "$APP_ID" --no-terminal --input -- sh -c 'cat >/usr/local/bin/shop.py' <shop.py
vx machine exec "$DB_ID" --no-terminal --input -- sh -c 'cat >/usr/local/bin/stock-count.py' <stock-count.py

vx machine exec "$APP_ID" --no-terminal --input -- bash -s <<'EOF'
set -euo pipefail
rm -rf /run/demo && mkdir -p /run/demo
cat >/usr/local/bin/start-app <<'SH'
#!/bin/sh
pkill -f "^python3 /usr/local/bin/shop.py intake" 2>/dev/null && sleep 0.5 || true
exec setsid -f python3 /usr/local/bin/shop.py intake redis >/var/log/intake.log 2>&1 </dev/null
SH
cat >/usr/local/bin/start-worker <<'SH'
#!/bin/sh
pkill -f "^python3 /usr/local/bin/shop.py worker" 2>/dev/null && sleep 0.5 || true
exec setsid -f python3 /usr/local/bin/shop.py worker redis db >/var/log/worker.log 2>&1 </dev/null
SH
chmod +x /usr/local/bin/start-app /usr/local/bin/start-worker
start-worker
for _ in $(seq 30); do [ -s /run/demo/worker.started ] && break; sleep 0.3; done
[ -s /run/demo/worker.started ] || { tail -20 /var/log/worker.log >&2; exit 1; }
start-app
for _ in $(seq 30); do [ -s /run/demo/intake.started ] && break; sleep 0.3; done
[ -s /run/demo/intake.started ] || { tail -20 /var/log/intake.log >&2; exit 1; }
EOF

# The connections that the referee expects to find again after a repair.
{
  echo "INTAKE_CONN='$(vx machine exec "$APP_ID" --no-terminal -- cat /run/demo/intake.started)'"
  echo "WORKER_CONN='$(vx machine exec "$APP_ID" --no-terminal -- cat /run/demo/worker.started)'"
} >>"$ENV_FILE"

echo
echo "Demo stack is live! Orders are flowing: app -> redis -> worker -> db"
echo "  intake: $(vx machine exec "$APP_ID" --no-terminal -- cat /run/demo/intake.started)"
echo "  worker: $(vx machine exec "$APP_ID" --no-terminal -- cat /run/demo/worker.started)"
echo "Next: ./demo/transaction.sh   or   ./demo/run-demo.sh"
