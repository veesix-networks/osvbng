#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Pushes a configuration document into a running CP over gNMI, the way
# an operator or controller would (ADR 0019): one Set with the whole
# tree as a JSON update on the root. gnmic runs inside the CP
# container's network namespace because the lab CP listens on loopback
# in plaintext (the gNMI 3.1 dev exception). With --delete it is one
# Set deleting the path instead. With --acknowledge the Set carries
# the impact acknowledgement (ADR 0022, CFG-45): the mi SetOptions
# extension (api/proto/osvbng/mi/v1/mi.proto) as gNMI's experimental
# registered extension, which gnmic only sends from a prototext
# request, so the request is written as one.
#
#   configure-cp.sh <cp container> <config.json>
#   configure-cp.sh <cp container> --delete <path> [<path> ...]
#   configure-cp.sh <cp container> --acknowledge <impact class> <config.json>
#   configure-cp.sh <cp container> --acknowledge <impact class> --delete <path>

set -euo pipefail

cp_container=$1
GNMIC_IMAGE=${GNMIC_IMAGE:-ghcr.io/openconfig/gnmic:0.49.0}

if [ "$2" = "--delete" ]; then
  # Every path given is deleted in the one Set, so the one commit: a
  # member leaves its group with its port (ADR 0149).
  deletes=()
  for path in "${@:3}"; do
    deletes+=(--delete "$path")
  done
  docker run --rm --network "container:$cp_container" "$GNMIC_IMAGE" \
    -a 127.0.0.1:9339 --insecure set "${deletes[@]}" >/dev/null
  exit 0
fi

if [ "$2" = "--acknowledge" ]; then
  request=$(mktemp)
  trap 'rm -f "$request"' EXIT
  # SetOptions{acknowledge_impact: [class]} is field 1, wire type 2:
  # the tag octet 0x0a, the length, the class. json_val is what
  # --update-file sends.
  python3 -I - "${@:3}" >"$request" <<'EOF'
import re, sys
cls, path = sys.argv[1], sys.argv[-1]
def esc(b):
    return "".join(chr(c) if 32 <= c < 127 and c not in (34, 92) else "\\%03o" % c for c in b)
msg = bytes([0x0A, len(cls)]) + cls.encode()
if sys.argv[2] == "--delete":
    elems = ""
    for name, keys in re.findall(r"/([^/\[]+)((?:\[[^\]]*\])*)", path):
        elems += ' elem { name: "%s"' % name
        for k, v in re.findall(r"\[([^=]+)=([^\]]*)\]", keys):
            elems += ' key { key: "%s" value: "%s" }' % (k, v)
        elems += " }"
    print("delete {%s }" % elems)
else:
    print('update { path { } val { json_val: "%s" } }' % esc(open(path, "rb").read()))
print('extension { registered_ext { id: EID_EXPERIMENTAL msg: "%s" } }' % esc(msg))
EOF
  chmod 644 "$request"
  docker run --rm --network "container:$cp_container" -v "$request":/request.txt:ro "$GNMIC_IMAGE" \
    -a 127.0.0.1:9339 --insecure set --set-proto-request-file /request.txt >/dev/null
  exit 0
fi

config=$(readlink -f "$2")
docker run --rm --network "container:$cp_container" -v "$config":/config.json:ro "$GNMIC_IMAGE" \
  -a 127.0.0.1:9339 --insecure set --update-path / --update-file /config.json >/dev/null
