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
#   cycle-records.sh keep <suite> <dir>  a lab suite's coverage profiles
#                                        into <dir>, which the run uploads
#   cycle-records.sh profiles <records dir> <dir>
#                                        the profiles of every lab suite
#                                        with a passing record, fetched
#                                        from the runs that gave them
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
  # A dispatched run does not repeat a unit whose record stands (ADR
  # 0141): the load leg's steps are fixed in hw.yml, so a rerun of the
  # leg for one suite would otherwise repeat the two that passed. The
  # record is of this checkout's product and suite, so a branch that
  # changed either runs. A pull request's run always does.
  if [ "${GITHUB_EVENT_NAME:-}" = workflow_dispatch ]; then
    dir=${RUNNER_TEMP:?run skips in a workflow}/records
    [ -d "$dir/.git" ] || ./scripts/cycle-records.sh fetch "$dir"
    load=$(./scripts/cycle-records.sh load)
    # A suite that is no unit of the cycle has no record to stand.
    if go run ./cmd/cycle units -load "$load" | grep -q "^$unit " &&
      ! go run ./cmd/cycle missing -records "$dir/records" -load "$load" | grep -qxF "$unit"; then
      echo "cycle-records: $unit has a passing record of this product and suite, and is not run again"
      exit 0
    fi
  fi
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
  suite=${2:?keep <suite> <dir>}
  dir=${3:?keep <suite> <dir>}
  mkdir -p "$dir"
  for run in .cover/lab/"$suite"-*/; do
    [ -d "$run" ] || continue
    rm -rf "$dir/$(basename "$run")"
    cp -r "$run" "$dir/$(basename "$run")"
  done
  ;;
profiles)
  records=${2:?profiles <records dir> <dir>}
  dir=${3:?profiles <records dir> <dir>}
  product=$(go run ./cmd/cycle product)
  mkdir -p "$dir"
  got=$(mktemp -d)
  # Each passing lab record names the run that gave it, and that
  # run's artifacts hold the suite's profiles.
  for record in "$records/records/$product"/lab__*.json; do
    [ -f "$record" ] || continue
    read -r suite run pass < <(python3 -I -c 'import json, sys; r = json.load(open(sys.argv[1])); print(r["suite"], r["run"], r["pass"])' "$record")
    [ "$pass" = True ] && [ "$suite" != ratchet ] || continue
    if [ ! -d "$got/$run" ]; then
      gh run download "$run" -R "$repo" -p 'lab-profiles-*' -D "$got/$run" >/dev/null
    fi
    # A suite with no instrumented process of ours has no profile
    # (tests/21-k3s-install runs the release's images): none is kept
    # and none is missed. A profile that should have been there and
    # is not shows as the drop it causes in the full column.
    for kept in "$got/$run"/*/"$suite"-*/; do
      [ -d "$kept" ] || continue
      cp -r "$kept" "$dir/$(basename "$kept")"
    done
  done
  rm -rf "$got"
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
