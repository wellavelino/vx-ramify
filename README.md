# vx-ramify

[![ci](https://github.com/wellavelino/vx-ramify/actions/workflows/ci.yml/badge.svg)](https://github.com/wellavelino/vx-ramify/actions/workflows/ci.yml)

**Virtax forks a VM. `vx-ramify` *(ramify: to branch)* branches an entire running multi-VM system — RAM, disks, and open TCP & TLS-over-TCP connections — so you (or an AI agent) can test repairs in parallel, delta-debug the winning fix down to the minimal proven commands, and apply it back to production.**

<p align="center">
  <img src="docs/demo.gif" alt="vx-ramify 5-beat live demo on Virtax 0.1.27 (45 s): live Postgres TX fork, fault injection, zero-prod-pause branching, parallel ddmin fix extraction, and verified live production repair" width="860">
</p>

<!-- Upload your voiced video to YouTube and drop the link here before submitting -->

| Start here | What it is |
|---|---|
| **[Five-minute judge tour](JUDGES.md)** | Fastest path through the code, proofs, and commands |
| **[Claude Code on the broken shop](#claude-code-with-vx-ramify-as-its-only-tool)** | Claude Code with `vx-ramify mcp` as its only tool finds and proves the fix for a stuck 3-VM shop (`0` lost) |
| **[Architecture & packet flows](docs/architecture.md)** | Diagrams, two-phase `nftables` barrier, `ddmin`, MCP sandbox, and safety invariants |
| **[Unedited benchmark & run logs](results/)** | The demo, the benchmark, the whole agent session and the runs on GitHub's machines |
| **[The demo on GitHub's machines](https://github.com/wellavelino/vx-ramify/actions/workflows/live.yml)** | Virtax 0.1.27 by its own installer, then the whole demo, 3 times on each of 3 empty machines |
| **[Upstream Virtax issue #2790](https://github.com/boxd-sh/virtax/issues/2790)** | A pause that came late at every 7th capture. Found here, confirmed by Virtax's developers and fixed in `0.1.26` |

- **Zero Tailscale, zero config files, zero app modifications.** Works directly on any running Virtax machines (`--machine`, `--network`, or `--label`) anywhere `vx node list` answers.
- **Coordinated multi-VM live-memory `fork` & zero-prod-pause `branch`.**
- **Surviving inter-VM TCP & TLS-over-TCP connections** across isolated Virtax networks and IP reassignments — even across multi-generation branches (`prod → c1 → c2`). In the live Debian 13 Postgres demo, active `psycopg2` SSL sessions keep running across two generations of IP reassignment without dropping a byte.
- **Closed-loop verified repair (`diff`, `extract-fix`, `apply`):** runs Zeller's delta-debugging (`ddmin`) algorithm on fresh Virtax branches against an external referee, collapsing messy exploratory commands into a minimal proven script before touching production.
- **Alert-triggered flight recorder (`on-alert`) & MCP server (`mcp`)** for autonomous AI SRE workflows.

---

## The Problem It Solves

When a live system deadlocks with in-flight work sitting only in RAM, Redis, or uncommitted database transactions, restarting it destroys both customer data and the only evidence of why it broke:

```
1. DETECT      Alert fires (or operator runs `vx-ramify fork`)
2. FORK        All VMs pause briefly (~70 ms) -> CoW Points -> isolated networks
               Open TCP & TLS sockets between VMs stay alive across the new Virtax IPs
3. BRANCH      `vx-ramify branch` forks copies into parallel experiments (0ms prod pause)
4. VERIFY      External referee checks each candidate copy from outside
5. EXTRACT     `vx-ramify extract-fix` runs parallel ddmin from a single baseline capture: 8 cmds -> 1 proven cmd
6. APPLY       `vx-ramify apply --yes` executes the minimal verified fix on the live originals
```

In our live 3-VM demo (`app` + `redis` + `db`, where a stuck `stock-count` transaction locks `orders` while confirmed orders pile up in `app` RAM and `redis` RAM):

| Copy | Repair tried | Confirmed orders not stored | Live TCP intact? | Referee |
|---|---|---:|---|---|
| `try-restart-app` | Restart `app` (+ clear lock) | 47 lost | No | **REJECTED** |
| `try-restart-redis` | Restart `redis` (+ clear lock) | 207 lost (app and worker crashed) | No | **REJECTED** |
| `try-restart-db` | Restart Postgres | 361 stranded in Redis, none lost (the worker's SSL connection is gone and it has no way back) | No | **REJECTED** |
| `try-agent` | 5 probes + 2 red herrings + `pg_terminate_backend` | **0** (558 / 558 stored) | **Yes** (`redis 5`, `pg 7143`) | **ACCEPTED** |

These are the numbers of [the recorded run](results/demo.txt). There the referee printed `same_tcp=yes` for the `app` restart, because it compared the new process with itself. It now compares with the connections from before the fault, and every restart shows `same_tcp=no`.

`vx-ramify extract-fix` then captures `base` once (0 ms pause on prod), runs parallel Zeller `ddmin` with first-PASS sibling cancellation, and collapses all 8 commands (including 2 state-mutating red herrings) down to the **1 verified command** in 8 trials — and `vx-ramify apply --fix-file fix.json --yes` heals the live production system (**547 / 547 confirmed orders stored, 0 lost**).

---

## Under the Hood: How Open TCP Connections Survive IP Reassignment

*For full system diagrams, sequence flows, extensibility interfaces, and safety invariants, see [`docs/architecture.md`](docs/architecture.md).*

When Virtax restores a captured Point onto a new isolated network, each VM receives a new IPv4 on `eth0` and Virtax's eBPF anti-spoofing drops packets sourced from the original IP — silently hanging every open socket.

`vx-ramify` keeps those sockets alive without modifying guest applications:

```
  Copy VM A (new eth0: 10.64.1.2)                    Copy VM B (new eth0: 10.64.1.3)
  Socket still bound to 10.64.0.2:40000              Socket still bound to 10.64.0.3:5432
  ─────────────────────────────────────              ────────────────────────────────────
  1. Authoritative old->now IP map fetched from Virtax control plane (guests never trusted)
  2. Probe /proc/net/tcp{,6} on every VM -> strict mutual intersection of open 4-tuples
  3. Phase 1 (incoming, ALL VMs first):
     - ip addr replace <old>/32 dev lo   (and flush stale parent rules/aliases on `branch`)
     - reserve local ports in /proc/sys/net/ipv4/ip_local_reserved_ports
     - relax strict rp_filter=1 -> 2 (loose) so rewritten saddr passes fib_validate_source
     - nft prerouting (-350, notrack): (10.64.1.3 -> 10.64.1.2) => (10.64.0.3 -> 10.64.0.2)
  4. Phase 2 (outgoing, ONLY after Phase 1 completes everywhere — prevents TCP RSTs):
     - nft output (-350, notrack) + postrouting (300):
       (10.64.0.2 -> 10.64.0.3) => (10.64.1.2 -> 10.64.1.3)
  5. Per-copy pipelining: each copy restores TCP as soon as its own VMs answer (no global barrier)
  6. Multi-generation branching: historical IP aliases are carried forward so `branch` keeps both
     original sockets and newly opened copy sockets alive across generations.
```

Verified automatically in CI inside real Linux network namespaces (`VX_RAMIFY_TEST_NETNS=1 go test -v ./internal/fork -run TestKeepConnectionsForReal`) across 2 generations of IP reassignment, strict `rp_filter=1`, 1 MiB transfers, and injected mid-install rollback.

---

## Try It in 2 Minutes (Zero Tailscale, Zero Config)

Requires Go 1.26+, `jq`, and a working `vx` CLI (`vx node list` answers).

```sh
git clone https://github.com/wellavelino/vx-ramify
cd vx-ramify
go build -o vx-ramify ./cmd/vx-ramify
sudo install vx-ramify /usr/local/bin/

# Run the complete 5-beat live demo on plain Virtax VMs:
./demo/up.sh          # Creates 1 network + 3 debian:13 VMs (app, redis, db)
./demo/run-demo.sh    # Live TX -> fault -> fork+branch -> diff+extract-fix -> apply
./demo/down.sh        # Tears down all copies, demo VMs, disks, and network
```

### Claude Code with vx-ramify as its only tool

A recorded **Claude Code** session with `vx-ramify mcp` as its only tool (`--tools ""`: no shell, no files). It is told that orders are confirmed but no longer reach the database, and to prove a fix on a copy. Nothing in the VMs explains the fault: the shop's own code and the stock count's are ordinary scripts.

In 66 seconds Claude copied production, branched a copy, found the `stock-count` session that holds the lock, ended it there, had the referee check the copy (`421/421` stored, `0` lost, same connections), and had `extract_fix` cut its 7 commands to the 1 that matters, in fresh copies. The operator then applied that command: **70 seconds from the alert to a healed shop, `382/382` orders stored, `0` lost**. [The whole session, every call and answer](results/agent-session.jsonl). Run it yourself with [`demo/agent-demo.py`](demo/agent-demo.py).

<p align="center">
  <img src="docs/agent-demo.gif" alt="Recorded Claude Code session over vx-ramify mcp: it copies production, finds the lock, proves a fix on a copy, and the operator applies it with no order lost" width="860">
</p>

To run a deterministic, zero-API-spend protocol test of the MCP server:

```sh
./demo/up.sh && ./demo/break.sh
./demo/mcp-demo.py    # Exercises make_copies, branch_copy, run, check, diff_copy, extract_fix, throw_away
```

Or wire Claude Code / Cursor directly:

```sh
source ./demo/.demo-env
claude mcp add shop -- vx-ramify mcp --network "$NET_ID" --max 4 -- ./demo/check.sh
```

### Run on Your Own Existing Virtax Machines

```sh
# Fork any running machines by name/ID, network, or label:
vx-ramify fork base fix1 fix2 --machine app --machine redis --machine db
vx-ramify fork base fix1 --network net_0123456789ab
vx-ramify fork base fix1 --label app=shop

# Branch a copy with zero pause on production:
vx-ramify branch base try-a try-b

# Run commands (recorded in ledger), diff runtime state, delta-debug, and apply:
vx-ramify exec try-a db -- psql -U postgres -d shop -c "SELECT pg_terminate_backend(42)"
vx-ramify diff base try-a
vx-ramify extract-fix try-a --baseline base --out fix.sh --out-json fix.json -- ./check.sh
vx-ramify apply --fix-file fix.json          # dry-run preview
vx-ramify apply --fix-file fix.json --yes    # execute verified fix on originals

# Alert-triggered flight recorder (Prometheus Alertmanager webhook):
(umask 077; openssl rand -hex 32 > alert.token)
vx-ramify on-alert base r1 r2 --network net_0123456789ab --token-file alert.token -- ./triage.sh
```

---

## Measured on Virtax 0.1.27

Measured directly with `scripts/bench.py` on an 8-vCPU / 32 GiB Boxd machine (`Linux 6.18`, Virtax `0.1.27`) running the live 3-VM `app + redis + db` stack (3 runs per copy count = 42 live copies):

| Operation | Copies at once | Median ready time | Median prod pause | Live TCP/TLS kept |
|---|---:|---:|---:|---|
| `vx-ramify fork` (gen 1) | 1 | **0.80 s** | **76 ms** | 3 / 3 (all runs) |
| `vx-ramify fork` (gen 1) | 2 | **1.04 s** | **67 ms** | 3 / 3 in every copy |
| `vx-ramify fork` (gen 1) | 4 | **1.90 s** | **72 ms** | 3 / 3 in every copy |
| `vx-ramify branch` (gen 2) | 1 | **0.90 s** | **0 ms** | 3 / 3 (all runs) |
| `vx-ramify branch` (gen 2) | 2 | **1.08 s** | **0 ms** | 3 / 3 in every copy |
| `vx-ramify branch` (gen 2) | 4 | **2.03 s** | **0 ms** | 3 / 3 in every copy |

- **126 / 126 live inter-VM TCP & TLS-over-TCP connections preserved** across all 42 copies with zero warnings.
- **The first capture of fresh VMs** took `1.17 s` with a `111 ms` pause, the longest of the 9 forks.
- **On GitHub's machines** (4 cores, Virtax inside a cloud VM) the whole demo passed 9 times out of 9, on 3 empty machines, and all 162 connections of the benchmark's 54 copies were kept. It is slower there: the first fork of fresh VMs takes 4 to 8 s, and production pauses for 0.2 to 0.7 s in the demo ([logs](results/github), [the run](https://github.com/wellavelino/vx-ramify/actions/runs/52840434307)).
- **On Virtax `0.1.23`** the same benchmark gave `0.68 s` and a `62 ms` pause for one copy ([log](results/bench-0.1.23.json)). One of its forks paused for `1,877 ms`: the fault reported as [`boxd-sh/virtax#2790`](https://github.com/boxd-sh/virtax/issues/2790), at every 7th capture. Virtax fixed it in `0.1.26`, and [`scripts/virtax-pause-repro.sh`](scripts/virtax-pause-repro.sh) shows it [on `0.1.25`](results/pause-repro-0.1.25.txt) and [gone on `0.1.27`](results/pause-repro-0.1.27.txt).

---

## Honest Limits

- **TCP over IPv4 on the group's Virtax network:** UDP, native IPv6, and connections to external/managed databases (RDS, Cloud SQL) are not translated.
- **New connections after fork use Virtax DNS (`--known-as`):** existing open sockets survive IP reassignment transparently, while *new* post-fork connections resolve to the copy's new IPs via Virtax `--known-as` hostnames (apps dialing hardcoded peer IPv4s preserve existing sockets only).
- **Guest tools:** guests need `ip` (`iproute2`) and `nft` (`nftables`) for live TCP preservation; if absent, `vx-ramify` warns and leaves apps to reconnect cleanly.
- **App timeouts:** guest timers keep ticking while copies boot; apps with timeouts shorter than copy startup time will reconnect automatically.
- **Single Virtax cluster:** all machines in one fork must reside on the active `vx` cluster.
- **Data sensitivity:** copies hold live RAM and disk state (including secrets) from the originals — treat copies with the same access control as production.

---

## Built During the Virtax Holiday Hackathon

Everything here that works with Virtax was written during the hackathon. The work began on 21 December 2026 in my older project [Province](https://github.com/wellavelino/province/tree/hackathon/virtax): copying a group of machines together, keeping their TCP connections open, the MCP server and the alert webhook. On 25 December it moved to this repository as a tool of its own, and `branch`, `diff`, `extract-fix` and `apply` were added.

Older than the hackathon, from Province: small helpers for running commands and reporting errors (`internal/run`, `internal/errs`).

What was made during the hackathon:
- Standalone Virtax `Cluster` & `ConnPreserver` engine (`fork`, multi-generation zero-prod-pause `branch`, two-phase stateless `nftables` live TCP/TLS bridge, root Linux `netns` CI verification).
- Closed-loop verified repair (`diff`, single-baseline parallel Zeller `ddmin` `extract-fix` with first-PASS sibling cancellation, target-verified `apply`), hardened Prometheus `on-alert` webhook, and session-sandboxed `mcp` server.
- Zero-Tailscale 3-VM demo stack, the same demo on GitHub's machines, benchmarks on Virtax `0.1.23` and `0.1.27`, the recorded Claude Code session, and [`boxd-sh/virtax#2790`](https://github.com/boxd-sh/virtax/issues/2790), fixed in Virtax `0.1.26`.

---

## Development & Verification

```sh
bash scripts/verify.sh
# Root Linux network-namespace integration test (gen1 fork + gen2 branch + rp_filter=1):
sudo VX_RAMIFY_TEST_NETNS=1 go test -v ./internal/fork -run TestKeepConnectionsForReal
```
