#!/usr/bin/env python3
"""Keeps each processor thread of Virtax's machines on one CPU, until stopped.

Only for Intel servers that are virtual machines themselves, as some of GitHub's
are. There the hypervisor below now and then refuses to run a machine whose
thread has just changed CPU, and the machine stops ("entry failed on cpu 0: 0x7").
Any hypervisor is hit by it, not only Virtax, and this is the workaround that
Virtax's developers give: https://github.com/boxd-sh/virtax/issues/3000

Usage: sudo ./scripts/pin-vcpus.py &
"""

import glob
import os
import time


def main():
    cpus = sorted(os.sched_getaffinity(0))
    pinned = {}
    while True:
        alive = set()
        for comm in glob.glob("/proc/[0-9]*/task/[0-9]*/comm"):
            try:
                with open(comm) as f:
                    if not f.read().startswith("virtax-cpu-"):
                        continue
                thread = int(comm.split("/")[4])
                alive.add(thread)
                if thread not in pinned:
                    used = list(pinned.values())
                    cpu = min(cpus, key=used.count)
                    os.sched_setaffinity(thread, {cpu})
                    pinned[thread] = cpu
                    print(f"{thread} -> cpu {cpu}", flush=True)
            except (FileNotFoundError, ProcessLookupError):
                continue
        pinned = {t: c for t, c in pinned.items() if t in alive}
        time.sleep(0.05)


if __name__ == "__main__":
    main()
