# vx-ramify

**Virtax forks a VM. `vx-ramify` branches an entire running multi-VM system — RAM, disks, and open TCP connections — so you (or an AI agent) can test repairs in parallel, delta-debug the winning fix down to the minimal proven commands, and apply it back to production.**

- **Zero Tailscale, zero config files, zero app modifications.** Works directly on any running Virtax machines (`--machine`, `--network`, or `--label`) anywhere `vx node list` answers.
- **Coordinated multi-VM live-memory fork (`fork`) & zero-prod-pause branching (`branch`).**
- **Surviving inter-VM TCP connections** across isolated Virtax networks and IP reassignments — even across multi-generation branches (`prod → c1 → c2`).
- **Closed-loop verified repair (`diff`, `extract-fix`, `apply`):** runs Zeller's delta-debugging (`ddmin`) algorithm on fresh Virtax branches against an external referee, collapsing exploratory agent/human commands into a minimal proven script before touching production.
- **Alert-triggered flight recorder (`on-alert`) & MCP server (`mcp`)** for autonomous AI SRE workflows.

---

## Why `vx-ramify`?

When a live system deadlocks with in-flight work sitting only in RAM, Redis, or uncommitted database transactions, restarting it destroys both the data and the evidence.

```
1. DETECT      Alert fires (or operator runs `vx-ramify fork`)
2. FORK        All VMs pause briefly (~80-300ms) -> CoW Points -> isolated networks
               Open TCP sockets between VMs stay alive across the new Virtax IPs
3. BRANCH      `vx-ramify branch` forks copies into parallel experiments (0ms prod pause)
4. VERIFY      External referee checks each candidate copy from outside
5. EXTRACT     `vx-ramify extract-fix` runs ddmin on fresh branches: 15 agent cmds -> 1 proven cmd
6. APPLY       `vx-ramify apply --yes` executes the minimal verified fix on the originals
```

---

## Under the Hood: How Open TCP Connections Survive IP Reassignment

When Virtax restores a captured Point onto a new isolated network, each VM receives a new IPv4 on `eth0` and Virtax's eBPF anti-spoofing drops packets sourced from the original IP — silently hanging every open socket.

`vx-ramify` keeps those sockets alive without touching the guest applications:

```
  Copy VM A (new eth0: 10.64.1.2)                    Copy VM B (new eth0: 10.64.1.3)
  Socket still bound to 10.64.0.2:40000              Socket still bound to 10.64.0.3:5432
  ─────────────────────────────────────              ────────────────────────────────────
  1. Authoritative old->now IP map fetched from Virtax control plane (guests never trusted)
  2. Probe /proc/net/tcp{,6} on every VM -> strict mutual intersection of open 4-tuples
  3. Phase 1 (incoming, ALL VMs first):
     - ip addr replace <old>/32 dev lo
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

Verified automatically in CI inside real Linux network namespaces (`VX_RAMIFY_TEST_NETNS=1 go test ./internal/fork -run TestKeepConnectionsForReal -v`) across 2 generations of IP moves, strict `rp_filter=1`, 1 MiB transfers, and injected mid-install rollback.

---

## Quick Start

Requires Go 1.27.5+ and a working `vx` CLI (`vx node list` answers). No config file or Tailscale required.

```sh
git clone https://github.com/wellavelino/vx-ramify
cd vx-ramify
go build -o vx-ramify ./cmd/vx-ramify
```

### 1. Fork any running Virtax machines together

```sh
# By machine name or ID:
vx-ramify fork base fix1 fix2 --machine app --machine redis --machine db

# Or fork every running VM on a Virtax network or label:
vx-ramify fork base fix1 --network net_0123456789ab
vx-ramify fork base fix1 --label app=shop
```

### 2. Branch a copy with ZERO pause on production

```sh
vx-ramify branch base try-a try-b
```

### 3. Run commands (automatically recorded in the copy's ledger) & diff state

```sh
vx-ramify exec try-a db -- psql -U postgres -d shop -c "SELECT pg_stat_activity..."
vx-ramify exec try-a db -- psql -U postgres -d shop -c "SELECT pg_terminate_backend(42)"
vx-ramify diff base try-a
```

### 4. Delta-debug the winning repair down to the minimal proven fix & apply

```sh
# Runs Zeller's ddmin over try-a's ledger on fresh branches from base:
vx-ramify extract-fix try-a --baseline base --out fix.sh --out-json fix.json -- ./check.sh

# Dry-run first, then apply to the original Virtax VMs:
vx-ramify apply --fix-file fix.json
vx-ramify apply --fix-file fix.json --yes
```

### 5. Autonomous Alert Flight Recorder & MCP Server

```sh
# Fork automatically on a Prometheus Alertmanager webhook:
(umask 077; openssl rand -hex 32 > alert.token)
vx-ramify on-alert base r1 r2 --network net_0123456789ab --token-file alert.token -- ./triage.sh

# Expose make_copies, branch_copy, run, check, diff_copy, extract_fix, throw_away over MCP:
vx-ramify mcp --network net_0123456789ab --max 4 -- ./check.sh
```

---

## Empirical Virtax 0.1.16 Benchmarks (Real KVM Hardware)

Measured with the underlying Virtax multi-VM fork + stateless `nftables` engine on GCP `n2-standard-4` / `n2-standard-16` KVM hosts:

- **1 / 2 / 4 / 8 copies at once (16 vCPU):** originals paused **0.07–0.09 s** (median), copies ready in **0.52–1.71 s**.
- **4-machine topology (`app` + `redis` + `worker` + `postgres`):** 11 consecutive runs (30 copies, **27,744 confirmed orders** with hundreds in-flight in Redis RAM) — **0 orders lost** in all normal copies, all 3 inter-VM TCP connections kept in every copy; restarting Redis in a control copy lost 498–500 orders each time.
- **Large database CoW scaling (`pgbench`, 100 tx/s):** a **5,092 MB** Postgres database copied in **1.4–1.9 s** with **0.17–0.23 s** pause (virtually identical to a 23 MB database) and ~2.8 GB total storage delta across 3 live copies.

---

## Honest Limits

- **TCP over IPv4 on the group's Virtax network:** UDP, native IPv6, and connections to external/managed databases (RDS, Cloud SQL) are not translated.
- **Guest tools:** guests need `ip` (`iproute2`) and `nft` (`nftables`) for live TCP preservation; if absent, `vx-ramify` warns and leaves apps to reconnect cleanly.
- **App timeouts:** guest timers keep ticking while copies boot; apps with timeouts shorter than copy startup time will reconnect automatically.
- **Single Virtax cluster:** all machines in one fork must reside on the active `vx` cluster.

---

## Development & Verification

```sh
bash scripts/verify.sh
# Root Linux network-namespace integration test (gen1 fork + gen2 branch + rp_filter=1):
sudo VX_RAMIFY_TEST_NETNS=1 go test -v ./internal/fork -run TestKeepConnectionsForReal
```
