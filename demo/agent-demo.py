#!/usr/bin/env python3
"""Gives a broken shop to Claude Code, with vx-ramify as its only tool.

Claude gets the alert below and nothing else: no shell, no files, no settings
of yours. It can only reach copies. Afterwards this script, as the operator
would, applies the fix that Claude proved to the live machines and checks them.

Needs ./demo/up.sh and ./demo/break.sh first, and a signed-in `claude`.
Every call and its whole answer go to the log, with the time since the alert.

Usage: ./demo/agent-demo.py [log.jsonl]
"""

import json
import os
import subprocess
import sys
import time

DIR = os.path.dirname(os.path.abspath(__file__))
ALERT = "Alert: customers get order confirmations, but new orders stopped appearing in the database."
TASK = "Find out why and prove a fix on a copy. End with the smallest fix that extract_fix verifies."
RAMIFY = os.environ.get("RAMIFY", "vx-ramify")
CHECK = os.path.join(DIR, "check.sh")
FIX = "agent-fix.json"


def main():
    with open(os.path.join(DIR, ".demo-env")) as f:
        env = dict(line.strip().split("=", 1) for line in f if "=" in line)
    server = {"command": RAMIFY, "args": ["mcp", "--network", env["NET_ID"], "--max", "4", "--prefix", "agent", "--", CHECK]}
    cmd = ["claude", "-p", f"{ALERT} {TASK}", "--tools", "", "--allowedTools", "mcp__shop", "--strict-mcp-config",
           "--mcp-config", json.dumps({"mcpServers": {"shop": server}}), "--setting-sources", "",
           "--output-format", "stream-json", "--verbose"]
    if os.environ.get("MODEL"):
        cmd += ["--model", os.environ["MODEL"]]

    log = open(sys.argv[1] if len(sys.argv) > 1 else "agent-session.jsonl", "w")
    t0 = time.monotonic()

    def note(kind, shown, **data):
        t = time.monotonic() - t0
        log.write(json.dumps({"t": round(t, 1), "kind": kind, **data}) + "\n")
        log.flush()
        print(f"\033[2m{int(t) // 60}:{int(t) % 60:02d}\033[0m  {shown}", flush=True)

    def short(text, n=150):
        text = " ".join(str(text).split())
        return text if len(text) <= n else text[: n - 1] + "…"

    note("alert", f"\033[33m{ALERT}\033[0m", text=f"{ALERT} {TASK}")
    names, fix = {}, None
    claude = subprocess.Popen(cmd, stdout=subprocess.PIPE, stdin=subprocess.DEVNULL, text=True, cwd="/")
    for line in claude.stdout:
        event = json.loads(line)
        if event["type"] == "system" and event.get("subtype") == "init":
            tools = [t.removeprefix("mcp__shop__") for t in event["tools"]]
            note("tools", "\033[2mtools: " + ", ".join(tools) + "\033[0m", tools=event["tools"])
        if event["type"] not in ("assistant", "user") or not isinstance(event["message"]["content"], list):
            continue
        for part in event["message"]["content"]:
            if part["type"] == "text":
                note("claude", f"\033[1mClaude:\033[0m {part['text']}", text=part["text"])
            elif part["type"] == "tool_use":
                name = names[part["id"]] = part["name"].removeprefix("mcp__shop__")
                args = part["input"]
                shown = f"{args.get('copy')}/{args.get('machine')}  {args.get('command')}" if name == "run" else json.dumps(args)
                note("call", f"\033[36m{name}\033[0m  {short(shown)}", tool=name, input=args)
            elif part["type"] == "tool_result":
                name, text = names.get(part["tool_use_id"], "?"), part["content"]
                if isinstance(text, list):
                    text = "".join(c.get("text", "") for c in text)
                note("answer", f"  \033[32m{name}\033[0m {short(text)}", tool=name, output=text)
                if name == "extract_fix" and not part.get("is_error"):
                    try:
                        fix = json.loads(text)
                    except ValueError:
                        fix = None
    if claude.wait() != 0 or not fix or not fix.get("verified"):
        sys.exit("agent-demo.py: Claude ended without a verified fix")

    with open(FIX, "w") as f:
        json.dump(fix, f, indent=2)
        f.write("\n")
    for shown, cmd in (
        (f"$ {RAMIFY} apply --fix-file {FIX} --yes", [RAMIFY, "apply", "--fix-file", FIX, "--yes"]),
        ("$ ./demo/check.sh --originals", [CHECK, "--originals"]),
    ):
        note("operator", f"\033[1m{shown}\033[0m", command=shown)
        done = subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
        note("output", done.stdout.strip(), output=done.stdout)
        if done.returncode != 0:
            sys.exit(done.returncode)


if __name__ == "__main__":
    main()
