# Draft Issue for `boxd-sh/virtax`

**Title:** Periodic `vx machine pause --wait` latency spike (16×–38× slower around every 7th–9th capture of the same VM)

## Environment
- **Virtax versions verified:**
  - `vx 0.1.23` (commit `5e2917f343511869346a308d7e0c051f359caeeb`) on Boxd `8 vCPU / 32 GiB` (`Linux 6.18.0-boxd6`)
  - `vx 0.1.16` (commit `c33aa7d80d3396dd01c03166e9db10d2c3703aa8`) on GCP `n2-standard-4` (`4 vCPU / 16 GiB`, Ubuntu 24.04)
- **Guest:** `docker.io/library/debian:13`, 1 vCPU, 512 MiB RAM, running `/bin/sleep infinity`

## Description
When repeatedly running `vx machine pause --wait` → `vx machine capture` → `vx machine resume --wait` → `vx point wait` → `vx point remove` against the same running machine, `vx machine pause --wait` normally completes in ~6–10 ms (`0.1.23`, idle VM) or ~50–62 ms (`0.1.23`, live 3-VM app+Redis+Postgres stack).

However, reliably on the 9th capture of the same machine (across both `0.1.16` and `0.1.23`), `vx machine pause --wait` exhibits a large latency spike:
- **Single idle `debian:13` VM (`scripts/virtax-pause-repro.sh`):**
  - On `0.1.23` (8 vCPU Boxd): rounds 1–8 and 10 took **6–10 ms**, while round 9 spiked to **111 ms** (~16×).
  - On `0.1.16` (4 vCPU GCP): rounds 1–8 and 10 took **22–28 ms**, while round 9 spiked to **647 ms** (~25×).
- **Live 3-VM workload (`app + redis + postgres`, 512 MiB each):**
  - On `0.1.23` (8 vCPU Boxd): runs 1–8 paused for **46–62 ms** (96 ms cold), while run 9 (`k=4, run=3`) spiked to **1,877 ms** (~30×).
  - On `0.1.16` (4 vCPU GCP): runs 1–8 paused for **138–187 ms** (440 ms cold), while run 9 (`k=4, run=3`) spiked to **7,125 ms** (~38×).

## Minimal Standalone Reproducer
See [`scripts/virtax-pause-repro.sh`](../scripts/virtax-pause-repro.sh) (pure `vx` + `jq`, zero external dependencies):

```sh
./scripts/virtax-pause-repro.sh 10
```

Observed output on `vx 0.1.23` (`5e2917f3`):

```text
ROUND  PAUSE_MS     CAPTURE_MS   RESUME_MS
1      10           10           28
2      8            5            15
3      8            6            12
4      7            6            11
5      7            4            13
6      7            6            13
7      6            6            14
8      7            5            10
9      111          7            12
10     9            8            11
```

## Context / Suggestion
I hit this while building **`vx-ramify`** (coordinated multi-VM live-memory forking with surviving TCP/TLS connections) for the Virtax Holiday Hackathon. Two related quality-of-life notes from building on Virtax:
1. Investigating what periodic housekeeping/CoW flush happens inside `pause` around every 9th capture would eliminate tail pause spikes for live-production snapshots.
2. Allowing an isolated network copy (`vx machine create --point ... --net eth0=<new-net>`) to optionally preserve the point's original guest IPv4 address would let multi-VM live forks keep open TCP sockets natively at Virtax's eBPF layer without needing guest-side `nftables` address translation.
