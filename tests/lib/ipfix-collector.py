#!/usr/bin/env python3
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""An IPFIX collector for the CGNAT labs (tests/41-cgnat-ipfix,
tests/42-cgnat-standalone; rfc7011, rfc8158; design/cgnat.md, the
fourth section's "The lab"): listens on UDP or TCP, learns the templates
from the Template and Options Template Sets of the stream (rfc7011 3.4.1,
3.4.2, 8), decodes every data record against them (3.4.3; the Veesix
elements under PEN 66471 by `66471/<id>`, variable-length strings per
7), and appends one JSON line per message to the output file:

  {"message": N, "transport": "udp", "version": 10, "length": L,
   "export_time": T, "sequence": S, "domain": D, "templates": [ids],
   "records": [{"template": 256, "natEvent": 16, ...}, ...]}

A message with a data set whose template the collector does not hold yet
is kept and logged, with "held": true, once the template arrives
(rfc7011 9: a Collecting Process MAY buffer such records; over UDP the
first datagrams to a new neighbour can arrive in another order than they
left, 10.3). The lines of a UDP log are therefore in arrival order,
which is the export order only by the header's sequence.

Standard library only, as the other lab tools. A field is named by its
IANA name when the collector knows it (the elements of rfc8158's
templates), else by its id.

  ipfix-collector.py --udp 4739 --out /tmp/udp.jsonl
  ipfix-collector.py --tcp 4739 --out /tmp/tcp.jsonl
"""

import argparse
import json
import socket
import struct
import sys
import time

NAMES = {
    4: "protocolIdentifier",
    8: "sourceIPv4Address",
    225: "postNATSourceIPv4Address",
    230: "natEvent",
    283: "natPoolID",
    323: "observationTimeMilliseconds",
    361: "portRangeStart",
    362: "portRangeEnd",
    463: "natInstanceID",
    466: "natQuotaExceededEvent",
    473: "maxEntriesPerUser",
    "66471/1": "natInsideNetworkInstance",
    "66471/2": "natDeterministicInsidePrefixes",
    "66471/3": "natDeterministicOutsidePrefixes",
    "66471/4": "natDeterministicDynamicFactor",
    "66471/5": "natDeterministicMaxPorts",
    "66471/6": "natDeterministicAlgorithm",
    "66471/7": "natDeterministicReservedPorts",
}

ADDRESSES = {8, 225}


class Collector:
    def __init__(self, out, transport):
        self.out = out
        self.transport = transport
        self.templates = {}
        self.n = 0
        # Messages holding a data set whose template has not arrived.
        self.held = []

    def message(self, data):
        self.n += 1
        if len(data) < 16:
            self.emit({"message": self.n, "error": "short message", "length": len(data)})
            return
        version, length, export_time, sequence, domain = struct.unpack("!HHIII", data[:16])
        msg = {"message": self.n, "transport": self.transport, "version": version, "length": length,
               "export_time": export_time, "sequence": sequence, "domain": domain,
               "templates": [], "records": [], "received": time.time()}
        off = 16
        while off + 4 <= length:
            set_id, set_len = struct.unpack("!HH", data[off:off + 4])
            body = data[off + 4:off + set_len]
            if set_id in (2, 3):
                self.templates_from(body, set_id == 3, msg)
            elif set_id >= 256:
                self.records_from(set_id, body, msg)
            else:
                msg.setdefault("unknown_sets", []).append(set_id)
            off += set_len
        if msg.get("pending"):
            self.held.append(msg)
            return
        self.emit(msg)
        if msg["templates"]:
            self.release()

    def release(self):
        """Decode and log the held messages whose templates are known now."""
        still = []
        for msg in self.held:
            pending, msg["pending"] = msg["pending"], []
            for tid, body in pending:
                self.records_from(tid, body, msg)
            if msg["pending"]:
                still.append(msg)
                continue
            del msg["pending"]
            msg["held"] = True
            self.emit(msg)
        self.held = still

    def templates_from(self, body, options, msg):
        while len(body) >= 4:
            tid, count = struct.unpack("!HH", body[:4])
            body = body[4:]
            scope = 0
            if options:
                scope = struct.unpack("!H", body[:2])[0]
                body = body[2:]
            fields = []
            for _ in range(count):
                raw_id, flen = struct.unpack("!HH", body[:4])
                body = body[4:]
                enterprise = None
                if raw_id & 0x8000:
                    enterprise = struct.unpack("!I", body[:4])[0]
                    body = body[4:]
                fields.append((raw_id & 0x7FFF, flen, enterprise))
            self.templates[tid] = {"fields": fields, "scope": scope}
            msg["templates"].append(tid)

    def records_from(self, tid, body, msg):
        tmpl = self.templates.get(tid)
        if tmpl is None:
            msg.setdefault("pending", []).append((tid, body))
            return
        while body:
            rec = {"template": tid}
            for fid, flen, enterprise in tmpl["fields"]:
                if flen == 65535:
                    n = body[0]
                    val, body = body[1:1 + n], body[1 + n:]
                    value = val.decode("utf-8", "replace")
                else:
                    val, body = body[:flen], body[flen:]
                    if enterprise is None and fid in ADDRESSES:
                        value = ".".join(str(b) for b in val)
                    else:
                        value = int.from_bytes(val, "big")
                key = f"{enterprise}/{fid}" if enterprise is not None else fid
                rec[NAMES.get(key, str(key))] = value
            msg["records"].append(rec)

    def emit(self, obj):
        self.out.write(json.dumps(obj) + "\n")
        self.out.flush()


def serve_udp(port, collector):
    s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.bind(("0.0.0.0", port))
    while True:
        data, _ = s.recvfrom(65535)
        collector.message(data)


def serve_tcp(port, collector):
    ln = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    ln.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    ln.bind(("0.0.0.0", port))
    ln.listen(4)
    while True:
        conn, _ = ln.accept()
        collector.emit({"connection": "accepted", "received": time.time()})
        buf = b""
        try:
            while True:
                chunk = conn.recv(65535)
                if not chunk:
                    break
                buf += chunk
                # rfc7011 10.4.3: the header's length separates the
                # messages of the stream.
                while len(buf) >= 16:
                    length = struct.unpack("!H", buf[2:4])[0]
                    if length < 16 or len(buf) < length:
                        break
                    collector.message(buf[:length])
                    buf = buf[length:]
        finally:
            conn.close()
            collector.emit({"connection": "closed", "received": time.time()})


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--udp", type=int)
    p.add_argument("--tcp", type=int)
    p.add_argument("--out", required=True)
    a = p.parse_args()
    with open(a.out, "a", buffering=1) as out:
        if a.udp:
            serve_udp(a.udp, Collector(out, "udp"))
        elif a.tcp:
            serve_tcp(a.tcp, Collector(out, "tcp"))
        else:
            sys.exit("one of --udp or --tcp")


if __name__ == "__main__":
    main()
