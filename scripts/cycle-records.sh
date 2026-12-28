#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# The release cycle's records (ADR 0141): one file a unit under the
# product's digest, on the branch `cycle-records`, written by lab.yml
# and hw.yml and read by scripts/release-cycle.sh and
# scripts/release-gate.sh through cmd/cycle. This script is the
# branch's plumbing and the steps both workflows share.
#
#   cycle-records.sh fetch <dir>         the branch as a checkout in <dir>
#   cycle-records.sh push <dir> <what>   commit what changed there and push
#   cycle-records.sh verdicts <dir> <file>
#                                        record every line of <file>
#                                        ("leg/suite pass|fail") for HEAD
#   cycle-records.sh run <leg/suite> <command>...
#                                        run a unit's command and write
#                                        its verdict to $CYCLE_VERDICTS
#   cycle-records.sh finish <leg>        a job's last step: record its
#                                        verdicts and set the cycle's
#                                        statuses from the records
#   cycle-records.sh keep <product> <suite>
#                                        keep a lab suite's coverage
#                                        profiles for the ratchet
#   cycle-records.sh profiles <product> <dir>
#                                        put the kept profiles of every
#                                        lab suite back under .cover/lab
#   cycle-records.sh load                steady for a patch release, else full
#
# A workflow needs contents: write to push. Two runs push to the one
# branch, so a push that lost the race is rebased and tried again: the
# files of two runs never collide unless both ran the same unit, where
# the later verdict is the one to keep.

set -euo pipefail
cd "$(dirname "$0")/.."

branch=cycle-records
repo=${GITHUB_REPOSITORY:-veesix-networks/osvbng}
# The kept profiles are the runner's, beside its workspace and outside
# what a checkout cleans.
kept=${OSVBNG_CYCLE_PROFILES:-$HOME/.cache/osvbng-cycle/profiles}
# A job's verdicts, one line a unit, until they are recorded.
verdicts=${CYCLE_VERDICTS:-${RUNNER_TEMP:-tests/out}/cycle-verdicts.txt}
cmd=${1:?usage: cycle-records.sh fetch|push|run|verdicts|finish|keep|profiles|load}

origin() { git remote get-url origin; }

case "$cmd" in
fetch)
  dir=${2:?fetch <dir>}
  rm -rf "$dir"
  if git ls-remote --exit-code --heads "$(origin)" "$branch" >/dev/null 2>&1; then
    git clone -q --depth 1 --branch "$branch" "$(origin)" "$dir"
  else
    # The first record of all: the branch starts empty and apart from
    # main's history.
    git init -q "$dir"
    git -C "$dir" checkout -q --orphan "$branch"
    git -C "$dir" remote add origin "$(origin)"
  fi
  # The workflow's token is the checkout's; the records' clone pushes
  # with the same.
  header=$(git config --get-all http.https://github.com/.extraheader || true)
  [ -z "$header" ] || git -C "$dir" config http.https://github.com/.extraheader "$header"
  ;;
push)
  dir=${2:?push <dir> <what>}
  what=${3:?push <dir> <what>}
  git -C "$dir" add -A
  if git -C "$dir" diff --cached --quiet; then
    echo "cycle-records: nothing to record"
    exit 0
  fi
  git -C "$dir" -c user.name="osvbng cycle" -c user.email="lab@veesix.net" commit -q -m "$what"
  for _ in 1 2 3 4 5; do
    if git -C "$dir" push -q origin "HEAD:$branch"; then
      echo "cycle-records: recorded ($what)"
      exit 0
    fi
    git -C "$dir" fetch -q origin "$branch"
    git -C "$dir" -c user.name="osvbng cycle" -c user.email="lab@veesix.net" rebase -q FETCH_HEAD
  done
  echo "cycle-records: the records could not be pushed" >&2
  exit 1
  ;;
run)
  unit=${2:?run <leg/suite> <command>...}
  shift 2
  rc=0
  "$@" || rc=$?
  verdict=pass
  [ "$rc" = 0 ] || verdict=fail
  echo "$unit $verdict" >> "$verdicts"
  exit "$rc"
  ;;
verdicts)
  dir=${2:?verdicts <dir> <file>}
  file=${3:?verdicts <dir> <file>}
  [ -s "$file" ] || { echo "cycle-records: no verdict in $file"; exit 0; }
  go build -o "$dir/.cycle" ./cmd/cycle
  while read -r unit verdict; do
    [ -n "$unit" ] || continue
    "$dir/.cycle" record -records "$dir/records" -load "$(./scripts/cycle-records.sh load)" \
      -unit "$unit" -verdict "$verdict" -run "${GITHUB_RUN_ID:-by hand}"
  done <"$file"
  rm -f "$dir/.cycle"
  ;;
finish)
  leg=${2:?finish <leg>}
  dir=${RUNNER_TEMP:?finish runs in a workflow}/records
  [ -d "$dir/.git" ] || ./scripts/cycle-records.sh fetch "$dir"
  ./scripts/cycle-records.sh verdicts "$dir" "$verdicts"
  ./scripts/cycle-records.sh push "$dir" "$leg, run ${GITHUB_RUN_ID:?}"
  : > "$verdicts"
  # Every leg's status and the gate, from the records.
  ./scripts/release-gate.sh "$GITHUB_SHA"
  ;;
keep)
  product=${2:?keep <product> <suite>}
  suite=${3:?keep <product> <suite>}
  mkdir -p "$kept/$product"
  for run in .cover/lab/"$suite"-*/; do
    [ -d "$run" ] || continue
    rm -rf "$kept/$product/$(basename "$run")"
    cp -r "$run" "$kept/$product/$(basename "$run")"
  done
  # A product's profiles are of use while its records stand; the
  # products before the last five are gone from the runner.
  ls -1dt "$kept"/*/ 2>/dev/null | tail -n +6 | xargs -r rm -rf
  ;;
profiles)
  product=${2:?profiles <product> <dir>}
  dir=${3:?profiles <product> <dir>}
  mkdir -p "$dir"
  [ -d "$kept/$product" ] || { echo "cycle-records: no profile kept for product $product" >&2; exit 1; }
  for run in "$kept/$product"/*/; do
    [ -d "$dir/$(basename "$run")" ] || cp -r "$run" "$dir/$(basename "$run")"
  done
  ;;
load)
  # As scripts/release-cycle.sh has always read it (ADR 0116 point 2):
  # the Release PR's version against the last release's.
  next=$(gh pr list -R "$repo" --state open --json headRefName,title \
    -q '.[] | select(.headRefName | startswith("release-please--")) | .title' | grep -oE '[0-9]+\.[0-9]+\.[0-9]+' | head -1 || true)
  last=$(gh api "repos/$repo/releases/latest" -q .tag_name 2>/dev/null | grep -oE '[0-9]+\.[0-9]+\.[0-9]+' || true)
  if [ -n "$next" ] && [ -n "$last" ] && [ "${next%.*}" = "${last%.*}" ]; then
    echo steady
  else
    echo full
  fi
  ;;
*)
  echo "cycle-records: $cmd is no command" >&2
  exit 2
  ;;
esac
