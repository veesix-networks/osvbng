#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Captures one window of a binary's profiles from its -profile-listen
# (internal/profiling): the block and mutex profiles as deltas over the
# window and a CPU profile beside them, each also rendered as a pprof
# top table. The lab keyword's implementation detail; the storm suite
# reads the tables (design/cp-performance-and-logging.md, Measurement).
#
#   fetch-profiles.sh <container> <port> <seconds> <out dir> <name>

set -euo pipefail

container=$1
port=$2
seconds=$3
out=$4
name=$5

ip=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$container")
base="http://$ip:$port/debug/pprof"
mkdir -p "$out"
for p in block mutex profile; do
  curl -sf -o "$out/$name-$p.pb.gz" "$base/$p?seconds=$seconds" &
done
wait
for p in block mutex profile; do
  go tool pprof -top -nodecount=25 "$out/$name-$p.pb.gz" > "$out/$name-$p.txt" 2>&1 || true
done
