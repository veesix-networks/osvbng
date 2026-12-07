#!/usr/bin/env python3
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""A scripted TCP SYN through the user plane, for the MSS clamp (ADR
0043; research/pppoe.md PP-111 to PP-116, design/pppoe-and-radius.md
"TCP MSS clamp"). The subscribers container sits on both edges of the
lab's UP (its eth1 is the access circuit, its eth2 the core side), so
one command sends a SYN with a chosen MSS option on one edge and reads
the MSS of the forwarded copy on the other, as JSON for a Robot keyword
to assert on. Raw sockets only (the blaster image has python3 and no
scapy), nd-client.py's shape.

  tcp-syn.py --access eth1 --core eth2 --direction up \
      --client-mac 02:00:00:00:00:01 --ac-mac 02:00:5e:00:01:01 \
      --client-ip 10.1.1.10 --core-ip 10.100.0.2 --gateway 10.100.0.1 \
      [--pppoe 1234] [--vlan 100.7] [--mss 65535] [--syn-ack] [--timeout 5]

up:   the subscriber's SYN (client-ip:40000 to core-ip:80) framed on the
      access edge (inside the PPPoE session with --pppoe, tagged with
      --vlan) and the copy the UP forwards read on the core edge.
down: the far end's SYN (or SYN-ACK with --syn-ack) from the core edge
      toward the client, the next hop resolved by ARP for --gateway,
      and the copy the UP encapsulates read on the access edge.

The SYN is built from rfc9293 3.1 (the header, the checksum over the
pseudo-header, header and text) and 3.2 (the MSS option, kind 2 length
4, in a SYN only); the IPv4 header from rfc791. The output is
{"seen": bool, "mss": int or null, "sent_mss": int, "flags": "S"|"SA"}.
"""

import argparse
import json
import os
import socket
import struct
import sys
import time

ETH_P_IP = 0x0800
ETH_P_ARP = 0x0806
ETH_P_8021Q = 0x8100
ETH_P_8021AD = 0x88A8
ETH_P_PPPOE_SESSION = 0x8864
PPP_PROTO_IPV4 = 0x0021


def mac_bytes(text):
    return bytes(int(x, 16) for x in text.split(":"))


def mac_text(b):
    return ":".join("%02x" % x for x in b)


def iface_mac(iface):
    with open("/sys/class/net/%s/address" % iface) as f:
        return f.read().strip()


def checksum(data):
    if len(data) % 2:
        data += b"\x00"
    total = sum(struct.unpack("!%dH" % (len(data) // 2), data))
    while total >> 16:
        total = (total & 0xFFFF) + (total >> 16)
    return (~total) & 0xFFFF


def tcp_syn(src, dst, sport, dport, mss, syn_ack):
    # rfc9293 3.1: data offset 6 (the 20 octet header and one 4 octet
    # option), SYN (and ACK for the far end's answer), window 65535;
    # 3.2: the MSS option kind 2, length 4, the value.
    flags = 0x12 if syn_ack else 0x02
    opts = struct.pack("!BBH", 2, 4, mss)
    seg = struct.pack("!HHIIBBHHH", sport, dport, 1, 1 if syn_ack else 0, 6 << 4, flags, 65535, 0, 0) + opts
    pseudo = socket.inet_aton(src) + socket.inet_aton(dst) + struct.pack("!BBH", 0, 6, len(seg))
    seg = seg[:16] + struct.pack("!H", checksum(pseudo + seg)) + seg[18:]
    return seg


def ipv4(src, dst, payload):
    # rfc791: version 4, IHL 5, DF set so nothing fragments on the way,
    # TTL 64, protocol 6, the header checksum last.
    hdr = struct.pack("!BBHHHBBH4s4s", 0x45, 0, 20 + len(payload), 0, 0x4000, 64, 6, 0,
                      socket.inet_aton(src), socket.inet_aton(dst))
    hdr = hdr[:10] + struct.pack("!H", checksum(hdr)) + hdr[12:]
    return hdr + payload


def ethernet(dst_mac, src_mac, vlans, pppoe_sid, packet):
    head = mac_bytes(dst_mac) + mac_bytes(src_mac)
    for vid in vlans:
        head += struct.pack("!HH", ETH_P_8021Q, vid)
    if pppoe_sid is not None:
        # rfc2516 sec 4: VER 1, TYPE 1, CODE 0, the session id, LENGTH
        # over the PPP protocol and the packet, then PPP 0x0021.
        return head + struct.pack("!H", ETH_P_PPPOE_SESSION) + struct.pack("!BBHHH", 0x11, 0, pppoe_sid, len(packet) + 2, PPP_PROTO_IPV4) + packet
    return head + struct.pack("!H", ETH_P_IP) + packet


def untag(data):
    # The kernel moves the outermost tag out of a packet socket's data
    # and leaves any inner one in place; every remaining tag is skipped.
    while len(data) >= 18 and struct.unpack("!H", data[12:14])[0] in (ETH_P_8021Q, ETH_P_8021AD):
        data = data[:12] + data[16:]
    return data


def open_socket(iface):
    s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW, socket.htons(0x0003))
    s.bind((iface, 0))
    s.settimeout(0.2)
    return s


def resolve(iface, src_mac, src_ip, target, timeout):
    # rfc826: an ARP request for the next hop, the reply's sender MAC.
    s = open_socket(iface)
    req = (mac_bytes("ff:ff:ff:ff:ff:ff") + mac_bytes(src_mac) + struct.pack("!H", ETH_P_ARP)
           + struct.pack("!HHBBH", 1, ETH_P_IP, 6, 4, 1) + mac_bytes(src_mac) + socket.inet_aton(src_ip)
           + bytes(6) + socket.inet_aton(target))
    deadline = time.monotonic() + timeout
    s.send(req)
    while time.monotonic() < deadline:
        try:
            data = untag(s.recv(2048))
        except socket.timeout:
            s.send(req)
            continue
        if len(data) < 42 or struct.unpack("!H", data[12:14])[0] != ETH_P_ARP:
            continue
        op = struct.unpack("!H", data[20:22])[0]
        if op == 2 and data[28:32] == socket.inet_aton(target):
            return mac_text(data[22:28])
    return None


def ip_packet(data, pppoe_sid):
    # The IPv4 packet inside a received frame: plain, or inside the
    # PPPoE session the suite named (any session when none was named).
    data = untag(data)
    if len(data) < 34:
        return None
    etype = struct.unpack("!H", data[12:14])[0]
    if etype == ETH_P_IP:
        return data[14:]
    if etype == ETH_P_PPPOE_SESSION and len(data) >= 42:
        ver_type, code, sid, _, proto = struct.unpack("!BBHHH", data[14:22])
        if ver_type != 0x11 or code != 0 or proto != PPP_PROTO_IPV4:
            return None
        if pppoe_sid is not None and sid != pppoe_sid:
            return None
        return data[22:]
    return None


def syn_of(pkt, src, dst, sport, dport, nat=False):
    # The forwarded copy: our addresses and ports, SYN set; the MSS
    # option walked as rfc9293 3.2 lays the list out. Behind a NAT
    # (--nat) the upstream copy's source address and port are the
    # translation's, so only the destination is matched and the source
    # is reported (tests/37-cgnat-pppoe reads it against the block).
    if len(pkt) < 40 or pkt[0] >> 4 != 4 or pkt[9] != 6:
        return None
    ihl = (pkt[0] & 0x0F) * 4
    if socket.inet_ntoa(pkt[16:20]) != dst:
        return None
    if not nat and socket.inet_ntoa(pkt[12:16]) != src:
        return None
    tcp = pkt[ihl:]
    if len(tcp) < 20:
        return None
    sp, dp = struct.unpack("!HH", tcp[:4])
    if dp != dport or not tcp[13] & 0x02 or (not nat and sp != sport):
        return None
    doff = (tcp[12] >> 4) * 4
    opts, i, mss = tcp[20:doff], 0, None
    while i < len(opts):
        kind = opts[i]
        if kind == 0:
            break
        if kind == 1:
            i += 1
            continue
        if i + 1 >= len(opts):
            break
        n = opts[i + 1]
        if n < 2:
            break
        if kind == 2 and n == 4:
            mss = struct.unpack("!H", opts[i + 2:i + 4])[0]
        i += n
    return {"mss": mss, "flags": "SA" if tcp[13] & 0x10 else "S", "src_mac": mac_text(b""), "doff": doff,
            "src": socket.inet_ntoa(pkt[12:16]), "sport": sp}


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--access", required=True)
    p.add_argument("--core", required=True)
    p.add_argument("--direction", choices=["up", "down"], required=True)
    p.add_argument("--client-mac", required=True)
    p.add_argument("--ac-mac", required=True, help="the MAC the circuit answers from (the port's or the group's virtual MAC)")
    p.add_argument("--client-ip", required=True)
    p.add_argument("--core-ip", required=True, help="the far end's address, the core edge's own")
    p.add_argument("--gateway", required=True, help="the core edge's next hop, resolved by ARP for the downstream SYN")
    p.add_argument("--pppoe", type=lambda v: int(v, 0), default=None, help="the PPPoE session id; absent, a plain IPoE frame")
    p.add_argument("--vlan", default="", help="the circuit's tags, outer.inner")
    p.add_argument("--mss", type=int, default=65535)
    p.add_argument("--syn-ack", action="store_true")
    p.add_argument("--sport", type=int, default=40000)
    p.add_argument("--dport", type=int, default=80)
    p.add_argument("--timeout", type=float, default=5.0)
    p.add_argument("--nat", action="store_true", help="the upstream copy's source is translated: match the destination alone and report the source")
    args = p.parse_args()
    vlans = [int(v) for v in args.vlan.split(".") if v]

    if args.direction == "up":
        pkt = ipv4(args.client_ip, args.core_ip, tcp_syn(args.client_ip, args.core_ip, args.sport, args.dport, args.mss, args.syn_ack))
        frame = ethernet(args.ac_mac, args.client_mac, vlans, args.pppoe, pkt)
        send_if, listen_if = args.access, args.core
        src, dst, listen_sid = args.client_ip, args.core_ip, None
    else:
        core_mac = iface_mac(args.core)
        next_hop = resolve(args.core, core_mac, args.core_ip, args.gateway, args.timeout)
        if next_hop is None:
            print(json.dumps({"seen": False, "mss": None, "sent_mss": args.mss, "error": "no arp reply from %s" % args.gateway}))
            return 0
        pkt = ipv4(args.core_ip, args.client_ip, tcp_syn(args.core_ip, args.client_ip, args.dport, args.sport, args.mss, args.syn_ack))
        frame = ethernet(next_hop, core_mac, [], None, pkt)
        send_if, listen_if = args.core, args.access
        src, dst, listen_sid = args.core_ip, args.client_ip, args.pppoe
    sport, dport = (args.sport, args.dport) if args.direction == "up" else (args.dport, args.sport)

    listener = open_socket(listen_if)
    sender = open_socket(send_if)
    sender.send(frame)
    deadline = time.monotonic() + args.timeout
    while time.monotonic() < deadline:
        try:
            data = listener.recv(4096)
        except socket.timeout:
            continue
        pkt = ip_packet(data, listen_sid)
        if pkt is None:
            continue
        seen = syn_of(pkt, src, dst, sport, dport, nat=args.nat and args.direction == "up")
        if seen:
            print(json.dumps({"seen": True, "mss": seen["mss"], "sent_mss": args.mss, "flags": seen["flags"],
                              "direction": args.direction, "src": seen["src"], "sport": seen["sport"]}))
            return 0
    print(json.dumps({"seen": False, "mss": None, "sent_mss": args.mss, "direction": args.direction}))
    return 0


if __name__ == "__main__":
    sys.exit(main())
