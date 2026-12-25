# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""One trial from TRex on the other machine (tests/hw/rates.py): frames of
one kind out of its port 0 at a rate, each of a random subscriber of the
3,840 the box has. Prints what was sent.

    send.py '{"kind": ..., "mac": ..., "frame": ..., "mpps": ..., "seconds": ...}'

"sessions" is CGNAT with many: every one of 61,440 subscribers, on that many
ports each, "every" one of them once from one core, or at random. Going down,
"slots" are the places in a block of 256 ports that are in use.

With "numbered" and "burst" it sends numbered frames of some 240
subscribers in turn from one core, for the box to be asked whether each
one's left it in order. With "packets" it sends those sizes of IP packet
one after the other and not a size of frame, each octet of the padding saying where it is. With "fragments" each packet comes in
two, "in order", "reversed", or as its first half alone: the subscriber's own
packet, and for a tunnel the tunnel's, whose second half says nothing of the
call it is.
"""

import json
import struct
import sys
import time

sys.path.insert(0, "/opt/trex/automation/trex_control_plane/interactive")
from trex.stl.api import *  # noqa: E402,F403

ask = json.loads(sys.argv[1])
kind, mac = ask["kind"], ask["mac"]
CORE = "02:cc:00:00:00:01"
SIX = kind.replace("-down", "").endswith("6")
# From an IP header: the length it says and what that counts from, UDP's
# length, and the first octet past both.
LENGTH, COUNTS, UDP_LENGTH, PAST = (4, 40, 44, 48) if SIX else (2, 0, 24, 28)
# A subscriber of each top octet, for frames sent in turn. A list: TRex's own
# steps leave the range when they come round.
SOME = [o << 8 | o & 15 for o in range(16, 256)]


NETS = {"ipoe": 2, "ipoe-qinq": 3, "ipoe-qinq-88a8": 4, "pppoe": 5, "l2tp": 6}


def ip(net, dst="100.64.0.1"):
    return IP(src="10.%d.0.0" % net, dst=dst) / UDP(sport=1025, dport=443, chksum=0)


def ip6(net, down=False):
    """A subscriber's by the /64 their number is in, to a host of the core's
    or from it."""
    who, core = "2001:db8:%d:0::1" % net, "2001:db8:f::1"
    return IPv6(src=core if down else who, dst=who if down else core) / UDP(sport=1025, dport=443, chksum=0)


def build():
    """The frame, where the subscriber's number goes, and its IP header's
    place, None for a frame without one."""
    who = Ether(src="02:aa:00:00:00:00", dst=mac)
    if kind.endswith("-down"):
        # from the core to a subscriber, by the address its kind has
        if SIX:
            return Ether(src=CORE, dst=mac) / ip6(NETS[kind[:-6]], True), [44], 14
        return Ether(src=CORE, dst=mac) / IP(src="100.64.0.1", dst="198.18.0.0" if ask.get("to") else "10.%d.0.0" % NETS[kind[:-5]]) / UDP(sport=443, dport=1025, chksum=0), [32], 14
    if kind == "ip":
        return Ether(src=CORE, dst=mac) / ip(1), [28], 14
    if kind == "ipoe6":
        return who / Dot1Q(vlan=102) / ip6(2), [10, 32], 18
    if kind == "pppoe6":
        return who / Dot1Q(vlan=100, type=0x8864) / Raw(struct.pack("!BBHHH", 0x11, 0, 0, 0, 0x57)) / ip6(5), [10, 20, 40], 26
    if kind == "l2tp6":
        return (Ether(src=CORE, dst=mac) / IP(src="192.0.2.1", dst="198.51.100.1") / UDP(sport=1701, dport=1701, chksum=0) /
                Raw(struct.pack("!HHHHH", 0x0002, 564, 0, 0xFF03, 0x57)) / ip6(6)), [46, 66], 52
    if kind == "ipoe":
        return who / Dot1Q(vlan=102) / ip(2), [10, 32], 18
    if kind == "ipoe-qinq":
        return who / Dot1Q(vlan=201) / Dot1Q(vlan=5) / ip(3), [10, 36], 22
    if kind == "ipoe-qinq-88a8":
        # what the box was told its ports have there (ADR 0133)
        who.type = int(ask.get("s_tag", "0x88a8"), 16)
        return who / Dot1Q(vlan=101) / Dot1Q(vlan=5) / ip(4), [10, 36], 22
    if kind == "pppoe":
        inner = bytes(ip(5) / Raw(b"\0" * 8))
        return who / Dot1Q(vlan=100, type=0x8864) / Raw(struct.pack("!BBHHH", 0x11, 0, 0, len(inner) + 2, 0x21)) / ip(5), [10, 20, 40], 26
    if kind == "l2tp":
        return (Ether(src=CORE, dst=mac) / IP(src="192.0.2.1", dst="198.51.100.1") / UDP(sport=1701, dport=1701, chksum=0) /
                Raw(struct.pack("!HHHHH", 0x0002, 564, 0, 0xFF03, 0x21)) / ip(6)), [46, 66], 52
    if kind == "mpls":
        return Ether(src=CORE, dst=mac, type=0x8847) / Raw(struct.pack("!I", 80 << 12 | 0x100 | 64)) / IP(src="192.0.2.9", dst="100.65.0.0") / UDP(sport=1025, dport=443, chksum=0), [36], 18
    if kind == "line":
        return who / Dot1Q(vlan=300, type=0x88B5) / Raw(b"m" * 28), [10], None
    sys.exit("no kind %s" % kind)


PARTS = 16 if ask.get("to") else 1
MANY = 0xF000


def many():
    """A stream of CGNAT's many sessions, one frame of each or at random."""
    frame, places, l3 = build()
    raw = frame / Raw(b"n" * max(0, ask["frame"] - 4 - len(frame)))
    op = "inc" if ask.get("every") else "random"
    if ask.get("slots"):
        # 198.18.0.h, a block's 256 ports from b * 256 up, and one in use there
        raw[IP].dst = "198.18.0.0"
        vm = [STLVmFlowVar(name="h", min_value=0, max_value=MANY // 252 - 1, size=1, op=op), STLVmWrFlowVar(fv_name="h", pkt_offset=33),
              STLVmFlowVar(name="b", min_value=4, max_value=255, size=1, op=op), STLVmWrFlowVar(fv_name="b", pkt_offset=36),
              STLVmFlowVar(name="s", value_list=ask["slots"], size=1, op=op), STLVmWrFlowVar(fv_name="s", pkt_offset=37), STLVmFixIpv4(offset=14)]
    else:
        vm = [STLVmFlowVar(name="x", min_value=0x1000, max_value=0xFFFF, size=2, op=op)]
        vm += [STLVmWrFlowVar(fv_name="x", pkt_offset=o) for o in places]
        vm += [STLVmFlowVar(name="p", min_value=1025, max_value=1024 + ask["sessions"], size=2, op=op), STLVmWrFlowVar(fv_name="p", pkt_offset=l3 + 20), STLVmFixIpv4(offset=l3)]
    rate = ask["mpps"] * 1e6
    mode = STLTXSingleBurst(pps=rate, total_pkts=MANY * ask["sessions"]) if ask.get("every") else STLTXCont(pps=rate)
    return STLStream(packet=STLPktBuilder(pkt=raw, vm=STLScVmRaw(vm)), mode=mode), len(raw) + 4


def stream(packet=None, part=0):
    """One size of the kind, as a TRex stream."""
    frame, places, l3 = build()
    if packet:
        # what comes before the subscriber's IP header, and a line's own frame
        pad = packet - (len(frame) - l3 if l3 is not None else len(frame) - 18)
    else:
        pad = ask["frame"] - 4 - len(frame)
    filler = bytes((n * 7 + (n >> 8)) & 255 for n in range(max(pad, 0)))
    if kind in ("pppoe", "pppoe6"):
        # the PPPoE length covers what follows it (rfc2516 4)
        raw = bytearray(bytes(frame) + filler)
        raw[22:24] = struct.pack("!H", len(raw) - 24)
        raw = Ether(bytes(raw))
    else:
        raw = frame / Raw(filler)
    if l3 is not None and pad > 0:
        # and the innermost IP header its own
        b = bytearray(bytes(raw))
        b[l3 + LENGTH:l3 + LENGTH + 2] = struct.pack("!H", len(b) - l3 - COUNTS)
        b[l3 + UDP_LENGTH:l3 + UDP_LENGTH + 2] = struct.pack("!H", len(b) - l3 - PAST + 8)
        if kind in ("l2tp", "l2tp6"):
            b[16:18], b[38:40] = struct.pack("!H", len(b) - 14), struct.pack("!H", len(b) - 34)
        raw = Ether(bytes(b))
    # 0x1000 to 0xffff with four bits taken out: 240 times 16 numbers, the top
    # four bits never 0, as osvbng gives its L2TP sessions (ADR 0131).
    flows = ask.get("numbered")
    # "every" goes through them in turn, for each to be met with each port.
    x = STLVmFlowVar(name="x", min_value=0x1000, max_value=0xFFFF, size=2, op="inc" if ask.get("every") else "random")
    if flows:
        x = STLVmFlowVar(name="x", value_list=SOME, size=2, op="inc")
    if ask.get("to"):
        # CGNAT's outside address and port of a flow, 198.18.0.x and the port
        # in one number, a sixteenth of them in this stream
        z = STLVmFlowVar(name="z", value_list=ask["to"][part::PARTS], size=4, op="inc")
        vm = [z, STLVmWrMaskFlowVar(fv_name="z", pkt_offset=32, pkt_cast_size=2, mask=0xFFFF, shift=-16),
              STLVmWrMaskFlowVar(fv_name="z", pkt_offset=36, pkt_cast_size=2, mask=0xFFFF), STLVmFixIpv4(offset=14)]
        rate = ask["mpps"] * 1e6 / PARTS
        return STLStream(packet=STLPktBuilder(pkt=raw, vm=STLScVmRaw(vm)), mode=STLTXCont(pps=rate)), len(raw) + 4
    vm = [x] + [STLVmWrMaskFlowVar(fv_name="x", pkt_offset=o, pkt_cast_size=2, mask=0xFF0F) for o in places]
    if flows:
        vm += [STLVmFlowVar(name="n", min_value=1, max_value=0x7FFFFFFF, size=4, op="inc"), STLVmWrFlowVar(fv_name="n", pkt_offset=(l3 or 0) + (PAST if l3 is not None else 28))]
    if ask.get("ports"):
        vm += [STLVmFlowVar(name="p", min_value=1025, max_value=1024 + ask["ports"], size=2, op="inc" if ask.get("every") else "random"), STLVmWrFlowVar(fv_name="p", pkt_offset=l3 + 20)]
    if l3 is not None and not SIX:
        vm.append(STLVmFixIpv4(offset=l3))
    if kind in ("l2tp", "l2tp6"):
        vm.append(STLVmFixIpv4(offset=14))
    mode = STLTXSingleBurst(pps=ask["mpps"] * 1e6, total_pkts=ask["burst"]) if flows else STLTXCont(pps=ask["mpps"] * 1e6)
    return STLStream(packet=STLPktBuilder(pkt=raw, vm=STLScVmRaw(vm)), mode=mode), len(raw) + 4


def halves(how, packet=2000, cut=1480):
    """A packet of the kind in two, a stream each, sent turn about."""
    frame, places, l3 = build()
    b = bytearray(bytes(frame) + bytes((n * 7 + (n >> 8)) & 255 for n in range(packet - (len(frame) - l3))))
    if SIX:
        return apart(how, b, places, l3, packet, cut)
    outer = 14 if kind == "l2tp" else l3
    b[l3 + 2:l3 + 4] = struct.pack("!H", packet)
    b[l3 + 24:l3 + 26] = struct.pack("!H", packet - 20)
    if kind == "l2tp":
        b[38:40] = struct.pack("!H", len(b) - 34)
        # the packet inside is whole, and its sums with it
        b[l3 + 10:l3 + 12] = b"\0\0"
    out = []
    for first in (True, False):
        body = b[outer + 20:outer + 20 + cut] if first else b[outer + 20 + cut:]
        head = b[:outer + 20]
        head[outer + 2:outer + 4] = struct.pack("!H", 20 + len(body))
        head[outer + 6:outer + 8] = struct.pack("!H", 0x2000 if first else cut // 8)
        if kind == "pppoe":
            head[22:24] = struct.pack("!H", 2 + 20 + len(body))
        vm = [STLVmFlowVar(name="x", value_list=SOME, size=2, op="inc"),
              STLVmFlowVar(name="n", min_value=1, max_value=0xFFFF, size=2, op="inc"), STLVmWrFlowVar(fv_name="n", pkt_offset=outer + 4)]
        vm += [STLVmWrMaskFlowVar(fv_name="x", pkt_offset=o, pkt_cast_size=2, mask=0xFF0F) for o in places if first or o < outer + 20]
        if first and kind == "l2tp":
            vm.append(STLVmFixIpv4(offset=l3))
        vm.append(STLVmFixIpv4(offset=outer))
        out.append((Ether(bytes(head + body)), vm, first))
    return in_turn(how, out)


def apart(how, b, places, l3, packet, cut):
    """The same of a subscriber's IPv6 packet: its sender alone may cut one,
    and says so in a header between IPv6's and UDP's (rfc8200 4.5)."""
    b[l3 + 44:l3 + 46] = struct.pack("!H", packet - 40)
    out = []
    for first in (True, False):
        body = b[l3 + 40:l3 + 40 + cut] if first else b[l3 + 40 + cut:]
        head = b[:l3 + 40] + struct.pack("!BBHI", 17, 0, 1 if first else cut, 0)
        head[l3 + 4:l3 + 6], head[l3 + 6] = struct.pack("!H", 8 + len(body)), 44
        if kind == "pppoe6":
            head[22:24] = struct.pack("!H", 2 + 48 + len(body))
        vm = [STLVmFlowVar(name="x", value_list=SOME, size=2, op="inc"),
              STLVmFlowVar(name="n", min_value=1, max_value=0xFFFF, size=2, op="inc"), STLVmWrFlowVar(fv_name="n", pkt_offset=l3 + 46)]
        vm += [STLVmWrMaskFlowVar(fv_name="x", pkt_offset=o, pkt_cast_size=2, mask=0xFF0F) for o in places if o < l3 + 40]
        out.append((Ether(bytes(head + body)), vm, first))
    return in_turn(how, out)


def in_turn(how, out):
    if how == "first only":
        out = out[:1]
    elif how == "reversed":
        out.reverse()
    gap = 1e6 / (ask["mpps"] * 1e6)
    if ask.get("seconds"):
        return [STLStream(packet=STLPktBuilder(pkt=p, vm=STLScVmRaw(vm)), isg=10 + i * gap, mode=STLTXCont(pps=ask["mpps"] * 1e6 / 2)) for i, (p, vm, _) in enumerate(out)]
    return [STLStream(packet=STLPktBuilder(pkt=p, vm=STLScVmRaw(vm)), isg=10 + i * gap / 2,
                      mode=STLTXSingleBurst(pps=ask["mpps"] * 1e6, total_pkts=ask["burst"])) for i, (p, vm, _) in enumerate(out)]


c = STLClient()
c.connect()
try:
    if ask.get("fragments"):
        c.reset(ports=[0])
        c.add_streams(halves(ask["fragments"]), ports=[0])
        c.clear_stats()
        c.start(ports=[0], duration=ask.get("seconds", -1), force=True, **({} if ask.get("seconds") else {"core_mask": [1]}))
        c.wait_on_traffic(ports=[0])
        time.sleep(0.5)
        print(json.dumps({"sent": c.get_stats()[0]["opackets"], "packet": 2000}))
        sys.exit()
    for packet in ask.get("packets") or [None]:
        c.reset(ports=[0])
        for part in range(PARTS):
            one, size = many() if ask.get("sessions") else stream(packet, part)
            c.add_streams(one, ports=[0])
        c.clear_stats()
        once = ask.get("numbered") or ask.get("sessions") and ask.get("every")
        c.start(ports=[0], duration=-1 if once else ask["seconds"], force=True, **({"core_mask": [1]} if once else {}))
        c.wait_on_traffic(ports=[0])
        time.sleep(0.1 if packet else 0.5)
        print(json.dumps({"sent": c.get_stats()[0]["opackets"], "frame": size, "packet": packet}))
finally:
    c.disconnect()
