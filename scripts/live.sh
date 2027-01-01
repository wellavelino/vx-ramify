#!/usr/bin/env bash
# Runs the full demo, the MCP client and a benchmark on a live Virtax cluster,
# several times, and keeps every log unedited.
#
# Usage: ./scripts/live.sh [rounds] [output directory]
set -euo pipefail
cd "$(dirname "$0")/.."

rounds=${1:-3}
out=${2:-live-results}
env_file=${VIRTAX_WORK:-$HOME/virtax-one}/env.sh
# shellcheck source=/dev/null
[ ! -f "$env_file" ] || . "$env_file"
mkdir -p "$out"
export CHECK_WAIT=${CHECK_WAIT:-20}

{ vx version; uname -r; nproc; free -g | sed -n 2p; lscpu | grep 'Model name'; } | tee "$out/machine.txt"
printf '| round | demo | MCP client | benchmark |\n|---|---|---|---|\n' >"$out/summary.md"

# why <file>: what Virtax says of the machines, before they are removed.
why() {
  {
    vx machine list
    for id in $(vx machine list --json | jq -r '.machines[] | select(.phase != "running") | .id'); do
      vx machine get "$id"
    done
    sudo journalctl -u virtax-worker --no-pager -n 400 | grep -E 'WARN|ERROR' | tail -40
  } >"$1" 2>&1 || true
}

failed=0
for n in $(seq "$rounds"); do
  echo "::group::round $n"
  demo=FAILED mcp=FAILED bench=-
  if ./demo/up.sh 2>&1 | tee "$out/up-$n.log"; then
    # shellcheck disable=SC2015
    ./demo/run-demo.sh 2>&1 | tee "$out/demo-$n.log" && demo=passed || true
  fi
  [ "$demo" = passed ] || why "$out/why-demo-$n.txt"
  ./demo/down.sh >/dev/null 2>&1 || true
  if [ "$demo" = passed ] && ./demo/up.sh >"$out/up-mcp-$n.log" 2>&1; then
    if [ "$n" = 1 ]; then
      net=$(sed -n 's/^NET_ID=//p' demo/.demo-env)
      bench=FAILED
      # shellcheck disable=SC2015
      python3 scripts/bench.py --network "$net" --copies 1,2 --runs 3 --out "$out/bench.json" 2>&1 | tee "$out/bench.log" && bench=passed || failed=1
    fi
    # shellcheck disable=SC2015
    { ./demo/break.sh && ./demo/mcp-demo.py; } 2>&1 | tee "$out/mcp-$n.log" && mcp=passed || true
    [ "$mcp" = passed ] || why "$out/why-mcp-$n.txt"
  fi
  ./demo/down.sh >/dev/null 2>&1 || true
  echo "::endgroup::"
  [ "$demo $mcp" = "passed passed" ] || failed=1
  echo "| $n | $demo | $mcp | $bench |" | tee -a "$out/summary.md"
done
exit "$failed"
