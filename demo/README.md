# vx-ramify Demo: Live Multi-VM Branching & Verified Repair

Zero Tailscale, zero SSH keys, zero YAML config. Everything runs on **plain Virtax** (`vx` + `jq` + `vx-ramify`).

## Topology

```
app (intake + worker) ──TCP──▶ redis (in-memory queue, no disk save)
      │
      └──────────────────TCP──▶ db (Postgres `shop.orders`)
```

- `intake` confirms orders and buffers them in **app RAM** when Redis backs up, pushing to Redis over **one persistent TCP connection**.
- `worker` drains Redis into Postgres over **one persistent Redis TCP connection** and **one persistent Postgres TCP connection**.
- `break.sh` starts a stuck `stock-count` Postgres transaction holding `LOCK TABLE orders IN SHARE MODE`, causing hundreds of confirmed orders to pile up in **both app RAM and Redis RAM**.

Because `worker` holds persistent TCP sockets and both `app` and `redis` hold unpersisted confirmed orders:
- Restarting `app` → **REJECTED** (loses orders in `app` RAM buffer).
- Restarting `redis` → **REJECTED** (loses orders in `redis` RAM queue).
- Restarting `db` → **REJECTED** (cuts `worker`'s connection to Postgres; no order is lost, but the queue is stranded in Redis).
- Terminating only the blocking `stock-count` backend → **ACCEPTED** (0 lost orders, same live TCP sockets).

## Run It End-to-End

```sh
./demo/up.sh          # Boots 3 plain debian:13 Virtax VMs (app, redis, db) and starts order traffic
./demo/run-demo.sh    # Runs all 5 beats: live TX -> fault -> fork+branch -> diff+extract-fix -> apply
./demo/down.sh        # Cleans up all copies, VMs, disks, and network
```

## Test the MCP Server Over Stdio

After `./demo/up.sh` and `./demo/break.sh`:

```sh
./demo/mcp-demo.py    # Exercises make_copies, branch_copy, run, check, diff_copy, extract_fix, throw_away
```

Or connect Claude Code / Cursor directly:

```sh
source ./demo/.demo-env
claude mcp add shop -- vx-ramify mcp --network "$NET_ID" --max 4 -- ./demo/check.sh
```
