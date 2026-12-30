# `vx-ramify` — End-to-End Architecture & Flows

> **One-sentence summary:** Virtax snapshots a single VM; `vx-ramify` coordinates multi-VM live-memory forks and zero-prod-pause branches on Virtax while keeping open inter-VM TCP connections alive across IP changes, then delta-debugs repairs into a minimal verified fix you can apply back to production.

---

## 1. High-Level System Architecture

`vx-ramify` is a single Go binary with **zero config files, zero Tailscale dependency, and zero changes to your guest apps**. It drives any active Virtax cluster through the `virtax.Cluster` interface (defaulting to the `vx` CLI client) and persists lightweight copy metadata + command ledgers locally under `$XDG_STATE_HOME/vx-ramify` (default `~/.local/state/vx-ramify`).

```mermaid
flowchart TB
    subgraph Operator["Operator / Automation Host"]
        CLI["vx-ramify CLI (fork, branch, exec, diff, extract-fix, apply)"]
        MCP["vx-ramify mcp (Stdio JSON-RPC MCP Server)"]
        ALERT["vx-ramify on-alert (Alertmanager Webhook)"]
        STATE["Local State Dir (~/.local/state/vx-ramify)<br/>copies/*.json + .locks/*.lock"]
        REF["External Referee (check.sh)"]
        ENGINE["Core Engine (internal/fork)<br/>fork / ops / ConnPreserver / ledger + ddmin"]
        VXCLI["virtax.Cluster (internal/virtax)<br/>Default: *virtax.Client over vx CLI"]

        CLI --> ENGINE
        MCP --> ENGINE
        MCP --> REF
        ALERT --> ENGINE
        ENGINE <--> STATE
        ENGINE --> VXCLI
        ENGINE --> REF
    end

    subgraph Cluster["Virtax Cluster (KVM + CoW Points + eBPF Networking)"]
        CTRL["Virtax Control Plane"]
        subgraph ProdNet["Original Network (e.g. 10.64.0.0/24)"]
            PAPP["app (10.64.0.2)"]
            PRED["redis (10.64.0.3)"]
            PDB["db (10.64.0.4)"]
            PAPP <--> PRED
            PAPP <--> PDB
        end
        subgraph CopyNet1["Isolated Copy Network: base (10.64.1.0/24, egress=none)"]
            BAPP["base-app (10.64.1.2 + lo 10.64.0.2)"]
            BRED["base-redis (10.64.1.3 + lo 10.64.0.3)"]
            BDB["base-db (10.64.1.4 + lo 10.64.0.4)"]
            BAPP <--> BRED
            BAPP <--> BDB
        end
        subgraph CopyNet2["Isolated Child Network: try-agent (10.64.2.0/24, egress=none)"]
            TAPP["try-agent-app (10.64.2.2 + lo aliases)"]
            TRED["try-agent-redis (10.64.2.3 + lo aliases)"]
            TDB["try-agent-db (10.64.2.4 + lo aliases)"]
            TAPP <--> TRED
            TAPP <--> TDB
        end

        CTRL --> ProdNet
        CTRL --> CopyNet1
        CTRL --> CopyNet2
    end

    VXCLI --> CTRL
```

### What Virtax Provides vs. What `vx-ramify` Builds

| Layer | Provided by Virtax (`vx`) | Added by `vx-ramify` |
|---|---|---|
| **Compute & Memory** | Fast KVM microVMs + single-VM CoW RAM/disk `Points` | Coordinated multi-VM `freeze()` (pause all → capture all → unconditional resume) |
| **Networking** | Isolated eBPF networks (`--egress none`), DNS (`--known-as`) | **Live TCP socket survival across IP changes** & across multi-generation branches |
| **Workflow** | Low-level VM/disk/point/network CRUD | Copy lineage (`fork` → `branch`), command ledger, runtime `diff`, **Zeller `ddmin` `extract-fix`**, target-verified `apply` |
| **Automation** | CLI & SDKs | Hardened Prometheus `on-alert` webhook & session-scoped `mcp` server for AI SRE agents |

### Clean Extension Seams

`fork.Manager` depends on two narrow, mockable interfaces rather than hard-coded subprocess or `nftables` plumbing:

- **`virtax.Cluster`** ([`internal/virtax/virtax.go`](../internal/virtax/virtax.go)): Implemented by `*virtax.Client` (`vx` CLI wrapper). Allows plugging in a direct Virtax HTTP/gRPC SDK client or in-memory test double without changing any orchestration code.
- **`fork.ConnPreserver`** ([`internal/fork/conns.go`](../internal/fork/conns.go)): Defaults to `NFTPreserver{}` (two-phase stateless `nftables` notrack). Allows plugging in alternative transport strategies (e.g., CO-RE eBPF `tc`, UDP/IPv6 handlers, or a no-op if Virtax adds native static-IP cloning) via `Manager.Preserver`.

---

## 2. End-to-End Closed-Loop Lifecycle

Think of `vx-ramify` as **branching reality into a tree**, testing repairs in sealed universes, mathematically shrinking the winning repair, and applying only the proven command back to production:

```mermaid
flowchart LR
    PROD["Live Production<br/>(app + redis + db)<br/>Stuck with orders in RAM"]
    BASE["base copy<br/>(fork: ~70 ms prod pause)"]
    R1["try-restart-app<br/>(branch: 0ms prod pause)"]
    R2["try-restart-redis<br/>(branch: 0ms prod pause)"]
    R3["try-restart-db<br/>(branch: 0ms prod pause)"]
    R4["try-agent<br/>(8 cmds in ledger)"]
    DD["ddmin Ephemeral Trials<br/>(branched from base,<br/>0ms prod pause)"]
    FIX["Verified Minimal Fix<br/>(8 cmds -> 1 cmd)<br/>fix.sh + fix.json"]
    HEAL["Live Production Healed<br/>(apply --yes)<br/>0 orders lost"]

    PROD -->|"1. fork"| BASE
    BASE -->|"2. branch"| R1
    BASE -->|"2. branch"| R2
    BASE -->|"2. branch"| R3
    BASE -->|"2. branch"| R4
    R1 -.->|"check: REJECTED<br/>(app RAM lost)"| X1["Discarded"]
    R2 -.->|"check: REJECTED<br/>(Redis RAM lost)"| X2["Discarded"]
    R3 -.->|"check: REJECTED<br/>(queue stranded)"| X3["Discarded"]
    R4 -->|"3. check: ACCEPTED<br/>(0 lost, same TCP)"| DD
    BASE -.->|"clean baseline"| DD
    DD -->|"4. extract-fix"| FIX
    FIX -->|"5. apply --yes"| HEAL
```

---

## 3. Flow 1 — Coordinated Multi-VM `fork` & Per-Copy Pipelining

Implemented in [`internal/fork/fork.go`](../internal/fork/fork.go), [`internal/fork/ops.go`](../internal/fork/ops.go), and [`internal/virtax/virtax.go`](../internal/virtax/virtax.go).

```mermaid
sequenceDiagram
    participant User as CLI / MCP / Alert
    participant Mgr as fork.Manager
    participant VX as virtax.Cluster
    participant Orig as Original VMs (app, redis, db)
    participant Copy as Copy VMs (c1, c2)

    Note over Mgr,VX: Phase 0: Cached Preflight (only 2 list calls)
    User->>Mgr: Fork(selector, ["c1", "c2"])
    Mgr->>VX: Machines() (once)
    Mgr->>VX: Disks() (once)
    Mgr->>Mgr: SelectMachines + acquire flocks + check leftover labels

    Note over Mgr,VX: Phase 1: Isolated Networks (parallel)
    par Create networks
        Mgr->>VX: CreateNetwork("vx-ramify-c1")
        Mgr->>VX: CreateNetwork("vx-ramify-c2")
    end
    Mgr->>Mgr: Write-ahead state (Ready=false, Network IDs)

    Note over Mgr,Orig: Phase 2: Coordinated Freeze (~70 ms)
    par Pause all source VMs
        Mgr->>VX: PauseMachine(app)
        Mgr->>VX: PauseMachine(redis)
        Mgr->>VX: PauseMachine(db)
    end
    par Capture Virtax Points (skipped if ctx canceled)
        Mgr->>VX: StartCapture(app, vx-ramify-app-XXXX)
        Mgr->>VX: StartCapture(redis, vx-ramify-redis-XXXX)
        Mgr->>VX: StartCapture(db, vx-ramify-db-XXXX)
    end
    par Unconditional Resume (CleanupContext, 3 retries)
        Mgr->>VX: ResumeMachine(app)
        Mgr->>VX: ResumeMachine(redis)
        Mgr->>VX: ResumeMachine(db)
    end
    Note over Orig: Production is running again!

    Note over Mgr,VX: Phase 3: Wait for Points & Resolve Boot Disks
    Mgr->>VX: WaitPoint + BootDisk (parallel)
    Note over Mgr: On Branch(), parent copy flock is released right here!

    Note over Mgr,Copy: Phase 4: Per-Copy Pipelined Boot + ConnPreserver
    par Copy c1 pipeline
        Mgr->>VX: CopyDisk + StartCopy(--point, --egress none)
        Mgr->>Copy: Ping guest agent until ready
        Mgr->>VX: Machines() (authoritative new IPs)
        Mgr->>Copy: Preserver.Preserve(c1) immediately!
    and Copy c2 pipeline
        Mgr->>VX: CopyDisk + StartCopy(--point, --egress none)
        Mgr->>Copy: Ping guest agent until ready
        Mgr->>VX: Machines()
        Mgr->>Copy: Preserver.Preserve(c2) immediately!
    end

    Note over Mgr,VX: Phase 5: Cleanup & Commit
    Mgr->>VX: RemovePoint (CoW copies keep running)
    Mgr->>Mgr: Atomic write copies/*.json (Ready=true)
    Mgr-->>User: ForkResult (timings, paused_ms, kept TCP counts)
```

### Key Design Decisions
1. **Pause all before capturing any:** Capturing `app` at t₀ and `db` at t₁ would risk split-brain state where an order appears in one VM without matching state in another. Pausing every VM first creates a consistent multi-VM cut.
2. **Per-copy pipelining:** Guest application timeouts keep ticking as soon as a copy VM boots. Restoring TCP on `c1` the moment `c1`'s own VMs answer prevents `c1` from starving behind slower sibling copies.
3. **Write-ahead state (`Ready: false`):** Network, point, and VM IDs are flushed to disk before resources finish booting so even a `kill -9` mid-fork leaves everything cleanable via `vx-ramify destroy <copy> --yes`.
4. **Early parent-lock release on `branch`:** `Branch` holds `lockCopyWait` on the parent only until `WaitPoint` + `BootDisk` finish — releasing the parent lock immediately before child copies boot so concurrent `exec` or sibling `branch` calls don't block on child startup.

---

## 4. Flow 2 — Live TCP Preservation Across IP Changes (`NFTPreserver`)

Implemented in [`internal/fork/conns.go`](../internal/fork/conns.go) and verified in real Linux network namespaces in [`internal/fork/conns_linux_test.go`](../internal/fork/conns_linux_test.go).

### The Problem
Every open TCP socket inside Linux is bound to an immutable 4-tuple `(src_ip, src_port, dst_ip, dst_port)` — e.g., `(10.64.0.2:40000 ↔ 10.64.0.4:5432)`. When Virtax boots the captured Point onto a fresh isolated network (`10.64.1.0/24`), Virtax assigns new `eth0` IPs (`10.64.1.2`, `10.64.1.4`) and **Virtax's host eBPF anti-spoofing drops packets sourced from `10.64.0.2`**. Without translation, every open Postgres/Redis socket silently hangs.

### Packet Path Through the Stateless `nftables` Bridge

```mermaid
flowchart LR
    subgraph AppVM["Copy VM: app (eth0 = 10.64.1.2, lo += 10.64.0.2/32)"]
        ASOCK["App Socket<br/>10.64.0.2:40000 -> 10.64.0.4:5432"]
        AOUT1["nft output (-350)<br/>notrack"]
        AOUT2["nft postrouting (300)<br/>saddr->10.64.1.2<br/>daddr->10.64.1.4"]
        ASOCK --> AOUT1 --> AOUT2
    end

    WIRE["Virtax Isolated eBPF Network<br/>Wire packet: 10.64.1.2:40000 -> 10.64.1.4:5432<br/>Passes Virtax anti-spoofing!"]

    subgraph DbVM["Copy VM: db (eth0 = 10.64.1.4, lo += 10.64.0.4/32)"]
        DIN1["nft prerouting (-350)<br/>saddr->10.64.0.2<br/>daddr->10.64.0.4<br/>notrack"]
        DRP["Kernel Routing<br/>loose rp_filter=2<br/>10.64.0.4/32 is local (lo)"]
        DSOCK["Postgres Socket (PID 7144)<br/>10.64.0.4:5432 <- 10.64.0.2:40000"]
        DIN1 --> DRP --> DSOCK
    end

    AOUT2 --> WIRE --> DIN1
```

*(Replies follow the exact mirror path in reverse so guest apps never know their IPs changed.)*

### Two-Phase Installation Barrier (Why Order Prevents TCP RSTs)

```mermaid
sequenceDiagram
    participant Mgr as NFTPreserver.Preserve
    participant App as Copy: app
    participant DB as Copy: db

    Note over Mgr: Step 1: Authoritative old->now IP Map from Virtax (guests never trusted)
    par Step 2: Probe /proc/net/tcp & /proc/net/tcp6
        Mgr->>App: connProbe (ip/nft check, reserved ports, rp_filter, /proc/net/tcp{,6})
        Mgr->>DB: connProbe
    end
    Note over Mgr: planConns(): mutual 4-tuple intersection, IP collision check, port bitmap <= 3800B

    Note over Mgr: Step 3: Phase 1 (INCOMING) MUST finish on ALL VMs first
    par Phase 1 — Incoming barrier
        Mgr->>App: flush old nft table + stale lo, ip addr replace old/32 lo, reserve ports, rp_filter=2, prerouting (-350)
        Mgr->>DB: flush old nft table + stale lo, ip addr replace old/32 lo, reserve ports, rp_filter=2, prerouting (-350)
    end

    Note over Mgr: Step 4: Phase 2 (OUTGOING) runs ONLY after Phase 1 succeeds everywhere
    par Phase 2 — Outgoing release
        Mgr->>App: output (-350 notrack) + postrouting (300)
        Mgr->>DB: output (-350 notrack) + postrouting (300)
    end
```

### Critical Low-Level Invariants
- **Two-phase barrier:** Installing `outgoing` on `app` before `incoming` lands on `db` would cause `db`'s kernel to reject the translated packet with a **`TCP RST`**, killing the socket permanently. During the short gap before Phase 2, Virtax's anti-spoofing silently drops untranslated packets and TCP retransmits cleanly once Phase 2 completes.
- **Control-plane IP authority:** `connNets()` fetches `old → now` IPv4s solely from Virtax's `Shape.Devices`, never trusting guest-reported IPs.
- **Single-write port reservation:** `ip_local_reserved_ports` is updated via `echo '...' | cat >` under 3800 bytes (`< 4096` `PAGE_SIZE`) so bash cannot split the write mid-port-number and corrupt procfs parsing, preventing new ephemeral sockets in the copy from colliding with kept 4-tuples.
- **`notrack` + `rp_filter=2`:** `notrack` keeps `nf_conntrack` from dropping stateless rewrites; `nft_payload_set` incrementally updates IPv4/TCP checksums in-kernel; relaxing strict `rp_filter=1` → `2` (loose) lets rewritten source addresses pass `fib_validate_source`.
- **Multi-generation `branch` (`prod → base → try-agent`):** Each `CopyMachine` carries forward its historical `Aliases`. On a gen-2 branch, `NFTPreserver` flushes the inherited `vx_ramify_kept` table and unused stale `lo` addresses (even if 0 sockets remain or preservation is skipped), aliases active historical IPs on `lo`, and installs direct gen-2 wire translations.

---

## 5. Flow 3 — `branch`, Ledger, `diff`, Zeller `ddmin` `extract-fix`, & Verified `apply`

Implemented in [`internal/fork/state.go`](../internal/fork/state.go), [`internal/fork/fork.go`](../internal/fork/fork.go), [`internal/fork/ops.go`](../internal/fork/ops.go), and [`internal/fork/ledger.go`](../internal/fork/ledger.go).

### Delta-Debugged Repair Extraction (`extract-fix`)

```mermaid
flowchart TD
    START["Input: repaired copy ledger<br/>(e.g. 8 commands: probes + red herrings + 1 fix)<br/>and untouched baseline copy"]
    CAP["Capture baseline Virtax Points ONCE<br/>(1 pause on baseline, 0ms prod pause,<br/>bit-identical RAM across every trial)"]
    S1["Trial 1: Boot from retained Points, run 0 cmds, run check.sh<br/>Must FAIL (proves bug reproduces)"]
    S2["Trial 2: Boot from retained Points, run all 8 cmds, run check.sh<br/>Must PASS (proves fix reproduces)"]
    SPLIT["Split active set into n chunks (start n = 2)"]
    TCHUNK["Test up to --jobs chunks in parallel from retained Points<br/>(cancel slow losing siblings on first PASS, auto-destroy)"]
    CHOK{"Any chunk<br/>passed?"}
    RED1["Replace active set with passing chunk<br/>Reset n = 2"]
    TCOMP["If n > 2: test complements in parallel<br/>(active set minus 1 chunk)"]
    CMPOK{"Any complement<br/>passed?"}
    RED2["Replace active set with complement<br/>n = max(n - 1, 2)"]
    GRAN{"n < len(active)?"}
    INC["Double granularity:<br/>n = min(2 * n, len(active))"]
    DONE["1-minimal fix proven! Remove baseline Points<br/>Emit fix.sh + fix.json (Verified=true)"]

    START --> CAP --> S1 --> S2 --> SPLIT --> TCHUNK --> CHOK
    CHOK -->|"Yes"| RED1 --> SPLIT
    CHOK -->|"No"| TCOMP --> CMPOK
    CMPOK -->|"Yes"| RED2 --> SPLIT
    CMPOK -->|"No"| GRAN
    GRAN -->|"Yes"| INC --> SPLIT
    GRAN -->|"No"| DONE
```

- **Single baseline Point capture + parallel first-PASS cancellation:** `ExtractFix` captures `baseline`'s Virtax Points **once** upfront (`captureBaseline`) and boots every ephemeral trial branch (`bootFromSnapshot`) from that retained Point set — guaranteeing bit-identical initial RAM across all trials, zero repeated pauses on `baseline`, and zero risk of triggering the periodic pause spike of Virtax before `0.1.26` mid-search. Up to `--jobs` chunks (default `2`; serialized to `1` under MCP `--serial-check` or when only 1 `--max` slot is free) run concurrently, immediately canceling slow losing siblings as soon as any candidate passes.
- **Shared `divergedLedger`:** Both `Diff` and `ExtractFix` compute the exact command slice executed after diverging from the baseline copy.
- **Clean diff & trial logs:** `diffProbeScript` filters out Virtax boot-injected `/etc/hostname`, `/etc/hosts`, and `/etc/resolv.conf` noise, surfaces probe errors explicitly, and `ExtractFix` uses `m.quietCopy()` for ephemeral trial branches so operators see one crisp `PASS`/`FAIL` summary line per trial.
- **Hardened `apply`:**
  1. Dry-run by default; requires `--yes` to execute on production.
  2. Refuses unverified `--fix-file` JSON (`Verified == false`).
  3. Refuses ledger steps with `ExitCode != 0` unless `--include-failed` is passed (or sourced from a verified `--fix-file`).
  4. Before executing a single command on production, queries `m.Client.Machines(ctx)` once to confirm every target original VM still exists, is `running`, and matches its recorded VM name.
  5. Bounds captured output to 1 MiB per step via thread-safe `boundedOutput` without ever returning write errors that could `SIGPIPE` a live repair command.

---

## 6. Flow 4 — Automation Surfaces: `on-alert` & `mcp`

### A. Prometheus Alertmanager Flight Recorder (`vx-ramify on-alert`)
Implemented in [`internal/alert/alert.go`](../internal/alert/alert.go) and [`internal/cli/alert.go`](../internal/cli/alert.go).

- **Network & auth hardening:** Refuses public `--listen` IPs (loopback, RFC1918, or `100.64.0.0/10` only); validates `--token-file` via `f.Stat()` on the open descriptor as a regular file (`IsRegular()`) with mode `0600`; verifies `Authorization: Bearer <token>` using constant-time SHA-256 comparison.
- **Prompt-injection defense:** Only checks `{"status": "resolved"}` in webhook JSON; alert text and annotations are never forwarded to downstream commands or AI agents.
- **Crash resilience:** Ignores `SIGPIPE` and uses `tolerant` stderr so a disconnected terminal/log pipe cannot kill `vx-ramify` mid-freeze.

### B. AI Agent MCP Server (`vx-ramify mcp`)
Implemented in [`internal/agent/agent.go`](../internal/agent/agent.go) and [`internal/cli/mcp.go`](../internal/cli/mcp.go).

```mermaid
sequenceDiagram
    participant LLM as AI Agent (Claude Code / Cursor)
    participant Outer as vx-ramify mcp (wrapper)
    participant Inner as vx-ramify mcp --inner (Setsid)
    participant Mgr as fork.Manager
    participant Ref as External Referee (check.sh)

    LLM->>Outer: spawn stdio MCP server
    Outer->>Inner: re-exec in own session (Setsid=true)
    Note over Inner: Survives abrupt client kill to resume VMs & clean up copies

    LLM->>Inner: make_copies(count=1)
    Inner->>Mgr: Fork -> agent-1 (1/min prod rate limit)
    LLM->>Inner: branch_copy(from="agent-1", count=2)
    Inner->>Mgr: Branch -> agent-2, agent-3 (0ms prod pause)
    LLM->>Inner: run(copy="agent-2", machine="db", command="...")
    Inner->>Mgr: Exec (ledger recorded, cappedWriter 20KB)
    LLM->>Inner: check(copy="agent-2")
    Inner->>Ref: check.sh (RAMIFY_COPY=agent-2)
    LLM->>Inner: diff_copy(base="agent-1", target="agent-2")
    LLM->>Inner: extract_fix(copy="agent-2", baseline="agent-1")
    Note over Inner: Reserves up to 2 --max slots (1 if --serial-check) + 15m timeout
    Inner->>Mgr: Zeller ddmin (single baseline capture + parallel chunks) -> minimal fix
    LLM->>Inner: disconnect / EOF
    Inner->>Mgr: cleanupAll() destroys all session-owned copies
```

- **Strict session sandbox:** Agents can only access copies owned by their session (matched by name and nanosecond `ID()`), strictly bounded by `--max` (including reserving up to 2 slots during `extract_fix` for concurrent `ddmin` trial branches, or 1 under `--serial-check`) and bounded to 15 minutes per `extract_fix` run. Agents never receive any tool that can execute on production.

---

## 7. Safety Invariants & Failure-Mode Matrix

| Failure Scenario | How `vx-ramify` Handles It |
|---|---|
| **Ctrl-C during `PauseMachine`** | `freeze()` checks `ctx.Err() == nil` before `StartCapture`, skips capture, and unconditionally resumes all VMs via `CleanupContext` (3 retries + `Machines()` phase check). |
| **Ctrl-C during `Preserve`** | `forkSources` checks `ctx.Err()` before/after `Preserve` and rolls back via `destroyCopy`, never marking partial copies `Ready`. |
| **Partial Phase 2 (`outgoing`) failure** | `NFTPreserver` executes `undo()` across all VMs, removing `vx_ramify_kept`, `lo` aliases, port reservations, and restoring `rp_filter`. |
| **IP collision on `lo` alias** | `planConns` detects `old_i == now_j` across peers and refuses cleanly instead of blackholing traffic. |
| **Concurrent `exec` on one copy** | `appendLedger` serializes via `lockCopyWait` (`flock`) so concurrent commands never drop ledger entries. |
| **Concurrent `branch` / `destroy` on parent** | `Branch` holds `lockCopyWait` until `WaitPoint` + `BootDisk` finish, then releases immediately before child VMs boot. |
| **Stale/wrong original VM on `apply --yes`** | `Apply` verifies every target original VM exists, is `running`, and matches its recorded name before running step 1, and refuses non-zero ledger steps by default. |
| **Terminal escape injection from guest output** | `escapeControl` strips C0 controls (except `\t`/`\n`), DEL (`0x7f`), and C1 controls (`0x80..0x9f`) across `diff`, `show`, `extract-fix`, `apply`, `on-alert`, and `mcp` output. |
| **Accidental deletion of non-owned VMs** | `destroyCopy` refuses to delete any VM unless **both** its recorded ID and `vx-ramify-copy=<copy>.<role>` label match, and only removes orphaned disks carrying that copy's `vx-ramify-copy` label. |
| **MCP client crashes mid-fork** | `inOwnSession` (`Setsid: true`) + `ignoreClosedPipes()` lets the server finish resuming paused VMs and destroying owned copies. |

---

## 8. Codebase Map

| File | Responsibility |
|---|---|
| [`cmd/vx-ramify/main.go`](../cmd/vx-ramify/main.go) | Process entrypoint (`os.Exit(cli.Main(...))`) |
| [`internal/virtax/virtax.go`](../internal/virtax/virtax.go) | `Cluster` interface, `*Client` (`vx` CLI wrapper), `Machine`/`Device`/`Disk` schema, `SelectMachines` |
| [`internal/fork/state.go`](../internal/fork/state.go) | `Copy`/`CopyMachine`/`OriginMachine`/`LedgerEntry` types, atomic JSON persistence, `flock` locking |
| [`internal/fork/fork.go`](../internal/fork/fork.go) | `Manager`, `Fork`, `Branch` (early parent-lock release), `freeze`, `resume`, per-copy pipelining |
| [`internal/fork/ops.go`](../internal/fork/ops.go) | `Destroy`, label-verified `destroyCopy`, `Exec`/`ExecRaw` + serialized `appendLedger`, `Tunnel`, `OpenEgress` |
| [`internal/fork/conns.go`](../internal/fork/conns.go) | `ConnPreserver` interface + `NFTPreserver` two-phase stateless `nftables` TCP bridge & multi-generation cleanup |
| [`internal/fork/conns_linux_test.go`](../internal/fork/conns_linux_test.go) | Root Linux `netns` integration test (gen1 fork + gen2 branch + strict `rp_filter=1` + 1 MiB transfer + `undo`) |
| [`internal/fork/ledger.go`](../internal/fork/ledger.go) | Runtime `Diff`, Zeller `ddmin` `ExtractFix`, `RenderFixScript`, target-verified dry-run/live `Apply` |
| [`internal/alert/alert.go`](../internal/alert/alert.go) | Hardened Prometheus Alertmanager webhook server |
| [`internal/agent/agent.go`](../internal/agent/agent.go) | Session-scoped MCP server (`make_copies`, `branch_copy`, `list_copies`, `run`, `check`, `diff_copy`, `extract_fix`, `throw_away`) |
| [`internal/run/local.go`](../internal/run/local.go) | Subprocess execution, shared `Stdout==Stderr` `syncWriter`, process-group isolation, line-safe `Tail` |
| [`internal/cli/`](../internal/cli/) | Cobra CLI commands (`root.go`, `fork.go`, `fix.go`, `alert.go`, `mcp.go`), JSON/table output, `escapeControl` |
| [`demo/`](../demo/) | Self-contained 3-VM zero-Tailscale demo (`up.sh`, `shop.py`, `stock-count.py`, `agent-demo.py`, `transaction.sh`, `break.sh`, `check.sh`, `run-demo.sh`, `mcp-demo.py`) |
