#!/usr/bin/env python3
"""Real stdio MCP JSON-RPC client exercising `vx-ramify mcp` end-to-end:
  initialize -> tools/list -> make_copies -> branch_copy -> run (x4)
  -> check -> diff_copy -> extract_fix -> throw_away

Proves the MCP server protocol works over stdio with zero LLM API spend.
Usage: ./demo/mcp-demo.py
"""

import json
import os
import subprocess
import sys

DIR = os.path.dirname(os.path.abspath(__file__))


def load_env():
    env = {}
    with open(os.path.join(DIR, ".demo-env")) as f:
        for line in f:
            if "=" in line:
                k, v = line.strip().split("=", 1)
                env[k] = v
    return env


class MCPClient:
    def __init__(self, cmd):
        self.proc = subprocess.Popen(
            cmd,
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=sys.stderr,
            text=True,
            bufsize=1,
        )
        self.seq = 0

    def send(self, method, params=None, notify=False):
        msg = {"jsonrpc": "2.0", "method": method}
        if params is not None:
            msg["params"] = params
        if not notify:
            self.seq += 1
            msg["id"] = self.seq
        self.proc.stdin.write(json.dumps(msg) + "\n")
        self.proc.stdin.flush()
        if notify:
            return None
        while True:
            line = self.proc.stdout.readline()
            if not line:
                raise RuntimeError("MCP server closed stdout unexpectedly")
            resp = json.loads(line)
            if resp.get("id") == self.seq:
                if "error" in resp:
                    raise RuntimeError(f"MCP error on {method}: {resp['error']}")
                return resp["result"]

    def call_tool(self, name, arguments=None):
        res = self.send("tools/call", {"name": name, "arguments": arguments or {}})
        if res.get("isError"):
            raise RuntimeError(f"tool {name} failed: {res}")
        if "structuredContent" in res:
            return res["structuredContent"]
        text = "".join(c.get("text", "") for c in res.get("content", []))
        return json.loads(text) if text.startswith("{") else text

    def close(self):
        self.proc.stdin.close()
        self.proc.wait(timeout=60)


def main():
    env = load_env()
    ramify = os.environ.get("RAMIFY", "vx-ramify")
    cmd = [
        ramify,
        "mcp",
        "--network",
        env["NET_ID"],
        "--max",
        "4",
        "--prefix",
        "mcpdemo",
        "--",
        os.path.join(DIR, "check.sh"),
    ]
    client = MCPClient(cmd)
    try:
        init = client.send(
            "initialize",
            {
                "protocolVersion": "2024-11-05",
                "capabilities": {},
                "clientInfo": {"name": "mcp-demo", "version": "1.0"},
            },
        )
        print("MCP connected:", init["serverInfo"])
        client.send("notifications/initialized", notify=True)

        tools = [t["name"] for t in client.send("tools/list")["tools"]]
        print("MCP tools:", ", ".join(tools))

        made = client.call_tool("make_copies", {"count": 1})
        base = made["copies"][0]
        print(f"make_copies -> {base} (machines: {made['machines']})")

        branched = client.call_tool("branch_copy", {"from": base, "count": 1})
        work = branched["copies"][0]
        print(f"branch_copy -> {work} (zero pause on prod)")

        for role, sh_cmd in [
            ("redis", "redis-cli llen queue"),
            ("db", "psql -U postgres -d shop -c 'SELECT pid, application_name FROM pg_stat_activity'"),
            ("db", "psql -U postgres -d shop -Atc \"SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name = 'stock-count'\""),
            ("db", "psql -U postgres -d shop -Atc 'SELECT count(*) FROM orders'"),
        ]:
            out = client.call_tool("run", {"copy": work, "machine": role, "command": sh_cmd})
            print(f"run [{work}/{role}] exit={out['exit_code']}")

        chk = client.call_tool("check", {"copy": work})
        print(f"check [{work}] passed={chk['passed']}: {chk['output'].strip()}")
        assert chk["passed"], f"expected check to pass: {chk}"

        diff = client.call_tool("diff_copy", {"base": base, "target": work})
        print(f"diff_copy [{base} -> {work}]: {len(diff.get('ledger', []))} ledger steps")

        ext = client.call_tool("extract_fix", {"copy": work, "baseline": base})
        print(
            f"extract_fix: {ext['original_steps']} -> {len(ext['minimal_steps'])} step(s) "
            f"in {ext['trials']} trials (verified={ext['verified']})"
        )
        assert ext["verified"] and len(ext["minimal_steps"]) == 1

        gone = client.call_tool("throw_away", {"copies": [work, base]})
        print("throw_away ->", gone["destroyed"])
        print("MCP DEMO PASS")
    finally:
        client.close()


if __name__ == "__main__":
    main()
