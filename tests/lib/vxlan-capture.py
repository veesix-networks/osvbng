# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Reads `tcpdump -nn -x` of VXLAN over IPv4 on stdin and prints a JSON
# list with each frame's VNI, VXLAN flags, outer UDP source port and
# checksum and outer DF bit (tests/51-vxlan-access, rfc7348 4.3 and 5). tcpdump -x
# prints from the IP header on, so offset 0 is the outer IPv4 header.
import json
import sys


def frames(lines):
    current = None
    for line in lines:
        if not line.startswith("\t"):
            if current:
                yield bytes.fromhex("".join(current))
            current = [] if " IP " in line else None
            continue
        if current is not None:
            current.extend(line.split(":", 1)[1].split())
    if current:
        yield bytes.fromhex("".join(current))


out = []
for raw in frames(sys.stdin):
    ihl = (raw[0] & 0x0F) * 4
    udp = raw[ihl:ihl + 8]
    vx = raw[ihl + 8:ihl + 16]
    if len(vx) < 8:
        continue
    out.append({
        "df": bool(raw[6] & 0x40),
        "sport": int.from_bytes(udp[0:2], "big"),
        "csum": int.from_bytes(udp[6:8], "big"),
        "flags": vx[0],
        "vni": int.from_bytes(vx[4:7], "big"),
    })
print(json.dumps(out))
