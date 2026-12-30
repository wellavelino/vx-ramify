# 2:00 Voiceover Script for `vx-ramify` Hackathon Demo

Record over `demo.cast` (47.2 s real-time footage on an 8-vCPU Boxd machine running Virtax `0.1.23` — pause briefly between beats or pair with a 45 s live MCP/Claude Code clip so the full video lands cleanly around 1:45–2:15, well under the 3:00 limit).

---

### 0:00–0:20 — Hook (over Title / Beat 1 start)
> "Hi, I'm Wellington, and I built `vx-ramify` — *ramify* means to branch — for the Virtax Holiday Hackathon.
> Virtax gives you instant copy-on-write forks of a single VM.
> `vx-ramify` extends that to an entire running multi-machine system — memory, disks, **and the live TCP & TLS connections between the VMs** — with zero Tailscale, zero config files, and zero changes to your apps."

### 0:20–0:50 — Beat 1: Live Postgres Transaction Across Isolated Networks
> "First, here's the proof that open TCP and TLS sockets actually survive IP reassignment.
> The `app` VM opens an SSL Postgres transaction on `db`, writes an uncommitted order on session `7140`, and pauses halfway.
> `vx-ramify fork` pauses all three VMs together for 100 milliseconds, snapshots Virtax Points, boots two completely isolated networks with new IP addresses, and uses a two-phase stateless `nftables` rewrite so every open socket stays alive without a single TCP reset.
> On that exact same Postgres session `7140`, copy `t1` commits the order, copy `t2` rolls it back, and the original stays untouched."

### 0:50–1:25 — Beats 2 & 3: Stuck System + Zero-Prod-Pause Branching
> "Now here's why this matters in real incidents.
> We inject a stuck `stock-count` transaction that locks the `orders` table. Confirmed orders immediately pile up in `app`'s RAM and in RAM-only Redis.
> We fork production **once** into `base` — **0.84 seconds, 70 milliseconds of pause** — and then use `vx-ramify branch` to spawn four parallel repair experiments (12 live VMs) from `base` in **2.04 seconds with zero pause on production**, keeping all live TCP and TLS connections intact across generation two.
> Watch the external referee test every naive fix:
> restarting `app` — even after clearing the DB lock — permanently loses 47 buffered orders: **rejected**.
> Restarting Redis crashes the pipeline and loses 207 queued orders: **rejected**.
> Restarting Postgres cuts the worker's SSL connection and strands 361 orders in Redis: **rejected**.
> Only the surgical fix — terminating just the blocking `stock-count` backend — drains all 584 orders with zero loss and the exact same TCP sessions."

### 1:25–2:00 — Beats 4 & 5: Diff, Parallel Delta-Debugged Fix Extraction (`ddmin`), & Live Apply
> "Next, `vx-ramify diff` shows the exact process and connection delta between `base` and the repaired copy — zero noise.
> Then `vx-ramify extract-fix` captures `base` once, runs parallel Zeller delta-debugging with first-PASS sibling cancellation, and automatically strips out all 5 diagnostic probes **and** both state-mutating red herrings (`redis-cli config set` and Postgres `CHECKPOINT`), proving the **1 minimal command** that passes the referee.
> Finally, `vx-ramify apply --yes` verifies the original VM and runs that single proven command on live production. Production recovers with **568 of 568 orders stored and zero lost**.
> Everything also runs over MCP (`vx-ramify mcp`) and Prometheus webhooks (`vx-ramify on-alert`). Check out the repo and 0.68-second benchmarks — thanks!"
