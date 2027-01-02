#!/usr/bin/env python3
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""What one full show of the subscribers costs the control plane.

show-cost.py <cp-container> <shows> [flag...]

Runs `osvbng show subscribers` in the CP's container the given number
of times, one after another, and prints one JSON object: the rows and
bytes the last one printed, the wall time of a show, and the CPU the
CP process itself spent on one, read from its /proc entry on the host
so the CLI's own start-up (it compiles the YANG modules it carries, a
third of a second) is not counted against the CP. The CP's resident
memory is read before the first show and after the last.

The show prints its first thousand rows (osvbng #785), which is what
an operator's first screen costs; with the flag -all it is the whole
list, a page at a time. The line the show prints under a table it cut
short is not counted as a row.

YCLI-12 (context research/yang-rendered-cli.md): a show of tens of
thousands of subscribers must not slow the control plane. This is the
measurement; tests/55-scale-mlx5 takes it at each wave's full size.
"""

import json
import os
import subprocess
import sys
import time


def cp_pid(container):
    top = subprocess.check_output(["docker", "top", container, "-eo", "pid,comm"]).decode()
    for line in top.splitlines()[1:]:
        fields = line.split()
        if fields and fields[-1] == "osvbng-cp":
            return fields[0]
    raise SystemExit("no osvbng-cp process in " + container)


def cpu_seconds(pid):
    fields = open("/proc/%s/stat" % pid).read().rsplit(")", 1)[1].split()
    return (int(fields[11]) + int(fields[12])) / os.sysconf("SC_CLK_TCK")


def rss_mib(pid):
    for line in open("/proc/%s/status" % pid):
        if line.startswith("VmRSS"):
            return int(line.split()[1]) / 1024
    return 0.0


def main():
    container, shows, flags = sys.argv[1], int(sys.argv[2]), sys.argv[3:]
    pid = cp_pid(container)
    # What the CP spends with nobody asking, taken out of the shows'.
    c0, t0 = cpu_seconds(pid), time.monotonic()
    time.sleep(5)
    idle = (cpu_seconds(pid) - c0) / (time.monotonic() - t0)
    rss_before = rss_mib(pid)
    c0 = cpu_seconds(pid)
    # What running any command of the CLI in the container takes: docker
    # exec and the CLI's own start, which are in every show's wall time
    # and are not the show's.
    floors = []
    for _ in range(3):
        t = time.monotonic()
        subprocess.run(["docker", "exec", container, "/usr/bin/osvbng", "help"], capture_output=True)
        floors.append(time.monotonic() - t)
    c0 = cpu_seconds(pid)
    walls, rows, size, failed = [], 0, 0, 0
    for _ in range(shows):
        t = time.monotonic()
        r = subprocess.run(["docker", "exec", container, "/usr/bin/osvbng", "show", "subscribers"] + flags, capture_output=True)
        walls.append(time.monotonic() - t)
        if r.returncode != 0:
            failed += 1
            continue
        cut = 1 if b" rows; -where " in r.stdout[-200:] else 0
        rows, size = max(r.stdout.count(b"\n") - 1 - cut, 0), len(r.stdout)
    span = sum(walls)
    cp_cpu = round((cpu_seconds(pid) - c0 - idle * span) / shows, 3)
    # The same show with no docker between the CLI and where its output
    # goes: a CLI built on the host (OSVBNG_CLI), run in the CP's network
    # namespace with its output discarded. docker exec copies what a
    # command prints through the daemon, which is in the figures above
    # and is not the product's.
    direct = []
    cli = os.environ.get("OSVBNG_CLI")
    if cli:
        for _ in range(shows):
            t = time.monotonic()
            r = subprocess.run(["nsenter", "-t", pid, "-n", cli, "show", "subscribers"] + flags,
                               stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
            if r.returncode == 0:
                direct.append(time.monotonic() - t)
    print(json.dumps({
        "shows": shows,
        "failed": failed,
        "rows": rows,
        "bytes": size,
        "seconds_mean": round(span / shows, 3),
        "seconds_max": round(max(walls), 3),
        "seconds_of_any_command": round(sum(floors) / len(floors), 3),
        "seconds_without_docker": round(sum(direct) / len(direct), 3) if direct else None,
        "seconds_without_docker_max": round(max(direct), 3) if direct else None,
        "cp_cpu_seconds_a_show": cp_cpu,
        "cp_idle_cores": round(idle, 2),
        "cp_rss_mib_before": round(rss_before),
        "cp_rss_mib_after": round(rss_mib(pid)),
    }))


if __name__ == "__main__":
    main()
