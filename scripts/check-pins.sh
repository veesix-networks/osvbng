#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# A submodule pin only moves forward: the commit a change pins is the
# base's pin or a descendant of it. A pin moved back takes merged work
# out of the build without a line of the diff saying so. #563 carried a
# stale vpp pin from its branch and moved it back past the punt classes
# the agent requires; no user plane attached to its dataplane on main
# and the gate, which builds no dataplane, passed it.
#
#   scripts/check-pins.sh [base]     base defaults to origin/main
#
# The submodule's history is fetched into a scratch repository, commits
# only, so the check needs no submodule checked out (the gate has none).

set -euo pipefail
cd "$(dirname "$0")/.."
base=${1:-origin/main}

rc=0
scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT
while read -r _ path; do
  url=$(git config -f .gitmodules --get "submodule.$path.url")
  was=$(git ls-tree "$base" -- "$path" | awk '{print $3}')
  now=$(git ls-tree HEAD -- "$path" | awk '{print $3}')
  if [ -z "$was" ] || [ "$was" = "$now" ]; then
    continue
  fi
  repo="$scratch/$path"
  git init -q --bare "$repo"
  if ! git -C "$repo" fetch -q --filter=tree:0 "$url" "$was" "$now"; then
    echo "pin-check: $path: could not fetch $was and $now from $url" >&2
    rc=1
    continue
  fi
  if ! git -C "$repo" merge-base --is-ancestor "$was" "$now"; then
    echo "pin-check: $path moves from $was to $now, which does not contain it: update the submodule to its main and commit that" >&2
    rc=1
  fi
done < <(git config -f .gitmodules --get-regexp '^submodule\..*\.path$')
[ "$rc" = 0 ] && echo "pin-check: every submodule pin is the base's or ahead of it"
exit $rc
