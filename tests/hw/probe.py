# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""What qualify.py asks of a machine, run there as root with nothing but
Python's own library: `python3 -I - <what> [args]` with this file on its
standard input, so the other machine needs no checkout. Prints JSON.

    facts                     the machine and every Ethernet card in it
    say <token> <ifname>...   one frame out of each interface, naming it
    hear <token> <seconds>    the interfaces such frames arrive on
"""

import glob
import json
import os
import re
import select
import shutil
import socket
import struct
import subprocess
import sys
import time

# 802's own for experiments between consenting machines (IEEE 802 9.2.4).
ETHERTYPE = 0x88B5
SYS = "/sys/bus/pci/devices/"


def sh(*command):
    if not (shutil.which(command[0]) or os.path.exists(command[0])):
        return ""
    return subprocess.run(command, capture_output=True, text=True).stdout.strip()


def read(path, default=""):
    try:
        with open(path) as f:
            return f.read().strip()
    except OSError:
        return default


def tool(name):
    return shutil.which(name) or next((p for p in ("/usr/sbin/" + name, "/sbin/" + name) if os.path.exists(p)), name)


def field(name, text):
    m = re.search(r"^\s*%s\s*:\s*(.+)$" % re.escape(name), text, re.M)
    return m[1].strip() if m else None


def dbm(text):
    m = re.search(r"(-?[\d.]+) dBm", text or "")
    return float(m[1]) if m else None


def optic(net):
    """The module in a port by its own account, None for one that has no
    diagnostics to give. A copper cable has a vendor and no light."""
    text = sh(tool("ethtool"), "-m", net)
    if not text:
        return None
    out = {"vendor": field("Vendor name", text), "part": field("Vendor PN", text), "serial": field("Vendor SN", text)}
    tx, rx = [], []
    for line in text.splitlines():
        name = line.split(":")[0].strip().lower()
        value = dbm(line)
        if value is None or "threshold" in name:
            continue
        if name.startswith(("laser output power", "transmit avg optical power")):
            tx.append(value)
        elif name.startswith(("receiver signal", "rcvr signal", "laser rx power")):
            rx.append(value)
    out["tx_dbm"], out["rx_dbm"] = tx or None, rx or None
    # SFF-8472 table 9-11: byte 110 of the diagnostics page, an SFP's.
    raw = subprocess.run([tool("ethtool"), "-m", net, "hex", "on", "offset", str(256 + 110), "length", "1"],
                         capture_output=True, text=True).stdout
    m = re.search(r"^0x016e:\s+([0-9a-f]{2})\b", raw, re.M)
    if m and (field("Identifier", text) or "").startswith("0x03") and (tx or rx):
        bits = int(m[1], 16)
        out["transmit_fault"], out["no_light"] = bool(bits & 4), bool(bits & 2)
    return out


def port(pci):
    d = SYS + pci
    net = next(iter(sorted(os.listdir(d + "/net"))), None) if os.path.isdir(d + "/net") else None
    driver = os.path.basename(os.path.realpath(d + "/driver")) if os.path.exists(d + "/driver") else None
    out = {"pci": pci, "driver": driver, "net": net, "numa": int(read(d + "/numa_node", "-1")),
           "slot": {k: read("%s/%s" % (d, k)) for k in ("current_link_speed", "max_link_speed", "current_link_width", "max_link_width")},
           "functions": {"made": int(read(d + "/sriov_numvfs", "0") or 0), "offered": int(read(d + "/sriov_totalvfs", "0") or 0)}}
    if net:
        n = "/sys/class/net/%s/" % net
        out.update(mac=read(n + "address"), mtu=int(read(n + "mtu", "0")), up=bool(int(read(n + "flags", "0"), 16) & 1),
                   carrier=read(n + "carrier", "0") == "1", speed=int(read(n + "speed", "0") or 0),
                   addresses=re.findall(r"inet6? (\S+) .*scope global", sh("ip", "addr", "show", net)),
                   master=os.path.basename(os.path.realpath(n + "master")) if os.path.exists(n + "master") else None,
                   firmware=field("firmware-version", sh(tool("ethtool"), "-i", net)), optic=optic(net))
        pause = sh(tool("ethtool"), "-a", net)
        out["pause"] = {"rx": field("RX", pause) == "on", "tx": field("TX", pause) == "on"}
    # An X710 keeps what a program wrote of the fields it hashes, IPv6 with
    # UDP among them, after that program and its driver are gone.
    command = "/sys/kernel/debug/i40e/%s/command" % pci
    if driver == "i40e" and os.path.exists(command):
        with open(command, "w") as f:
            f.write("read 0x26774c\n")
        m = re.findall(r"read: 0x0*26774c = 0x([0-9a-f]+)", sh("dmesg"))
        out["hash_fields_changed"] = bool(m) and int(m[-1], 16) == 0xFFFFFFFF
    return out


def facts():
    cards = {}
    for d in sorted(glob.glob(SYS + "*")):
        pci = os.path.basename(d)
        if read(d + "/class")[:6] != "0x0200" or os.path.exists(d + "/physfn"):
            continue
        name = sh("lspci", "-s", pci).split(": ", 1)[-1]
        card = cards.setdefault(pci.rsplit(".", 1)[0], {"card": pci.rsplit(".", 1)[0], "name": name, "ports": []})
        card["ports"].append(port(pci))
    cpu = sh("lscpu")
    pages = {}
    for d in glob.glob("/sys/devices/system/node/node*/hugepages/hugepages-*kB"):
        node, size = re.search(r"node(\d+)/hugepages/hugepages-(\d+)kB", d).groups()
        pages.setdefault(node, {})[size] = [int(read(d + "/nr_hugepages")), int(read(d + "/free_hugepages"))]
    maps = "".join(read(p) for p in glob.glob("/proc/[0-9]*/maps"))
    left = [p for p in glob.glob("/dev/hugepages/*") if os.path.isfile(p) and p not in maps]
    channels = {}
    for unit in re.split(r"\n\n", sh("dmidecode", "-t", "17")):
        size = field("Size", unit)
        if size and size != "No Module Installed":
            channels[field("Locator", unit)] = "%s at %s" % (size, field("Configured Memory Speed", unit))
    return {"machine": read("/sys/class/dmi/id/product_name"), "cpu": field("Model name", cpu), "sockets": field("Socket(s)", cpu),
            "cores_a_socket": field("Core(s) per socket", cpu), "threads_a_core": field("Thread(s) per core", cpu),
            "kernel": os.uname().release, "cmdline": read("/proc/cmdline"), "iommu": bool(glob.glob("/sys/kernel/iommu_groups/*")),
            "governor": read("/sys/devices/system/cpu/cpu1/cpufreq/scaling_governor") or None, "hugepages": pages,
            "hugepages_left_behind": len(left), "memory": channels, "cards": list(cards.values())}


def say(token, nets):
    for net in nets:
        s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW)
        s.bind((net, 0))
        payload = ("osvbng-qualify %s %s" % (token, net)).encode()
        for _ in range(3):
            s.send(b"\xff" * 6 + s.getsockname()[4] + struct.pack("!H", ETHERTYPE) + payload.ljust(46, b"\0"))
            time.sleep(0.05)
    return nets


def hear(token, seconds):
    s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW, socket.htons(ETHERTYPE))
    heard, end = {}, time.time() + float(seconds)
    while time.time() < end:
        if not select.select([s], [], [], 0.2)[0]:
            continue
        frame, where = s.recvfrom(2048)
        words = frame[14:].rstrip(b"\0").split()
        # Not what this machine sent, which a packet socket sees as well.
        if where[2] != socket.PACKET_OUTGOING and len(words) == 3 and words[1].decode() == token:
            heard[words[2].decode()] = where[0]
    return heard


if __name__ == "__main__":
    what, args = sys.argv[1], sys.argv[2:]
    print(json.dumps(facts() if what == "facts" else say(args[0], args[1:]) if what == "say" else hear(*args)))
