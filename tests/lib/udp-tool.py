#!/usr/bin/env python3
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""Datagrams from a real Linux stack, for the CGNAT suites that need
what a traffic generator cannot do (tests/40-cgnat-icmp; design/cgnat.md
"The lab"): a UDP datagram from a chosen source port, with DF set or
clear and of any size, so the kernel fragments it or the path answers
Fragmentation Needed; a listener that reports the first datagram's
source, which is how a hairpinned flow proves it carries the sender's
outside endpoint and how EIF and ADF prove what they admit; an echo
server for the fragmented round trip; and a raw GRE packet for the
portless refusal. Standard library only; the answer is one JSON line.

  udp-tool.py send --dst A --dport P [--sport S] [--bind B] [--size N] [--df] [--count C] [--wait-reply T]
  udp-tool.py listen --port P [--timeout T] [--echo]
  udp-tool.py echo --port P --seconds T
  udp-tool.py gre --dst A [--count C]
"""

import argparse
import json
import socket
import struct
import sys
import time

IP_MTU_DISCOVER = 10
IP_PMTUDISC_DONT = 0
IP_PMTUDISC_DO = 2


def send(args):
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.setsockopt(socket.IPPROTO_IP, IP_MTU_DISCOVER,
                 IP_PMTUDISC_DO if args.df else IP_PMTUDISC_DONT)
    if args.sport or args.bind:
        s.bind((args.bind, args.sport))
    payload = bytes(args.size)
    sent, error = 0, None
    for _ in range(args.count):
        try:
            s.sendto(payload, (args.dst, args.dport))
            sent += 1
        except OSError as e:
            # EMSGSIZE from a cached path MTU after a Fragmentation
            # Needed arrived: the error the suite is after.
            error = e.strerror
        time.sleep(0.1)
    out = {"sent": sent, "error": error, "sport": s.getsockname()[1]}
    if args.wait_reply:
        s.settimeout(args.wait_reply)
        try:
            data, peer = s.recvfrom(65535)
            out.update({"reply_from": peer[0], "reply_port": peer[1], "reply_len": len(data)})
        except socket.timeout:
            out["reply_from"] = None
    print(json.dumps(out))


def listen(args):
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.bind(("", args.port))
    s.settimeout(args.timeout)
    try:
        data, peer = s.recvfrom(65535)
    except socket.timeout:
        print(json.dumps({"from": None, "port": None, "len": 0}))
        return
    if args.echo:
        s.sendto(data, peer)
    print(json.dumps({"from": peer[0], "port": peer[1], "len": len(data)}))


def echo(args):
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.bind(("", args.port))
    s.settimeout(0.5)
    deadline = time.monotonic() + args.seconds
    n = 0
    while time.monotonic() < deadline:
        try:
            data, peer = s.recvfrom(65535)
        except socket.timeout:
            continue
        s.sendto(data, peer)
        n += 1
    print(json.dumps({"echoed": n}))


def gre(args):
    # A GRE header (rfc2784 2.1: flags and version 0, protocol type
    # IPv4) over raw IP, the kernel writing the IP header.
    s = socket.socket(socket.AF_INET, socket.SOCK_RAW, 47)
    pkt = struct.pack("!HH", 0, 0x0800) + bytes(64)
    for _ in range(args.count):
        s.sendto(pkt, (args.dst, 0))
        time.sleep(0.2)
    print(json.dumps({"sent": args.count}))


def main():
    p = argparse.ArgumentParser()
    sub = p.add_subparsers(dest="mode", required=True)
    a = sub.add_parser("send")
    a.add_argument("--dst", required=True)
    a.add_argument("--dport", type=int, required=True)
    a.add_argument("--sport", type=int, default=0)
    a.add_argument("--bind", default="", help="the source address, for a host with several")
    a.add_argument("--size", type=int, default=32)
    a.add_argument("--df", action="store_true")
    a.add_argument("--count", type=int, default=1)
    a.add_argument("--wait-reply", type=float, default=0)
    a.set_defaults(fn=send)
    a = sub.add_parser("listen")
    a.add_argument("--port", type=int, required=True)
    a.add_argument("--timeout", type=float, default=10)
    a.add_argument("--echo", action="store_true")
    a.set_defaults(fn=listen)
    a = sub.add_parser("echo")
    a.add_argument("--port", type=int, required=True)
    a.add_argument("--seconds", type=float, default=30)
    a.set_defaults(fn=echo)
    a = sub.add_parser("gre")
    a.add_argument("--dst", required=True)
    a.add_argument("--count", type=int, default=3)
    a.set_defaults(fn=gre)
    args = p.parse_args()
    args.fn(args)
    return 0


if __name__ == "__main__":
    sys.exit(main())
