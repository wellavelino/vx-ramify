#!/usr/bin/env python3
"""Draws the README's diagrams, each for a light and a dark page.

Usage: python3 docs/diagrams/draw.py
"""

import os
from html import escape

HERE = os.path.dirname(os.path.abspath(__file__))
SANS = "-apple-system,BlinkMacSystemFont,'Segoe UI','Noto Sans',Helvetica,Arial,sans-serif"
MONO = "ui-monospace,SFMono-Regular,'SF Mono',Menlo,Consolas,'Liberation Mono',monospace"
# Pastel fills with a soft edge; "...ink" is the same hue, dark enough to read as text.
THEMES = {
    "light": dict(ink="#3b4252", dim="#6b7385", line="#aab2c2", box="#f7f7fb", edge="#d9dce8",
                  red="#eba9b0", redbg="#fdeef0", redink="#a8485a", green="#9dd0b2", greenbg="#ebf7f0", greenink="#2f7a55",
                  blue="#a9c4ec", bluebg="#edf3fd", blueink="#456fa8"),
    "dark": dict(ink="#e3e6ee", dim="#a0a7b8", line="#6f788c", box="#1b202b", edge="#3a4152",
                 red="#b9808a", redbg="#33232a", redink="#f0b3bc", green="#7fb497", greenbg="#1f3029", greenink="#ace0c3",
                 blue="#829fca", bluebg="#212b3d", blueink="#b4cdf3"),
}


class Svg:
    def __init__(self, w, h, title, c):
        self.w, self.h, self.title, self.c, self.out = w, h, title, c, []

    def box(self, x, y, w, h, fill="box", edge="edge", dash=False):
        d = ' stroke-dasharray="5 4"' if dash else ""
        self.out.append(f'<rect x="{x}" y="{y}" width="{w}" height="{h}" rx="8" fill="{self.c[fill]}" stroke="{self.c[edge]}" stroke-width="1.5"{d}/>')

    def text(self, x, y, s, size=14, color="ink", bold=False, mono=False, at="start", strike=False):
        extra = (' font-weight="600"' if bold else "") + (' text-decoration="line-through"' if strike else "")
        self.out.append(f'<text x="{x}" y="{y}" font-family="{MONO if mono else SANS}" font-size="{size}" fill="{self.c[color]}" text-anchor="{at}"{extra}>{escape(s)}</text>')

    def arrow(self, points, color="line", width=1.8, head=True):
        path = "M" + " L".join(f"{x} {y}" for x, y in points)
        end = f' marker-end="url(#{color})"' if head else ""
        self.out.append(f'<path d="{path}" fill="none" stroke="{self.c[color]}" stroke-width="{width}" stroke-linejoin="round"{end}/>')

    def save(self, name):
        heads = "".join(f'<marker id="{k}" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse"><path d="M0 0L10 5L0 10z" fill="{self.c[k]}"/></marker>' for k in ("line", "green", "blue", "red"))
        with open(os.path.join(HERE, name), "w") as f:
            f.write(f'<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 {self.w} {self.h}" width="{self.w}" height="{self.h}" role="img" aria-label="{escape(self.title)}"><title>{escape(self.title)}</title><defs>{heads}</defs>' + "\n".join(self.out) + "</svg>\n")


def loop(c):
    s = Svg(960, 452, "Production is forked once. Four copies of the fork each get a repair. The one the referee accepts is cut down to one command, which is applied to production.", c)
    # production
    s.box(20, 126, 170, 134, "redbg", "red")
    s.text(36, 152, "Production", 15, bold=True)
    s.text(36, 175, "app, redis, db", 13, "dim", mono=True)
    s.text(36, 204, "a lock blocks orders;", 13)
    s.text(36, 222, "paid ones pile up", 13)
    s.text(36, 240, "in memory", 13)
    s.arrow([(190, 193), (276, 193)])
    s.text(233, 166, "1  fork", 14, bold=True, at="middle")
    s.text(233, 183, "~70 ms pause", 12, "dim", at="middle")
    # base
    s.box(278, 146, 136, 94, "bluebg", "blue")
    s.text(294, 172, "base", 15, bold=True, mono=True)
    s.text(294, 195, "untouched copy,", 13)
    s.text(294, 213, "connections open", 13)
    s.text(452, 24, "2  branch", 14, bold=True)
    s.text(526, 24, "production doesn't pause", 12, "dim")
    s.text(940, 24, "3  the referee checks each copy", 14, bold=True, at="end")
    rows = [("restart app", "47 orders lost", 0), ("restart redis", "207 orders lost", 0), ("restart Postgres", "361 stranded in Redis", 0), ("8 commands, one of them the fix", "558 of 558 stored", 1)]
    s.arrow([(414, 193), (433, 193)], head=False)
    for i, (repair, result, ok) in enumerate(rows):
        y = 42 + i * 76
        s.box(454, y, 244, 58)
        s.text(470, y + 25, f"copy {i + 1}", 12, "dim")
        s.text(470, y + 44, repair, 14)
        s.arrow([(433, 193), (433, y + 29), (452, y + 29)])
        col = "green" if ok else "red"
        s.arrow([(698, y + 29), (736, y + 29)], col)
        s.box(738, y, 202, 58, col + "bg", col)
        s.text(754, y + 25, "accepted" if ok else "rejected", 13, col + "ink", bold=True)
        s.text(754, y + 44, result, 14)
    # extract + apply
    s.arrow([(839, 328), (839, 374)], "green")
    s.box(620, 376, 320, 58, "greenbg", "green")
    s.text(636, 400, "4  extract-fix", 14, bold=True)
    s.text(636, 420, "8 commands become 1, tested on fresh copies", 13)
    s.arrow([(620, 405), (105, 405), (105, 262)], "green")
    s.text(362, 394, "5  apply the one proven command", 14, bold=True, at="middle")
    s.text(362, 424, "547 of 547 orders stored, none lost", 13, "dim", at="middle")
    return s


def connections(c):
    s = Svg(960, 404, "Inside a copy the sockets keep the old addresses. nftables rules rewrite each packet to the new addresses on the way out and back to the old ones on the way in.", c)
    for x, name, old, new, port in ((20, "app", "10.64.0.2", "10.64.1.2", "40000"), (660, "db", "10.64.0.3", "10.64.1.3", "5432")):
        s.box(x, 20, 280, 214)
        s.text(x + 18, 46, f"copy of {name}", 15, bold=True)
        s.text(x + 262, 46, f"now {new}", 13, "blueink", mono=True, at="end")
        s.box(x + 18, 62, 244, 58, "bluebg", "blue")
        s.text(x + 34, 85, "open socket, unchanged", 13)
        s.text(x + 34, 106, f"{old}:{port}", 14, mono=True)
    s.box(38, 162, 244, 54, "greenbg", "green")
    s.text(54, 184, "outgoing rule", 13, "greenink", bold=True)
    s.text(54, 204, "old addresses → new ones", 13)
    s.box(678, 162, 244, 54, "greenbg", "green")
    s.text(694, 184, "incoming rule", 13, "greenink", bold=True)
    s.text(694, 204, "new addresses → old ones", 13)
    s.arrow([(160, 120), (160, 160)])
    s.arrow([(800, 162), (800, 122)])
    s.arrow([(282, 189), (676, 189)], "green")
    s.text(480, 122, "Virtax's network", 13, "dim", at="middle")
    s.text(480, 142, "drops the old addresses", 13, "dim", at="middle")
    s.text(480, 176, "10.64.1.2 → 10.64.1.3", 14, mono=True, at="middle")
    s.text(480, 212, "answers take the same way back", 12, "dim", at="middle")
    # order
    s.text(20, 274, "Why the order matters", 15, bold=True)
    steps = [("1", "Incoming rules", "on every machine", "box", "edge"), ("2", "Wait", "until all of them are in place", "box", "edge"), ("3", "Outgoing rules", "on every machine", "box", "edge")]
    for i, (n, a, b, f, e) in enumerate(steps):
        x = 20 + i * 236
        s.box(x, 290, 204, 58, f, e)
        s.text(x + 16, 314, f"{n}  {a}", 14, bold=True)
        s.text(x + 16, 334, b, 13, "dim")
        if i:
            s.arrow([(x - 32, 319), (x - 2, 319)])
    s.text(20, 380, "The other way round, a rewritten packet could reach a machine that doesn't know it yet. That machine would answer with a reset and end the connection.", 13, "dim")
    return s


def extract(c):
    s = Svg(960, 322, "extract-fix starts a fresh copy for each trial and replays part of the eight commands. Each time a smaller part passes, the rest is dropped, until one command is left.", c)
    cmds = ["ps", "llen", "config set", "pg_stat", "CHECKPOINT", "pg_locks", "terminate", "count(*)"]
    x0, w, g = 176, 72, 8
    s.text(20, 30, "replayed on a fresh copy", 13, "dim")
    for i, n in enumerate(cmds):
        s.text(x0 + i * (w + g) + w / 2, 30, n, 11, "ink" if i == 6 else "dim", mono=True, at="middle", bold=i == 6)
    rows = [("trial 1", [], 0, "the fault is there"), ("trial 2", range(8), 1, "the repair works"), ("trial 3", range(4, 8), 1, "drop the first 4"), ("trial 5", range(6, 8), 1, "drop 2 more"), ("trial 8", [6], 1, "this one is the fix")]
    for r, (name, on, ok, note) in enumerate(rows):
        y = 46 + r * 48
        s.text(20, y + 22, name, 14, bold=True)
        s.text(74, y + 22, f"{len(list(on))} of 8", 13, "dim")
        for i in range(8):
            x = x0 + i * (w + g)
            if i in on:
                s.box(x, y, w, 34, "greenbg" if i == 6 else "bluebg", "green" if i == 6 else "blue")
                s.text(x + w / 2, y + 22, f"#{i + 1}", 13, mono=True, at="middle")
            else:
                s.box(x, y, w, 34, "box", "edge", dash=True)
        col = "green" if ok else "red"
        s.text(826, y + 15, "PASS" if ok else "FAIL", 13, col + "ink", bold=True)
        s.text(826, y + 32, note, 12, "dim")
    s.text(20, 308, "Trials 4, 6 and 7 ran beside these and were stopped as soon as their neighbour passed.", 13, "dim")
    return s


for theme, colors in THEMES.items():
    for draw in (loop, connections, extract):
        draw(colors).save(f"{draw.__name__}-{theme}.svg")
