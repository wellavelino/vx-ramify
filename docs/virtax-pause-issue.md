# Virtax issue: a pause that comes late at every 7th capture

> Filed as [`boxd-sh/virtax#2790`](https://github.com/boxd-sh/virtax/issues/2790). Virtax's developers [confirmed it](https://github.com/boxd-sh/virtax/issues/2790#issuecomment-8148309320) and [fixed it in `0.1.26`](https://github.com/boxd-sh/virtax/issues/2790#issuecomment-8175015802). [On `0.1.27`](../results/pause-repro-0.1.27.txt) it is gone.

**Title:** Periodic `vx machine pause --wait` latency spike (15×–38× slower every 7th capture: rounds 9, 16, ...)

## Environment
- **Virtax versions verified:**
  - `vx 0.1.25` (commit `b04059eb6d59dd6b3a74f2d1f6763a46e4064843`, rules `5-13`) on Boxd `8 vCPU / 32 GiB` (`Linux 6.18.0-boxd6`)
  - `vx 0.1.23` (commit `5e2917f343511869346a308d7e0c051f359caeeb`) on Boxd `8 vCPU / 32 GiB`
  - `vx 0.1.16` (commit `c33aa7d80d3396dd01c03166e9db10d2c3703aa8`) on GCP `n2-standard-4` (`4 vCPU / 16 GiB`, Ubuntu 24.04)
- **Guest:** `docker.io/library/debian:13`, 1 vCPU, 512 MiB RAM, running `/bin/sleep infinity`

## Description
When repeatedly running `vx machine pause --wait` → `vx machine capture` → `vx machine resume --wait` → `vx point wait` → `vx point remove` against the same running machine, `vx machine pause --wait` normally completes in **7–8 ms** (`0.1.25`, idle VM) or **46–62 ms** (`0.1.23`, live 3-VM app+Redis+Postgres stack).

However, reliably on **round 9** and then every **7th capture thereafter (round 16, ...)** — reproduced across `0.1.16`, `0.1.23`, and **`0.1.25`** — `vx machine pause --wait` exhibits a large latency spike:
- **Single idle `debian:13` VM (20 rounds on `0.1.25`, 8 vCPU Boxd):**
  - Normal rounds (`1–8`, `10–15`, `17–20`): **7–14 ms** (steady-state `7–8 ms`)
  - **Round 9:** **113 ms** (~15×)
  - **Round 16:** **119 ms** (~15×)
- **Live 3-VM workload (`app + redis + postgres`, 512 MiB each):**
  - On `0.1.23` (8 vCPU Boxd): runs 1–8 paused for **46–62 ms** (96 ms cold), while run 9 spiked to **1,877 ms** (~30×).
  - On `0.1.16` (4 vCPU GCP): runs 1–8 paused for **138–187 ms** (440 ms cold), while run 9 spiked to **7,125 ms** (~38×).

## Minimal Standalone Reproducer
Pure `vx` + `jq`, zero external dependencies (attached below or from [`scripts/virtax-pause-repro.sh`](../scripts/virtax-pause-repro.sh)):

```sh
./scripts/virtax-pause-repro.sh 20
```

Observed output on **`vx 0.1.25`** (`b04059eb`):

```text
ROUND  PAUSE_MS     CAPTURE_MS   RESUME_MS
1      14           11           14
2      8            6            11
3      10           6            12
4      9            6            16
5      8            5            11
6      7            6            12
7      7            6            10
8      8            6            12
9      113          6            16    <-- 15x spike
10     7            6            10
11     7            6            15
12     8            6            13
13     8            5            14
14     8            6            11
15     7            6            13
16     119          7            14    <-- 15x spike (7 captures later)
17     7            5            13
18     8            6            10
19     8            5            17
20     8            5            11
```

## Context / Suggestion
I hit this while building **`vx-ramify`** (coordinated multi-VM live-memory forking with surviving TCP/TLS connections) for the Virtax Holiday Hackathon. Two related quality-of-life notes from building on Virtax:
1. Investigating what periodic CoW/housekeeping flush happens inside `pause` on round 9 and every 7th capture thereafter would eliminate tail pause spikes for live-production snapshots.
2. Allowing an isolated network copy (`vx machine create --point ... --net eth0=<new-net>`) to optionally preserve the point's original guest IPv4 address would let multi-VM live forks keep open TCP/TLS sockets natively at Virtax's eBPF layer without needing guest-side `nftables` address translation.
