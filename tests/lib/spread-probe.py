# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""Every kind of frame a card has to spread, and where each arrived
(tests/82-card-spread, osvbng #726).

    spread-probe.py send <ifname> <dst-mac>
    spread-probe.py read <trace> <queues> [<glob> ...]
    spread-probe.py shared <trace> <workers> <glob> [<glob> ...]

send writes 128 flows of each kind out of an interface: IPoE, PPPoE and
a frame of an unknown ethertype as a subscriber sends them (a source
MAC a subscriber), untagged, behind one tag and behind two of either
TPID; L2TP, MPLS and IP as a core router sends them (one source MAC),
one L2TP tunnel's calls to the box itself among them;
what an L2 line hands back to subscribers (one source MAC, a
destination MAC each); and the same pair of MAC addresses with a C-VLAN
a flow. The third octet of each source MAC is the kind.

read takes VPP's `show trace` of dpdk-input and prints, a kind a line,
how many frames arrived on each receive queue. A kind is "ONE QUEUE"
when one queue has them all. It fails when a kind lost a frame, or is
on one queue and matches none of the globs, which name the kinds this
card is known not to spread.

shared takes the same trace and prints, for each kind that matches a
glob, how many of its frames dpdk-spread handed to each worker. It fails
when a kind has fewer than all of them handed over, or fewer than
<workers> workers were given any.
"""

import collections
import fnmatch
import re
import socket
import struct
import sys
import time

FLOWS = 128
# The local address of tests/66's tunnel group.
BOX_LNS = bytes([192, 0, 2, 2])


def csum(b):
    s = sum(struct.unpack("!%dH" % (len(b) // 2), b))
    while s >> 16:
        s = (s & 0xFFFF) + (s >> 16)
    return ~s & 0xFFFF


def v4(src, dst, proto, payload):
    h = struct.pack("!BBHHHBBH4s4s", 0x45, 0, 20 + len(payload), 0, 0, 64, proto, 0, src, dst)
    return h[:10] + struct.pack("!H", csum(h)) + h[12:] + payload


def v6(src, dst, proto, payload):
    return struct.pack("!IHBB16s16s", 0x60000000, len(payload), proto, 64, src, dst) + payload


def udp(sport, dport, payload):
    return struct.pack("!HHHH", sport, dport, 8 + len(payload), 0) + payload


def ip(version, flow, down=False):
    """A subscriber's packet to the far end, or the far end's to it."""
    if version == 4:
        a, b = bytes([10, 1, 0, 2 + flow]), bytes([192, 0, 2, 1])
    else:
        a = bytes.fromhex("20010db80001") + bytes(8) + bytes([0, 2 + flow])
        b = bytes.fromhex("20010db8ffff") + bytes(9) + b"\1"
    if down:
        a, b = b, a
    return (v4 if version == 4 else v6)(a, b, 17, udp(10000 + flow * 7, 443, b"s" * 24))


def ethertype(version):
    return struct.pack("!H", 0x0800 if version == 4 else 0x86DD)


def pppoe(version, flow):
    p = ip(version, flow)
    return struct.pack("!HBBHHH", 0x8864, 0x11, 0, 1 + flow, len(p) + 2, 0x21 if version == 4 else 0x57) + p


def l2tp(tunnel, call, flow):
    # rfc2661 3.1: a data message, tunnel and session id, then PPP.
    lac = bytes([198, 51, 100, 1 + tunnel])
    inner = struct.pack("!HHHH", 0x0002, 1 + tunnel, 1 + call, 0xFF03) + struct.pack("!H", 0x21) + ip(4, flow)
    return struct.pack("!H", 0x0800) + v4(lac, bytes([203, 0, 113, 1]), 17, udp(1701, 1701, inner))


def l2tp_to_box(length, flow):
    # A call of one tunnel that ends at the box: its session id names a
    # worker (ADR 0131: a bucket, 1 to 15, over random bits), and with
    # the L bit both ids are two octets on (rfc2661 3.1).
    sid = (1 + flow % 15) << 12 | flow * 97 & 0xFFF
    inner = struct.pack("!HHH", 0x0234, sid, 0xFF03) + struct.pack("!H", 0x21) + ip(4, flow)
    head = struct.pack("!HH", 0x4002, 4 + len(inner)) if length else struct.pack("!H", 0x0002)
    return struct.pack("!H", 0x0800) + v4(bytes([198, 51, 100, 1]), BOX_LNS, 17, udp(1701, 1701, head + inner))


def mpls(labels, version, flow):
    stack = [(16001, 0), (80, 1)] if labels == 2 else [(80, 1)]
    return struct.pack("!H", 0x8847) + b"".join(struct.pack("!I", (l << 12) | (s << 8) | 64) for l, s in stack) + ip(version, flow, True)


TAGS = {
    "untagged": [],
    "one tag": [(0x8100, 101)],
    "two tags 0x8100": [(0x8100, 101), (0x8100, 5)],
    "two tags 0x88a8": [(0x88A8, 101), (0x8100, 5)],
}
# Whose MAC addresses a kind has: a subscriber's source, a core
# router's one source, a retail router's one source with a destination
# a subscriber, or one pair with a C-VLAN a flow.
SUBSCRIBER, CORE, HANDOFF, ONE_PAIR = range(4)


def kinds():
    out = []
    for tags in TAGS:
        for v in (4, 6):
            out.append(("IPoE IPv%d" % v, tags, SUBSCRIBER, lambda f, v=v: ethertype(v) + ip(v, f)))
        for v in (4, 6):
            out.append(("PPPoE IPv%d" % v, tags, SUBSCRIBER, lambda f, v=v: pppoe(v, f)))
        out.append(("L2 line, unknown ethertype", tags, SUBSCRIBER, lambda f: struct.pack("!H", 0x88B5) + bytes([f]) * 40))
        out.append(("L2 line back to subscribers, PPPoE", tags, HANDOFF, lambda f: pppoe(4, f)))
        out.append(("L2TP, a tunnel a flow", tags, CORE, lambda f: l2tp(f, 0, f)))
        out.append(("L2TP, one tunnel", tags, CORE, lambda f: l2tp(0, f, f)))
        out.append(("L2TP to the box, one tunnel", tags, CORE, lambda f: l2tp_to_box(False, f)))
        out.append(("L2TP to the box, one tunnel, with a length", tags, CORE, lambda f: l2tp_to_box(True, f)))
        if len(TAGS[tags]) < 2:
            for labels in (1, 2):
                for v in (4, 6):
                    out.append(("MPLS %d label IPv%d" % (labels, v), tags, CORE, lambda f, n=labels, v=v: mpls(n, v, f)))
            for v in (4, 6):
                out.append(("IP from the core IPv%d" % v, tags, CORE, lambda f, v=v: ethertype(v) + ip(v, f, True)))
    out.append(("One MAC pair, a C-VLAN a flow", "two tags 0x8100", ONE_PAIR, lambda f: pppoe(4, 1)))
    return out


def flow(ifname, dst, count):
    """One subscriber's packets, which a card can only give to one queue."""
    s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW)
    s.bind((ifname, 0))
    ip = struct.pack("!BBHHHBBH4s4s", 0x45, 0, 46, 0, 0, 64, 17, 0, bytes([10, 9, 8, 7]), bytes([192, 0, 2, 9]))
    udp = struct.pack("!HHHH", 4000, 5000, 26, 0)
    frame = bytes.fromhex(dst.replace(":", "")) + bytes.fromhex("02aabbccddee") + b"\x08\x00" + ip + udp + bytes(18)
    for _ in range(count):
        s.send(frame)


def send(ifname, dst):
    s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW)
    s.bind((ifname, 0))
    port = bytes.fromhex(dst.replace(":", ""))
    for i, (_, tags, macs, make) in enumerate(kinds()):
        for f in range(FLOWS):
            stack = TAGS[tags] if macs != ONE_PAIR else [(0x8100, 101), (0x8100, 2 + f)]
            to = port if macs != HANDOFF else bytes([2, 0x5B, 0, 0, 0, f])
            src = bytes([2, 0x5A, i, 0, 0, f if macs == SUBSCRIBER else 1])
            s.send(to + src + b"".join(struct.pack("!HH", t, v) for t, v in stack) + make(f))
            time.sleep(0.0006)


def read(trace, queues, known):
    text = open(trace, errors="replace").read()
    seen = collections.defaultdict(collections.Counter)
    for packet in re.split(r"\nPacket \d+\n", text):
        queue = re.search(r"rx queue (\d+)", packet)
        kind = re.search(r"02:5a:(\w\w):[0-9a-f:]{8} ->", packet, re.I)
        if queue and kind:
            seen[int(kind[1], 16)][int(queue[1])] += 1
    failed = 0
    for i, (name, tags, _, _) in enumerate(kinds()):
        by_queue = [seen[i][q] for q in range(queues)]
        label = "%s, %s" % (name, tags)
        if sum(by_queue) != FLOWS:
            verdict, failed = "LOST %d" % (FLOWS - sum(by_queue)), failed + 1
        elif max(by_queue) < FLOWS:
            verdict = "spread"
        elif any(fnmatch.fnmatch(label, g) for g in known):
            verdict = "ONE QUEUE, as this card is known to"
        else:
            verdict, failed = "ONE QUEUE", failed + 1
        print("%-52s %-34s %s" % (label, by_queue, verdict))
    return failed


def shared(trace, workers, wanted):
    text = open(trace, errors="replace").read()
    given = collections.defaultdict(collections.Counter)
    for packet in re.split(r"\nPacket \d+\n", text):
        kind = re.search(r"02:5a:(\w\w):[0-9a-f:]{8} ->", packet, re.I)
        to = re.search(r"dpdk-spread\n\s+spread hash \S+ to thread (\d+)", packet)
        if kind and to:
            given[int(kind[1], 16)][int(to[1])] += 1
    failed = 0
    for i, (name, tags, _, _) in enumerate(kinds()):
        label = "%s, %s" % (name, tags)
        if not any(fnmatch.fnmatch(label, g) for g in wanted):
            continue
        ok = sum(given[i].values()) == FLOWS and len(given[i]) >= workers
        failed += not ok
        print("%-52s %-34s %s" % (label, [given[i][t] for t in sorted(given[i])], "shared" if ok else "NOT SHARED"))
    return failed


if __name__ == "__main__":
    if sys.argv[1] == "flow":
        flow(sys.argv[2], sys.argv[3], int(sys.argv[4]))
    elif sys.argv[1] == "send":
        send(sys.argv[2], sys.argv[3])
    elif sys.argv[1] == "shared":
        sys.exit(1 if shared(sys.argv[2], int(sys.argv[3]), sys.argv[4:]) else 0)
    else:
        sys.exit(1 if read(sys.argv[2], int(sys.argv[3]), sys.argv[4:]) else 0)
