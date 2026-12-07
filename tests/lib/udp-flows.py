#!/usr/bin/env python3
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""Open UDP flows from one IPoE subscriber by the hundred, for the
CGNAT lab (ADR 0062; context/design/cgnat.md "The lab"). bngblaster's
streams are one flow per configured stream per session, so filling a
block of 256 ports or overrunning one of 16 from a single subscriber
is done here instead: datagrams from the subscriber's address with
consecutive source ports, framed on the access edge with the
subscriber's own MAC, the circuit's tags and the group's virtual MAC
as the destination, exactly as bngblaster frames the session's own
traffic (bng_ipoe's anti-spoof filter admits them as the session's).
Each distinct source port is a new translation session on the user
plane; a round re-sends every flow so a refused one is refused again
a little later (the ICMP code 1 reply is rate limited per mapping).
Raw sockets only (the blaster image has python3 and no scapy),
tcp-syn.py's shape.

  udp-flows.py --access eth1 --client-mac 02:00:00:00:00:01 \
      --ac-mac 02:00:5e:00:01:01 --client-ip 10.1.2.10 \
      --dst-ip 10.100.0.2 [--dst-port 7] [--vlan 100.7] \
      [--sport-base 30000] --count 300 [--rounds 1] [--interval 0.002] \
      [--round-interval 0.7]

The datagram is rfc768's (the checksum over the pseudo-header, header
and data, never zero so a translator's incremental update stays
valid); the IPv4 header rfc791's. The output is {"sent": N, "flows":
N, "rounds": R} for a Robot keyword to log.
"""

import argparse
import json
import socket
import struct
import time

ETH_P_IP = 0x0800
ETH_P_8021Q = 0x8100


def mac_bytes(text):
    return bytes(int(x, 16) for x in text.split(":"))


def checksum(data):
    if len(data) % 2:
        data += b"\x00"
    total = sum(struct.unpack("!%dH" % (len(data) // 2), data))
    while total >> 16:
        total = (total & 0xFFFF) + (total >> 16)
    return (~total) & 0xFFFF


def udp(src, dst, sport, dport, payload):
    # rfc768: the length covers the header and the data; the checksum
    # over the pseudo-header, the header and the data, 0xffff where it
    # computes to zero (a zero checksum means none was computed).
    length = 8 + len(payload)
    hdr = struct.pack("!HHHH", sport, dport, length, 0)
    pseudo = socket.inet_aton(src) + socket.inet_aton(dst) + struct.pack("!BBH", 0, 17, length)
    c = checksum(pseudo + hdr + payload) or 0xFFFF
    return struct.pack("!HHHH", sport, dport, length, c) + payload


def ipv4(src, dst, payload):
    # rfc791: version 4, IHL 5, DF set so nothing fragments on the way,
    # TTL 64, protocol 17, the header checksum last.
    hdr = struct.pack("!BBHHHBBH4s4s", 0x45, 0, 20 + len(payload), 0, 0x4000, 64, 17, 0,
                      socket.inet_aton(src), socket.inet_aton(dst))
    hdr = hdr[:10] + struct.pack("!H", checksum(hdr)) + hdr[12:]
    return hdr + payload


def ethernet(dst_mac, src_mac, vlans, packet):
    head = mac_bytes(dst_mac) + mac_bytes(src_mac)
    for vid in vlans:
        head += struct.pack("!HH", ETH_P_8021Q, vid)
    return head + struct.pack("!H", ETH_P_IP) + packet


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--access", required=True)
    ap.add_argument("--client-mac", required=True)
    ap.add_argument("--ac-mac", required=True)
    ap.add_argument("--client-ip", required=True)
    ap.add_argument("--dst-ip", required=True)
    ap.add_argument("--dst-port", type=int, default=7)
    ap.add_argument("--vlan", default="", help="the circuit's tags, outer.inner, empty for untagged")
    ap.add_argument("--sport-base", type=int, default=30000)
    ap.add_argument("--count", type=int, required=True)
    ap.add_argument("--rounds", type=int, default=1)
    ap.add_argument("--interval", type=float, default=0.002)
    ap.add_argument("--round-interval", type=float, default=0.7)
    args = ap.parse_args()

    vlans = [int(v) for v in args.vlan.split(".") if v]
    s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW)
    s.bind((args.access, 0))
    payload = b"osvbng-cgnat-flow"
    sent = 0
    for r in range(args.rounds):
        if r:
            time.sleep(args.round_interval)
        for i in range(args.count):
            sport = args.sport_base + i
            frame = ethernet(args.ac_mac, args.client_mac, vlans,
                             ipv4(args.client_ip, args.dst_ip, udp(args.client_ip, args.dst_ip, sport, args.dst_port, payload)))
            s.send(frame)
            sent += 1
            if args.interval:
                time.sleep(args.interval)
    print(json.dumps({"sent": sent, "flows": args.count, "rounds": args.rounds}))


if __name__ == "__main__":
    main()
