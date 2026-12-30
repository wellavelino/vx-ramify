# Five-Minute Judge Tour — `vx-ramify`

Everything below runs on plain Virtax (`vx node list` answers) — **zero Tailscale, zero config files, zero SSH keys, and zero patches to Virtax**.

---

## Minute 0–1: See It Work Without Installing Anything

1. **5-beat live CLI proof (47 s on Virtax `0.1.23`):** [`docs/demo.gif`](docs/demo.gif)
   - Beat 1: Live uncommitted SSL Postgres transaction (`pg_backend_pid = 7140`) forked across isolated Virtax networks → `COMMIT` in `t1`, `ROLLBACK` in `t2`, untouched in original.
   - Beats 2–3: Deadlocked order pipeline (`app → redis → db`) forked once (`0.84 s`, `70 ms` pause) and branched into 4 parallel repair universes (`2.04 s`, `0 ms` prod pause). All 3 naive restarts are rejected (`47`, `231`, `361` lost orders / broken SSL socket); surgical fix accepted (`584/584`, `0` lost, same TCP/TLS sessions).
   - Beats 4–5: Zero-noise `diff`, parallel Zeller `ddmin` `extract-fix` (`8 → 1` stripping both probes and 2 state-mutating red herrings), and live `apply --yes` (`568/568`, `0` lost).
2. **Real unscripted AI agent rescue (89 s, `--tools ""`):** [`docs/agent-demo.gif`](docs/agent-demo.gif)
   - Real Claude Code connected exclusively to `vx-ramify mcp` with zero local file/bash access and only a 2-sentence incident alert. Autonomously called `make_copies` → `branch_copy` → `run` → `check` → `extract_fix` (`3 → 1` in 6 trials) → operator applied `results/agent-fix.json` to live production (`375/375` stored, `0` lost).

---

## Minute 1–2: Inspect the Hard Systems Engineering

- **Live TCP & TLS-over-TCP preservation across IP changes (`NFTPreserver`):** [`internal/fork/conns.go`](internal/fork/conns.go)
  - Control-plane-authoritative IP map (`connNets`), mutual `/proc/net/tcp{,6}` 4-tuple intersection, `< 3800 B` single-write `ip_local_reserved_ports`, `rp_filter=1 → 2` relaxation, multi-generation alias carry-forward + stale flush, and the **two-phase barrier** (`incoming` prerouting on all VMs before `outgoing` on any VM to prevent fatal `TCP RST`s).
- **Real root Linux `netns` integration test (runs in GitHub Actions CI):** [`internal/fork/conns_linux_test.go`](internal/fork/conns_linux_test.go)
  - Proves gen1 `fork` + gen2 `branch` + strict `rp_filter=1` + 1 MiB transfer + injected mid-install rollback in real Linux network namespaces.
- **Packet-level diagrams & safety invariants:** [`docs/architecture.md`](docs/architecture.md)

---

## Minute 2–3: Check the Unedited Raw Evidence (`results/`)

| File | What it proves |
|---|---|
| [`results/bench.json`](results/bench.json) | 42 live copies on Boxd `8 vCPU / 32 GiB` + Virtax `0.1.23`: `0.68 s` fork (`52–62 ms` pause), `1.73 s` for 4 parallel 3-VM branches (`0 ms` prod pause), `126/126` live TCP/TLS kept, `0` warnings |
| [`results/agent-fix.json`](results/agent-fix.json) | Verified minimal fix JSON emitted by unscripted Claude Code via `vx-ramify mcp` (`extract_fix`: `3 → 1` step in 6 trials) |
| [`results/mcp-demo.txt`](results/mcp-demo.txt) | Deterministic stdio MCP JSON-RPC protocol harness output (`MCP DEMO PASS`) |
| [`results/pause-repro-0.1.25.txt`](results/pause-repro-0.1.25.txt) | 20-round standalone reproducer output on Virtax `0.1.25` for upstream issue [`boxd-sh/virtax#2790`](https://github.com/boxd-sh/virtax/issues/2790) (rounds 9 & 16 pause spike) |

---

## Minute 3–5: Run It Yourself on Any Virtax Host

```sh
git clone https://github.com/wellavelino/vx-ramify && cd vx-ramify
go build -o vx-ramify ./cmd/vx-ramify
sudo install vx-ramify /usr/local/bin/

# Run full unit + race + staticcheck + govulncheck suite (and root netns test):
bash scripts/verify.sh
sudo VX_RAMIFY_TEST_NETNS=1 go test -v ./internal/fork -run TestKeepConnectionsForReal

# Run the complete 5-beat live Virtax demo (creates 3 debian:13 VMs, proves live TX + repair, cleans up):
./demo/up.sh
./demo/run-demo.sh
./demo/down.sh
```
