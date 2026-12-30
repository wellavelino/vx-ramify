#!/usr/bin/env python3
"""Benchmarks vx-ramify `fork` (from originals) and `branch` (from a copy,
0 ms pause on originals) on a live Virtax topology.

Usage:
  scripts/bench.py --network net_xxx --copies 1,2,4 --runs 3 --out bench.json
"""

import argparse
import json
import statistics
import subprocess


def run_cmd(cmd):
    p = subprocess.run(cmd, capture_output=True, text=True)
    if p.returncode != 0:
        raise RuntimeError(f"{' '.join(cmd)} failed ({p.returncode}):\n{p.stderr}\n{p.stdout}")
    return p.stdout


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--ramify", default="vx-ramify")
    ap.add_argument("--network", required=True)
    ap.add_argument("--copies", default="1,2,4")
    ap.add_argument("--runs", type=int, default=3)
    ap.add_argument("--out", default="bench.json")
    args = ap.parse_args()

    counts = [int(x) for x in args.copies.split(",")]
    results = {"fork": [], "branch": []}

    for k in counts:
        for r in range(1, args.runs + 1):
            names = [f"bf-{k}-{r}-{i}" for i in range(1, k + 1)]
            out = json.loads(
                run_cmd([args.ramify, "--json", "fork", *names, "--network", args.network])
            )
            try:
                max_pause = max(out["paused_ms"].values()) if out.get("paused_ms") else 0
                conns = [c["connections"] for c in out["copies"]]
                rec = {
                    "copies": k,
                    "run": r,
                    "total_ms": out["timings_ms"]["total"],
                    "max_paused_ms": max_pause,
                    "timings_ms": out["timings_ms"],
                    "kept_conns": conns,
                    "warnings": out.get("warnings", []),
                }
                results["fork"].append(rec)
                print(
                    f"fork   k={k} run={r}: total={rec['total_ms']}ms  paused={max_pause}ms  kept_conns={conns}",
                    flush=True,
                )
            finally:
                run_cmd([args.ramify, "destroy", *names, "--yes"])

    # Benchmark zero-prod-pause branching from a single base copy.
    run_cmd([args.ramify, "--json", "fork", "bbase", "--network", args.network])
    try:
        for k in counts:
            for r in range(1, args.runs + 1):
                names = [f"bb-{k}-{r}-{i}" for i in range(1, k + 1)]
                out = json.loads(run_cmd([args.ramify, "--json", "branch", "bbase", *names]))
                conns = [c["connections"] for c in out["copies"]]
                rec = {
                    "copies": k,
                    "run": r,
                    "total_ms": out["timings_ms"]["total"],
                    "prod_paused_ms": 0,
                    "parent_paused_ms": max(out["paused_ms"].values()) if out.get("paused_ms") else 0,
                    "timings_ms": out["timings_ms"],
                    "kept_conns": conns,
                    "warnings": out.get("warnings", []),
                }
                results["branch"].append(rec)
                print(
                    f"branch k={k} run={r}: total={rec['total_ms']}ms  prod_pause=0ms  kept_conns={conns}",
                    flush=True,
                )
                run_cmd([args.ramify, "destroy", *names, "--yes"])
    finally:
        run_cmd([args.ramify, "destroy", "bbase", "--yes"])

    summary = {"fork_median_ms": {}, "fork_median_pause_ms": {}, "branch_median_ms": {}}
    for k in counts:
        fk = [x for x in results["fork"] if x["copies"] == k]
        bk = [x for x in results["branch"] if x["copies"] == k]
        summary["fork_median_ms"][str(k)] = int(statistics.median(x["total_ms"] for x in fk))
        summary["fork_median_pause_ms"][str(k)] = int(statistics.median(x["max_paused_ms"] for x in fk))
        summary["branch_median_ms"][str(k)] = int(statistics.median(x["total_ms"] for x in bk))

    results["summary"] = summary
    with open(args.out, "w") as f:
        json.dump(results, f, indent=2)
    print("\nSummary:", json.dumps(summary, indent=2))

    runs = results["fork"] + results["branch"]
    most = max(n for r in runs for n in r["kept_conns"])
    bad = [r for r in runs if r["warnings"] or min(r["kept_conns"]) < most or most == 0]
    if bad:
        raise SystemExit(f"bench.py: {len(bad)} runs lost connections or gave warnings")


if __name__ == "__main__":
    main()
