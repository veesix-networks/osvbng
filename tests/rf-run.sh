#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Runs one Robot Framework lab suite, v0-style (testing-strategy layer
# 3): robot from a local venv under tests/.venv, log and output under
# tests/out. Local only, never hosted CI (CLAUDE.md minutes policy).
#
#   tests/rf-run.sh tests/03-srg-switchover [robot args]
#   make lab suite=03-srg-switchover
#
# --keep (or KEEP_LAB=1 in the environment) is the standing lab of ADR
# 0063: the shared keywords leave the topology up at the end, and a
# later run on the standing lab skips the deploy, the CP data wipe,
# the coverage reset and harvest and the suite-level teardown, so one
# case runs alone (make lab-up, lab-case, lab-down).

set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
out_dir="$script_dir/out"

if [ -z "${1:-}" ]; then
  echo "usage: $0 <suite directory> [--keep] [robot args]" >&2
  exit 1
fi
suite=$1
shift
args=()
for arg in "$@"; do
  case "$arg" in
    --keep) export KEEP_LAB=1 ;;
    *) args+=("$arg") ;;
  esac
done
set -- "${args[@]+"${args[@]}"}"

mkdir -p "$out_dir"
# ncclient is the NETCONF suite's oracle (ADR 0061 point 14), pinned
# beside robotframework; a venv from before it gains it on the next run.
if [ ! -x "$script_dir/.venv/bin/robot" ]; then
  echo "creating $script_dir/.venv"
  python3 -m venv "$script_dir/.venv"
  "$script_dir/.venv/bin/pip" install -q robotframework==7.4.1 ncclient==0.7.1
elif ! "$script_dir/.venv/bin/python" -c 'import ncclient' 2>/dev/null; then
  "$script_dir/.venv/bin/pip" install -q ncclient==0.7.1
fi

name=$(basename "$suite")
exec "$script_dir/.venv/bin/robot" \
  --consolecolors on \
  -r none \
  -l "$out_dir/$name-log" \
  --output "$out_dir/$name-out.xml" \
  "$@" \
  "$suite"
