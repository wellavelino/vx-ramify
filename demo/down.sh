#!/usr/bin/env bash
# Removes all vx-ramify copies plus the demo Virtax VMs, disks, and network.
set -euo pipefail
cd "$(dirname "$0")"

RAMIFY=${RAMIFY:-vx-ramify}
LABEL="vx-ramify-demo=shop"

# Destroy any active vx-ramify copies first.
if command -v "$RAMIFY" >/dev/null 2>&1; then
  copies=$("$RAMIFY" list --json 2>/dev/null | jq -r '.[].name' || true)
  if [ -n "$copies" ]; then
    # shellcheck disable=SC2086
    "$RAMIFY" destroy $copies --yes || true
  fi
fi

# Stop and remove demo VMs.
for id in $(vx machine list --label "$LABEL" --json 2>/dev/null | jq -r '.machines[].id'); do
  vx machine stop "$id" --force --wait >/dev/null 2>&1 || true
  vx machine remove "$id" --disks boot >/dev/null 2>&1 || true
done

# Remove any leftover demo disks.
for id in $(vx disk list --label "$LABEL" --json 2>/dev/null | jq -r '.disks[].id'); do
  vx disk remove "$id" >/dev/null 2>&1 || true
done

# Remove demo networks.
for id in $(vx network list --label "$LABEL" --json 2>/dev/null | jq -r '.networks[].id'); do
  vx network remove "$id" >/dev/null 2>&1 || true
done

rm -f .demo-env fix.sh fix.json
echo "Demo cleaned up."
