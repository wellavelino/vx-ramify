# Draft Issue for `boxd-sh/virtax`

**Title:** Periodic `vx machine pause --wait` latency spike (25x–40x slower around every 7th–9th capture of the same VM)

## Environment
- **Virtax version:** `vx 0.1.16` (commit `c33aa7d80d3396dd01c03166e9db10d2c3703aa8`)
- **Host:** Ubuntu 24.04, 4 vCPU / 16 GB (`n2-standard-4` with nested KVM) & 16 vCPU / 64 GB (`n2-standard-16`)
- **Guest:** `docker.io/library/debian:13`, 1 vCPU, 512 MiB RAM, running `/bin/sleep infinity`

## Description
When repeatedly running `vx machine pause --wait` → `vx machine capture` → `vx machine resume --wait` → `vx point wait` → `vx point remove` against the same running machine, `vx machine pause --wait` normally completes in ~20–30 ms (idle VM) or ~140–190 ms (3-VM app+Redis+Postgres stack).

However, roughly every 7th–9th capture of the same machine, `vx machine pause --wait` exhibits a large latency spike:
- **Single idle `debian:13` VM (`scripts/virtax-pause-repro.sh`):** rounds 1–8 and 10 took **22–28 ms**, while round 9 spiked to **647 ms** (~25×).
- **Live 3-VM workload (`app + redis + postgres`, 512 MiB each):** runs 1–8 paused for **138–187 ms** (440 ms cold), while run 9 (`k=4, run=3`) spiked to **7,125 ms** (~38×).
- On a 16-vCPU host across 80 runs of a 2-VM workload, this ~2.8–9.1 s spike occurred in 11 of 80 runs (almost always on every 7th capture).

## Minimal Standalone Reproducer
See [`scripts/virtax-pause-repro.sh`](../scripts/virtax-pause-repro.sh) (pure `vx` + `jq`, zero external dependencies):

```sh
./scripts/virtax-pause-repro.sh 10
```

Observed output on `vx 0.1.16`:

```text
ROUND  PAUSE_MS     CAPTURE_MS   RESUME_MS
1      26           15           82
2      25           15           70
3      22           15           61
4      28           16           79
5      24           16           52
6      27           16           54
7      27           17           58
8      24           15           60
9      647          17           50
10     27           17           65
```

## Context / Suggestion
I hit this while building **`vx-ramify`** (coordinated multi-VM live-memory forking with surviving TCP connections) for the Virtax Holiday Hackathon. Two related quality-of-life notes from building on Virtax:
1. Investigating what periodic housekeeping/CoW flush happens inside `pause` every ~7–9 captures would eliminate tail pause spikes for live-production snapshots.
2. Allowing an isolated network copy (`vx machine create --point ... --net eth0=<new-net>`) to optionally preserve the point's original guest IPv4 address would let multi-VM live forks keep open TCP sockets natively at Virtax's eBPF layer without needing guest-side `nftables` address translation.
