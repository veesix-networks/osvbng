#!/usr/bin/env python3
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later
"""A subscriber gateway's view of BFD on its access link, for
tests/59-ipoe-bfd (research/ipoe-subscriber-bfd.md, Exit): what a BFD
daemon does not show and cannot send. Frames are read and written on a
packet socket of the gateway's own interface, so what is asserted is
what was on the wire. Standard library only; the answer is one JSON
line.

  bfd-tool.py capture --iface I --seconds T
      every BFD Control packet (UDP 3784, rfc5881 section 4) received
      on the interface, with its Ethernet source, TTL, UDP source port
      and the fields of rfc5880 4.1
  bfd-tool.py send --iface I --gw-mac M --src A --dst G [--ttl N]
          [--state S] [--diag D] [--my N] [--your N] [--sport P]
          [--mult N] [--tx US] [--rx US] [--count C]
      a hand-built BFD Control packet from the gateway to the BNG
  bfd-tool.py probe --iface I --gw-mac M --addr A [--count C] [--seconds T]
      UDP to port 3785 from the gateway's own address to that address
      by way of the BNG (rfc9747 section 2;
      draft-patterson-intarea-ipoe-health 3.4): how many came back, the
      TTL they came back with, and the ICMP redirects seen meanwhile
"""
import argparse
import json
import socket
import struct
import time

ETH_P_IP = 0x0800
BFD_PORT = 3784
PROBE_PORT = 3785
STATES = {0: "AdminDown", 1: "Down", 2: "Init", 3: "Up"}


def mac_text(b):
    return ":".join("%02x" % x for x in b)


def mac_bytes(s):
    return bytes(int(x, 16) for x in s.split(":"))


def checksum(data):
    if len(data) % 2:
        data += b"\0"
    total = sum(struct.unpack("!%dH" % (len(data) // 2), data))
    while total >> 16:
        total = (total & 0xFFFF) + (total >> 16)
    return ~total & 0xFFFF


def open_socket(iface):
    s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW, socket.htons(ETH_P_IP))
    s.bind((iface, ETH_P_IP))
    return s


def own_mac(s):
    return s.getsockname()[4]


def ipv4(frame):
    """(header fields, payload) of an untagged IPv4 frame, or None."""
    if len(frame) < 34 or frame[12:14] != b"\x08\x00":
        return None
    ihl = (frame[14] & 0x0F) * 4
    ip = frame[14:14 + ihl]
    if len(ip) < 20:
        return None
    return {"src_mac": mac_text(frame[6:12]), "ttl": ip[8], "proto": ip[9],
            "src": socket.inet_ntoa(ip[12:16]), "dst": socket.inet_ntoa(ip[16:20])}, frame[14 + ihl:]


def udp_frame(src_mac, dst_mac, src, dst, sport, dport, payload, ttl):
    udp_len = 8 + len(payload)
    pseudo = socket.inet_aton(src) + socket.inet_aton(dst) + struct.pack("!BBH", 0, 17, udp_len)
    udp = struct.pack("!HHHH", sport, dport, udp_len, 0) + payload
    csum = checksum(pseudo + udp) or 0xFFFF
    udp = struct.pack("!HHHH", sport, dport, udp_len, csum) + payload
    ip = struct.pack("!BBHHHBBH4s4s", 0x45, 0xC0, 20 + udp_len, 0, 0x4000, ttl, 17, 0,
                     socket.inet_aton(src), socket.inet_aton(dst))
    ip = ip[:10] + struct.pack("!H", checksum(ip)) + ip[12:]
    return dst_mac + src_mac + b"\x08\x00" + ip + udp


def capture(args):
    s = open_socket(args.iface)
    mine = own_mac(s)
    s.settimeout(0.2)
    end, out = time.time() + args.seconds, []
    while time.time() < end:
        try:
            frame = s.recv(2048)
        except socket.timeout:
            continue
        if frame[6:12] == mine:
            continue
        parsed = ipv4(frame)
        if not parsed or parsed[0]["proto"] != 17 or len(parsed[1]) < 8 + 24:
            continue
        head, udp = parsed
        sport, dport = struct.unpack("!HH", udp[:4])
        if dport != BFD_PORT:
            continue
        b = udp[8:]
        my, your, tx, rx, echo = struct.unpack("!IIIII", b[4:24])
        head.update({"time": time.time(), "sport": sport, "version": b[0] >> 5, "diag": b[0] & 0x1F,
                     "state": STATES[b[1] >> 6], "poll": bool(b[1] & 0x20), "final": bool(b[1] & 0x10),
                     "cpi": bool(b[1] & 0x08), "auth": bool(b[1] & 0x04), "demand": bool(b[1] & 0x02),
                     "mult": b[2], "length": b[3], "my": my, "your": your,
                     "tx": tx, "rx": rx, "echo_rx": echo})
        out.append(head)
    print(json.dumps(out))


def send(args):
    s = open_socket(args.iface)
    state = {v: k for k, v in STATES.items()}[args.state]
    bfd = struct.pack("!BBBBIIIII", (1 << 5) | args.diag, state << 6, args.mult, 24,
                      args.my, args.your, args.tx, args.rx, 0)
    frame = udp_frame(own_mac(s), mac_bytes(args.gw_mac), args.src, args.dst, args.sport, BFD_PORT, bfd, args.ttl)
    for _ in range(args.count):
        s.send(frame)
        time.sleep(0.05)
    print(json.dumps({"sent": args.count}))


def probe(args):
    s = open_socket(args.iface)
    mine = own_mac(s)
    frame = udp_frame(mine, mac_bytes(args.gw_mac), args.addr, args.addr, 49999, PROBE_PORT, b"osvbng-probe" * 2, 255)
    for _ in range(args.count):
        s.send(frame)
        time.sleep(0.05)
    s.settimeout(0.2)
    end, ttls, redirects = time.time() + args.seconds, [], 0
    while time.time() < end:
        try:
            got = s.recv(2048)
        except socket.timeout:
            continue
        if got[6:12] == mine:
            continue
        parsed = ipv4(got)
        if not parsed:
            continue
        head, rest = parsed
        if head["proto"] == 1 and rest[:1] == b"\x05":
            redirects += 1
        if head["proto"] == 17 and head["src"] == args.addr and head["dst"] == args.addr and \
                struct.unpack("!H", rest[2:4])[0] == PROBE_PORT:
            ttls.append(head["ttl"])
    print(json.dumps({"sent": args.count, "returned": len(ttls), "ttls": sorted(set(ttls)), "redirects": redirects}))


def main():
    p = argparse.ArgumentParser()
    sub = p.add_subparsers(dest="command", required=True)
    c = sub.add_parser("capture")
    c.add_argument("--iface", required=True)
    c.add_argument("--seconds", type=float, default=3)
    c.set_defaults(run=capture)
    x = sub.add_parser("send")
    x.add_argument("--iface", required=True)
    x.add_argument("--gw-mac", required=True)
    x.add_argument("--src", required=True)
    x.add_argument("--dst", required=True)
    x.add_argument("--ttl", type=int, default=255)
    x.add_argument("--state", default="Down", choices=sorted(STATES.values()))
    x.add_argument("--diag", type=int, default=0)
    x.add_argument("--my", type=int, default=0x0BADF00D)
    x.add_argument("--your", type=int, default=0)
    x.add_argument("--sport", type=int, default=50000)
    x.add_argument("--mult", type=int, default=3)
    x.add_argument("--tx", type=int, default=1000000)
    x.add_argument("--rx", type=int, default=1000000)
    x.add_argument("--count", type=int, default=1)
    x.set_defaults(run=send)
    r = sub.add_parser("probe")
    r.add_argument("--iface", required=True)
    r.add_argument("--gw-mac", required=True)
    r.add_argument("--addr", required=True)
    r.add_argument("--count", type=int, default=5)
    r.add_argument("--seconds", type=float, default=2)
    r.set_defaults(run=probe)
    args = p.parse_args()
    args.run(args)


if __name__ == "__main__":
    main()
