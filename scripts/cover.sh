#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# The coverage ratchet (ADR 0027). Runs the unit suite with every
# package instrumented, converts any lab profiles found under
# .cover/lab/<run>/ (GOCOVERDIR output of binaries built with -cover),
# and checks or updates coverage-baseline.txt through cmd/covercheck.
# lab.yml runs it with every suite's profile present, both columns
# checked and the bump opened as a PR (ADR 0063). The unit column needs
# no lab and is the pull request gate's (`unit`, osvbng #1007): a drop
# fails the pull request that makes it, where the release cycle used to
# find weeks of them at once.
#
#   scripts/cover.sh          check against the baseline
#   scripts/cover.sh unit     check the unit column alone, whatever lab
#                             profiles the checkout holds
#   scripts/cover.sh update   rewrite the baseline from this run

set -euo pipefail
cd "$(dirname "$0")/.."

mode=${1:-check}
dir=.cover
mkdir -p "$dir"
rm -f "$dir"/unit.out "$dir"/lab-*.out

# -count=1: the profile is the output, a cached pass would measure
# nothing. Test output is kept quiet unless something fails.
# The tests' temporary directories in memory, as `make test` keeps
# them (#970): on a disk every package's journals sync at once.
tests() { go test -count=1 -coverpkg=./... -coverprofile="$dir/unit.out" ./... >"$dir/test.log" 2>&1; }
if [ -d /dev/shm ] && [ -w /dev/shm ]; then
  tmp=$(mktemp -d /dev/shm/oc.XXXXXX)
  trap 'rm -rf "$tmp"' EXIT
  GOTMPDIR="${GOTMPDIR:-${TMPDIR:-/tmp}}" TMPDIR="$tmp" tests && ok=1 || ok=0
else
  tests && ok=1 || ok=0
fi
if [ "$ok" = 0 ]; then
  grep -v '^ok\|no test files' "$dir/test.log"
  exit 1
fi

labs=()
for run in "$dir"/lab/*/; do
  [ "$mode" = unit ] && break
  [ -d "$run" ] || continue
  ls "$run"/covcounters.* >/dev/null 2>&1 || continue
  name=$(basename "$run")
  go tool covdata textfmt -i="$run" -o "$dir/lab-$name.out"
  labs+=(-lab "$dir/lab-$name.out")
done

# The binaries measure themselves: cmd/covercheck by an instrumented
# first run whose verdict is discarded, osvbng-cp and osvbng-up by the
# runs in scripts/cmd-runs.sh. Their counters merge into the unit
# column like a second unit profile.
rm -rf "$dir/self" "$dir/bin" && mkdir -p "$dir/self" "$dir/bin"
go build -cover -o "$dir/bin/" ./cmd/covercheck ./cmd/osvbng-cp ./cmd/osvbng-up ./cmd/yangtree ./cmd/osvbng ./cmd/bundle ./cmd/cycle
GOCOVERDIR="$dir/self" "$dir/bin/covercheck" -unit "$dir/unit.out" "${labs[@]}" >/dev/null 2>&1 || true
GOCOVERDIR="$dir/self" ./scripts/cmd-runs.sh "$dir/bin"
go tool covdata textfmt -i="$dir/self" -o "$dir/self.out"

flags=()
[ "$mode" = update ] && flags+=(-update)
go run ./cmd/covercheck -unit "$dir/unit.out" -unit "$dir/self.out" "${labs[@]}" "${flags[@]}"
