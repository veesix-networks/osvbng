# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""One access line from the subscriber's side (tests/81-any-inner-vlan).

    line-probe.py ping --iface line40 --mac M --gateway-mac G --src A --dst B
                       [--count N] [--pps P] [--size S]
    line-probe.py ras --iface eth1 --seconds S

ping sends ICMP echoes as a host at --src with --mac, on the VLAN device
of one line, and counts the replies that come back on that same device
to that MAC. ras listens on the trunk and lists the Router
Advertisements by the inner tag they came on. Both print one JSON
object.
"""

import argparse
import json
import select
import socket
import struct
import time

ETH_P_ALL = 0x0003
SOL_PACKET = 263
PACKET_AUXDATA = 8


def mac(text):
    return bytes.fromhex(text.replace(":", ""))


def checksum(data):
    if len(data) % 2:
        data += b"\0"
    total = sum(struct.unpack("!%dH" % (len(data) // 2), data))
    while total >> 16:
        total = (total & 0xFFFF) + (total >> 16)
    return ~total & 0xFFFF


def echo(args, ident, seq):
    icmp = struct.pack("!BBHHH", 8, 0, 0, ident, seq) + b"l" * args.size
    icmp = icmp[:2] + struct.pack("!H", checksum(icmp)) + icmp[4:]
    ip = struct.pack("!BBHHHBBH4s4s", 0x45, 0, 20 + len(icmp), seq, 0, 64, 1, 0,
                     socket.inet_aton(args.src), socket.inet_aton(args.dst))
    ip = ip[:10] + struct.pack("!H", checksum(ip)) + ip[12:]
    return mac(args.gateway_mac) + mac(args.mac) + b"\x08\x00" + ip + icmp


def ping(args):
    s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW, socket.htons(ETH_P_ALL))
    s.bind((args.iface, 0))
    ident = int(time.time()) & 0xFFFF
    got = set()

    def drain(until):
        while True:
            left = until - time.time()
            if not select.select([s], [], [], max(left, 0))[0]:
                return
            frame, addr = s.recvfrom(4096)
            if addr[2] == socket.PACKET_OUTGOING or frame[:6] != mac(args.mac) or frame[12:14] != b"\x08\x00":
                continue
            body = frame[14 + (frame[14] & 15) * 4:]
            if frame[23] == 1 and body[0] == 0 and struct.unpack("!H", body[4:6])[0] == ident:
                got.add(struct.unpack("!H", body[6:8])[0])

    start = time.time()
    for seq in range(args.count):
        s.send(echo(args, ident, seq))
        drain(start + (seq + 1) / args.pps)
    drain(time.time() + 1)
    print(json.dumps({"sent": args.count, "replies": len(got)}))


def ras(args):
    s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW, socket.htons(ETH_P_ALL))
    s.setsockopt(SOL_PACKET, PACKET_AUXDATA, 1)
    s.bind((args.iface, 0))
    lines = {}
    end = time.time() + args.seconds
    while time.time() < end:
        if not select.select([s], [], [], max(end - time.time(), 0))[0]:
            break
        frame, aux, _, addr = s.recvmsg(4096, 256)
        if addr[2] == socket.PACKET_OUTGOING:
            continue
        # The kernel takes the outer tag off into the auxiliary data and
        # leaves the inner one in the frame.
        tags = []
        for level, kind, data in aux:
            if level == SOL_PACKET and kind == PACKET_AUXDATA:
                status, _, _, _, _, tci, _ = struct.unpack("=IIIHHHH", data[:20])
                if status & 0x10:
                    tags.append(tci & 0xFFF)
        at = 12
        while frame[at:at + 2] in (b"\x81\x00", b"\x88\xa8"):
            tags.append(struct.unpack("!H", frame[at + 2:at + 4])[0] & 0xFFF)
            at += 4
        ip = frame[at + 2:]
        if frame[at:at + 2] != b"\x86\xdd" or ip[6] != 58 or ip[40] != 134:
            continue
        lines.setdefault(".".join(map(str, tags)), []).append({
            "time": time.time(), "dst_mac": frame[:6].hex(":"), "src_mac": frame[6:12].hex(":"),
            "dst": socket.inet_ntop(socket.AF_INET6, ip[24:40]),
            "router_lifetime": struct.unpack("!H", ip[46:48])[0]})
    print(json.dumps(lines))


def main():
    p = argparse.ArgumentParser()
    sub = p.add_subparsers(dest="command", required=True)
    c = sub.add_parser("ping")
    for name in ("iface", "mac", "gateway-mac", "src", "dst"):
        c.add_argument("--" + name, required=True)
    c.add_argument("--count", type=int, default=20)
    c.add_argument("--pps", type=float, default=20)
    c.add_argument("--size", type=int, default=56)
    c = sub.add_parser("ras")
    c.add_argument("--iface", required=True)
    c.add_argument("--seconds", type=float, required=True)
    args = p.parse_args()
    {"ping": ping, "ras": ras}[args.command](args)


if __name__ == "__main__":
    main()
