# Five-Minute Judge Tour — `vx-ramify`

Everything below runs on plain Virtax (`vx node list` answers) — no config file, no SSH keys, and Virtax as released.

---

## Minute 0–1: See It Work Without Installing Anything

- **[The film](https://youtu.be/6WNJi-0j1Yw)** (2:51), with the real recordings from 1:20 on.

0. **On GitHub's machines:** the [`live` workflow](https://github.com/wellavelino/vx-ramify/actions/workflows/live.yml) installs Virtax `0.1.27` on an empty machine and runs the whole demo, 3 times on each of 3 machines. Fork the repo and press *Run workflow* to do it yourself.
1. **5-beat live CLI proof (45 s on Virtax `0.1.27`):** [`docs/demo.gif`](docs/demo.gif)
   - Beat 1: Live uncommitted SSL Postgres transaction (`pg_backend_pid = 7144`) forked across isolated Virtax networks → `COMMIT` in `t1`, `ROLLBACK` in `t2`, untouched in original.
   - Beats 2–3: Deadlocked order pipeline (`app → redis → db`) forked once (`0.73 s`, `70 ms` pause) and branched into 4 parallel repair universes (`1.79 s`, `0 ms` prod pause). All 3 naive restarts are rejected (app: `47` orders lost; Redis: `207` lost; Postgres: none lost, but `361` stranded in Redis behind a dead SSL connection); surgical fix accepted (`558/558`, `0` lost, same TCP/TLS sessions).
   - Beats 4–5: Zero-noise `diff`, parallel Zeller `ddmin` `extract-fix` (`8 → 1` stripping both probes and 2 state-mutating red herrings), and live `apply --yes` (`547/547`, `0` lost).
2. **Claude Code on the broken shop (70 s from alert to healed, `--tools ""`):** [`docs/agent-demo.gif`](docs/agent-demo.gif)
   - `vx-ramify mcp` is its only tool, and nothing in the VMs explains the fault. It called `make_copies` → `branch_copy` → `run` → `check` → `extract_fix` (`7 → 1`); the operator applied the result to production (`382/382` stored, `0` lost). [Every call and answer](results/agent-session.jsonl).

---

## Minute 1–2: Inspect the Hard Systems Engineering

- **Live TCP & TLS-over-TCP preservation across IP changes (`NFTPreserver`):** [`internal/fork/conns.go`](internal/fork/conns.go)
  - Control-plane-authoritative IP map (`connNets`), mutual `/proc/net/tcp{,6}` 4-tuple intersection, `< 3800 B` single-write `ip_local_reserved_ports`, `rp_filter=1 → 2` relaxation, multi-generation alias carry-forward + stale flush, and the **two-phase barrier** (`incoming` prerouting on all VMs before `outgoing` on any VM to prevent fatal `TCP RST`s).
- **Real root Linux `netns` integration test (runs in GitHub Actions CI):** [`internal/fork/conns_linux_test.go`](internal/fork/conns_linux_test.go)
  - Proves gen1 `fork` + gen2 `branch` + strict `rp_filter=1` + 1 MiB transfer + injected mid-install rollback in real Linux network namespaces.
- **Diagrams:** [in the README](README.md#how-open-connections-survive), and packet by packet with the safety rules in [`docs/architecture.md`](docs/architecture.md)

---

## Minute 2–3: Check the Unedited Raw Evidence (`results/`)

| File | What it proves |
|---|---|
| [`results/bench.json`](results/bench.json) | 42 live copies on Boxd `8 vCPU / 32 GiB` + Virtax `0.1.27`: `0.80 s` fork (`67–76 ms` median pause), `2.03 s` for 4 parallel 3-VM branches (`0 ms` prod pause), the 3 connections of every copy set up again (126 in total), `0` warnings |
| [`results/demo.txt`](results/demo.txt) | The whole demo as it ran, start to end |
| [`results/agent-session.jsonl`](results/agent-session.jsonl) | The whole Claude Code session: every call, every answer, with the time since the alert |
| [`results/agent-fix.json`](results/agent-fix.json) | The fix it ended with, from `extract_fix` (`7 → 1`) |
| [`results/github/`](results/github) | The same demo from [one run on GitHub's machines](https://github.com/wellavelino/vx-ramify/actions/runs/52840434307): 9 of 9 passed, with a benchmark on each machine |
| [`results/mcp-demo.txt`](results/mcp-demo.txt) | Deterministic stdio MCP JSON-RPC protocol harness output (`MCP DEMO PASS`) |
| [`0.1.25`](results/pause-repro-0.1.25.txt) and [`0.1.27`](results/pause-repro-0.1.27.txt) pause logs | [`boxd-sh/virtax#2790`](https://github.com/boxd-sh/virtax/issues/2790) before and after Virtax fixed it in `0.1.26` |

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
