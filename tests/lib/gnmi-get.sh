#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Reads one path from a running CP over gNMI (ADR 0044 point 11: the
# lab reads the product's state through gnmic, never through the CP's
# log): a Get of the path with the given type, JSON_IETF, gnmic's own
# JSON output. gnmic runs inside the CP container's network namespace
# because the lab CP listens on loopback in plaintext (the gNMI 3.1
# dev exception), as configure-cp.sh and show-cp.sh do.
#
#   gnmi-get.sh <cp container> <path> [state|operational|config|all]
#   gnmi-get.sh clab-x-cp /system/state/converged state

set -euo pipefail

cp_container=$1
path=$2
type=${3:-state}
GNMIC_IMAGE=${GNMIC_IMAGE:-ghcr.io/openconfig/gnmic:0.49.0}
# The listener inside that namespace; the k3s suite names its
# port-forward to the CP pod's loopback instead.
GNMI_ADDR=${GNMI_ADDR:-127.0.0.1:9339}

docker run --rm --network "container:$cp_container" "$GNMIC_IMAGE" \
  -a "$GNMI_ADDR" --insecure get --type "$type" --path "$path" -e json_ietf
