#!/usr/bin/env python3
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""Send raw L2TP SCCRQs from a chosen source (tests/46-l2tp-lns).

    l2tp-send.py --src A --dst B --tunnel-id N [--sport P] [--dport P]
                 [--host-name H] [--ver V] [--count C] [--rate PPS]
                 [--wait SECONDS]

xl2tpd, the suite's LAC, sends from its interface's address, always
with Ver 2 and one message per event (research/l2tp.md "xl2tpd"), so
three things the LNS must do have no oracle: drop a first SCCRQ whose
source is outside every tunnel group's peers, drop a packet whose Ver
is not 2, and hold a flood of first SCCRQs to the tunnel group's own
setup rate. This sends the datagrams for all three: one SCCRQ, built
from rfc2661's numbers, --count times at --rate a second, from --src
and --sport, with the Ver field of the header set to --ver. Every copy
is the same message (Ns 0, the same Assigned Tunnel ID), which is what
a retransmitted SCCRQ is.

It then listens on the same socket for --wait seconds and prints one
JSON line: how many it sent and the header of everything that came
back (an SCCRP, a StopCCN, nothing at all). It never answers: a tunnel
the LNS opened for it is left to the LNS's own retransmission limit.

    l2tp-send.py --src A --dst B --tunnel-id N --calls C [--wait SECONDS]

With --calls it is a LAC's control channel instead, for the one thing
xl2tpd cannot do with a call: place a second one on a tunnel it holds
(xl2tpd 1.3.18 has one call per section and one tunnel per section,
and a call placed by its tunnel's number, which belongs to no
section, ends in a segmentation fault as it is established). The
tunnel is opened (SCCRQ, SCCRP, SCCCN), C calls are placed on it one
after the other (ICRQ, ICRP, ICCN), everything the LNS sends for
--wait seconds is acknowledged and recorded, and the tunnel is closed
with a StopCCN. No PPP is spoken: what the LNS sends on each session
(its LCP Configure-Requests) is recorded by the Session ID it came to.
The JSON line is then the ids both ends assigned, each call's with
the time it was established, and every data message with its time.

Standard library only (the lab images carry python3 and no scapy).
"""

import argparse
import json
import socket
import struct
import time

# rfc2661 3.1: the first header word. T (bit 0) marks a control
# message; L and S "MUST be set to 1 for control messages"; O and P
# MUST be 0 and the reserved bits 0; Ver is the low four bits.
FLAG_T = 0x8000
FLAG_L = 0x4000
FLAG_S = 0x0800
VER_MASK = 0x000F

# rfc2661 4.1: the first AVP word. M is bit 0, H bit 1, the next four
# reserved, the Length the low ten bits.
AVP_M = 0x8000
AVP_LENGTH_MASK = 0x03FF

# rfc2661 3.2 and 4.4.1, 4.4.3: the message type and the Attribute
# Types of the AVPs an SCCRQ MUST carry (6.1).
SCCRQ = 1
AVP_MESSAGE_TYPE = 0
AVP_PROTOCOL_VERSION = 2
AVP_FRAMING_CAPABILITIES = 3
AVP_HOST_NAME = 7
AVP_ASSIGNED_TUNNEL_ID = 9

# rfc2661 3.2: the other message types of a tunnel with incoming
# calls; 4.4.2, 4.4.4 and 4.4.5: the Attribute Types of the AVPs a
# StopCCN (6.4), an ICRQ (6.6), an ICRP (6.7) and an ICCN (6.8) MUST
# carry.
SCCRP = 2
SCCCN = 3
STOPCCN = 4
ICRQ = 10
ICRP = 11
ICCN = 12
AVP_RESULT_CODE = 1
AVP_ASSIGNED_SESSION_ID = 14
AVP_CALL_SERIAL_NUMBER = 15
AVP_FRAMING_TYPE = 19
AVP_TX_CONNECT_SPEED = 24


def avp(attribute, value):
    """One AVP of the IETF's (Vendor ID 0) with M set and H clear.

    rfc2661 4.1: "The Length may be calculated as 6 + the length of the
    Attribute Value field in octets." Every AVP built here has M=1 by
    its own paragraph of 4.4.1 and 4.4.3.
    """
    return struct.pack("!HHH", AVP_M | (6 + len(value)), 0, attribute) + value


def sccrq(ver, tunnel_id, host_name):
    """An SCCRQ with the AVPs of rfc2661 6.1's MUST list and no other."""
    avps = b"".join([
        # 4.4.1: "The Message Type AVP MUST be the first AVP in a
        # message"; a 2 octet unsigned integer.
        avp(AVP_MESSAGE_TYPE, struct.pack("!H", SCCRQ)),
        # 4.4.3 Protocol Version: Ver 1, Rev 0, "not the same version
        # number that is included in the header of each message".
        avp(AVP_PROTOCOL_VERSION, struct.pack("!BB", 1, 0)),
        # 4.4.3 Host Name: "MUST be at least 1 octet".
        avp(AVP_HOST_NAME, host_name.encode()),
        # 4.4.3 Framing Capabilities: a 32-bit mask, A (asynchronous)
        # and S (synchronous) its two low bits; both set.
        avp(AVP_FRAMING_CAPABILITIES, struct.pack("!I", 0x3)),
        # 4.4.3 Assigned Tunnel ID: "a 2 octet non-zero unsigned
        # integer".
        avp(AVP_ASSIGNED_TUNNEL_ID, struct.pack("!H", tunnel_id)),
    ])
    # 3.1: Length is "the total length of the message in octets", the
    # twelve octet control header included. Tunnel ID and Session ID
    # are the recipient's, which a first SCCRQ does not know: zero. Ns
    # and Nr start at zero.
    header = struct.pack("!HHHHHH", FLAG_T | FLAG_L | FLAG_S | (ver & VER_MASK),
                         12 + len(avps), 0, 0, 0, 0)
    return header + avps


def describe(data, peer):
    """What came back, by the header of rfc2661 3.1 and, for a control
    message, its Message Type and Assigned Tunnel ID AVPs."""
    out = {"from": "%s:%d" % peer, "octets": len(data)}
    if len(data) < 2:
        return out
    flags, = struct.unpack("!H", data[:2])
    out["ver"] = flags & VER_MASK
    out["control"] = bool(flags & FLAG_T)
    if not out["control"] or len(data) < 12:
        return out
    _, out["tunnel-id"], out["session-id"], out["ns"], out["nr"] = struct.unpack("!HHHHH", data[2:12])
    # A control message with no AVP is the acknowledgement (ZLB).
    out["message-type"] = None
    at = 12
    while at + 6 <= len(data):
        word, _, attribute = struct.unpack("!HHH", data[at:at + 6])
        length = word & AVP_LENGTH_MASK
        if length < 6 or at + length > len(data):
            break
        value = data[at + 6:at + length]
        if attribute == AVP_MESSAGE_TYPE and len(value) == 2:
            out["message-type"], = struct.unpack("!H", value)
        if attribute == AVP_ASSIGNED_TUNNEL_ID and len(value) == 2:
            out["assigned-tunnel-id"], = struct.unpack("!H", value)
        if attribute == AVP_ASSIGNED_SESSION_ID and len(value) == 2:
            out["assigned-session-id"], = struct.unpack("!H", value)
        if attribute == AVP_RESULT_CODE and len(value) >= 2:
            out["result-code"], = struct.unpack("!H", value[:2])
        at += length
    return out


class Refused(Exception):
    """The LNS did not take the exchange where a LAC's would go on."""


class Channel:
    """A LAC's end of one control connection (rfc2661 5.8), as little
    of it as an exchange with a willing LNS needs: one message of ours
    outstanding at a time, every message of the peer's acknowledged
    with a ZLB, nothing queued out of order."""

    def __init__(self, sock, dst, tunnel_id):
        self.sock = sock
        self.dst = dst
        self.tunnel_id = tunnel_id
        # 3.1: the Tunnel ID of a message is the recipient's, unknown
        # (zero) until the SCCRP's Assigned Tunnel ID.
        self.peer_tunnel_id = 0
        # 5.8: "The message sequence number, Ns, begins at 0"; Nr is
        # "the sequence number of the message the peer expects to
        # receive next".
        self.ns = 0
        self.nr = 0
        # The peer's last Nr: what it has of ours.
        self.peer_nr = 0
        self.start = time.monotonic()
        self.inbox = []
        self.data = []
        self.control = []

    def now(self):
        return round(time.monotonic() - self.start, 3)

    def header(self, session_id, ns, body):
        return struct.pack("!HHHHHH", FLAG_T | FLAG_L | FLAG_S | 2, 12 + len(body),
                           self.peer_tunnel_id, session_id, ns, self.nr) + body

    def acknowledge(self):
        # 5.8: a ZLB takes no slot, "Ns is not incremented after a ZLB
        # message is sent"; a duplicate "MUST be acknowledged" too.
        self.sock.sendto(self.header(0, self.ns, b""), self.dst)

    def pump(self, seconds):
        """Reads what arrives for that long: data messages are
        recorded by the Session ID they came to, control messages in
        order are queued for the exchange and acknowledged."""
        deadline = time.monotonic() + seconds
        while True:
            left = deadline - time.monotonic()
            if left <= 0:
                return
            self.sock.settimeout(left)
            try:
                packet, peer = self.sock.recvfrom(65535)
            except (socket.timeout, BlockingIOError):
                return
            except OSError:
                continue
            if len(packet) < 6:
                continue
            flags, = struct.unpack("!H", packet[:2])
            if not flags & FLAG_T:
                # 3.1: a data message. With L its Length comes before
                # the ids; the LNS's frames are read for their Session
                # ID and the first octets behind the header alone.
                at = 4 if flags & FLAG_L else 2
                tunnel_id, session_id = struct.unpack("!HH", packet[at:at + 4])
                at += 4
                if flags & FLAG_S:
                    at += 4
                if flags & 0x0200:
                    size, = struct.unpack("!H", packet[at:at + 2])
                    at += 2 + size
                self.data.append({"at": self.now(), "tunnel-id": tunnel_id, "session-id": session_id,
                                  "ppp": packet[at:at + 6].hex()})
                continue
            message = describe(packet, peer)
            message["at"] = self.now()
            self.control.append(message)
            if "nr" in message:
                self.peer_nr = message["nr"]
            if message.get("message-type") is None:
                continue
            if message["ns"] == self.nr:
                self.nr = (self.nr + 1) & 0xFFFF
                self.inbox.append(message)
            self.acknowledge()

    def request(self, session_id, avps, want=None):
        """Sends one message and waits for the reply named, or with
        none named for the peer's acknowledgement (its Nr past this
        message), sending the same Ns again each second (5.8: "The
        retransmitted message contains the same Ns value, but the Nr
        value MUST be updated"). Returns the reply."""
        ns = self.ns
        self.ns = (self.ns + 1) & 0xFFFF
        body = b"".join(avps)
        for _ in range(5):
            self.sock.sendto(self.header(session_id, ns, body), self.dst)
            deadline = time.monotonic() + 1.0
            while time.monotonic() < deadline:
                self.pump(0.1)
                if want is None:
                    if self.peer_nr == self.ns:
                        return None
                    continue
                while self.inbox:
                    message = self.inbox.pop(0)
                    if message["message-type"] == want:
                        return message
                    if message["message-type"] == STOPCCN:
                        raise Refused("StopCCN, result code %s" % message.get("result-code"))
        raise Refused("no %s after five sends" % ("acknowledgement" if want is None else "message of type %d" % want))


def calls(sock, args):
    """A tunnel and --calls incoming calls on it (rfc2661 5.1 and 5.2,
    the messages of 6.1 to 6.3 and 6.6 to 6.8), then the StopCCN."""
    ch = Channel(sock, (args.dst, args.dport), args.tunnel_id)
    out = {"tunnel": {"assigned": args.tunnel_id}, "calls": [], "error": None}
    try:
        reply = ch.request(0, [sccrq(2, args.tunnel_id, args.host_name)[12:]], SCCRP)
        ch.peer_tunnel_id = reply.get("assigned-tunnel-id", 0)
        out["tunnel"]["peer"] = ch.peer_tunnel_id
        ch.request(0, [avp(AVP_MESSAGE_TYPE, struct.pack("!H", SCCCN))])
        for i in range(args.calls):
            ours = args.session_id + i
            # 6.6: Message Type, Assigned Session ID, Call Serial
            # Number. 4.4.4: until the peer's Assigned Session ID is
            # known, messages go "with a Session ID of 0 in the
            # header".
            reply = ch.request(0, [
                avp(AVP_MESSAGE_TYPE, struct.pack("!H", ICRQ)),
                avp(AVP_ASSIGNED_SESSION_ID, struct.pack("!H", ours)),
                avp(AVP_CALL_SERIAL_NUMBER, struct.pack("!I", i + 1)),
            ], ICRP)
            theirs = reply.get("assigned-session-id", 0)
            # 6.8: Message Type, (Tx) Connect Speed, Framing Type
            # (4.4.4: bit S, the lowest, is synchronous framing).
            ch.request(theirs, [
                avp(AVP_MESSAGE_TYPE, struct.pack("!H", ICCN)),
                avp(AVP_TX_CONNECT_SPEED, struct.pack("!I", 10000000)),
                avp(AVP_FRAMING_TYPE, struct.pack("!I", 0x1)),
            ])
            out["calls"].append({"assigned": ours, "peer": theirs, "icrp-session-id": reply["session-id"],
                                 "at": ch.now()})
        ch.pump(args.wait)
    except Refused as e:
        out["error"] = str(e)
    if ch.peer_tunnel_id:
        # 6.4: Message Type, Assigned Tunnel ID, Result Code; 4.4.2:
        # "1 - General request to clear control connection".
        try:
            ch.request(0, [
                avp(AVP_MESSAGE_TYPE, struct.pack("!H", STOPCCN)),
                avp(AVP_ASSIGNED_TUNNEL_ID, struct.pack("!H", args.tunnel_id)),
                avp(AVP_RESULT_CODE, struct.pack("!H", 1)),
            ])
        except Refused as e:
            out["error"] = out["error"] or "StopCCN: %s" % e
    out["data"] = ch.data
    out["control"] = ch.control
    print(json.dumps(out))


def main():
    p = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    p.add_argument("--src", required=True, help="source address, one the node holds")
    p.add_argument("--sport", type=int, default=1701)
    p.add_argument("--dst", required=True)
    p.add_argument("--dport", type=int, default=1701)
    p.add_argument("--tunnel-id", type=int, required=True, help="the Assigned Tunnel ID, 1 to 65535")
    p.add_argument("--host-name", default="l2tp-send")
    p.add_argument("--ver", type=int, default=2, help="the header's Ver field, 0 to 15")
    p.add_argument("--count", type=int, default=1)
    p.add_argument("--rate", type=float, default=0, help="datagrams a second; 0 sends them back to back")
    p.add_argument("--wait", type=float, default=2.0, help="seconds to listen after the last datagram")
    p.add_argument("--calls", type=int, default=0, help="open the tunnel and place this many calls on it")
    p.add_argument("--session-id", type=int, default=101, help="the first call's Assigned Session ID")
    args = p.parse_args()
    if not 1 <= args.tunnel_id <= 0xFFFF:
        p.error("--tunnel-id is 1 to 65535 (rfc2661 4.4.3: non-zero)")
    if not 0 <= args.ver <= VER_MASK:
        p.error("--ver is 0 to 15, the field is four bits (rfc2661 3.1)")

    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.bind((args.src, args.sport))
    if args.calls > 0:
        calls(s, args)
        return
    s.setblocking(False)

    message = sccrq(args.ver, args.tunnel_id, args.host_name)
    received = []

    def drain():
        while True:
            try:
                data, peer = s.recvfrom(65535)
            except BlockingIOError:
                return
            except OSError:
                # An ICMP error queued on the socket (the LNS's address
                # unreachable): nothing came back, which the output says.
                return
            received.append(describe(data, peer))

    gap = 1.0 / args.rate if args.rate > 0 else 0.0
    start = time.monotonic()
    sent = 0
    for i in range(args.count):
        # Paced against the start, not the last send, so the rate holds
        # over the run whatever one sendto took.
        due = start + i * gap
        now = time.monotonic()
        if due > now:
            time.sleep(due - now)
        try:
            s.sendto(message, (args.dst, args.dport))
            sent += 1
        except OSError:
            pass
        drain()
    took = time.monotonic() - start

    deadline = time.monotonic() + args.wait
    while time.monotonic() < deadline:
        drain()
        time.sleep(0.05)

    print(json.dumps({"sent": sent, "seconds": round(took, 3), "received": received}))


if __name__ == "__main__":
    main()
