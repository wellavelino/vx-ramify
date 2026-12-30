#!/usr/bin/env bash
# Minimal standalone `vx`-only reproducer for the periodic
# `vx machine pause` latency spike of Virtax before 0.1.26 (round 9 and every 7th
# capture after it): https://github.com/boxd-sh/virtax/issues/2790
#
# Usage: ./scripts/virtax-pause-repro.sh [rounds]   (default: 10)
set -euo pipefail

ROUNDS=${1:-10}
LABEL="vx-repro=pause-spike"
NET_ID=""
DISK_ID=""
VM_ID=""

cleanup() {
  for p in $(vx point list --json 2>/dev/null | jq -r '.points[]? | select(.name | startswith("repro-pt-")) | .id'); do
    vx point remove "$p" >/dev/null 2>&1 || true
  done
  [ -z "$VM_ID" ] || { vx machine stop "$VM_ID" --force --wait >/dev/null 2>&1 || true; vx machine remove "$VM_ID" --disks boot >/dev/null 2>&1 || true; }
  [ -z "$DISK_ID" ] || vx disk remove "$DISK_ID" >/dev/null 2>&1 || true
  [ -z "$NET_ID" ] || vx network remove "$NET_ID" >/dev/null 2>&1 || true
}
trap cleanup EXIT

echo "vx version: $(vx version)"
NET_ID=$(vx network create --name vx-pause-repro --label "$LABEL" --json | jq -er .id)
DISK_ID=$(vx disk from-image docker.io/library/debian:13 --name vx-pause-repro-boot --label "$LABEL" --json | jq -er .id)
vx disk wait "$DISK_ID" >/dev/null 2>&1
VM_ID=$(vx machine create "$DISK_ID" --name repro-vm --label "$LABEL" --cpus 1 --memory 512M --net "eth0=$NET_ID" --json -- /bin/sleep infinity | jq -er .id)

for _ in $(seq 60); do
  vx machine exec "$VM_ID" --no-terminal -- true >/dev/null 2>&1 && break
  sleep 0.5
done

printf '\n%-6s %-12s %-12s %-12s\n' "ROUND" "PAUSE_MS" "CAPTURE_MS" "RESUME_MS"
for i in $(seq 1 "$ROUNDS"); do
  t0=$(date +%s%3N)
  vx machine pause "$VM_ID" --wait >/dev/null
  t1=$(date +%s%3N)
  pt=$(vx machine capture "$VM_ID" --name "repro-pt-$i" --json | jq -er .id)
  t2=$(date +%s%3N)
  vx machine resume "$VM_ID" --wait >/dev/null
  t3=$(date +%s%3N)
  vx point wait "$pt" >/dev/null
  vx point remove "$pt" >/dev/null
  printf '%-6d %-12d %-12d %-12d\n' "$i" "$((t1 - t0))" "$((t2 - t1))" "$((t3 - t2))"
done
