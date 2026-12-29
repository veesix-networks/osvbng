#!/usr/bin/env python3
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""Send one DHCPv6 Renew or Release by unicast from a routed interface,
as a client that honours the Server Unicast option does (rfc8415 18.2.4,
18.2.7, 21.12; osvbng ADR 0145).

    dhcp6-unicast.py --iface ppp0 --duid-file /var/lib/dhcpv6/dhcp6c_duid \
        --server 2001:db8:fe:4::2 --server-duid <hex> renew --na-addr <address>

It speaks for a client that is already bound on the interface, by
dhcp6c: the Client Identifier is the DUID dhcp6c keeps (its file is the
length as a 16 bit integer in the host's order, then the DUID), and the
IA_NA is IAID 1 with the address named. The datagram leaves from that
address, the leased one, to the server's own on port 547.

dhcp6c holds port 546 on the interface, so the server's Reply is its to
receive and this sends from another port and waits for nothing. What
the message did is read where it arrived: the server's log and the
session.
"""

import argparse
import ipaddress
import json
import random
import socket
import struct
import sys

TYPES = {"renew": 5, "release": 8}
OPT_CLIENTID, OPT_SERVERID, OPT_IA_NA, OPT_IAADDR, OPT_ELAPSED = 1, 2, 3, 5, 8


def option(code, data):
    return struct.pack("!HH", code, len(data)) + data


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--iface", required=True)
    p.add_argument("--duid-file", required=True, help="dhcp6c's DUID file")
    p.add_argument("--server", required=True, help="the server's own address, the destination")
    p.add_argument("--server-duid", required=True, help="the Server Identifier as hex")
    p.add_argument("--iaid", type=int, default=1)
    p.add_argument("--count", type=int, default=1, help="how many times the message is sent")
    p.add_argument("command", choices=sorted(TYPES))
    p.add_argument("--na-addr", required=True, help="the leased address: the IA Address and the source")
    a = p.parse_args()

    raw = open(a.duid_file, "rb").read()
    (length,) = struct.unpack("=H", raw[:2])
    duid = raw[2:2 + length]
    address = ipaddress.ip_address(a.na_addr)
    ia = struct.pack("!III", a.iaid, 0, 0) + option(OPT_IAADDR, address.packed + struct.pack("!II", 0, 0))
    xid = random.randint(1, 0xFFFFFF)
    msg = bytes([TYPES[a.command]]) + xid.to_bytes(3, "big")
    msg += option(OPT_CLIENTID, duid) + option(OPT_SERVERID, bytes.fromhex(a.server_duid))
    msg += option(OPT_ELAPSED, b"\x00\x00") + option(OPT_IA_NA, ia)

    s = socket.socket(socket.AF_INET6, socket.SOCK_DGRAM)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_BINDTODEVICE, a.iface.encode())
    s.bind((a.na_addr, 0))
    for _ in range(a.count):
        s.sendto(msg, (a.server, 547))
    json.dump({"sent": a.count, "type": a.command, "xid": xid, "src": a.na_addr, "dst": a.server, "duid": duid.hex()}, sys.stdout)
    print()


if __name__ == "__main__":
    main()
