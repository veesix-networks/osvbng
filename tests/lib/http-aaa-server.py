#!/usr/bin/env python3
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""The scripted HTTP AAA server of tests/25-http-aaa (research/http-aaa.md
Oracles; design/http-aaa.md The lab): the operator's API written to the
contract, standing in for FreeRADIUS. It serves TLS from the suite's
fixtures, requires the bearer token, answers POST <base>/authenticate
from a replies file keyed by username (an unknown username is a
reject) and POST <base>/accounting with 200 after appending the record
to a file, and logs every document it takes as one line on stdout for
the suite to read:

  AUTH <json>      an authenticate document, as received
  ACCT <json>      an accounting document, as received
  DENY <reason>    a request refused before any document (the token,
                   the path, the body)

  http-aaa-server.py --listen 0.0.0.0:8443 --base /v1 --cert server.pem
      --key server-key.pem --token lab-token --replies replies.json
      --records /tmp/accounting.jsonl
"""

import argparse
import json
import ssl
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


def log(line):
    sys.stdout.write(line + "\n")
    sys.stdout.flush()


class Handler(BaseHTTPRequestHandler):
    server_version = "osvbng-lab-aaa/1"

    def log_message(self, fmt, *args):
        pass

    def _reply(self, status, body):
        data = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_POST(self):
        cfg = self.server.cfg
        if self.headers.get("Authorization") != "Bearer " + cfg.token:
            log("DENY unauthorized " + self.path)
            self.send_response(401)
            self.send_header("WWW-Authenticate", 'Bearer realm="lab"')
            self.send_header("Content-Length", "0")
            self.end_headers()
            return
        if self.headers.get("Content-Type", "").split(";")[0].strip() != "application/json":
            log("DENY content-type " + self.path)
            self._reply(415, {"error": "application/json expected"})
            return
        length = int(self.headers.get("Content-Length", "0"))
        raw = self.rfile.read(length)
        try:
            doc = json.loads(raw)
        except ValueError:
            log("DENY body " + self.path)
            self._reply(400, {"error": "not json"})
            return
        if self.path == cfg.base + "/authenticate":
            log("AUTH " + json.dumps(doc, sort_keys=True))
            reply = cfg.replies.get(doc.get("username", ""), {"version": 1, "accept": False, "reason": "unknown subscriber"})
            self._reply(200, reply)
        elif self.path == cfg.base + "/accounting":
            log("ACCT " + json.dumps(doc, sort_keys=True))
            with open(cfg.records, "a") as f:
                f.write(json.dumps(doc, sort_keys=True) + "\n")
            self._reply(200, {})
        else:
            log("DENY path " + self.path)
            self._reply(404, {"error": "no such resource"})


def main():
    p = argparse.ArgumentParser()
    p.add_argument("--listen", default="0.0.0.0:8443")
    p.add_argument("--base", default="/v1")
    p.add_argument("--cert", required=True)
    p.add_argument("--key", required=True)
    p.add_argument("--token", required=True)
    p.add_argument("--replies", required=True)
    p.add_argument("--records", required=True)
    cfg = p.parse_args()
    with open(cfg.replies) as f:
        cfg.replies = json.load(f)
    host, port = cfg.listen.rsplit(":", 1)
    srv = ThreadingHTTPServer((host, int(port)), Handler)
    srv.cfg = cfg
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    ctx.minimum_version = ssl.TLSVersion.TLSv1_2
    ctx.load_cert_chain(cfg.cert, cfg.key)
    srv.socket = ctx.wrap_socket(srv.socket, server_side=True)
    log("listening on %s base %s" % (cfg.listen, cfg.base))
    srv.serve_forever()


if __name__ == "__main__":
    main()
