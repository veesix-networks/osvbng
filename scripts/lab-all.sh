#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# The release cycle's suites (ADR 0063 point 5): every suite directory
# under tests/ in order, each run whatever the others did, the failed
# ones listed at the end and the exit code theirs. The hardware hosts'
# own suites are skipped here (tests/23, tests/57 and tests/80 need the X520,
# tests/44, tests/49, tests/55, tests/66 and tests/67 the ConnectX-5;
# tests/55 runs by hand only and tests/66 and tests/67 are hw.yml's leg
# `load`), and tests/60-acceptance, which holds both nodes and is
# hw.yml's leg `acceptance` (context design/m2-acceptance.md);
# the arguments name more to skip. Run by lab.yml after make
# vpp-build and tests/build-images.sh; by hand: make lab-all
# SKIP="21-k3s-install".

set -uo pipefail
cd "$(dirname "$0")/.."

list=
if [ "${1:-}" = --list ]; then
  list=1
  shift
fi
skip=" 23-hw-x520 44-hw-mlx5 49-box-compose 55-scale-mlx5 57-host-packages-x520 60-acceptance 62-hw-lag 66-load-mlx5 67-load-steady 80-host-kvm 82-card-spread 83-vf-queues $* "
# LAB_ONLY names the suites to run, any of them, and nothing is skipped
# then: a failed suite of a cycle is run again alone (ADR 0141 point 3).
# LAB_SHARD is this node's share, "1/2": the suites that are left, in
# order, every other one from its number (lab.yml runs a share on each
# lab node, osvbng #1007). --list prints the share and runs nothing.
# Each suite's verdict is a line of the job's verdicts file
# (scripts/cycle-records.sh), which the workflow turns into records.
only=" ${LAB_ONLY:-} "
shard=${LAB_SHARD:-1/1}
mine=()
at=0
for dir in tests/[0-9][0-9]-*/; do
  suite=$(basename "$dir")
  if [ -n "${LAB_ONLY:-}" ]; then
    case "$only" in *" $suite "*) ;; *) continue ;; esac
  else
    case "$skip" in *" $suite "*) [ -n "$list" ] || echo "lab-all: skipping $suite"; continue ;; esac
  fi
  if [ $((at % ${shard#*/})) = $((${shard%/*} - 1)) ]; then
    mine+=("$suite")
  fi
  at=$((at + 1))
done
if [ -n "$list" ]; then
  [ ${#mine[@]} = 0 ] || printf '%s\n' "${mine[@]}"
  exit 0
fi
verdicts=${CYCLE_VERDICTS:-${RUNNER_TEMP:-tests/out}/cycle-verdicts.txt}
mkdir -p "$(dirname "$verdicts")"
: > "$verdicts"
failed=()
for suite in ${mine[@]+"${mine[@]}"}; do
  echo "lab-all: $suite $(date -u +%H:%M:%S)"
  if make lab suite="$suite"; then
    echo "lab/$suite pass" >> "$verdicts"
  else
    failed+=("$suite")
    echo "lab/$suite fail" >> "$verdicts"
  fi
done
if [ ${#failed[@]} -gt 0 ]; then
  echo "lab-all: failed: ${failed[*]}" >&2
  exit 1
fi
echo "lab-all: every suite green"
