#!/usr/bin/env python3
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""Send one PADT as a PPPoE client (tests/45-l2tp-lac).

    pppoe-padt.py <ifname> <src-mac> <dst-mac> <session-id> [<vlans>]

blaster ends a session with an LCP Terminate-Request first, and on a
session a LAC has handed off that request is bridged to the LNS, which
answers it with a CDN: the LAC never sees the client's PADT as the
first event. This sends the PADT alone, which rfc2516 5.5 allows a
host ("the PADT MAY be used when PPP can not be used").

The frame is rfc2516 section 4 and 5.5: ETHER_TYPE 0x8863, VER 1 and
TYPE 1, CODE 0xa7, the SESSION_ID of the session to terminate, LENGTH
0 ("No TAGs are required"), to the AC's unicast address. <vlans> is
the circuit's tags, outer first ("100.7"), each 802.1Q with TPID
0x8100 as tests/lib/nd-client.py frames them. Raw sockets only (the
blaster image has python3 and no scapy).
"""

import socket
import struct
import sys

ETH_P_8021Q = 0x8100
ETH_P_PPPOE_DISCOVERY = 0x8863
PADT = 0xA7


def main():
    ifname, src, dst, session_id = sys.argv[1:5]
    vlans = sys.argv[5] if len(sys.argv) > 5 else ""
    frame = bytes.fromhex(dst.replace(":", "")) + bytes.fromhex(src.replace(":", ""))
    for vid in filter(None, vlans.split(".")):
        frame += struct.pack("!HH", ETH_P_8021Q, int(vid))
    frame += struct.pack("!HBBHH", ETH_P_PPPOE_DISCOVERY, 0x11, PADT, int(session_id), 0)
    # The minimum Ethernet payload: the veth carries a short frame, a
    # real port would not.
    frame = frame.ljust(60, b"\0")
    s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW)
    s.bind((ifname, 0))
    s.send(frame)


if __name__ == "__main__":
    main()
