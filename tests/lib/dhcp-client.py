#!/usr/bin/env python3
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""A scripted DHCPv4 client for the lab (research/dhcpv4-ipoe.md,
Exit): the client states bngblaster cannot produce, sent one message
at a time from the subscribers container, with the reply printed as
JSON for a Robot keyword to assert on. Raw sockets only (the blaster
image has python3 and no scapy); the interface is a kernel VLAN device
the topology creates, so the kernel tags the frames and strips the
tags on the way back.

Every message is built from rfc2131 section 2 (the fixed fields),
4.4.1 (what the client sends in each state) and Table 5 (which option
goes in which message); option 82 is rfc3046 2.0 with sub-options 1
and 2. The client does not run a state machine: the suite is the
client's state, and names the message it wants.

  dhcp-client.py --iface eth1.100.7 --mac 02:00:00:00:07:01 discover
  dhcp-client.py ... request --server 10.1.1.1 --requested 10.1.1.10
  dhcp-client.py ... request --requested 10.1.1.10        (INIT-REBOOT)
  dhcp-client.py ... inform --ciaddr 10.1.1.10
  dhcp-client.py ... decline --server 10.1.1.1 --requested 10.1.1.10
  dhcp-client.py ... release --server 10.1.1.1 --ciaddr 10.1.1.10

The reply is {"reply": "offer"|"ack"|"nak"|null, ...} on stdout; null
is silence for --timeout seconds, which is an assertion in its own
right for the states the server MUST NOT answer.
"""

import argparse
import json
import os
import random
import socket
import struct
import sys
import time

ETH_P_IP = 0x0800
BROADCAST_MAC = b"\xff" * 6
MAGIC = b"\x63\x82\x53\x63"
TYPE_NAMES = {1: "discover", 2: "offer", 3: "request", 4: "decline",
              5: "ack", 6: "nak", 7: "release", 8: "inform"}
TYPES = {v: k for k, v in TYPE_NAMES.items()}


def mac_bytes(s):
    return bytes(int(x, 16) for x in s.split(":"))


def ip_bytes(s):
    return socket.inet_aton(s)


def checksum(data):
    if len(data) % 2:
        data += b"\x00"
    total = sum(struct.unpack("!%dH" % (len(data) // 2), data))
    while total >> 16:
        total = (total & 0xFFFF) + (total >> 16)
    return (~total) & 0xFFFF


def option(code, data):
    return bytes([code, len(data)]) + data


def relay_agent(circuit_id, remote_id):
    # rfc3046 2.0: option 82 is a sequence of sub-options, 1 the
    # circuit id, 2 the remote id, each length-prefixed.
    subs = b""
    if circuit_id:
        subs += option(1, circuit_id.encode())
    if remote_id:
        subs += option(2, remote_id.encode())
    return option(82, subs)


def build(args, msg_type, ciaddr, options):
    # rfc2131 section 2, the fixed fields: op 1 (BOOTREQUEST), htype 1
    # and hlen 6 (Ethernet), hops 0, xid, secs 0, flags (the broadcast
    # bit when asked, 4.1), ciaddr only in the states that have one
    # (4.4.1), yiaddr, siaddr and giaddr zero, chaddr, no sname or
    # file, then the magic cookie and the options.
    flags = 0x8000 if args.broadcast else 0
    # hops and giaddr as a relay closer to the client would leave them
    # (rfc1542 4.1.1), for the pre-relayed cases of tests/14.
    giaddr = ip_bytes(args.giaddr) if args.giaddr else b"\x00" * 4
    fixed = struct.pack("!BBBBIHH4s4s4s4s16s64s128s",
                        1, 1, 6, args.hops, args.xid, 0, flags,
                        ip_bytes(ciaddr), b"\x00" * 4, b"\x00" * 4, giaddr,
                        mac_bytes(args.mac) + b"\x00" * 10, b"\x00" * 64, b"\x00" * 128)
    opts = option(53, bytes([msg_type]))
    if args.client_id:
        # rfc2132 9.14: type 1 (Ethernet) plus the hardware address.
        opts += option(61, b"\x01" + mac_bytes(args.client_id))
    opts += options
    if args.hostname:
        opts += option(12, args.hostname.encode())
    if msg_type in (TYPES["discover"], TYPES["request"], TYPES["inform"]):
        # rfc2131 Table 5: the parameter request list is for these
        # three; the order is the order the server must answer in
        # (DH4-6).
        opts += option(55, bytes([1, 3, 6, 51, 58, 59, 15]))
    if args.circuit_id or args.remote_id:
        # The relay agent's option goes last (rfc3046 2.1: appended
        # by the agent after the client's options).
        opts += relay_agent(args.circuit_id, args.remote_id)
    return fixed + MAGIC + opts + b"\xff"


def frame(args, payload, src_ip, dst_ip, dst_mac):
    udp_len = 8 + len(payload)
    # No UDP checksum (rfc768: zero says the sender computed none).
    # --bad-udp-checksum writes the datagram's own with one bit turned,
    # never zero, which a receiver must drop.
    udp = struct.pack("!HHHH", 68, 67, udp_len, 0) + payload
    if args.bad_udp_checksum:
        pseudo = ip_bytes(src_ip) + ip_bytes(dst_ip) + struct.pack("!BBH", 0, 17, udp_len)
        wrong = (checksum(pseudo + udp) ^ 0x0100) or 0x0100
        udp = udp[:6] + struct.pack("!H", wrong) + udp[8:]
    ip_hdr = struct.pack("!BBHHHBBH4s4s", 0x45, 0, 20 + udp_len, 0, 0, 64, 17, 0,
                         ip_bytes(src_ip), ip_bytes(dst_ip))
    ip_hdr = ip_hdr[:10] + struct.pack("!H", checksum(ip_hdr)) + ip_hdr[12:]
    eth = dst_mac + mac_bytes(args.mac) + struct.pack("!H", ETH_P_IP)
    return eth + ip_hdr + udp


def parse(data):
    if len(data) < 14 + 20 + 8 + 240:
        return None
    if struct.unpack("!H", data[12:14])[0] != ETH_P_IP:
        return None
    ihl = (data[14] & 0x0F) * 4
    if data[14 + 9] != 17:
        return None
    udp = data[14 + ihl:]
    sport, dport = struct.unpack("!HH", udp[:4])
    if dport != 68:
        return None
    body = udp[8:]
    op, htype, hlen, hops, xid, secs, flags = struct.unpack("!BBBBIHH", body[:12])
    reply = {"xid": xid, "flags": flags,
             "ciaddr": socket.inet_ntoa(body[12:16]),
             "yiaddr": socket.inet_ntoa(body[16:20]),
             "siaddr": socket.inet_ntoa(body[20:24]),
             "giaddr": socket.inet_ntoa(body[24:28]),
             "chaddr": ":".join("%02x" % b for b in body[28:34]),
             "dst_mac": ":".join("%02x" % b for b in data[0:6]),
             "dst_ip": socket.inet_ntoa(data[14 + 16:14 + 20]),
             "options": []}
    if body[236:240] != MAGIC:
        return None
    i = 240
    while i < len(body):
        code = body[i]
        if code == 255:
            break
        if code == 0:
            i += 1
            continue
        length = body[i + 1]
        value = body[i + 2:i + 2 + length]
        reply["options"].append({"code": code, "hex": value.hex()})
        i += 2 + length
    codes = [o["code"] for o in reply["options"]]
    reply["option_codes"] = codes
    by_code = {o["code"]: bytes.fromhex(o["hex"]) for o in reply["options"]}
    t = by_code.get(53)
    reply["reply"] = TYPE_NAMES.get(t[0]) if t else None
    for code, name in ((54, "server_id"), (1, "subnet_mask"), (3, "router"),
                       (6, "dns"), (28, "broadcast")):
        if code in by_code and len(by_code[code]) >= 4:
            reply[name] = socket.inet_ntoa(by_code[code][:4])
    for code, name in ((51, "lease"), (58, "t1"), (59, "t2")):
        if code in by_code and len(by_code[code]) == 4:
            reply[name] = struct.unpack("!I", by_code[code])[0]
    if 56 in by_code:
        reply["message"] = by_code[56].decode(errors="replace")
    if 82 in by_code:
        reply["relay_agent"] = by_code[82].hex()
    return reply


def send_and_wait(args, payload, src_ip, dst_ip, dst_mac=BROADCAST_MAC):
    s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW, socket.htons(0x0003))
    s.bind((args.iface, 0))
    s.settimeout(0.2)
    s.send(frame(args, payload, src_ip, dst_ip, dst_mac))
    deadline = time.monotonic() + args.timeout
    while time.monotonic() < deadline:
        try:
            data = s.recv(4096)
        except socket.timeout:
            continue
        reply = parse(data)
        if reply and reply["xid"] == args.xid:
            return reply
    return {"reply": None, "xid": args.xid}


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--iface", required=True)
    p.add_argument("--mac", required=True, help="chaddr and the frame's source")
    p.add_argument("--xid", type=int, default=random.randint(1, 0xFFFFFFFF))
    p.add_argument("--timeout", type=float, default=3.0)
    p.add_argument("--broadcast", action="store_true", help="set the broadcast bit (rfc2131 4.1)")
    p.add_argument("--giaddr", help="a relay closer to the client already set giaddr (rfc1542 4.1.1)")
    p.add_argument("--hops", type=int, default=0, help="the hops field as received (rfc1542 4.1.1)")
    p.add_argument("--client-id", help="option 61 as a MAC (rfc2132 9.14)")
    p.add_argument("--hostname", help="option 12")
    p.add_argument("--circuit-id", help="option 82 sub-option 1 (rfc3046 3.1)")
    p.add_argument("--remote-id", help="option 82 sub-option 2 (rfc3046 3.2)")
    p.add_argument("--bad-udp-checksum", action="store_true", help="a UDP checksum that is not the datagram's (rfc768)")
    sub = p.add_subparsers(dest="cmd", required=True)

    d = sub.add_parser("discover")
    d.add_argument("--requested", help="option 50, the address the client wants (4.3.1)")

    r = sub.add_parser("request", help="SELECTING with --server, INIT-REBOOT with --requested alone, RENEWING or REBINDING with --ciaddr (4.3.2)")
    r.add_argument("--server", help="option 54: SELECTING names the server whose offer is accepted")
    r.add_argument("--requested", help="option 50")
    r.add_argument("--ciaddr", help="the bound address in RENEWING and REBINDING (4.4.5)")
    r.add_argument("--unicast", help="RENEWING: the server's MAC and IP as mac,ip; else broadcast (REBINDING)")

    i = sub.add_parser("inform")
    i.add_argument("--ciaddr", required=True, help="the client's configured address (4.4.3)")

    dc = sub.add_parser("decline")
    dc.add_argument("--server", required=True)
    dc.add_argument("--requested", required=True, help="option 50: the address found in use (4.3.3)")

    rl = sub.add_parser("release")
    rl.add_argument("--server", required=True)
    rl.add_argument("--ciaddr", required=True)
    rl.add_argument("--unicast", help="the gateway's MAC and the server's IP as mac,ip: the unicast a client sends (4.4.6); else broadcast")

    args = p.parse_args()
    if args.cmd == "discover":
        opts = option(50, ip_bytes(args.requested)) if args.requested else b""
        reply = send_and_wait(args, build(args, TYPES["discover"], "0.0.0.0", opts), "0.0.0.0", "255.255.255.255")
    elif args.cmd == "request":
        opts = b""
        if args.server:
            opts += option(54, ip_bytes(args.server))
        if args.requested:
            opts += option(50, ip_bytes(args.requested))
        ciaddr = args.ciaddr or "0.0.0.0"
        if args.unicast:
            mac, ip = args.unicast.split(",")
            reply = send_and_wait(args, build(args, TYPES["request"], ciaddr, opts), ciaddr, ip, mac_bytes(mac))
        else:
            reply = send_and_wait(args, build(args, TYPES["request"], ciaddr, opts), ciaddr, "255.255.255.255")
    elif args.cmd == "inform":
        reply = send_and_wait(args, build(args, TYPES["inform"], args.ciaddr, b""), args.ciaddr, "255.255.255.255")
    elif args.cmd == "decline":
        # Table 5: DECLINE carries the server identifier and the
        # requested address, ciaddr zero; the server does not answer.
        opts = option(54, ip_bytes(args.server)) + option(50, ip_bytes(args.requested))
        reply = send_and_wait(args, build(args, TYPES["decline"], "0.0.0.0", opts), "0.0.0.0", "255.255.255.255")
    else:
        opts = option(54, ip_bytes(args.server))
        if args.unicast:
            mac, ip = args.unicast.split(",")
            reply = send_and_wait(args, build(args, TYPES["release"], args.ciaddr, opts), args.ciaddr, ip, mac_bytes(mac))
        else:
            reply = send_and_wait(args, build(args, TYPES["release"], args.ciaddr, opts), args.ciaddr, "255.255.255.255")
    json.dump(reply, sys.stdout)
    sys.stdout.write("\n")


if __name__ == "__main__":
    main()
