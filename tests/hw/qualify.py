#!/usr/bin/env python3
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""What a server and its network cards do for an osvbng user plane, by one
command on that server (osvbng #906). tests/hw/README.md has how to use it.

    qualify.py find [--peer HOST]      look at both machines, find the
                                       cables, write rig.json
    qualify.py run [MODULE ...]        run the modules, all of them by
                                       default, and write the report
    qualify.py report                  the report again, from the results
    qualify.py modules                 the modules there are

A module writes its result as it ends, so a run that is cut short has a
report of what it finished, and one module can be run again by itself. It
fails on what is wrong whatever the CPU: a kind of traffic that is not
spread as the docs say, a frame lost or out of order, a link that is not
sound. A speed is measured and reported, and fails nothing.
"""

import argparse
import contextlib
import datetime
import fcntl
import json
import os
import re
import secrets
import signal
import subprocess
import sys
import tempfile
import time

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import rates as bench  # noqa: E402

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.dirname(os.path.dirname(HERE))
PROBE = open(os.path.join(HERE, "probe.py")).read()
MODULES = {}


def module(name, about):
    def add(f):
        MODULES[name] = (about, f)
        return f
    return add


def probe(host, *args, wait=True):
    """probe.py on a machine: this one, or the one ssh calls host."""
    command = ["sudo", "python3", "-I", "-", *args]
    if host:
        command = ["ssh", "-o", "BatchMode=yes", host, " ".join(command)]
    p = subprocess.Popen(command, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    p.stdin.write(PROBE)
    p.stdin.close()
    p.stdin = None
    if not wait:
        return p
    return answer(p, host)


def answer(p, host):
    out, err = p.communicate()
    if p.returncode:
        sys.exit("%s: %s" % (host or "this machine", err.strip() or "no answer"))
    return json.loads(out)


def usable(port):
    """A port this may send from and take: it has a kernel interface, and no
    address or master, so it is not how anyone reaches the machine."""
    return port.get("net") and not port.get("addresses") and not port.get("master")


def cables(peer, here, there):
    """Which port of the other machine each port here is wired to, by a
    frame out of each and who heard it."""
    mine = [p["net"] for c in here["cards"] for p in c["ports"] if usable(p) and p["carrier"]]
    if not mine:
        return {}
    token = secrets.token_hex(4)
    ear = probe(peer, "hear", token, "4", wait=False)
    time.sleep(1.5)
    probe(None, "say", token, *mine)
    heard = answer(ear, peer)
    theirs = {p["net"]: p["pci"] for c in there["cards"] for p in c["ports"] if usable(p)}
    return {here_pci: theirs[heard[net]] for net, here_pci in
            ((p["net"], p["pci"]) for c in here["cards"] for p in c["ports"] if p.get("net")) if heard.get(net) in theirs}


def find(args):
    here, there = probe(None, "facts"), probe(args.peer, "facts")
    wires = cables(args.peer, here, there)
    fast = [c for c in here["cards"] if any(usable(p) and (p["speed"] >= 10000 or not p["carrier"]) for p in c["ports"])
            and max(p.get("speed", 0) for p in c["ports"]) >= 10000]
    rig = {"peer": args.peer, "cards": [
        {"card": c["card"], "name": c["name"], "cpus": args.cpus or "1-13",
         "ports": [{"pci": p["pci"], "wired_to": wires.get(p["pci"])} for p in c["ports"]]} for c in fast]}
    with open(args.rig, "w") as f:
        json.dump(rig, f, indent=2)
        f.write("\n")
    for c in rig["cards"]:
        print("%s  %s" % (c["card"], c["name"]))
        for p in c["ports"]:
            print("    %s  %s" % (p["pci"], "wired to %s of %s" % (p["wired_to"], args.peer) if p["wired_to"] else "no frame of it was heard on the other machine"))
    print("written to %s: read it, take out a card you do not want touched, then `qualify.py run`" % args.rig)


class Result:
    """What a module found. A finding is for the reader; a failure makes the
    run fail."""

    def __init__(self):
        self.lines, self.failed, self.data = [], False, {}

    def ok(self, text):
        self.lines.append(["ok", text])

    def finding(self, text):
        self.lines.append(["finding", text])

    def fail(self, text):
        self.lines.append(["fail", text])
        self.failed = True

    def skip(self, text):
        self.lines.append(["skipped", text])


def ports_of(facts, rig):
    """The rig's ports as a machine sees them now, by address."""
    return {p["pci"]: p for c in facts["cards"] for p in c["ports"]}


@module("machine", "both machines: CPU, memory, slots, hugepages, what an earlier run left")
def machine(rig, r):
    for host in (None, rig["peer"]):
        f = probe(host, "facts")
        who = "the other machine" if host else "this machine"
        r.data[who] = f
        r.ok("%s: %s, %s sockets of %s cores, kernel %s, %d memory modules" %
             (who, f["cpu"], f["sockets"], f["cores_a_socket"], f["kernel"], len(f["memory"])))
        if not f["iommu"]:
            r.finding("%s: the IOMMU is off, so no Intel card can be given to a user plane (docs/deploy/host.md)" % who)
        for node, sizes in sorted(f["hugepages"].items()):
            if not any(free for _, free in sizes.values()):
                r.fail("%s: no hugepage is free on NUMA node %s, and a user plane there does not start" % (who, node))
        if f["hugepages_left_behind"]:
            r.fail("%s: %d files in /dev/hugepages that no process has open hold their pages: a program was killed; remove them" %
                   (who, f["hugepages_left_behind"]))
        for pci, p in ports_of(f, rig).items():
            wanted = [q["pci"] if not host else q["wired_to"] for c in rig["cards"] for q in c["ports"]]
            if pci not in wanted:
                continue
            s = p["slot"]
            if (s["current_link_speed"], s["current_link_width"]) != (s["max_link_speed"], s["max_link_width"]):
                r.finding("%s: %s runs at %s x%s in a slot, and can do %s x%s: the slot is slower than the card" %
                          (who, pci, s["current_link_speed"], s["current_link_width"], s["max_link_speed"], s["max_link_width"]))
            if p.get("hash_fields_changed"):
                r.fail("%s: %s hashes every field of a packet, which another program left it with; reset the card "
                       "(echo globr to /sys/kernel/debug/i40e/%s/command)" % (who, pci, pci))


def light(who, pci, o, r):
    """What a port's module says of itself. True when it is sound."""
    if not o or not (o["tx_dbm"] or o["rx_dbm"]):
        return True
    name = "%s: %s (%s %s, serial %s)" % (who, pci, o["vendor"], o["part"], o["serial"])
    sound = True
    if o.get("transmit_fault"):
        r.fail("%s reports a transmit fault: seat it again, or replace it" % name)
        sound = False
    # -40 dBm is what a module gives for nothing at all.
    if min(o["tx_dbm"] or [0]) <= -39 and not o.get("transmit_fault"):
        r.fail("%s sends no light" % name)
        sound = False
    if min(o["rx_dbm"] or [0]) <= -39:
        r.fail("%s receives no light" % name)
        sound = False
    return sound


@module("links", "each cable: its optics, speed and wiring, before anything is sent over it")
def links(rig, r):
    here, there = probe(None, "facts"), probe(rig["peer"], "facts")
    a, b = ports_of(here, rig), ports_of(there, rig)
    wires = cables(rig["peer"], here, there)
    for c in rig["cards"]:
        for q in c["ports"]:
            p, far = a.get(q["pci"]), b.get(q["wired_to"])
            if not p:
                r.fail("%s is not in this machine" % q["pci"])
                continue
            sound = light("this machine", q["pci"], p.get("optic"), r)
            if far:
                sound = light("the other machine", q["wired_to"], far.get("optic"), r) and sound
            if not p.get("net"):
                r.skip("%s is on %s and not a kernel driver: whatever holds it has to give it back" % (q["pci"], p["driver"]))
            elif not p["up"]:
                r.fail("%s (%s) is down: `ip link set %s up`" % (q["pci"], p["net"], p["net"]))
            elif not p["carrier"]:
                r.fail("%s (%s) has no link%s" % (q["pci"], p["net"], "" if sound is False else ", and both modules look sound: the cable, or the far port is down"))
            elif not q["wired_to"]:
                r.finding("%s has a link and the rig file does not say to what: run `qualify.py find` again" % q["pci"])
            elif wires.get(q["pci"]) != q["wired_to"]:
                r.fail("%s was wired to %s and a frame out of it arrives on %s" % (q["pci"], q["wired_to"], wires.get(q["pci"]) or "no port"))
            else:
                r.ok("%s to %s, %d Gb/s, light %s" % (q["pci"], q["wired_to"], p["speed"] // 1000,
                     "sound both ways" if (p.get("optic") or {}).get("rx_dbm") else "not reported by the module"))
            if p.get("pause") and (p["pause"]["rx"] or p["pause"]["tx"]):
                r.ok("%s has flow control on, as the kernel leaves it. There is nothing to do: the parts that measure a rate turn it off, and a user plane does" % q["pci"])
    r.data = {"wires": wires}


def suite(name, robot_args, r, about):
    """A Robot suite of the repository, whose verdicts are the module's."""
    log = subprocess.run(["sudo", "-E", "env", "PATH=" + os.environ["PATH"], "make", "lab", "suite=" + name,
                          "ROBOT_ARGS=" + robot_args], cwd=REPO, stdin=subprocess.DEVNULL, capture_output=True, text=True)
    text = re.sub(r"\x1b\[[0-9;]*m", "", log.stdout)
    count = re.findall(r"^(\d+) tests?, (\d+) passed, (\d+) failed(?:, (\d+) skipped)?", text, re.M)
    if not count:
        r.fail("%s: %s did not run: %s" % (about, name, (log.stderr.strip() or text.strip()).splitlines()[-1:]))
        return ""
    if log.returncode:
        r.fail("%s: %s of %s cases of %s failed, tests/out has why" % (about, count[-1][2], count[-1][0], name))
    else:
        r.ok("%s: %s of %s cases of %s pass%s" % (about, count[-1][1], count[-1][0], name, ", %s do not apply" % count[-1][3] if count[-1][3] else ""))
    return text


def kinds(text):
    """The lines spread-probe.py prints: a kind, and its frames by queue."""
    return {m[1].strip(): {"queues": [int(n) for n in m[2].split(",")], "said": m[3].strip()}
            for m in re.finditer(r"^(\S.*?)\s+\[([\d, ]+)\]\s+(spread|ONE QUEUE.*|LOST.*)$", text, re.M)}


def box_env(card, ports):
    """tests/67's settings of a box, on this card and these ports."""
    template = open(os.path.join(REPO, "tests/67-load-steady/box-x520.env")).read()
    template = re.sub(r"(?m)^OSVBNG_DPDK_PORTS=.*", "OSVBNG_DPDK_PORTS=access0:%s;core0:%s" % tuple(ports), template)
    template = re.sub(r"(?m)^OSVBNG_CPUS=.*", "OSVBNG_CPUS=" + card["cpus"], template)
    f = tempfile.NamedTemporaryFile("w", prefix="osvbng-qualify-", suffix=".env", delete=False)
    f.write(template)
    f.close()
    os.chmod(f.name, 0o644)
    return f.name


def wired(card, r):
    """The card's two ports, one that is wired first, None without one."""
    ports = sorted(card["ports"], key=lambda q: not q["wired_to"])
    if len(ports) < 2 or not ports[0]["wired_to"]:
        r.skip("%s: no port of it is wired to the other machine" % card["card"])
        return None
    if ports[0]["pci"].rsplit(".", 1)[1] != ports[0]["wired_to"].rsplit(".", 1)[1] or ports[0]["wired_to"].rsplit(".", 1)[0] != card["card"]:
        r.skip("%s: its far end is %s, and tests/82 and 83 ask for the same address at both ends" % (card["card"], ports[0]["wired_to"]))
        return None
    return [q["pci"] for q in ports]


@module("spread", "which worker each kind of traffic reaches, on each card (tests/82-card-spread)")
def spread(rig, r):
    now = ports_of(probe(None, "facts"), rig)
    for card in rig["cards"]:
        ports = wired(card, r)
        if not ports:
            continue
        mlx5 = now[ports[0]]["driver"] == "mlx5_core"
        text = suite("82-card-spread", "-v card:%s -v port:%s -v box-env:%s -v overlay:%s" % (
            card["card"], ports[0][-1], box_env(card, ports), "nic-mlx5.yml" if mlx5 else "nic-vfio.yml"), r, card["card"])
        r.data[card["card"]] = kinds(text)


@module("functions", "the receive queues of a virtual function, and what reaches them (tests/83-vf-queues)")
def functions(rig, r):
    now = ports_of(probe(None, "facts"), rig)
    for card in rig["cards"]:
        ports = wired(card, r)
        if not ports:
            continue
        if now[ports[0]]["driver"] not in ("ixgbe", "i40e"):
            r.skip("%s: tests/83 is for the Intel cards" % card["card"])
        elif ports[0][-1] != "0":
            r.skip("%s: tests/83 uses the card's first port, which is not wired" % card["card"])
        else:
            text = suite("83-vf-queues", "-v card:%s" % card["card"], r, card["card"])
            r.data[card["card"]] = kinds(text)


def kinds_of(rig, box, r):
    """The kinds to measure that the image can be set up for."""
    chosen = rig.get("kinds") or list(bench.KINDS)
    for kind in sorted(box.unable & set(chosen)):
        r.skip("%s: neither this image nor this port can be told such a session by hand" % bench.KINDS[kind])
    return [k for k in chosen if k not in box.unable]


def cpus_of(card):
    first, last = (int(n) for n in card["cpus"].split("-"))
    return list(range(first, last + 1))


def on_the_bench(rig, r, measure, mtu=2000):
    """measure(card, box, generator, line) for each card, with the box and
    the generator made and put away whatever it does."""
    for card in rig["cards"]:
        wired = [q for q in card["ports"] if q["wired_to"]]
        # The part before gave the card back, which resets an X710: its links
        # go some ten seconds later and return one after the other.
        for _ in range(30):
            now = ports_of(probe(None, "facts"), rig)
            ends = [q for q in wired if now[q["pci"]].get("carrier")]
            if ends == wired:
                break
            time.sleep(1)
        else:
            r.fail("%s: %s was wired when this rig was found and has no link" % (card["card"], ", ".join(q["pci"] for q in wired if q not in ends)))
            continue
        if not ends:
            r.skip("%s: no port of it is wired and has a link" % card["card"])
            continue
        near, far = ends[0], ends[1] if len(ends) > 1 else None
        mlx5, speed = now[near["pci"]]["driver"] == "mlx5_core", now[near["pci"]]["speed"]
        box = bench.Box(card["card"], near["pci"], far and far["pci"], mlx5, cpus_of(card), rig.get("image", "osvbng-up:local"), rig.get("s_tag", "0x88a8"), card.get("functions", 0))
        gen = bench.Generator(rig["peer"], near["wired_to"].rsplit(".", 1)[0], near["wired_to"], far and far["wired_to"], mlx5, rig.get("s_tag", "0x88a8"))
        if not far:
            r.finding("%s: one port is wired, so frames go out by the port they came in" % card["card"])
        # peer.sh's name for the other machine: held while its card is ours, so
        # that a lab there is refused and told by whom
        held = rig["peer"] == "peer"
        try:
            if held:
                bench.sh("%s/../peer.sh take qualify" % bench.LOAD)
            gen.up(mtu)
            box.take()
            r.data[card["card"]] = measure(card, box, gen, speed)
        except SystemExit as e:
            r.fail("%s: %s" % (card["card"], e))
            if str(e) == "told to stop":
                rig["stopped"] = True
                break
        finally:
            box.give()
            if box.damaged:
                r.fail("%s: %d frames arrived damaged: a cable, an optic or its seat, and what else was lost here may be that" % (card["card"], box.damaged))
            gen.down()
            if held:
                bench.sh("%s/../peer.sh release" % bench.LOAD, check=False)


def line_rate(speed, frame):
    """Mpps of a port: a frame, its preamble and the gap after it."""
    return speed * 1e6 / (8 * (frame + 20)) / 1e6


@module("rates", "the highest rate without loss of each kind of traffic, by one worker and by eight")
def rates(rig, r):
    def measure(card, box, gen, speed):
        got = {}
        most = min(rig.get("workers", 8), len(box.cpus) - 1)
        for workers in (1, most):
            box.start(workers, gen.far_mac())
            for kind in kinds_of(rig, box, r):
                found = bench.highest(box, gen, kind, rig.get("frame", 128), line_rate(speed, rig.get("frame", 128)),
                                      first=4.0 if workers == 1 else 0.7 * workers * got[kind]["1"]["mpps"])
                got.setdefault(kind, {})[str(workers)] = found
                print("    %-18s %d worker%s  %.2f Mpps, stopped by %s" % (kind, workers, "" if workers == 1 else "s", found["mpps"], found["stopped_by"]), flush=True)
        for kind, by in got.items():
            one, all_ = by["1"], by[str(most)]
            if all_["mpps"] < 1.2 * one["mpps"] and all_["stopped_by"] == "the box":
                r.finding("%s: %s is no faster with %d workers than with one" % (card["card"], bench.KINDS[kind], most))
        r.ok("%s: %d kinds measured with 1 and with %d workers, %d byte frames, 3,840 subscribers of each" % (card["card"], len(got), most, rig.get("frame", 128)))
        return got

    on_the_bench(rig, r, measure)


@module("services", "what a rate limit or a shaper on each subscriber, and CGNAT, take off the rate, by one worker and by eight")
def services(rig, r):
    def measure(card, box, gen, speed):
        got, frame = {}, rig.get("frame", 128)
        most = min(rig.get("workers", 8), len(box.cpus) - 1)
        line = line_rate(speed, frame)
        runs = [("limits", k) for k in ("ipoe", "pppoe", "l2tp", "ipoe-down", "pppoe-down", "l2tp-down")]
        runs += [("shaped", k) for k in ("ipoe-down", "pppoe-down", "l2tp-down")] + [("nat", "ipoe"), ("nat", "ipoe-down")]
        runs = [(s, k) for s, k in runs if k in (rig.get("kinds") or bench.KINDS)]
        for service in dict.fromkeys(s for s, _ in runs):
            for workers in (1, most):
                box.start(workers, gen.far_mac(), service=service)
                if service == "nat":
                    box.flows(gen)
                for kind in [k for s, k in runs if s == service]:
                    name = "%s, %s" % (bench.KINDS[kind], {"limits": "a rate limit each", "shaped": "a shaper each", "nat": "CGNAT"}[service])
                    gen.beside = {} if service != "nat" else {"to": box.outside_flows} if kind.endswith("-down") else {"ports": box.NAT_FLOWS}
                    counted = box.limited()
                    found = bench.highest(box, gen, kind, frame, line, first=3.0 if workers == 1 else 0.6 * workers * got[name]["1"]["mpps"], check=service != "nat")
                    gen.beside = {}
                    if service != "nat":
                        now = box.limited()
                        # a worker past its rate is late to a queue, and a shaper
                        # drops for that (rfc8289): the rate says it, not this
                        if now[0] == counted[0] or service == "limits" and now[1] != counted[1]:
                            r.fail("%s: %s: the limits counted %d packets and dropped %d, so this is not what they cost" % (card["card"], name, now[0] - counted[0], now[1] - counted[1]))
                    got.setdefault(name, {})[str(workers)] = found
                    print("    %-58s %d worker%s  %.2f Mpps, stopped by %s" % (name, workers, "" if workers == 1 else "s", found["mpps"], found["stopped_by"]), flush=True)
        r.ok("%s: %d kinds with a service, by 1 and by %d workers, %d byte frames, 3,840 subscribers" % (card["card"], len(got), most, frame))
        return got

    on_the_bench(rig, r, measure)


@module("nat", "CGNAT with 61,440 subscribers: up to 10 million sessions, how fast they are opened, and what they take off the rate")
def nat(rig, r):
    """Each subscriber on 7 ports, and on 163: 430 thousand sessions and 10
    million. Counts with no factor of the subscribers' number, so that going
    through both in turn opens each session once."""
    def measure(card, box, gen, speed):
        frame, many = rig.get("frame", 128), len(bench.MANY)
        workers = min(rig.get("workers", 8), len(box.cpus) - 1)
        box.start(workers, gen.far_mac(), service="many")
        got = {"workers": workers, "opened": [], "rates": {}}

        def clear(room):
            """A pool given another size has no sessions."""
            began = time.time()
            box.tell(box.pool(room))
            return round(time.time() - began, 2)

        def open_all(ports, mpps):
            before = box.sessions()
            sent = gen.send(kind="ipoe", mac=box.mac, frame=frame, sessions=ports, every=True, mpps=mpps)["sent"]
            time.sleep(0.5)
            now = box.sessions()
            return {"mpps": mpps, "asked": sent, "opened": now[0] - before[0], "refused": now[1] - before[1], "lost": now[2] - before[2]}

        good, bad = 0, None
        for n in range(7):
            mpps = round((good + bad) / 2 if bad and good else bad / 2 if bad else max(1.0, good * 2), 2)
            clear(11000000 + n)
            tried = open_all(31, mpps)
            got["opened"].append(tried)
            if tried["opened"] == 31 * many:
                good = mpps
            else:
                bad = mpps
            if bad and good and bad - good < 0.15 * good:
                break
        got["opens"] = good
        print("    sessions opened, none lost: %.2f million a second" % good, flush=True)
        # A ConnectX keeps what comes for UDP port 4791, its RDMA's (osvbng
        # #939), so the place that port has in a block is asked by itself.
        roce = 4791 & 255
        for ports in (7, 163):
            clear(11500000 + ports)
            for _ in range(4):
                open_all(ports, max(0.25, 0.7 * good))
                if box.sessions()[0] == ports * many:
                    break
            held = box.sessions()[0]
            if held != ports * many:
                r.fail("%s: %d sessions are open of %d asked for" % (card["card"], held, ports * many))
            for kind, beside in (("ipoe", {"sessions": ports}), ("ipoe-down", {"sessions": ports, "slots": [x for x in bench.slots_in_use(ports) if x != roce]})):
                gen.beside = beside
                found = bench.highest(box, gen, kind, frame, line_rate(speed, frame), first=8.0, check=False)
                gen.beside = {}
                got["rates"]["%s, %d sessions" % (kind, held)] = found
                print("    %-12s %8d sessions  %.2f Mpps, stopped by %s" % (kind, held, found["mpps"], found["stopped_by"]), flush=True)
            got["memory"] = box.cli("show memory main-heap").split("total:")[1].split("trimmable")[0].strip()
        gen.beside = {"sessions": 163, "slots": [roce]}
        sent, lost, _ = bench.trial(box, gen, "ipoe-down", frame, 1.0, 2)
        gen.beside = {}
        if lost > 3:
            r.finding("%s: UDP port 4791 does not reach the user plane, %d of %d packets to its place in every block were lost: the card keeps it for RDMA (osvbng #939)" % (card["card"], lost, sent))
        got["seconds to clear 10 million and make the pool again"] = clear(12000000)
        clear(4000000)
        got["full"] = open_all(163, max(0.25, 0.7 * good))
        held = box.sessions()[0]
        if not 0 < held <= 4000000 or not got["full"]["refused"]:
            r.fail("%s: a pool of 4,000,000 sessions held %d, and refused %d" % (card["card"], held, got["full"]["refused"]))
        r.ok("%s: %d subscribers behind CGNAT, %d sessions, by %d workers" % (card["card"], many, 163 * many, workers))
        return got

    on_the_bench(rig, r, measure)


@module("large", "the rate of packets of 9000 octets, and of 2000 octets in two fragments, by one worker and by eight")
def large(rig, r):
    def measure(card, box, gen, speed):
        got = {}
        most = min(rig.get("workers", 8), len(box.cpus) - 1)
        runs = [(k, None, False) for k in ("ipoe", "pppoe", "l2tp", "ipoe-down", "pppoe-down", "l2tp-down")]
        runs += [(k, None, True) for k in ("ipoe", "pppoe", "l2tp")] + [("ipoe", "nat", True)]
        runs = [x for x in runs if x[0] in (rig.get("kinds") or bench.KINDS)]
        for service in dict.fromkeys(s for _, s, _ in runs):
            for workers in (1, most):
                box.start(workers, gen.far_mac(), 9000, service)
                for kind, _, halves in [x for x in runs if x[1] == service]:
                    # what a tunnel and its tags leave of the port's 9000
                    frame = 1046 if halves else 9000 - bench.ROOM.get(kind.replace("-down", ""), 0)
                    line = line_rate(speed, frame)
                    name = "%s%s, %s" % (bench.KINDS[kind], ", CGNAT" if service else "", "2000 octets in two" if halves else "%d byte frames" % frame)
                    found = bench.highest(box, gen, kind, frame, line, first=min(line, 1.0), check=not service, halves=halves)
                    got.setdefault(name, {})[str(workers)] = found
                    print("    %-66s %d worker%s  %.2f Mframes/s, stopped by %s" % (name, workers, "" if workers == 1 else "s", found["mpps"], found["stopped_by"]), flush=True)
        r.ok("%s: %d kinds by 1 and by %d workers" % (card["card"], len(got), most))
        return got

    on_the_bench(rig, r, measure, mtu=9200)


@module("order", "whether each subscriber's frames leave in the order they came, and all of them")
def order(rig, r):
    def measure(card, box, gen, speed):
        got = {}
        box.start(min(rig.get("workers", 8), len(box.cpus) - 1), gen.far_mac())
        for kind in kinds_of(rig, box, r):
            for mpps in (0.5, 2):
                o = bench.order(box, gen, kind, mpps)
                got.setdefault(kind, {})[str(mpps)] = o
                if o["behind"]:
                    r.fail("%s: %s at %s Mpps: %d of %d frames left behind a later one of the same subscriber" % (card["card"], bench.KINDS[kind], mpps, o["behind"], o["came"]))
                if o["came"] < o["sent"]:
                    r.fail("%s: %s at %s Mpps: %d of %d frames were lost" % (card["card"], bench.KINDS[kind], mpps, o["sent"] - o["came"], o["sent"]))
        if box.pause_ms:
            r.finding("%s: the port stopped receiving for %.1f ms, once, while the card was given its rules for L2TP calls. It does so when L2TP first arrives after each start of the user plane, and what is measured leaves it out" % (card["card"], box.pause_ms))
        if not r.failed:
            r.ok("%s: %d kinds, some 240 subscribers of each and 48,000 numbered frames, at 0.5 and 2 Mpps: none lost, none out of order" % (card["card"], len(got)))
        return got

    on_the_bench(rig, r, measure)


# IP packets each side of what something counts in: Ethernet's 1500 and what
# PPPoE leaves of it, the 2000 over which a user plane carries jumbo frames,
# a buffer's 2048, and the largest most networks carry.
SIZES = (64, 576, 1280, 1492, 1500, 1501, 1508, 1996, 2000, 2001, 2047, 2048, 2049, 4000, 4096, 8192, 8900, 9000)


@module("sizes", "packets of every size up to 9000 octets, each compared octet by octet as it leaves")
def sizes(rig, r):
    def measure(card, box, gen, speed):
        got = {}
        workers = min(rig.get("workers", 8), len(box.cpus) - 1)
        for mtu, service in ((1500, None), (9000, None), (9000, "nat")):
            box.start(workers, gen.far_mac(), mtu, service)
            for kind in kinds_of(rig, box, r) if not service else ["ipoe"]:
                asked = [n for n in SIZES if n <= mtu and (mtu == 9000 or n > 1000)]
                by, changed, pieces = bench.whole(box, gen, kind, asked)
                named = bench.KINDS[kind] + (", CGNAT" if service else "")
                got.setdefault(kind + (", CGNAT" if service else ""), {})[str(mtu)] = {"sizes": by, "changed": changed, "fragments": pieces}
                short = [n for n, w in by.items() if w["whole"] < w["sent"]]
                room = mtu - bench.ROOM.get(kind.replace("-down", ""), 0)
                lost = [n for n in short if n <= room]
                if lost:
                    r.fail("%s, MTU %d: %s: IP packets of %s octets fit and do not leave whole" % (card["card"], mtu, named, ", ".join(map(str, lost))))
                    short = [n for n in short if n > room]
                if changed:
                    r.fail("%s, MTU %d: %s: %d packets left the box changed" % (card["card"], mtu, named, changed))
                if short:
                    r.finding("%s, MTU %d: %s: IP packets of %s octets do not fit, and %s" %
                              (card["card"], mtu, named, ", ".join(map(str, short)), "%d fragments leave" % pieces if pieces else "are dropped"))
                print("    %-18s MTU %d  whole: %s%s" % (kind + (", CGNAT" if service else ""), mtu, " ".join(str(n) for n in by if n not in short + lost), ("  too large: %s" % " ".join(map(str, short)) if short else "") + ("  LOST: %s" % " ".join(map(str, lost)) if lost else "")), flush=True)
        r.ok("%s: %d kinds at %d sizes" % (card["card"], len(got), len(SIZES)))
        return got

    on_the_bench(rig, r, measure, mtu=9200)


@module("fragments", "packets that come in two, in order, the wrong way round and with one missing")
def fragments(rig, r):
    def measure(card, box, gen, speed):
        got = {}
        # which kinds the image can be told is known once it has started
        box.start(min(rig.get("workers", 8), len(box.cpus) - 1), gen.far_mac(), 9000)
        # a tunnel's own fragments are IPv4 whatever is inside it
        kinds = [(k, None) for k in kinds_of(rig, box, r) if k not in ("line", "l2tp6") and not k.endswith("-down")] + [("ipoe", "nat")]
        service = None
        for kind, wanted in kinds:
            if wanted != service:
                service = wanted
                box.start(min(rig.get("workers", 8), len(box.cpus) - 1), gen.far_mac(), 9000, service)
            shown = kind + (", CGNAT" if service else "")
            for how in ("in order", "reversed", "first only"):
                w = bench.in_two(box, gen, kind, how)
                got.setdefault(shown, {})[how] = w
                n, name = w["packets"], "%s: %s%s, fragments %s" % (card["card"], bench.KINDS[kind], ", CGNAT" if service else "", how)
                # A tunnel's own fragments end at the box, which puts them
                # together (rfc791 3.2); a subscriber's pass as they came.
                good = (w["whole"] if how != "first only" else n - w["whole"] - w["first"]) if kind == "l2tp" else \
                    w["first"] if how == "first only" else min(w["first"], w["second"])
                if w["changed"]:
                    r.fail("%s: %d left the box changed" % (name, w["changed"]))
                if w["apart"]:
                    r.fail("%s: the halves of %d left from two addresses" % (name, w["apart"]))
                if good < n:
                    r.fail("%s: %d of %d packets are as they should be" % (name, good, n))
                print("    %-18s %-10s %s" % (shown, how, " ".join("%s %d" % x for x in w.items())), flush=True)
        if not r.failed:
            r.ok("%s: %d kinds in two fragments, in order, reversed and with the second missing" % (card["card"], len(got)))
        return got

    on_the_bench(rig, r, measure, mtu=9200)


@module("limits", "how much each card takes: queues, MAC addresses, L2TP tunnel addresses and calls, and what is past it")
def limits(rig, r):
    def measure(card, box, gen, speed):
        got, workers = {}, min(rig.get("workers", 8), len(box.cpus) - 1)
        box.start(workers, gen.far_mac())
        shown = box.cli("show hardware-interfaces in0")
        queues, most = re.search(r"rx: queues (\d+) \(max (\d+)\)", shown).groups()
        got["receive queues"] = {"used": int(queues), "most": int(most)}
        r.ok("%s: %s receive queues for %d workers, %s offered" % (card["card"], queues, workers, most))
        if int(queues) < workers:
            r.finding("%s: workers past the first %s receive nothing from this port themselves" % (card["card"], queues))
        # Each resilience group has a MAC address on the port (rfc5798's
        # kind), so this is how many groups a port carries.
        taken = 0
        for n in range(1, 300):
            if box.cli("set interface secondary-mac-address in0 02:00:5e:83:%02x:%02x add" % (n >> 8, n & 255)).strip():
                break
            taken = n
        got["mac addresses beside its own"] = taken
        r.ok("%s: %s%d MAC addresses beside its own, one for each resilience group" % (card["card"], "at least " if taken == 299 else "", taken))
        log = box.cli("show logging")
        # the card may take them over after, and then says so
        if log.rfind("its calls are spread over the workers at receive") > log.rfind("the spread at receive is off"):
            got["l2tp calls the card spreads"] = 0
            r.finding("%s: software spreads the %d L2TP calls there are: the card does not, or not that many" % (card["card"], len(bench.WHO)))
            return got
        spread = lambda: re.findall(r"\[0\] (.*(?:L2TP|refused).*)", box.cli("show logging"))
        calls = [m[1] for m in re.finditer(r"(\d+) L2TP calls are delivered", box.cli("show logging"))]
        if calls:
            got["l2tp calls the card spreads"] = int(calls[-1])
            r.ok("%s: the card spreads %s L2TP calls of the %d there are, a rule each; software spreads the rest" % (card["card"], calls[-1], len(bench.WHO)))
            return got
        addresses = 1
        for n in range(2, 25):
            box.cli("bng_l2tp tunnel local 198.51.100.%d peer 192.0.2.1 id %d peer-id 200 peer-port 1701 no-checksum" % (n, 564 + n))
            for _ in range(80):
                time.sleep(0.25)
                said = spread()
                if said and ("to %d local addresses" % n in said[-1] or "refused" in said[-1]):
                    break
            if not said or "to %d local addresses" % n not in said[-1]:
                break
            addresses = n
        got["l2tp tunnel addresses"] = addresses
        r.ok("%s: %s%d tunnel addresses whose L2TP calls the card spreads, however many calls each%s" %
             (card["card"], "at least " if addresses == 24 else "", addresses, "" if addresses == 24 else "; with one more software spreads them"))
        return got

    on_the_bench(rig, r, measure)


def save(out, name, body):
    with open(os.path.join(out, name + ".json.new"), "w") as f:
        json.dump(body, f, indent=1)
    os.replace(f.name, os.path.join(out, name + ".json"))


def report(out):
    """The results in one page, in the modules' order."""
    lines, failed = ["# What this hardware does for osvbng", ""], 0
    results = {n: json.load(open(os.path.join(out, n + ".json"))) for n in MODULES if os.path.exists(os.path.join(out, n + ".json"))}
    lines += ["| Module | Result | Took |", "| --- | --- | --- |"]
    for name in MODULES:
        got = results.get(name)
        lines.append("| %s | %s | %s |" % (name, "not run" if not got else "**failed**" if got["failed"] else "passed", "%d s" % got["seconds"] if got else "-"))
        failed += bool(got and got["failed"])
    for name, got in results.items():
        lines += ["", "## %s" % name.capitalize(), "", "%s. Run %s, osvbng %s." % (MODULES[name][0][0].upper() + MODULES[name][0][1:], got["at"], got["osvbng"]), ""]
        lines += ["- %s%s" % ({"ok": "", "finding": "**Note:** ", "fail": "**Wrong:** ", "skipped": "Not done: "}[level], text) for level, text in got["lines"]]
        for card, table in got["data"].items() if name in ("spread", "functions") else []:
            if table:
                lines += ["", "%s, 128 flows of each kind, by receive queue:" % card, "", "| Kind | Frames on each queue | |", "| --- | --- | --- |"]
                lines += ["| %s | %s | %s |" % (k, " ".join(map(str, v["queues"])), v["said"].lower()) for k, v in table.items()]
                if name == "functions" and any(v["said"].lower().startswith("lost") for v in table.values()):
                    lines += ["", "An X520's function is given only the VLANs and the MAC addresses it asks for, and this part asks for none: what is \"lost\" behind a tag, or sent to a subscriber's MAC, says that and no more. A user plane asks for those of its circuits (docs/hardware/virtual-functions.md)."]
        for card, d in got["data"].items() if name == "nat" else []:
            if not d.get("rates"):
                continue
            lines += ["", "%s, by %d workers, 61,440 subscribers, nothing lost:" % (card, d["workers"]), "", "| | |", "| --- | --- |",
                      "| New sessions a second | %.1f million |" % d["opens"]]
            lines += ["| %s | %.1f million packets a second, stopped by %s |" % (k.replace("ipoe-down,", "To subscribers,").replace("ipoe,", "From subscribers,"), v["mpps"], v["stopped_by"])
                      for k, v in d["rates"].items()]
            if d.get("full"):
                lines.append("| A pool of 4 million sessions, asked for %d | %d opened, %d refused |" % (d["full"]["asked"], d["full"]["opened"], d["full"]["refused"]))
        for card, table in got["data"].items() if name in ("rates", "services", "large") else []:
            many = max((n for by in table.values() for n in by), key=int, default="1")
            if not table:
                continue
            lines += ["", "%s, millions of frames a second with none lost, and what stopped it:" % card, "",
                      "| Traffic | One worker | %s workers | Gb/s then |" % many, "| --- | --- | --- | --- |"]
            for kind, by in table.items():
                cell = lambda v: "%.*f, %s" % (1 if v["mpps"] >= 1 else 2, v["mpps"], v["stopped_by"])
                lines.append("| %s | %s | %s | %.1f |" % (bench.KINDS.get(kind, kind), cell(by["1"]), cell(by[many]), by[many]["mpps"] * (by[many]["frame"] + 20) * 8 / 1000))
    path = os.path.join(out, "report.md")
    with open(path, "w") as f:
        f.write("\n".join(lines) + "\n")
    return path, failed


def run(args):
    if not os.path.exists(args.rig):
        sys.exit("no %s: `qualify.py find` writes it" % args.rig)
    rig = json.load(open(args.rig))
    unknown = [m for m in args.module if m not in MODULES]
    if unknown:
        sys.exit("no module %s; there are %s" % (", ".join(unknown), ", ".join(MODULES)))
    os.makedirs(args.out, exist_ok=True)
    version = subprocess.run(["git", "-C", REPO, "describe", "--always", "--dirty"], capture_output=True, text=True).stdout.strip()
    for name in args.module or MODULES:
        r, began = Result(), time.time()
        print("%s: %s" % (name, MODULES[name][0]), flush=True)
        try:
            MODULES[name][1](rig, r)
        except SystemExit as e:
            r.fail(str(e))
        for level, text in r.lines:
            print("  %-8s %s" % (level, text), flush=True)
        save(args.out, name, {"lines": r.lines, "failed": r.failed, "data": r.data, "seconds": round(time.time() - began),
                              "at": datetime.datetime.now().isoformat(" ", "minutes"), "osvbng": version})
        report(args.out)
        if rig.get("stopped"):
            break
        # Nothing measured over a cable that is not sound is worth having.
        if name == "links" and r.failed and not args.anyway:
            print("stopped: put the links right first, or --anyway for the cards that are sound")
            break
    path, failed = report(args.out)
    print("report: %s" % path)
    sys.exit(1 if failed else 0)


@contextlib.contextmanager
def alone():
    """This machine held for the run as every lab, build and suite here holds
    it (scripts/host-claim.sh), and by one run of this at a time: two from one
    checkout take the card from each other, and both read as losses."""
    lock = open("/tmp/osvbng-qualify.lock", "a")
    try:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except BlockingIOError:
        sys.exit("another run is going on this machine: wait for it, or stop it first")
    claim = os.path.join(REPO, "scripts", "host-claim.sh")
    if subprocess.run([claim, "take", "hardware qualification"]).returncode not in (0, 3):
        sys.exit(1)
    # The checkout may have had it already: from a suite that ended without
    # giving it back, whose place this takes, or from what runs this, whose it
    # stays.
    ours = "pid=%d\n" % os.getpid() in bench.sh("sudo cat ${OSVBNG_HOST_CLAIM:-/run/osvbng-host.claim}")
    try:
        yield
    finally:
        if ours:
            subprocess.run([claim, "release"])


def main():
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("what", choices=("find", "run", "report", "modules"))
    p.add_argument("module", nargs="*")
    p.add_argument("--peer", default="peer", help="the other machine, as ssh calls it")
    p.add_argument("--rig", default="rig.json")
    p.add_argument("--cpus", help="the user plane's CPUs, on the card's NUMA node")
    p.add_argument("--out", default="qualify", help="where the results and report.md go")
    p.add_argument("--anyway", action="store_true", help="go on past a link that is not sound")
    args = p.parse_args()
    if args.what == "modules":
        for name, (about, _) in MODULES.items():
            print("%-10s %s" % (name, about))
    elif args.what == "report":
        print(report(args.out)[0])
    else:
        # Told to stop, it gives the cards back all the same.
        signal.signal(signal.SIGTERM, lambda *_: sys.exit("told to stop"))
        if args.what == "find":
            find(args)
        else:
            with alone():
                run(args)


if __name__ == "__main__":
    main()
