# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""Send raw Ethernet frames with a given tag stack (tests/23-hw-x520).

    raw-frames.py <ifname> <dst-mac> <src-mac> <tags> <count>

<tags> is a comma separated stack, outermost first, each tpid:vid in
hex and decimal ("8100:101,8100:5", "88a8:300,8100:400"); empty sends
an untagged frame. The payload is a local experimental ethertype
(0x88b5, IEEE 802 local experimental) so nothing on the path acts on
it: the suite counts what reaches the UP's sub-interfaces to prove what
the VF's filter passes and drops.
"""

import socket
import struct
import sys


def main():
    ifname, dst, src, tags, count = sys.argv[1:6]
    frame = bytes.fromhex(dst.replace(":", "")) + bytes.fromhex(src.replace(":", ""))
    for tag in filter(None, tags.split(",")):
        tpid, vid = tag.split(":")
        frame += struct.pack("!HH", int(tpid, 16), int(vid))
    frame += struct.pack("!H", 0x88B5) + b"osvbng-hw-x520".ljust(46, b"\0")
    s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW)
    s.bind((ifname, 0))
    for _ in range(int(count)):
        s.send(frame)


if __name__ == "__main__":
    main()
