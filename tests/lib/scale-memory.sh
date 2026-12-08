#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# One memory sample of a box for tests/55-scale-mlx5, as JSON: each
# program's resident set in KiB (docker top reads it from the host's
# /proc, so a distroless image needs no shell), Redis's own count of the
# bytes its data holds, and the CP journal's bytes on disk.
# Usage: scale-memory.sh <cp container> <redis container> <up container>
set -euo pipefail

cp=$1 redis=$2 up=$3

# The resident sets of a container's processes whose command matches,
# summed, in KiB.
rss() {
  docker top "$1" -o pid,rss,comm | awk -v want="$2" 'NR > 1 && $3 ~ want { s += $2 } END { print s + 0 }'
}

# A CP whose /data is no volume (a tmpfs, to tell the disk from the
# code) has no host path to measure: its journal reads 0.
src=$(docker inspect -f '{{range .Mounts}}{{if eq .Destination "/data"}}{{.Source}}{{end}}{{end}}' "$cp")
if [ -n "$src" ]; then
  journal=$(sudo du -sb "$src" | cut -f1)
else
  journal=0
fi
redis_used=$(docker exec "$redis" redis-cli INFO memory | awk -F: '/^used_memory:/ { print $2 + 0 }')

printf '{"cp_kib": %d, "redis_kib": %d, "redis_used_bytes": %d, "agent_kib": %d, "vpp_kib": %d, "frr_kib": %d, "journal_bytes": %d}\n' \
  "$(rss "$cp" .)" "$(rss "$redis" .)" "$redis_used" \
  "$(rss "$up" '^osvbng-up$')" "$(rss "$up" '^vpp')" "$(rss "$up" '(zebra|bgpd|ospfd|ospf6d|ldpd|mgmtd|staticd|watchfrr)')" \
  "$journal"
