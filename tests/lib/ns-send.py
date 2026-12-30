#!/usr/bin/env python3
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""Send one Neighbor Solicitation out of a PPP interface and report the
Neighbor Advertisement that answers it (tests/46-l2tp-lns, osvbng #1044).

    ns-send.py --iface ppp0 --target fe80::5eff:fe00:101 [--multicast]

pppd's kernel sends none on a PPP interface, which has no link-layer
address to resolve, so the suite cannot wait for one. Other hosts probe
their router's reachability over PPP all the same (rfc4861 7.3), and
the router answers as it would on any link.

The solicitation is rfc4861 4.3's: type 135, code 0, the target, no
Source Link-Layer Address option (4.6.1: a link with no link-layer
address), hop limit 255, from the interface's link-local to the target
or, with --multicast, to its solicited-node group (rfc4291 2.7.1). The
socket is a raw ICMPv6 one, so the kernel fills the checksum.

The report is {"sent_to": ..., "na": {...} or null}: the answer's
source, its R, S and O flags and its length in octets, which is 24
when it carries no option.
"""

import argparse
import ipaddress
import json
import socket
import struct
import sys
import time


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--iface", required=True)
    p.add_argument("--target", required=True)
    p.add_argument("--multicast", action="store_true", help="to the target's solicited-node group")
    p.add_argument("--timeout", type=float, default=2.0)
    a = p.parse_args()

    target = ipaddress.ip_address(a.target).packed
    dst = a.target
    if a.multicast:
        dst = str(ipaddress.ip_address(bytes.fromhex("ff0200000000000000000001ff") + target[13:]))
    s = socket.socket(socket.AF_INET6, socket.SOCK_RAW, socket.IPPROTO_ICMPV6)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_BINDTODEVICE, a.iface.encode())
    s.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_UNICAST_HOPS, 255)
    s.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_MULTICAST_HOPS, 255)
    s.sendto(struct.pack("!BBHI", 135, 0, 0, 0) + target, (dst, 0, 0, socket.if_nametoindex(a.iface)))
    s.settimeout(0.2)
    end = time.monotonic() + a.timeout
    na = None
    while time.monotonic() < end:
        try:
            data, src = s.recvfrom(2048)
        except socket.timeout:
            continue
        if len(data) >= 24 and data[0] == 136 and data[8:24] == target:
            flags = data[4]
            na = {"src": src[0].split("%")[0], "router": bool(flags & 0x80), "solicited": bool(flags & 0x40),
                  "override": bool(flags & 0x20), "length": len(data)}
            break
    json.dump({"sent_to": dst, "na": na}, sys.stdout)
    print()


if __name__ == "__main__":
    main()
