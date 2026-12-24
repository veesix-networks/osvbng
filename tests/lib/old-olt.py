#!/usr/bin/env python3
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""An access switch whose S-VLANs have an outer tag of a type from before
802.1ad (tests/84-outer-tag-types). bngblaster's S-tag is 0x8100 or 0x88a8,
so it is given 0x8100 and this stands between it and the network.

  old-olt.py relay --homes olt1 --network eth1 --type 9100
      Every frame of two tags from the homes leaves with the outer one's type
      changed, and one from the network that has the type goes to the homes
      as 0x8100. A frame of two tags from the network whose outer type is
      another is not passed on: it is counted, by its type. One tag or none
      passes as it is. SIGTERM ends it, SIGUSR1 writes the counts to --counts
      and starts them again.

  old-olt.py send --network eth1 --type 88a8 --vlan 200.10 --src MAC --dst MAC
      Some frames of two tags with an outer one of any type at all.
"""

import argparse
import collections
import json
import select
import signal
import socket
import struct

SOL_PACKET, PACKET_AUXDATA, PACKET_IGNORE_OUTGOING = 263, 8, 23
TP_STATUS_VLAN_VALID, TP_STATUS_VLAN_TPID_VALID = 1 << 4, 1 << 6
DOT1Q = b"\x81\x00"
TAGS = (DOT1Q, b"\x88\xa8", b"\x91\x00", b"\x92\x00")


def port(name):
    s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW, 0)
    s.setsockopt(SOL_PACKET, PACKET_AUXDATA, 1)
    s.setsockopt(SOL_PACKET, PACKET_IGNORE_OUTGOING, 1)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 4 << 20)
    s.bind((name, 3))  # ETH_P_ALL
    # membership of everything: a home's MAC is not this machine's
    s.setsockopt(SOL_PACKET, 1, struct.pack("iHH8s", socket.if_nametoindex(name), 1, 0, b""))
    return s


def receive(s):
    """A frame as it was on the wire: the kernel takes an outer tag of the
    types it knows out of it and says so beside it."""
    frame, said, _, _ = s.recvmsg(65535, 256)
    for level, kind, data in said:
        if level == SOL_PACKET and kind == PACKET_AUXDATA:
            status, _, _, _, _, tci, tpid = struct.unpack("IIIHHHH", data[:20])
            if status & TP_STATUS_VLAN_VALID:
                tpid = tpid if status & TP_STATUS_VLAN_TPID_VALID else 0x8100
                frame = frame[:12] + struct.pack("!HH", tpid, tci) + frame[12:]
    return frame


def relay(args):
    ours, counts = bytes.fromhex(args.type), collections.Counter()

    def write(*_):
        with open(args.counts, "w") as f:
            json.dump(counts, f)
        counts.clear()

    signal.signal(signal.SIGUSR1, write)
    homes, network = port(args.homes), port(args.network)
    write()
    while True:
        for s in select.select([homes, network], [], [])[0]:
            frame = receive(s)
            outer, two = frame[12:14], frame[12:14] in TAGS and frame[16:18] in TAGS
            if s is homes:
                counts["up two tags" if two else "up others"] += 1
                network.send(frame[:12] + ours + frame[14:] if two else frame)
            elif not two:
                counts["down others"] += 1
                homes.send(frame)
            else:
                counts["down " + outer.hex()] += 1
                if outer == ours:
                    homes.send(frame[:12] + DOT1Q + frame[14:])


def send(args):
    mac = lambda text: bytes.fromhex(text.replace(":", ""))
    outer, inner = map(int, args.vlan.split("."))
    frame = mac(args.dst) + mac(args.src) + bytes.fromhex(args.type) + struct.pack("!HHHH", outer, 0x8100, inner, 0x0800)
    s = port(args.network)
    for _ in range(args.count):
        s.send(frame + b"\x45" + bytes(63))


def main():
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("what", choices=("relay", "send"))
    p.add_argument("--homes")
    p.add_argument("--network", required=True)
    p.add_argument("--type", required=True, help="the outer tag's type, four hex digits")
    p.add_argument("--counts", default="/tmp/old-olt.json")
    p.add_argument("--vlan")
    p.add_argument("--src")
    p.add_argument("--dst")
    p.add_argument("--count", type=int, default=20)
    args = p.parse_args()
    {"relay": relay, "send": send}[args.what](args)


if __name__ == "__main__":
    main()
