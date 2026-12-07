#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Scrapes a running CP's /metrics once (ADR 0044 point 9) from inside
# its network namespace, where the listener binds loopback by default,
# with the pinned Prometheus image (wget and promtool). Prints the
# exposition; with "check", runs `promtool check metrics` over it
# instead and prints what promtool said, failing as promtool fails.
#
#   scrape-cp.sh <cp container> [check]

set -euo pipefail

cp_container=$1
mode=${2:-}
PROM_IMAGE=${PROM_IMAGE:-prom/prometheus:v3.5.0}

body=$(docker run --rm --network "container:$cp_container" --entrypoint wget "$PROM_IMAGE" -qO- http://127.0.0.1:9502/metrics)
if [ "$mode" = check ]; then
  docker run --rm -i --entrypoint promtool "$PROM_IMAGE" check metrics <<<"$body"
else
  printf '%s\n' "$body"
fi
