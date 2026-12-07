#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Reads the scripted AAA server's accounting records out of its
# container (one JSON document per line, tests/lib/http-aaa-server.py)
# and answers one question about them (the Robot keywords AAA Record
# Count, Max and Last call it).
#
#   http-aaa-records.sh <container> <file> count <event>
#   http-aaa-records.sh <container> <file> max <field>
#   http-aaa-records.sh <container> <file> last <event> <field>
#   http-aaa-records.sh <container> <file> last-for <acct_session_id> <event> <field>

set -euo pipefail
container=$1 file=$2 op=$3; shift 3
records=$(docker exec "$container" sh -c "cat $file 2>/dev/null" || true)
# The records go in on stdin, the program as -c: a heredoc on stdin
# would be read as the records.
read -r -d '' program <<'EOF' || true
import json, sys
op, args = sys.argv[1], sys.argv[2:]
docs = [json.loads(l) for l in sys.stdin if l.strip()]
if op == "count":
    print(sum(1 for d in docs if d.get("event") == args[0]))
elif op == "max":
    print(max([d.get(args[0], 0) or 0 for d in docs] + [0]))
elif op == "last":
    v = ""
    for d in docs:
        if d.get("event") == args[0]:
            v = d.get(args[1], "")
    print(v)
elif op == "last-for":
    v = ""
    for d in docs:
        if d.get("acct_session_id") == args[0] and d.get("event") == args[1]:
            v = d.get(args[2], "")
    print(v)
else:
    sys.exit("http-aaa-records.sh: unknown op " + op)
EOF
printf '%s\n' "$records" | python3 -I -c "$program" "$op" "$@"
