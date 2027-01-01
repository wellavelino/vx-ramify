# vx-ramify

[![ci](https://github.com/wellavelino/vx-ramify/actions/workflows/ci.yml/badge.svg)](https://github.com/wellavelino/vx-ramify/actions/workflows/ci.yml)
[![live demo](https://github.com/wellavelino/vx-ramify/actions/workflows/live.yml/badge.svg)](https://github.com/wellavelino/vx-ramify/actions/workflows/live.yml)

**Find the smallest fix that is proven to work, on copies of your running system, before you touch production.**

**[Watch the film](https://youtu.be/6WNJi-0j1Yw)** (2:51): the problem, how it works, and the real recordings.

[Virtax](https://github.com/boxd-sh/virtax) forks one running machine. `vx-ramify` (*ramify*: to branch) forks a whole group of them at one moment, with their memory, their disks and the TCP connections open between them. You, or an AI agent, try repairs on the copies. A check of your own decides which repair worked. `extract-fix` then replays it on fresh copies, drops every command that wasn't needed, and gives you what is left to apply to production.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/diagrams/loop-dark.svg">
    <img alt="Production is forked once. Four copies each get a repair, and the referee rejects three of them. The accepted one is cut from eight commands to one, which is applied to production." src="docs/diagrams/loop-light.svg" width="860">
  </picture>
</p>

The numbers are from [the recorded demo](results/demo.txt) on Virtax 0.1.27: a small test shop on three VMs, where a stuck stock count locks the orders table.

## Start here

| Read or run | What it is |
|---|---|
| **[Five-minute tour for judges](JUDGES.md)** | What to look at, minute by minute |
| **[The demo on GitHub's machines](https://github.com/wellavelino/vx-ramify/actions/workflows/live.yml)** | An empty machine, Virtax by its own installer, then the whole demo. Fork the repository and run it yourself |
| **[Claude Code fixes the shop](#an-ai-agent-with-one-tool)** | 70 seconds from the alert to a healed shop, with every call and answer on record |
| **[Every log, unedited](results)** | The demo, the benchmark, the agent's session, and the runs on GitHub |
| **[Architecture](docs/architecture.md)** | Each step in detail, and what happens when one fails |
| **[A fault found in Virtax](https://github.com/boxd-sh/virtax/issues/2790)** | At every 7th capture a pause came late. Its developers confirmed it and fixed it in 0.1.26 |

<p align="center">
  <img src="docs/demo.gif" alt="The recorded demo, 45 seconds: a half-finished Postgres transaction is forked, the shop gets stuck, four repairs are tried on copies, the working one is cut to one command and applied" width="860">
</p>

## Why not just restart something?

In the demo, orders are confirmed to the customer first and stored a moment later. When the table is locked, they wait in the memory of the app and of Redis. Every restart does harm:

| Repair, each on its own copy | What happened to the confirmed orders | Referee |
|---|---|---|
| Restart the app, then clear the lock | 47 lost from its memory | rejected |
| Restart Redis, then clear the lock | 207 lost from its memory | rejected |
| Restart Postgres | none lost, but 361 stranded in Redis: the worker's connection is gone and it doesn't open another | rejected |
| End the one stuck database session | **558 of 558 stored, on the same connections** | **accepted** |

The referee is [a script of yours](demo/check.sh) that runs outside the copies. Here it counts every order and compares the connections with the ones from before the fault. In [the recorded run](results/demo.txt) it still compared a restarted app with itself, so the first line there says `same_tcp=yes`. That is corrected, and [the runs on GitHub](results/github) show it.

## How the fix is cut down

The repair that worked was eight commands: five that only look, two that change something harmless, and the fix. `extract-fix` finds out which ones matter with [delta debugging](https://www.st.cs.uni-saarland.de/dd/) (Zeller's `ddmin`). It captures the untouched copy once, so every trial starts from the same memory, and production isn't paused.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/diagrams/extract-dark.svg">
    <img alt="Five trials on fresh copies. No commands: fail. All eight: pass. The last four: pass. The last two: pass. Only the seventh: pass." src="docs/diagrams/extract-light.svg" width="860">
  </picture>
</p>

`apply` first shows what it would run. With `--yes` it checks that the machines are still the ones that were forked, and runs it.

## How open connections survive

A copy gets a network of its own, and new addresses with it. Its sockets still have the old ones, and Virtax drops packets that come from an address the machine doesn't have. Every open connection would hang. `vx-ramify` puts `nftables` rules into each copy that translate on the way out and back on the way in. The programs notice nothing.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/diagrams/connections-dark.svg">
    <img alt="The sockets keep their old addresses. A rule rewrites packets to the new addresses on the way out, and a rule on the other machine rewrites them back. Incoming rules are in place everywhere before the first outgoing rule." src="docs/diagrams/connections-light.svg" width="860">
  </picture>
</p>

It works again for a copy of a copy. The code is in [`internal/fork/conns.go`](internal/fork/conns.go). [A test on real Linux network namespaces](internal/fork/conns_linux_test.go) sends data through the kept connections over two generations of copies, and runs in CI.

## An AI agent with one tool

`vx-ramify mcp` gives an agent copies to work on and nothing that runs on production. In [the recorded session](results/agent-session.jsonl), Claude Code has no shell and no files, only this. It is told that orders are confirmed but no longer reach the database. Nothing in the VMs explains the fault.

| Time | What happens |
|---|---|
| 0:02 | copies production, then branches a copy to work on |
| 0:14 | sees the worker waiting for a lock that the stock count holds |
| 0:22 | ends that session on the copy |
| 0:25 | the referee accepts it: 421 of 421 orders stored |
| 0:56 | `extract_fix` is done: 7 commands become 1 |
| 1:08 | the operator applies that one to production |
| 1:10 | **the shop is healed: 382 of 382 orders stored, on the same connections** |

<p align="center">
  <img src="docs/agent-demo.gif" alt="The recorded Claude Code session: it copies production, finds the lock, proves a fix on a copy, and the operator applies it" width="860">
</p>

[`demo/agent-demo.py`](demo/agent-demo.py) runs it again with your own Claude Code.

## Try it

You need Go 1.26 or later, `jq`, and a Virtax cluster that `vx node list` answers for. [`scripts/virtax-up.sh`](scripts/virtax-up.sh) sets one up on a machine you can throw away.

```sh
git clone https://github.com/wellavelino/vx-ramify && cd vx-ramify
go build -o vx-ramify ./cmd/vx-ramify
sudo install vx-ramify /usr/local/bin/

./demo/up.sh          # three Debian VMs: app, redis, db
./demo/run-demo.sh    # the whole demo, under a minute
./demo/down.sh        # removes everything it made
```

On machines of your own, chosen by name, network or label. There is no config file, and nothing changes in your programs:

```sh
vx-ramify fork base --machine app --machine redis --machine db     # or --network, or --label
vx-ramify branch base try-a try-b                                  # production isn't paused

vx-ramify exec try-a db -- psql -U postgres -d shop -c "SELECT pg_terminate_backend(42)"
vx-ramify diff base try-a                                          # processes, connections, files

vx-ramify extract-fix try-a --baseline base --out-json fix.json -- ./check.sh
vx-ramify apply --fix-file fix.json                                # shows what it would run
vx-ramify apply --fix-file fix.json --yes                          # runs it on production
```

<details>
<summary>With an agent, or started by an alert</summary>

```sh
# Claude Code, or any other MCP client
claude mcp add shop -- vx-ramify mcp --network net_0123456789ab --max 4 -- ./check.sh

# Prometheus Alertmanager calls a webhook: fork at once, then run a script
(umask 077; openssl rand -hex 32 > alert.token)
vx-ramify on-alert base r1 r2 --network net_0123456789ab --token-file alert.token -- ./triage.sh
```

[`demo/mcp-demo.py`](demo/mcp-demo.py) goes through all the MCP tools without a model.
</details>

## Measured

Three VMs, 3 runs each, on an 8 vCPU Boxd machine with 32 GiB and Virtax 0.1.27 ([log](results/bench.json)):

| | Copies at once | Ready after (median) | Production paused (median) |
|---|---:|---:|---:|
| `fork` | 1 | 0.80 s | 76 ms |
| | 2 | 1.04 s | 67 ms |
| | 4 | 1.90 s | 72 ms |
| `branch` | 1 | 0.90 s | none |
| | 2 | 1.08 s | none |
| | 4 | 2.03 s | none |

- **`branch` doesn't pause production** because it copies a copy. That copy is paused instead.
- **Connections:** in all 42 copies, the 3 connections between the VMs were found and set up again, 126 in total. This benchmark doesn't send data over them. The demo does: its referee accepts a copy only if every order arrives over the connections from before the fault.
- **On GitHub's machines** the demo passed 9 of 9 times, on 3 machines ([logs](results/github), [run](https://github.com/wellavelino/vx-ramify/actions/runs/52840434307)). They are slower: the first fork takes 4 to 8 s, and production pauses for 0.2 to 0.7 s.
- **On Virtax 0.1.23** a fork took 0.68 s with a 62 ms pause ([log](results/bench-0.1.23.json)). One pause there lasted 1.9 s, which led to [the fault in Virtax](https://github.com/boxd-sh/virtax/issues/2790). It shows [on 0.1.25](results/pause-repro-0.1.25.txt) and is gone [on 0.1.27](results/pause-repro-0.1.27.txt).

## Limits

- **Only TCP over IPv4 between the forked machines is kept.** UDP, IPv6 and connections to anything outside the group are not.
- **New connections in a copy need names, not addresses.** Virtax's DNS gives a copy's machines their usual names. A program that dials a fixed address keeps only the connections it already has.
- **The VMs need `ip` and `nft`.** Without them you get a warning, and programs have to reconnect.
- **Time goes on in a copy.** A program whose timeout is shorter than the copy's start will reconnect.
- **`extract-fix` stops after 32 trials** (`--max-trials`). The result then still passed the check, but it may not be the smallest. A recorded command that never ends isn't cut off on its own.
- **All machines of a group are on one Virtax cluster.**
- **A copy holds everything production had in memory, secrets too.** Guard it the same way.

## Made during the hackathon

Everything here that works with Virtax was written during the hackathon. The work began on 21 December 2026 in my older project [Province](https://github.com/wellavelino/province/tree/hackathon/virtax): copying a group of machines together, keeping their TCP connections open, the MCP server and the alert webhook. On 25 December it moved to this repository as a tool of its own, and `branch`, `diff`, `extract-fix` and `apply` were added.

Older than the hackathon, from Province: small helpers for running commands and reporting errors (`internal/run`, `internal/errs`).

## Development

```sh
bash scripts/verify.sh
# The connections, on real network namespaces:
sudo VX_RAMIFY_TEST_NETNS=1 go test -v ./internal/fork -run TestKeepConnectionsForReal
```
