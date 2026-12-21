#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# The later release of ADR 0128 point 5: a CP built with the
# requestprobe tag, whose restore reads fields of every session's kept
# request that no release has read (internal/cp/pipeline/request.go).
#
#   request-probe.sh in <cp>    the probe build replaces the CP's binary
#   request-probe.sh out <cp>   the binary it replaced goes back
#
# The container is stopped around each copy, as scripts/lab-sync.sh
# does: the image has no shell to rename a running executable. Both
# leave it stopped; the case starts it, so it counts the restore it
# waits for first.

set -euo pipefail
cd "$(dirname "$0")/../.."

op=${1:?in or out}
cp=${2:?the CP container}
keep=.lab/request-probe
mkdir -p "$keep"

case "$op" in
  in)
    CGO_ENABLED=0 go build -tags requestprobe -o "$keep/osvbng-cp.probe" ./cmd/osvbng-cp
    docker stop -t 15 "$cp" >/dev/null
    docker cp "$cp:/usr/bin/osvbng-cp" "$keep/osvbng-cp.$cp"
    docker cp "$keep/osvbng-cp.probe" "$cp:/usr/bin/osvbng-cp"
    ;;
  out)
    # Nothing replaced, or already put back: a case's teardown after a
    # body that got that far.
    if [ ! -f "$keep/osvbng-cp.$cp" ]; then
      echo none
      exit 0
    fi
    docker stop -t 15 "$cp" >/dev/null
    docker cp "$keep/osvbng-cp.$cp" "$cp:/usr/bin/osvbng-cp"
    rm -f "$keep/osvbng-cp.$cp"
    ;;
  *)
    echo "usage: $0 in|out <cp>" >&2
    exit 1
    ;;
esac
