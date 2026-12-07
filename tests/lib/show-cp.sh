#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Reads one on-demand routing show from a running CP over gNMI (ADR
# 0038 point 8): a Get of one path on the osvbng-show origin, which the
# CP answers by asking the UP's routing stack; the value is the stack's
# own JSON. gnmic runs inside the CP container's network namespace, as
# configure-cp.sh does. Prints gnmic's JSON output.
#
#   show-cp.sh <cp container> <show> <user-plane> [network-instance]
#   show-cp.sh clab-x-cp bgp-summary up-lab-1

set -euo pipefail

cp_container=$1
show=$2
up=$3
instance=${4:-}
GNMIC_IMAGE=${GNMIC_IMAGE:-ghcr.io/openconfig/gnmic:0.49.0}

path="osvbng-show:/$show[user-plane=$up]"
if [ -n "$instance" ]; then
  path="osvbng-show:/$show[user-plane=$up][network-instance=$instance]"
fi

docker run --rm --network "container:$cp_container" "$GNMIC_IMAGE" \
  -a 127.0.0.1:9339 --insecure get --path "$path" -e json_ietf
