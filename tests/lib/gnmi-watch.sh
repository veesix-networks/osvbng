#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Watches one path on a running CP over gNMI (ADR 0044 point 11): a
# STREAM subscription in ON_CHANGE mode, gnmic's JSON output appended
# to a file until the container named is stopped. gnmic runs inside
# the CP container's network namespace, as gnmi-get.sh does. The
# container is named so the suite can stop it (docker stop <name>);
# the client's exit flushes nothing, so the file is read after the
# stop. gnmi-updates.py lists what it wrote.
#
# With a sample interval as the fifth argument the subscription is
# SAMPLE at that interval instead (#579, the osvbng-show origin).
#
#   gnmi-watch.sh <cp container> <path> <file> <name> [sample interval]
#   gnmi-watch.sh clab-x-cp /subscriber-management/subscribers /tmp/w.json w1

set -euo pipefail

cp_container=$1
path=$2
file=$3
name=$4
sample=${5:-}
GNMIC_IMAGE=${GNMIC_IMAGE:-ghcr.io/openconfig/gnmic:0.49.0}

mode=(--stream-mode on-change)
if [ -n "$sample" ]; then
  mode=(--stream-mode sample --sample-interval "$sample")
fi

exec docker run --rm --name "$name" --network "container:$cp_container" "$GNMIC_IMAGE" \
  -a 127.0.0.1:9339 --insecure subscribe --mode stream "${mode[@]}" --path "$path" -e json_ietf --format json >"$file" 2>"$file.err"
