#!/usr/bin/env python3
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""Send Router Solicitations out of a PPP interface and report the
Router Advertisements that come back (tests/46-l2tp-lns, vbng #593).

    rs-send.py --iface ppp0 [--unspecified] [--count C] [--rate PPS]
               [--after-ra SECONDS] [--ra-wait SECONDS] [--listen SECONDS]

pppd's kernel solicits once, when the interface comes up, and the
suite cannot choose that moment. The member also advertises by itself
every `ra-interval`, so an advertisement after a solicitation proves
nothing unless the solicitation was sent at a moment no unsolicited
one was due. This sends the solicitation at a chosen moment and times
what follows.

The solicitation is rfc4861 4.1's: type 133, code 0, no option (a PPP
link has no link-layer address, 4.6.1), hop limit 255, to all-routers
(ff02::2). Its source is the interface's link-local, or with
--unspecified the unspecified address (6.1.1 allows it with no
link-layer option). With --count and --rate it is sent that many times
at that rate.

With --after-ra the first solicitation waits: an advertisement must
arrive first (within --ra-wait), and the solicitation leaves that many
seconds after the last advertisement seen, so the time since the
router's last multicast advertisement is known (MIN_DELAY_BETWEEN_RAS,
rfc4861 6.2.6) and the next unsolicited one is not yet due.

It then listens until --listen seconds after the first solicitation
and prints one JSON line: what it sent and when, the advertisement it
waited for ("before") and every advertisement since the first
solicitation ("ras"), each with its arrival time relative to that
solicitation ("after"), source, destination, hop limit, the M and O
flags, the router lifetime and its options (the MTU, the RDNSS and
DNSSL, each Prefix Information option with its L and A flags and
lifetimes, and whether a Source Link-Layer Address option is there).

The receiving socket is a raw ICMPv6 one bound to the interface: on a
PPP interface the kernel hands it the ICMPv6 message with no link
header, and the destination and the hop limit come as ancillary data
(rfc3542 6.1, 6.3). The kernel fills the checksum of what that socket
sends (rfc3542 3.1) and picks no unspecified source, so the
--unspecified solicitation is a whole IPv6 packet, checksum computed
here (rfc4443 2.3), written to the interface through a packet socket.

Standard library only (the lab images carry python3 and no scapy).
"""

import argparse
import json
import select
import socket
import struct
import time

ALL_ROUTERS = "ff02::2"
ETH_P_IPV6 = 0x86DD
ICMP6_RS = 133
ICMP6_RA = 134
# rfc4861 4.1: type, code, checksum (the kernel's or ours), reserved.
RS = struct.pack("!BBHI", ICMP6_RS, 0, 0, 0)


def ip6(s):
    return socket.inet_pton(socket.AF_INET6, s)


def ip6_text(b):
    return socket.inet_ntop(socket.AF_INET6, b)


def link_local_of(iface):
    # /proc/net/if_inet6: address, ifindex, prefix length, scope (0x20
    # is link), flags, name. The link-local of a pppd interface is
    # fe80:: plus the interface identifier IPv6CP agreed (rfc5072 5).
    with open("/proc/net/if_inet6") as f:
        for line in f:
            addr, _, _, scope, _, name = line.split()
            if name == iface and int(scope, 16) == 0x20:
                return ip6_text(bytes.fromhex(addr))
    return None


def checksum(data):
    if len(data) % 2:
        data += b"\x00"
    total = sum(struct.unpack("!%dH" % (len(data) // 2), data))
    while total >> 16:
        total = (total & 0xFFFF) + (total >> 16)
    return (~total) & 0xFFFF


def unspecified_packet():
    # rfc8200 3 and 8.1: the header and the pseudo-header the ICMPv6
    # checksum covers (the addresses, the upper-layer length, the next
    # header 58).
    src, dst = ip6("::"), ip6(ALL_ROUTERS)
    pseudo = src + dst + struct.pack("!IBBBB", len(RS), 0, 0, 0, 58)
    icmp = RS[:2] + struct.pack("!H", checksum(pseudo + RS)) + RS[4:]
    return struct.pack("!IHBB", 6 << 28, len(icmp), 58, 255) + src + dst + icmp


def parse_ra(icmp):
    # rfc4861 4.2: cur hop limit, M (0x80) and O (0x40), the router
    # lifetime, reachable time, retrans timer, then the options (4.6;
    # rfc8106 5.1 and 5.2 for RDNSS and DNSSL).
    cur_hop, flags, lifetime, _, _ = struct.unpack("!BBHII", icmp[4:16])
    out = {"cur_hop_limit": cur_hop, "managed": bool(flags & 0x80), "other": bool(flags & 0x40),
           "router_lifetime": lifetime, "source_link_layer": False, "prefixes": []}
    data = icmp[16:]
    i = 0
    while i + 8 <= len(data):
        kind, n = data[i], data[i + 1]
        if n == 0:
            out["malformed"] = True
            break
        body = data[i + 2:i + n * 8]
        if kind == 1:
            out["source_link_layer"] = True
        elif kind == 5:
            out["mtu"] = struct.unpack("!I", body[2:6])[0]
        elif kind == 3:
            out["prefixes"].append({
                "prefix": ip6_text(body[14:30]), "prefix_len": body[0],
                "on_link": bool(body[1] & 0x80), "autonomous": bool(body[1] & 0x40),
                "valid": struct.unpack("!I", body[2:6])[0], "preferred": struct.unpack("!I", body[6:10])[0]})
        elif kind == 25:
            out["rdnss_lifetime"] = struct.unpack("!I", body[2:6])[0]
            out["rdnss"] = [ip6_text(body[6 + k:22 + k]) for k in range(0, len(body) - 6, 16)]
        elif kind == 31:
            out["dnssl_lifetime"] = struct.unpack("!I", body[2:6])[0]
            names, labels, j = [], [], 6
            while j < len(body):
                ln = body[j]
                if ln == 0:
                    if labels:
                        names.append(".".join(labels))
                        labels = []
                    j += 1
                    continue
                labels.append(body[j + 1:j + 1 + ln].decode(errors="replace"))
                j += 1 + ln
            out["dnssl"] = names
        i += n * 8
    return out


def receive(sock, until):
    """One advertisement, or None once `until` (monotonic) has passed."""
    while True:
        left = until - time.monotonic()
        if left <= 0:
            return None
        ready, _, _ = select.select([sock], [], [], left)
        if not ready:
            return None
        data, ancillary, _, addr = sock.recvmsg(4096, 256)
        at = time.monotonic()
        if len(data) < 16 or data[0] != ICMP6_RA:
            continue
        ra = parse_ra(data)
        ra["at"] = at
        ra["src"] = addr[0].split("%")[0]
        for level, kind, value in ancillary:
            if level != socket.IPPROTO_IPV6:
                continue
            if kind == socket.IPV6_PKTINFO:
                ra["dst"] = ip6_text(value[:16])
            elif kind == socket.IPV6_HOPLIMIT:
                ra["hop_limit"] = struct.unpack("@i", value[:4])[0]
        return ra


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--iface", required=True)
    p.add_argument("--unspecified", action="store_true", help="source :: (rfc4861 6.1.1)")
    p.add_argument("--count", type=int, default=1)
    p.add_argument("--rate", type=float, default=0, help="solicitations a second; 0 is as fast as the loop goes")
    p.add_argument("--after-ra", type=float, help="send this long after the last advertisement seen")
    p.add_argument("--ra-wait", type=float, default=10.0, help="how long to wait for that advertisement")
    p.add_argument("--listen", type=float, default=3.0, help="seconds after the first solicitation")
    args = p.parse_args()

    report = {"iface": args.iface, "src": None, "dst": ALL_ROUTERS, "sent": 0, "sent_at": None,
              "ended_at": None, "quiet_for": None, "before": None, "ras": [], "error": None}
    link_local = link_local_of(args.iface)
    if link_local is None:
        report["error"] = "%s holds no link-local address" % args.iface
        print(json.dumps(report))
        return
    ifindex = socket.if_nametoindex(args.iface)

    sock = socket.socket(socket.AF_INET6, socket.SOCK_RAW, socket.IPPROTO_ICMPV6)
    sock.setsockopt(socket.SOL_SOCKET, socket.SO_BINDTODEVICE, args.iface.encode() + b"\x00")
    # rfc4861 4.1: "The IP Hop Limit field has a value of 255".
    sock.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_MULTICAST_HOPS, 255)
    sock.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_UNICAST_HOPS, 255)
    sock.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_MULTICAST_IF, ifindex)
    sock.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_MULTICAST_LOOP, 0)
    sock.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_RECVPKTINFO, 1)
    sock.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_RECVHOPLIMIT, 1)
    sock.bind((link_local, 0, 0, ifindex))

    if args.unspecified:
        raw = socket.socket(socket.AF_PACKET, socket.SOCK_DGRAM, socket.htons(ETH_P_IPV6))
        packet = unspecified_packet()
        report["src"] = "::"

        def send():
            raw.sendto(packet, (args.iface, ETH_P_IPV6))
    else:
        report["src"] = link_local

        def send():
            sock.sendto(RS, (ALL_ROUTERS, 0, 0, ifindex))

    if args.after_ra is not None:
        # Wait for an advertisement, then for the quiet time after the
        # last one: one that arrives during the wait starts it again.
        give_up = time.monotonic() + args.ra_wait + 3 * args.after_ra
        last = receive(sock, time.monotonic() + args.ra_wait)
        while last is not None:
            later = receive(sock, min(last["at"] + args.after_ra, give_up))
            if later is None:
                break
            last = later
        if last is None or time.monotonic() >= give_up:
            report["error"] = "no advertisement to time the solicitation from, or they never paused"
            print(json.dumps(report))
            return
        report["before"] = last

    gap = 1.0 / args.rate if args.rate > 0 else 0.0
    start = time.monotonic()
    wall = time.time()
    seen = []
    for i in range(args.count):
        due = start + i * gap
        # What arrives while the flood is paced is read between sends.
        while time.monotonic() < due:
            ra = receive(sock, due)
            if ra is not None:
                seen.append(ra)
        send()
        report["sent"] += 1
    ended = time.monotonic()
    while True:
        ra = receive(sock, start + args.listen)
        if ra is None:
            break
        seen.append(ra)

    report["sent_at"] = round(wall, 3)
    report["ended_at"] = round(wall + (ended - start), 3)
    if report["before"] is not None:
        report["quiet_for"] = round(start - report["before"]["at"], 3)
        report["before"]["after"] = round(report["before"].pop("at") - start, 3)
    for ra in seen:
        ra["after"] = round(ra.pop("at") - start, 3)
    report["ras"] = seen
    print(json.dumps(report))


if __name__ == "__main__":
    main()
