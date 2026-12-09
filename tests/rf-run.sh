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
# One holder of the host at a time (scripts/host-claim.sh): a suite run
# holds it while it runs, a kept lab until `make lab-down`. A host held
# by another checkout ends the run here, naming the holder, before
# anything of that lab is touched.
kind=running
[ -n "${KEEP_LAB:-}" ] && kind=standing
claimed=0
"$script_dir/../scripts/host-claim.sh" take "lab $name" "$kind" || claimed=$?
case "$claimed" in
  0 | 3) ;;
  *) exit 1 ;;
esac
rc=0
"$script_dir/.venv/bin/robot" \
  --consolecolors on \
  -r none \
  -l "$out_dir/$name-log" \
  --output "$out_dir/$name-out.xml" \
  "$@" \
  "$suite" || rc=$?
# Released only by the run that took it: a suite run inside a job or
# beside a checkout's standing lab leaves that claim where it was.
[ "$claimed" = 0 ] && "$script_dir/../scripts/host-claim.sh" release
exit "$rc"
