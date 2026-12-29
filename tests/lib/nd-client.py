#!/usr/bin/env python3
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""A scripted IPv6 Neighbor Discovery client for the lab
(design/dhcpv6-ipoe.md, "The scripted ND client"): the messages a CPE
sends toward its router, sent one command at a time from the
subscribers container, with the observation printed as JSON for a
Robot keyword to assert on. Raw sockets only (the blaster image has
python3 and no scapy). The DHCPv6 client of step 6 part 2 grows out of
this file.

Every message is built from rfc4861 4.1 to 4.4 and 4.6 (the ND
headers and options), rfc8106 5 (RDNSS and DNSSL), rfc4443 2.3 (the
checksum over the pseudo-header, rfc8200 8.1), rfc4291 2.7.1 (the
solicited-node group) and rfc2464 7 (the multicast MAC).

  nd-client.py --iface eth1 --mac 02:a0:00:00:00:01 rs
  nd-client.py ... rs --unspecified
  nd-client.py ... --vlan 200 rs-storm --count 300 --inner-first 1
  nd-client.py ... ns 2001:db8:1::1
  nd-client.py ... ns 2001:db8:1::1 --dad
  nd-client.py ... ra-listen --timeout 15
  nd-client.py ... --timeout 20 ns-answer
  nd-client.py ... ra-send
  nd-client.py ... na 2001:db8:2::1
  nd-client.py ... send --src 2001:db8:1::100 --dst 2001:db8:ffff::1 --count 50 --pps 10

rs and ns wait for the answer and report it (or null after --timeout
seconds, an assertion in its own right for the messages the router
MUST NOT answer); ra-listen reports every RA seen in the window; send
reports what it sent.
"""

import argparse
import json
import os
import socket
import struct
import sys
import time

ETH_P_IPV6 = 0x86DD
ETH_P_PPPOE_SESSION = 0x8864
PPP_PROTO_IPV6 = 0x0057
ALL_NODES = "ff02::1"
ALL_ROUTERS = "ff02::2"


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


def solicited_node(target):
    # rfc4291 2.7.1: ff02::1:ffXX:XXXX from the target's low 24 bits.
    return ip6_text(b"\xff\x02" + b"\x00" * 9 + b"\x01\xff" + ip6(target)[13:16])


def checksum(data):
    if len(data) % 2:
        data += b"\x00"
    total = sum(struct.unpack("!%dH" % (len(data) // 2), data))
    while total >> 16:
        total = (total & 0xFFFF) + (total >> 16)
    return (~total) & 0xFFFF


def icmp6_checksum(src, dst, icmp):
    # rfc4443 2.3 and rfc8200 8.1: the pseudo-header is the addresses,
    # the upper-layer length and the next header.
    pseudo = ip6(src) + ip6(dst) + struct.pack("!IBBBB", len(icmp), 0, 0, 0, 58)
    return checksum(pseudo + icmp)


def ipv6_header(src, dst, next_header, payload_len, hop_limit):
    return struct.pack("!IHBB", 6 << 28, payload_len, next_header, hop_limit) + ip6(src) + ip6(dst)


PPPOE_SESSION_ID = None
# The circuit's 802.1Q tags (outer first), empty for an untagged one.
VLANS = []
ETH_P_8021Q = 0x8100
ETH_P_8021AD = 0x88A8


def ethernet(dst_mac, src_mac, payload_len=0):
    # The tags of a tagged circuit come first (802.1Q, TPID 0x8100 for
    # each, as the lab's circuits are shaped). With --pppoe the IPv6
    # packet rides a PPPoE session frame (rfc2516 sec 4 and 6: VER 1,
    # TYPE 1, CODE 0, the session id, LENGTH over the PPP protocol and
    # the packet) under PPP protocol 0x0057 (rfc5072 sec 2), the frame
    # unicast to the AC; the suite proves the router's ND over a PPP
    # link this way (research/pppoe.md PP-100, PP-101).
    head = dst_mac + mac_bytes(src_mac)
    for vid in VLANS:
        head += struct.pack("!HH", ETH_P_8021Q, vid)
    if PPPOE_SESSION_ID is not None:
        return (head + struct.pack("!H", ETH_P_PPPOE_SESSION)
                + struct.pack("!BBHHH", 0x11, 0, PPPOE_SESSION_ID, payload_len + 2, PPP_PROTO_IPV6))
    return head + struct.pack("!H", ETH_P_IPV6)


def untag(data):
    # A received frame without its tags, and their VLAN ids outer first
    # (receive has put back the one the kernel took out).
    vids = []
    while len(data) >= 18 and struct.unpack("!H", data[12:14])[0] in (ETH_P_8021Q, ETH_P_8021AD):
        vids.append(struct.unpack("!H", data[14:16])[0] & 0x0FFF)
        data = data[:12] + data[16:]
    return data, vids


SOL_PACKET = 263
PACKET_AUXDATA = 8
TP_STATUS_VLAN_VALID = 0x10


def receive(s):
    # The kernel moves the outermost tag out of a packet socket's data
    # and leaves any inner one in place; the tag it took is in the
    # packet's auxiliary data (packet(7), struct tpacket_auxdata) and is
    # put back in front here, so a frame is known by all its tags.
    data, ancillary, _, _ = s.recvmsg(4096, 64)
    for level, kind, aux in ancillary:
        if level == SOL_PACKET and kind == PACKET_AUXDATA and len(aux) >= 20:
            status, _, _, _, _, tci, _ = struct.unpack("=IIIHHHH", aux[:20])
            if status & TP_STATUS_VLAN_VALID:
                data = data[:12] + struct.pack("!HH", ETH_P_8021Q, tci) + data[12:]
    return data


def on_circuit(vids):
    # A frame is the client's when it carries the client's tags and no
    # others. Every circuit of a lab's access port is on the one
    # interface, and with the tags dropped another circuit's periodic RA
    # to all-nodes read as the answer to this one's solicitation: tests/15
    # took VLAN 105's for a second answer on 200.1 in 11 runs of 40
    # (osvbng #982).
    return vids == VLANS


ON_CIRCUIT = on_circuit


def nd_frame(args, src, dst, icmp, dst_mac=None):
    # ND messages carry hop limit 255 (rfc4861 4.1 to 4.4); the ICMPv6
    # checksum is filled before the headers are added.
    icmp = icmp[:2] + struct.pack("!H", icmp6_checksum(src, dst, icmp)) + icmp[4:]
    if dst_mac is None:
        dst_mac = multicast_mac(dst) if dst.startswith("ff") else args.dst_mac_bytes
    if PPPOE_SESSION_ID is not None:
        dst_mac = args.dst_mac_bytes
    return ethernet(dst_mac, args.mac, 40 + len(icmp)) + ipv6_header(src, dst, 58, len(icmp), 255) + icmp


def sll_option(mac):
    # rfc4861 4.6.1: type 1, length 1 (8 octets with the MAC).
    return bytes([1, 1]) + mac_bytes(mac)


def build_rs(args):
    # rfc4861 4.1: type 133, code 0, checksum, reserved; the Source
    # Link-Layer Address option unless the source is unspecified (the
    # option MUST NOT be included then).
    src = "::" if args.unspecified else args.link_local
    icmp = struct.pack("!BBHI", 133, 0, 0, 0)
    if not args.unspecified:
        icmp += sll_option(args.mac)
    # rfc4861 4.1 and 9: an option the router does not recognise is
    # skipped by its length and the message is still processed; type
    # 200 is unassigned, length 1 (8 octets).
    icmp += bytes([200, 1]) + bytes(6)
    return src, ALL_ROUTERS, icmp


def build_ns(args):
    # rfc4861 4.3: type 135, reserved, the target; the option with a
    # unicast source, never with the unspecified one (a DAD probe,
    # rfc4862 5.4.2, goes to the target's solicited-node group).
    if args.dad:
        src, dst = "::", solicited_node(args.target)
        icmp = struct.pack("!BBHI", 135, 0, 0, 0) + ip6(args.target)
    else:
        src = args.link_local
        dst = solicited_node(args.target) if args.multicast else args.target
        icmp = struct.pack("!BBHI", 135, 0, 0, 0) + ip6(args.target) + sll_option(args.mac)
    return src, dst, icmp


def build_rogue_ra(args):
    # rfc4861 4.2 from the subscriber side: what the RA guard drops.
    icmp = struct.pack("!BBHBBHII", 134, 0, 0, 64, 0, 1800, 0, 0) + sll_option(args.mac)
    return args.link_local, ALL_NODES, icmp


def build_na(args):
    # rfc9131 6.1.2: a node that configured a new address sends an
    # unsolicited NA for it to all-routers, R=0, S=0, O clear for a
    # preferred address, with the Target Link-Layer Address option
    # (rfc4861 4.4); the source is the address itself. What the UP
    # counts and drops (ADR 0041 point 7, DH6-231, DH6-233).
    icmp = struct.pack("!BBHI", 136, 0, 0, 0) + ip6(args.target) + bytes([2, 1]) + mac_bytes(args.mac)
    return args.target, ALL_ROUTERS, icmp


def build_echo(args):
    # rfc4443 4.1: an Echo Request, type 128, from the client's
    # link-local unless the suite names a source. A CPE tests its
    # default router this way (osvbng #1043).
    src = args.src or args.link_local
    icmp = struct.pack("!BBHHH", 128, 0, 0, 0x1043, 1) + b"osvbng" * 4
    return src, args.target, icmp


def parse_options(data):
    opts = []
    i = 0
    while i + 8 <= len(data):
        kind, n = data[i], data[i + 1]
        if n == 0:
            break
        body = data[i + 2:i + n * 8]
        o = {"type": kind}
        if kind in (1, 2):
            o["mac"] = mac_text(body[:6])
        elif kind == 5:
            o["mtu"] = struct.unpack("!I", body[2:6])[0]
        elif kind == 3:
            plen, flags = body[0], body[1]
            o.update(prefix_len=plen, on_link=bool(flags & 0x80), autonomous=bool(flags & 0x40),
                     valid=struct.unpack("!I", body[2:6])[0], preferred=struct.unpack("!I", body[6:10])[0],
                     prefix=ip6_text(body[14:30]))
        elif kind == 25:
            o["lifetime"] = struct.unpack("!I", body[2:6])[0]
            o["servers"] = [ip6_text(body[6 + k:22 + k]) for k in range(0, len(body) - 6, 16)]
        elif kind == 31:
            o["lifetime"] = struct.unpack("!I", body[2:6])[0]
            names, j, labels = [], 6, []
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
            o["names"] = names
        opts.append(o)
        i += n * 8
    return opts


def parse(data):
    data, vids = untag(data)
    if PPPOE_SESSION_ID is not None:
        # A PPPoE session frame of our session: the 6 octet header and the
        # PPP protocol stripped, the Ethernet header kept in front.
        if len(data) < 14 + 8 + 40 + 8 or struct.unpack("!H", data[12:14])[0] != ETH_P_PPPOE_SESSION:
            return None
        ver_type, code, sid, _, proto = struct.unpack("!BBHHH", data[14:22])
        if ver_type != 0x11 or code != 0 or sid != PPPOE_SESSION_ID or proto != PPP_PROTO_IPV6:
            return None
        data = data[:12] + struct.pack("!H", ETH_P_IPV6) + data[22:]
    if len(data) < 14 + 40 + 8 or struct.unpack("!H", data[12:14])[0] != ETH_P_IPV6:
        return None
    if data[14 + 6] != 58:
        return None
    hop_limit = data[14 + 7]
    src, dst = ip6_text(data[22:38]), ip6_text(data[38:54])
    icmp = data[54:]
    kind, code = icmp[0], icmp[1]
    out = {"type": kind, "code": code, "hop_limit": hop_limit, "src": src, "dst": dst,
           "src_mac": mac_text(data[6:12]), "dst_mac": mac_text(data[0:6]), "time": time.time(),
           "vlans": vids}
    if kind == 134 and len(icmp) >= 16:
        out["kind"] = "ra"
        cur_hop, flags, lifetime, reachable, retrans = struct.unpack("!BBHII", icmp[4:16])
        out.update(cur_hop_limit=cur_hop, managed=bool(flags & 0x80), other=bool(flags & 0x40),
                   router_lifetime=lifetime, reachable_time=reachable, retrans_timer=retrans,
                   options=parse_options(icmp[16:]))
        for o in out["options"]:
            if o["type"] == 1:
                out["source_link_layer"] = o["mac"]
            elif o["type"] == 5:
                out["mtu"] = o["mtu"]
            elif o["type"] == 25:
                out["rdnss"] = o["servers"]
                out["rdnss_lifetime"] = o["lifetime"]
            elif o["type"] == 31:
                out["dnssl"] = o["names"]
                out["dnssl_lifetime"] = o["lifetime"]
        out["prefixes"] = [o for o in out["options"] if o["type"] == 3]
    elif kind == 136 and len(icmp) >= 24:
        out["kind"] = "na"
        flags = icmp[4]
        out.update(router=bool(flags & 0x80), solicited=bool(flags & 0x40), override=bool(flags & 0x20),
                   target=ip6_text(icmp[8:24]), options=parse_options(icmp[24:]))
        for o in out["options"]:
            if o["type"] == 2:
                out["target_link_layer"] = o["mac"]
    elif kind == 135 and len(icmp) >= 24:
        # rfc4861 4.3: a Neighbor Solicitation, read for the router's
        # probe of this client (ns-answer).
        out["kind"] = "ns"
        out.update(target=ip6_text(icmp[8:24]), options=parse_options(icmp[24:]))
        for o in out["options"]:
            if o["type"] == 1:
                out["source_link_layer"] = o["mac"]
    elif kind == 129 and len(icmp) >= 8:
        # rfc4443 4.2: an Echo Reply, read for the client's own request
        # (echo).
        out["kind"] = "echo"
        out["identifier"], out["sequence"] = struct.unpack("!HH", icmp[4:8])
    else:
        return None
    return out


def open_socket(args):
    s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW, socket.htons(0x0003))
    s.bind((args.iface, 0))
    s.settimeout(0.2)
    s.setsockopt(SOL_PACKET, PACKET_AUXDATA, 1)
    return s


def wait_for(s, deadline, accept):
    while time.monotonic() < deadline:
        try:
            data = receive(s)
        except socket.timeout:
            continue
        msg = parse(data)
        if msg and ON_CIRCUIT(msg["vlans"]) and accept(msg):
            return msg
    return None


def cmd_solicit(args, build, accept_kind):
    s = open_socket(args)
    src, dst, icmp = build(args)
    t0 = time.monotonic()
    s.send(nd_frame(args, src, dst, icmp))
    # For an RS, the answer unicast to us is the one sought; an RA to
    # all-nodes is kept only in case nothing unicast arrives, because
    # the circuit's periodic RA (rfc4861 6.2.4) can land inside the wait
    # and is not the answer (it once failed tests/03's unicast case by
    # that race). An NA to all-nodes is a DAD defence's answer itself.
    multicast = []

    def accept(m):
        if m["kind"] != accept_kind:
            return False
        if accept_kind == "na":
            return m["dst_mac"] in (args.mac, "33:33:00:00:00:01")
        if m["dst_mac"] == "33:33:00:00:00:01" and not multicast:
            multicast.append(m)
        return m["dst_mac"] == args.mac

    msg = wait_for(s, t0 + args.timeout, accept) or (multicast[0] if multicast else None)
    if msg:
        msg["delay"] = round(msg["time"] - (time.time() - (time.monotonic() - t0)), 3)
    return {"reply": msg, "sent": {"src": src, "dst": dst}}


def cmd_rs_storm(args):
    # count subscribers of one S-VLAN solicit at once, each on its own
    # C-VLAN from its own MAC (--mac is the first, --vlan the S-VLAN,
    # --inner-first the first C-VLAN): what a restored access node does
    # to a circuit that matches any inner tag. Every RA is matched to
    # its solicitor by the MAC it is sent to, and the report is who was
    # answered and how long each waited (rfc4861 6.2.6: within
    # MAX_RA_DELAY_TIME).
    global VLANS, ON_CIRCUIT
    s = open_socket(args)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 8 << 20)
    outer = VLANS[0]
    # Every subscriber of the storm has a C-VLAN of its own under the
    # one S-VLAN: any of them is the storm's.
    ON_CIRCUIT = lambda vids: len(vids) == 2 and vids[0] == outer
    base = int.from_bytes(mac_bytes(args.mac), "big")
    sent_at = {}
    for i in range(args.count):
        args.mac = mac_text((base + i).to_bytes(6, "big"))
        args.link_local = link_local_of(args.mac)
        VLANS = [outer, args.inner_first + i]
        src, dst, icmp = build_rs(args)
        s.send(nd_frame(args, src, dst, icmp))
        sent_at[args.mac] = time.time()
    delays, to_all_nodes, multicast_mac_ras = {}, 0, 0
    deadline = time.monotonic() + args.timeout
    while time.monotonic() < deadline and len(delays) < len(sent_at):
        msg = wait_for(s, deadline, lambda m: m["kind"] == "ra")
        if not msg:
            break
        if msg["dst_mac"] == "33:33:00:00:00:01":
            multicast_mac_ras += 1
            continue
        if msg["dst_mac"] in sent_at and msg["dst_mac"] not in delays:
            delays[msg["dst_mac"]] = round(msg["time"] - sent_at[msg["dst_mac"]], 3)
            to_all_nodes += msg["dst"] == ALL_NODES
    missing = sorted(set(sent_at) - set(delays))
    return {"sent": len(sent_at), "answered": len(delays),
            "max_delay": max(delays.values()) if delays else None,
            "to_all_nodes": to_all_nodes, "multicast_mac_ras": multicast_mac_ras,
            "missing": missing[:10]}


def cmd_ra_listen(args):
    s = open_socket(args)
    deadline = time.monotonic() + args.timeout
    seen = []
    while time.monotonic() < deadline:
        msg = wait_for(s, deadline, lambda m: m["kind"] == "ra")
        if msg:
            seen.append(msg)
    return {"ras": seen}


def cmd_ra_send(args):
    s = open_socket(args)
    src, dst, icmp = build_rogue_ra(args)
    s.send(nd_frame(args, src, dst, icmp))
    return {"sent": {"src": src, "dst": dst, "type": 134}}


def cmd_ns_answer(args):
    # What a host does with the router's reachability probe (rfc4861
    # 7.2.3, 7.2.4): every Neighbor Solicitation for our link-local
    # that arrives at our MAC in the window is answered with a
    # solicited Neighbor Advertisement, S and O set, R clear, the
    # Target Link-Layer Address option, unicast to the solicitor. The
    # probes seen are reported, answered or not (--silent answers none).
    # --stop-file ends the window early, within half a second of the
    # file appearing: a case whose length is not known when the
    # answerer starts stops it there and reads what it heard.
    s = open_socket(args)
    deadline = time.monotonic() + args.timeout
    probes = []
    while time.monotonic() < deadline:
        if args.stop_file and os.path.exists(args.stop_file):
            break
        m = wait_for(s, min(deadline, time.monotonic() + 0.5),
                     lambda m: m["kind"] == "ns" and m["dst_mac"] == args.mac and m["target"] == args.link_local)
        if not m:
            continue
        probes.append({"src": m["src"], "src_mac": m["src_mac"], "dst": m["dst"], "hop_limit": m["hop_limit"],
                       "source_link_layer": m.get("source_link_layer"), "time": m["time"]})
        if args.silent:
            continue
        icmp = struct.pack("!BBHI", 136, 0, 0, 0x60000000) + ip6(args.link_local) + bytes([2, 1]) + mac_bytes(args.mac)
        s.send(nd_frame(args, args.link_local, m["src"], icmp, dst_mac=mac_bytes(m["src_mac"])))
    return {"probes": probes, "answered": 0 if args.silent else len(probes)}


def cmd_na(args):
    # count unsolicited NAs for the address, one per interval (rfc9131
    # 6.1.2's RetransTimer pacing by default).
    s = open_socket(args)
    src, dst, icmp = build_na(args)
    for i in range(args.count):
        s.send(nd_frame(args, src, dst, icmp))
        if i + 1 < args.count:
            time.sleep(args.interval)
    return {"sent": {"src": src, "dst": dst, "type": 136, "count": args.count}}


def cmd_send(args):
    # UDP datagrams from any source the suite names (rfc8200 8.1's
    # checksum over the pseudo-header, next header 17), at a rate, for
    # the anti-spoof and the switchover cases.
    s = open_socket(args)
    payload = b"\x00" * 32
    udp_len = 8 + len(payload)
    pseudo = ip6(args.src) + ip6(args.dst) + struct.pack("!IBBBB", udp_len, 0, 0, 0, 17)
    udp = struct.pack("!HHHH", 40000, 40001, udp_len, 0) + payload
    udp = udp[:6] + struct.pack("!H", checksum(pseudo + udp) or 0xFFFF) + udp[8:]
    dst_mac = multicast_mac(args.dst) if args.dst.startswith("ff") else args.dst_mac_bytes
    if PPPOE_SESSION_ID is not None:
        dst_mac = args.dst_mac_bytes
    frame = ethernet(dst_mac, args.mac, 40 + udp_len) + ipv6_header(args.src, args.dst, 17, udp_len, args.hop_limit) + udp
    interval = 1.0 / args.pps if args.pps else 0
    sent = 0
    for _ in range(args.count):
        s.send(frame)
        sent += 1
        if interval:
            time.sleep(interval)
    return {"sent": sent, "src": args.src, "dst": args.dst}


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--iface", required=True)
    p.add_argument("--mac", required=True, help="the client's MAC, the frames' source")
    p.add_argument("--link-local", help="the client's link-local; derived from the MAC when unset")
    p.add_argument("--dst-mac", default="02:00:5e:00:01:01", help="the gateway MAC for unicast frames")
    p.add_argument("--pppoe", type=int, help="send and receive inside this PPPoE session id (rfc5072 over rfc2516)")
    p.add_argument("--vlan", help="the circuit's tags, outer first: 100 or 100.7; untagged when unset")
    p.add_argument("--timeout", type=float, default=3.0)
    sub = p.add_subparsers(dest="command", required=True)
    rs = sub.add_parser("rs")
    rs.add_argument("--unspecified", action="store_true", help="source :: with no link-layer option (6.1.1)")
    storm = sub.add_parser("rs-storm")
    storm.add_argument("--count", type=int, required=True, help="the subscribers, one C-VLAN and one MAC each")
    storm.add_argument("--inner-first", type=int, default=1, help="the first subscriber's C-VLAN")
    storm.add_argument("--unspecified", action="store_true", help="every source :: with no link-layer option")
    ns = sub.add_parser("ns")
    ns.add_argument("target")
    ns.add_argument("--dad", action="store_true", help="a DAD probe: source ::, to the solicited-node group")
    ns.add_argument("--multicast", action="store_true", help="to the solicited-node group with a unicast source")
    sub.add_parser("ra-listen")
    answer = sub.add_parser("ns-answer")
    answer.add_argument("--silent", action="store_true", help="report the probes and answer none")
    answer.add_argument("--stop-file", help="stop answering and report once this file exists")
    sub.add_parser("ra-send")
    na = sub.add_parser("na")
    na.add_argument("target", help="the client's own address the NA announces")
    na.add_argument("--count", type=int, default=3, help="MAX_NEIGHBOR_ADVERTISEMENT by default (rfc4861 10)")
    na.add_argument("--interval", type=float, default=1.0, help="RetransTimer in seconds (rfc9131 6.1.2)")
    echo = sub.add_parser("echo")
    echo.add_argument("target", help="the address the Echo Request is sent to")
    echo.add_argument("--src", help="the request's source; the client's link-local when unset")
    send = sub.add_parser("send")
    send.add_argument("--src", required=True)
    send.add_argument("--dst", required=True)
    send.add_argument("--count", type=int, default=1)
    send.add_argument("--pps", type=float, default=0)
    send.add_argument("--hop-limit", type=int, default=64)
    args = p.parse_args()
    if not args.link_local:
        args.link_local = link_local_of(args.mac)
    args.dst_mac_bytes = mac_bytes(args.dst_mac)
    global PPPOE_SESSION_ID, VLANS
    PPPOE_SESSION_ID = args.pppoe
    if args.vlan:
        VLANS = [int(v) for v in args.vlan.split(".")]

    if args.command == "rs":
        out = cmd_solicit(args, build_rs, "ra")
    elif args.command == "rs-storm":
        out = cmd_rs_storm(args)
    elif args.command == "ns":
        out = cmd_solicit(args, build_ns, "na")
    elif args.command == "ra-listen":
        out = cmd_ra_listen(args)
    elif args.command == "ra-send":
        out = cmd_ra_send(args)
    elif args.command == "ns-answer":
        out = cmd_ns_answer(args)
    elif args.command == "na":
        out = cmd_na(args)
    elif args.command == "echo":
        out = cmd_solicit(args, build_echo, "echo")
    else:
        out = cmd_send(args)
    json.dump(out, sys.stdout)
    sys.stdout.write("\n")


if __name__ == "__main__":
    main()
