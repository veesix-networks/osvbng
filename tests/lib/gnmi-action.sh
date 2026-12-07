#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Invokes one operator action on a running CP (ADR 0044 point 8): the
# mi service's Action RPC with the keyed path of the action and its
# input as an RFC 7951 JSON object. grpcurl runs inside the CP
# container's network namespace, as gnmi-get.sh runs gnmic, against the
# loopback plaintext listener the lab CP serves gNMI on; the proto is
# the repo's own (no reflection on the listener). Prints grpcurl's JSON
# answer ({"output": "<the output object as a string>"}); a refused
# action exits non-zero with the status code and message.
#
#   gnmi-action.sh <cp container> <action path> [input json]
#   gnmi-action.sh clab-x-cp '/access/resilience-groups/resilience-group[name=srg-1]/announce'

set -euo pipefail

cp_container=$1
path=$2
input=${3:-}
proto_dir=$(cd "$(dirname "$0")/../../api/proto" && pwd)
GRPCURL_IMAGE=${GRPCURL_IMAGE:-fullstorydev/grpcurl:v1.9.3}
# As gnmi-get.sh: the k3s suite names its port-forward instead.
GNMI_ADDR=${GNMI_ADDR:-127.0.0.1:9339}

body=$(python3 -c 'import json, sys; print(json.dumps({"path": sys.argv[1], "input": sys.argv[2]}))' "$path" "$input")

docker run --rm --network "container:$cp_container" -v "$proto_dir":/proto:ro "$GRPCURL_IMAGE" \
  -plaintext -import-path /proto -proto osvbng/mi/v1/mi.proto -d "$body" \
  "$GNMI_ADDR" osvbng.mi.v1.ManagementService/Action
