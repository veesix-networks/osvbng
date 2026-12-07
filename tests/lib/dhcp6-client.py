#!/usr/bin/env python3
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""A scripted DHCPv6 client for the lab (design/dhcpv6-ipoe.md, "The
scripted DHCPv6 client"): the client states bngblaster cannot produce,
sent one message at a time from the subscribers container, with the
reply printed as JSON for a Robot keyword to assert on. Raw sockets
only (the blaster image has python3 and no scapy); the interface is a
kernel device the topology creates, so the kernel tags the frames and
strips the tags on the way back. The IPv6 and UDP builders are the ND
client's (nd-client.py).

Every message is built from rfc9915 8 (the header), 18.2 (what the
client sends in each state) and 21 (the options), rfc3646 for the DNS
options; the UDP checksum is rfc8200 8.1's. The client does not run a
state machine: the suite is the client's state and names the message
it wants.

  dhcp6-client.py --iface eth1.100.7 --mac 02:00:00:00:07:01 solicit --rapid-commit
  dhcp6-client.py ... solicit --no-pd
  dhcp6-client.py ... request --server <duid hex> --na-addr 2001:db8:2::1 --pd-prefix 2001:db8:100::/56
  dhcp6-client.py ... renew --server <duid hex> --na-addr ... --pd-prefix ...
  dhcp6-client.py ... rebind --na-addr ... --pd-prefix ...
  dhcp6-client.py ... confirm --na-addr ...
  dhcp6-client.py ... decline --server <duid hex> --na-addr ...
  dhcp6-client.py ... release --server <duid hex> --na-addr ... --pd-prefix ...
  dhcp6-client.py ... info-request
  dhcp6-client.py ... --relay --relay-iface-id "olt 0/1" solicit --rapid-commit
  dhcp6-client.py ... --relay --relay-hop 8 solicit
  dhcp6-client.py ... --relay --relay-nest 1 --relay-src fe80::1 solicit

--relay wraps the message in a Relay-forward as an LDRA does (rfc6221
6.1: link-address ::, peer-address the client's link-local, the
Interface-Id and the Remote-ID), with the knobs bngblaster's LDRA has
not: the hop count, a link-address, nested levels outside it, the
datagram's source. The client then listens on 547 for the Relay-reply
(rfc6221 6.2) and reports every level ("relay": outermost first) with
the inner message.

The reply is {"reply": "advertise"|"reply"|null, ...} on stdout; null
is silence for --timeout seconds, which is an assertion in its own
right for the messages the server MUST NOT answer.
"""

import argparse
import json
import random
import socket
import struct
import sys
import time

ETH_P_IPV6 = 0x86DD
ALL_RELAY_AGENTS_AND_SERVERS = "ff02::1:2"
TYPE_NAMES = {1: "solicit", 2: "advertise", 3: "request", 4: "confirm", 5: "renew", 6: "rebind",
              7: "reply", 8: "release", 9: "decline", 10: "reconfigure", 11: "info-request",
              12: "relay-forw", 13: "relay-repl"}
TYPES = {v: k for k, v in TYPE_NAMES.items()}
STATUS_NAMES = {0: "Success", 1: "UnspecFail", 2: "NoAddrsAvail", 3: "NoBinding", 4: "NotOnLink",
                5: "UseMulticast", 6: "NoPrefixAvail"}
OPT_CLIENTID, OPT_SERVERID, OPT_IA_NA, OPT_IAADDR, OPT_ORO, OPT_PREFERENCE, OPT_ELAPSED = 1, 2, 3, 5, 6, 7, 8
OPT_RELAY_MSG, OPT_INTERFACE_ID, OPT_REMOTE_ID, OPT_SUBSCRIBER_ID, OPT_CLIENT_LINKLAYER = 9, 18, 37, 38, 79
OPT_STATUS, OPT_RAPID_COMMIT, OPT_DNS, OPT_DOMAIN_LIST, OPT_IA_PD, OPT_IAPREFIX, OPT_IRT = 13, 14, 23, 24, 25, 26, 32
RELAY_FORW, RELAY_REPL = 12, 13


def mac_bytes(s):
    return bytes(int(x, 16) for x in s.split(":"))


def mac_text(b):
    return ":".join("%02x" % x for x in b)


def ip6(s):
    return socket.inet_pton(socket.AF_INET6, s)


def ip6_text(b):
    return socket.inet_ntop(socket.AF_INET6, b)


def link_local_of(mac):
    # rfc4291 2.5.1 and rfc2464 4: the modified EUI-64 of the MAC.
    m = mac_bytes(mac)
    return ip6_text(b"\xfe\x80" + b"\x00" * 6 + bytes([m[0] ^ 0x02, m[1], m[2], 0xFF, 0xFE, m[3], m[4], m[5]]))


def multicast_mac(dst):
    # rfc2464 7: 33:33 plus the last four octets of the address.
    return b"\x33\x33" + ip6(dst)[12:16]


def checksum(data):
    if len(data) % 2:
        data += b"\x00"
    total = sum(struct.unpack("!%dH" % (len(data) // 2), data))
    while total >> 16:
        total = (total & 0xFFFF) + (total >> 16)
    return (~total) & 0xFFFF


def option(code, data):
    return struct.pack("!HH", code, len(data)) + data


def ia_option(code, iaid, sub):
    # rfc9915 21.4 and 21.21: IAID, T1, T2 (0 from a client, DH6-152),
    # then the encapsulated options.
    return option(code, struct.pack("!III", iaid, 0, 0) + sub)


def iaaddr(addr):
    # rfc9915 21.6, lifetimes 0 from a client (DH6-155).
    return option(OPT_IAADDR, ip6(addr) + struct.pack("!II", 0, 0))


def iaprefix(prefix):
    # rfc9915 21.22: lifetimes 0, the length, the prefix; "::/56" is the
    # length hint alone (DH6-168).
    addr, plen = prefix.split("/")
    return option(OPT_IAPREFIX, struct.pack("!IIB", 0, 0, int(plen)) + ip6(addr))


def build(args, msg_type):
    msg = bytes([msg_type]) + args.xid.to_bytes(3, "big")
    if args.cmd != "info-request" or not args.anonymous:
        msg += option(OPT_CLIENTID, args.duid_bytes)
    if args.server:
        msg += option(OPT_SERVERID, bytes.fromhex(args.server))
    msg += option(OPT_ELAPSED, struct.pack("!H", 0))
    oro = [OPT_DNS, OPT_DOMAIN_LIST]
    if msg_type == TYPES["info-request"]:
        oro.append(OPT_IRT)
    if msg_type in (TYPES["solicit"], TYPES["request"], TYPES["renew"], TYPES["rebind"], TYPES["info-request"]):
        msg += option(OPT_ORO, b"".join(struct.pack("!H", c) for c in oro))
    if args.rapid_commit:
        msg += option(OPT_RAPID_COMMIT, b"")
    if msg_type != TYPES["info-request"]:
        if not args.no_na:
            sub = b"".join(iaaddr(a) for a in args.na_addr)
            msg += ia_option(OPT_IA_NA, args.iaid_na, sub)
            if args.second_na:
                msg += ia_option(OPT_IA_NA, args.second_na, b"")
        if not args.no_pd and msg_type not in (TYPES["confirm"], TYPES["decline"]):
            sub = b"".join(iaprefix(p) for p in args.pd_prefix)
            msg += ia_option(OPT_IA_PD, args.iaid_pd, sub)
    return msg


def relay_wrap(args, msg):
    # rfc6221 6.1 as bngblaster and an access node build the LDRA's
    # level: Relay-forward, hop-count, link-address :: (or the one
    # named), peer-address the client's link-local, the Relay Message,
    # the Interface-Id, the Remote-ID (rfc4649 3: enterprise number then
    # the id); --relay-nest adds relays behind the LDRA's trusted port
    # outside it (rfc9915 19.1.2: hop-count plus one each).
    def level(hop, link, peer, inner, opts):
        return (bytes([RELAY_FORW, hop]) + ip6(link) + ip6(peer) + option(OPT_RELAY_MSG, inner) + opts)
    opts = option(OPT_INTERFACE_ID, args.relay_iface_id.encode())
    if args.relay_remote_id:
        opts += option(OPT_REMOTE_ID, struct.pack("!I", 3561) + args.relay_remote_id.encode())
    out = level(args.relay_hop, args.relay_link, args.link_local, msg, opts)
    for i in range(args.relay_nest):
        out = level(args.relay_hop + 1 + i, "::", args.link_local, out, option(OPT_INTERFACE_ID, b"agg"))
    return out


def frame(args, msg, dst):
    src = args.relay_src if args.relay and args.relay_src else args.link_local
    sport = 547 if args.relay else 546
    udp_len = 8 + len(msg)
    pseudo = ip6(src) + ip6(dst) + struct.pack("!IBBBB", udp_len, 0, 0, 0, 17)
    udp = struct.pack("!HHHH", sport, 547, udp_len, 0) + msg
    udp = udp[:6] + struct.pack("!H", checksum(pseudo + udp) or 0xFFFF) + udp[8:]
    ip_hdr = struct.pack("!IHBB", 6 << 28, udp_len, 17, 64) + ip6(src) + ip6(dst)
    dst_mac = multicast_mac(dst) if dst.startswith("ff") else mac_bytes(args.dst_mac)
    return dst_mac + mac_bytes(args.mac) + struct.pack("!H", ETH_P_IPV6) + ip_hdr + udp


def parse_options(data, out):
    i = 0
    while i + 4 <= len(data):
        code, n = struct.unpack("!HH", data[i:i + 4])
        value = data[i + 4:i + 4 + n]
        i += 4 + n
        out.setdefault("option_codes", []).append(code)
        if code == OPT_SERVERID:
            out["server_id"] = value.hex()
        elif code == OPT_CLIENTID:
            out["client_id"] = value.hex()
        elif code == OPT_PREFERENCE and n == 1:
            out["preference"] = value[0]
        elif code == OPT_RAPID_COMMIT:
            out["rapid_commit"] = True
        elif code == OPT_STATUS and n >= 2:
            out["status"] = STATUS_NAMES.get(struct.unpack("!H", value[:2])[0], value[:2].hex())
            out["status_message"] = value[2:].decode(errors="replace")
        elif code in (OPT_IA_NA, OPT_IA_PD) and n >= 12:
            iaid, t1, t2 = struct.unpack("!III", value[:12])
            ia = {"iaid": iaid, "t1": t1, "t2": t2, "addresses": [], "prefixes": []}
            parse_ia(value[12:], ia)
            out.setdefault("ia_na" if code == OPT_IA_NA else "ia_pd", []).append(ia)
        elif code == OPT_DNS:
            out["dns"] = [ip6_text(value[k:k + 16]) for k in range(0, n - 15, 16)]
        elif code == OPT_DOMAIN_LIST:
            out["domain_list"] = decode_names(value)
        elif code == OPT_IRT and n == 4:
            out["info_refresh"] = struct.unpack("!I", value)[0]


def parse_ia(data, ia):
    i = 0
    while i + 4 <= len(data):
        code, n = struct.unpack("!HH", data[i:i + 4])
        value = data[i + 4:i + 4 + n]
        i += 4 + n
        if code == OPT_IAADDR and n >= 24:
            a = {"address": ip6_text(value[:16]), "preferred": struct.unpack("!I", value[16:20])[0],
                 "valid": struct.unpack("!I", value[20:24])[0]}
            ia["addresses"].append(a)
        elif code == OPT_IAPREFIX and n >= 25:
            pref, valid, plen = struct.unpack("!IIB", value[:9])
            ia["prefixes"].append({"prefix": "%s/%d" % (ip6_text(value[9:25]), plen), "preferred": pref, "valid": valid})
        elif code == OPT_STATUS and n >= 2:
            ia["status"] = STATUS_NAMES.get(struct.unpack("!H", value[:2])[0], value[:2].hex())
            ia["status_message"] = value[2:].decode(errors="replace")


def decode_names(data):
    names, labels, j = [], [], 0
    while j < len(data):
        ln = data[j]
        if ln == 0:
            names.append(".".join(labels))
            labels = []
            j += 1
            continue
        labels.append(data[j + 1:j + 1 + ln].decode(errors="replace"))
        j += 1 + ln
    if labels:
        names.append(".".join(labels))
    return names


def unwrap(body):
    # A Relay-reply chain (rfc9915 9.2, 19.3): each level's header and
    # Interface-Id reported outermost first, the inner message returned.
    levels = []
    while len(body) >= 34 and body[0] in (RELAY_FORW, RELAY_REPL):
        lvl = {"type": TYPE_NAMES[body[0]], "hop": body[1], "link": ip6_text(body[2:18]), "peer": ip6_text(body[18:34])}
        inner = None
        i = 34
        while i + 4 <= len(body):
            code, n = struct.unpack("!HH", body[i:i + 4])
            value = body[i + 4:i + 4 + n]
            i += 4 + n
            if code == OPT_RELAY_MSG:
                inner = value
            elif code == OPT_INTERFACE_ID:
                lvl["interface_id"] = value.decode(errors="replace")
            else:
                lvl.setdefault("option_codes", []).append(code)
        levels.append(lvl)
        if inner is None:
            break
        body = inner
    return levels, body


def parse(data, xid, relayed):
    if len(data) < 14 + 40 + 8 + 4 or struct.unpack("!H", data[12:14])[0] != ETH_P_IPV6 or data[14 + 6] != 17:
        return None
    udp = data[54:]
    sport, dport, ulen = struct.unpack("!HHH", udp[:6])
    if dport != (547 if relayed else 546):
        return None
    body = udp[8:ulen]
    levels, body = unwrap(body)
    if len(body) < 4 or int.from_bytes(body[1:4], "big") != xid:
        return None
    out = {"reply": TYPE_NAMES.get(body[0]), "xid": xid, "src": ip6_text(data[22:38]), "dst": ip6_text(data[38:54]),
           "src_mac": mac_text(data[6:12]), "dst_mac": mac_text(data[0:6]), "src_port": sport, "dst_port": dport,
           "hop_limit": data[14 + 7]}
    if levels:
        out["relay"] = levels
    parse_options(body[4:], out)
    return out


def send_and_wait(args, msg, dst):
    s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW, socket.htons(0x0003))
    s.bind((args.iface, 0))
    s.settimeout(0.2)
    if args.relay:
        msg = relay_wrap(args, msg)
    s.send(frame(args, msg, dst))
    deadline = time.monotonic() + args.timeout
    while time.monotonic() < deadline:
        try:
            data = s.recv(4096)
        except socket.timeout:
            continue
        reply = parse(data, args.xid, args.relay)
        if reply:
            return reply
    return {"reply": None, "xid": args.xid}


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--iface", required=True)
    p.add_argument("--mac", required=True, help="the client's MAC, the frames' source")
    p.add_argument("--link-local", help="the client's link-local, the source address; derived from the MAC when unset")
    p.add_argument("--duid", help="the client DUID as hex; DUID-LL from the MAC when unset (rfc9915 11.4)")
    p.add_argument("--dst-mac", default="02:00:5e:00:01:01", help="the gateway MAC for a unicast message")
    p.add_argument("--xid", type=lambda v: int(v, 0), default=random.randint(1, 0xFFFFFF))
    p.add_argument("--timeout", type=float, default=3.0)
    p.add_argument("--relay", action="store_true", help="wrap the message in a Relay-forward as an LDRA (rfc6221 6.1)")
    p.add_argument("--relay-hop", type=int, default=0, help="the LDRA level's hop-count (rfc9915 19.1.2)")
    p.add_argument("--relay-link", default="::", help="the LDRA level's link-address (rfc6221 6.1: ::)")
    p.add_argument("--relay-iface-id", default="olt 0/1", help="the LDRA's Interface-Id (rfc6221 5.3.2)")
    p.add_argument("--relay-remote-id", default="DEV-1", help="the LDRA's Remote-ID text under enterprise 3561 (rfc4649); empty for none")
    p.add_argument("--relay-nest", type=int, default=0, help="relays behind the LDRA's trusted port, nested outside it")
    p.add_argument("--relay-src", help="the relay's own source address (a real LDRA's, or a GUA); the client's link-local when unset")
    sub = p.add_subparsers(dest="cmd", required=True)
    for name in ("solicit", "request", "renew", "rebind", "confirm", "decline", "release", "info-request"):
        c = sub.add_parser(name)
        c.add_argument("--server", help="the Server Identifier DUID as hex (18.2.2, 18.2.4, 18.2.7, 18.2.8)")
        c.add_argument("--rapid-commit", action="store_true", help="the Rapid Commit option (21.14)")
        c.add_argument("--no-na", action="store_true", help="no IA_NA")
        c.add_argument("--no-pd", action="store_true", help="no IA_PD")
        c.add_argument("--iaid-na", type=int, default=1)
        c.add_argument("--iaid-pd", type=int, default=2)
        c.add_argument("--second-na", type=int, default=0, help="a second IA_NA with this IAID (ADR 0040 point 7)")
        c.add_argument("--na-addr", action="append", default=[], help="an IA Address inside the IA_NA (a hint, or the lease)")
        c.add_argument("--pd-prefix", action="append", default=[], help="an IA Prefix inside the IA_PD (::/56 is a length hint)")
        c.add_argument("--unicast", help="send to this unicast address instead of ff02::1:2 (the dropped case, rfc9915 16)")
        c.add_argument("--anonymous", action="store_true", help="info-request without a Client Identifier (18.2.6)")
    args = p.parse_args()
    if not args.link_local:
        args.link_local = link_local_of(args.mac)
    args.duid_bytes = bytes.fromhex(args.duid) if args.duid else b"\x00\x03\x00\x01" + mac_bytes(args.mac)
    dst = args.unicast or ALL_RELAY_AGENTS_AND_SERVERS
    reply = send_and_wait(args, build(args, TYPES[args.cmd]), dst)
    reply["client_duid"] = args.duid_bytes.hex()
    json.dump(reply, sys.stdout)
    sys.stdout.write("\n")


if __name__ == "__main__":
    main()
