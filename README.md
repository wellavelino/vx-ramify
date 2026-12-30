# vx-ramify

[![ci](https://github.com/wellavelino/vx-ramify/actions/workflows/ci.yml/badge.svg)](https://github.com/wellavelino/vx-ramify/actions/workflows/ci.yml)

**Virtax forks a VM. `vx-ramify` *(ramify: to branch)* branches an entire running multi-VM system — RAM, disks, and open TCP & TLS-over-TCP connections — so you (or an AI agent) can test repairs in parallel, delta-debug the winning fix down to the minimal proven commands, and apply it back to production.**

<p align="center">
  <img src="docs/demo.gif" alt="vx-ramify 5-beat live demo on Virtax 0.1.23 (47s): live Postgres TX fork, fault injection, zero-prod-pause branching, parallel ddmin fix extraction, and verified live production repair" width="860">
</p>

<!-- Upload your voiced video to YouTube and drop the link here before submitting -->

| Start here | What it is |
|---|---|
| **[Five-minute judge tour](JUDGES.md)** | Fastest path through the code, proofs, and commands |
| **[Real unscripted AI agent demo](#real-mcp-server-over-stdio--live-unscripted-claude-code-sre-session)** | Unscripted Claude Code (`--tools ""`) rescuing a live deadlocked 3-VM stack over `vx-ramify mcp` (`0` lost) |
| **[Architecture & packet flows](docs/architecture.md)** | Diagrams, two-phase `nftables` barrier, `ddmin`, MCP sandbox, and safety invariants |
| **[Unedited benchmark & run logs](results/)** | Raw `bench.json` (42 copies, `0.68 s` fork), `agent-fix.json`, `mcp-demo.txt`, and `pause-repro-0.1.25.txt` |
| **[Upstream Virtax issue #2790](https://github.com/boxd-sh/virtax/issues/2790)** | Periodic `vx machine pause --wait` latency spike reproduced on `0.1.16`, `0.1.23`, and `0.1.25` via [`scripts/virtax-pause-repro.sh`](scripts/virtax-pause-repro.sh) |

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
2. FORK        All VMs pause briefly (~52-62ms) -> CoW Points -> isolated networks
               Open TCP & TLS sockets between VMs stay alive across the new Virtax IPs
3. BRANCH      `vx-ramify branch` forks copies into parallel experiments (0ms prod pause)
4. VERIFY      External referee checks each candidate copy from outside
5. EXTRACT     `vx-ramify extract-fix` runs parallel ddmin from a single baseline capture: 8 cmds -> 1 proven cmd
6. APPLY       `vx-ramify apply --yes` executes the minimal verified fix on the live originals
```

In our live 3-VM demo (`app` + `redis` + `db`, where a stuck `stock-count` transaction locks `orders` while confirmed orders pile up in `app` RAM and `redis` RAM):

| Copy | Repair tried | Confirmed orders lost | Live TCP intact? | Referee |
|---|---|---:|---|---|
| `try-restart-app` | Restart `app` (+ clear lock) | 47 | No | **REJECTED** |
| `try-restart-redis` | Restart `redis` (+ clear lock) | 231 (app/worker crashed) | No | **REJECTED** |
| `try-restart-db` | Restart Postgres | 361 (SSL socket killed) | No | **REJECTED** |
| `try-agent` | 5 probes + 2 red herrings + `pg_terminate_backend` | **0** (584 / 584 stored) | **Yes** (`redis 5`, `pg 7139`) | **ACCEPTED** |

`vx-ramify extract-fix` then captures `base` once (0 ms pause on prod), runs parallel Zeller `ddmin` with first-PASS sibling cancellation, and collapses all 8 commands (including 2 state-mutating red herrings) down to the **1 verified command** in 8 trials — and `vx-ramify apply --fix-file fix.json --yes` heals the live production system (**568 / 568 confirmed orders stored, 0 lost**).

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

### Real MCP Server Over Stdio — Live Unscripted Claude Code SRE Session

This is **not** a mocked script: below is a real, unscripted **Claude Code** session wired exclusively to `vx-ramify mcp` with all local file/bash tools disabled (`--tools ""`) and given only a 2-sentence incident alert (*"Confirmed customer orders stopped landing in the DB while in-flight orders sit in memory"*). In **89 seconds**, Claude autonomously snapshotted production (`agent-1`), branched `agent-2` (investigation) and `agent-3` (clean repair candidate) at **0 ms prod pause**, diagnosed the `stock-count` `LOCK TABLE orders IN SHARE MODE` deadlock, verified `agent-3` (`515/515` stored, `0` lost, `same_tcp=yes`), ran `extract_fix` (`3 → 1` proven command in 6 trials), and handed back `agent-fix.json` — which healed live production with **375/375 orders stored and 0 lost**:

<p align="center">
  <img src="docs/agent-demo.gif" alt="Real unscripted Claude Code SRE session over vx-ramify MCP: autonomous make_copies, branch_copy, diagnosis, check, extract_fix, and verified zero-loss live production repair" width="860">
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

## Measured Benchmarks on Real Virtax 0.1.23 Hardware

Measured directly with `scripts/bench.py` on an 8-vCPU / 32 GiB Boxd machine (`Linux 6.18`, Virtax `0.1.23`) running the live 3-VM `app + redis + db` stack (3 runs per copy count = 42 live copies):

| Operation | Copies at once | Median ready time | Median prod pause | Live TCP/TLS kept |
|---|---:|---:|---:|---|
| `vx-ramify fork` (gen 1) | 1 | **0.68 s** | **62 ms** | 3 / 3 (all runs) |
| `vx-ramify fork` (gen 1) | 2 | **0.91 s** | **52 ms** | 3 / 3 in every copy |
| `vx-ramify fork` (gen 1) | 4 | **1.82 s** | **62 ms** | 3 / 3 in every copy |
| `vx-ramify branch` (gen 2) | 1 | **0.66 s** | **0 ms** | 3 / 3 (all runs) |
| `vx-ramify branch` (gen 2) | 2 | **0.97 s** | **0 ms** | 3 / 3 in every copy |
| `vx-ramify branch` (gen 2) | 4 | **1.73 s** | **0 ms** | 3 / 3 in every copy |

- **126 / 126 live inter-VM TCP & TLS-over-TCP connections preserved** across all 42 copies with zero warnings.
- **First cold capture** of fresh VMs took `1.15 s` (`96 ms` pause); subsequent warm forks took **`0.68 s`**.
- **Virtax periodic pause spike (reproduced on `0.1.16`, `0.1.23`, and `0.1.25`):** Reported upstream in [`boxd-sh/virtax#2790`](https://github.com/boxd-sh/virtax/issues/2790). On round 9 (and every 7th capture thereafter), `vx machine pause` spiked to `1,877 ms` on `0.1.23` (`7,125 ms` on `0.1.16`) — reproducible standalone in 10 seconds via [`scripts/virtax-pause-repro.sh`](scripts/virtax-pause-repro.sh) (raw `0.1.25` 20-round log in [`results/pause-repro-0.1.25.txt`](results/pause-repro-0.1.25.txt)).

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

Built from scratch as a standalone Virtax-native Go CLI and MCP server during the Virtax Holiday Hackathon (Dec 21, 2026 – Jan 2, 2027):
- Standalone Virtax `Cluster` & `ConnPreserver` engine (`fork`, multi-generation zero-prod-pause `branch`, two-phase stateless `nftables` live TCP/TLS bridge, root Linux `netns` CI verification).
- Closed-loop verified repair (`diff`, single-baseline parallel Zeller `ddmin` `extract-fix` with first-PASS sibling cancellation, target-verified `apply`), hardened Prometheus `on-alert` webhook, and session-sandboxed `mcp` server.
- Zero-Tailscale 3-VM demo stack, 42-copy real-hardware benchmarks on Virtax `0.1.23`, live unscripted Claude Code MCP rescue, and upstream bug report [`boxd-sh/virtax#2790`](https://github.com/boxd-sh/virtax/issues/2790).

---

## Development & Verification

```sh
bash scripts/verify.sh
# Root Linux network-namespace integration test (gen1 fork + gen2 branch + rp_filter=1):
sudo VX_RAMIFY_TEST_NETNS=1 go test -v ./internal/fork -run TestKeepConnectionsForReal
```
