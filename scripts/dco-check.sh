#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# The Developer Certificate of Origin check (ADR 0085 point 6): every
# commit a pull request adds carries "Signed-off-by:" with its author's
# name and email, which `git commit -s` writes. Merge commits are
# skipped, since they add no work of their own. Usage: dco-check.sh
# <base> <head>, the pull request's base and head commits.
set -euo pipefail

base=${1:?usage: dco-check.sh <base> <head>}
head=${2:?usage: dco-check.sh <base> <head>}

missing=0
for c in $(git rev-list --no-merges "$base..$head"); do
  want="Signed-off-by: $(git log -1 --format='%an <%ae>' "$c")"
  if ! git log -1 --format='%(trailers:key=Signed-off-by)' "$c" | grep -qxF "$want"; then
    echo "$(git log -1 --format='%h %s' "$c"): no \"$want\"" >&2
    missing=$((missing + 1))
  fi
done

if [ "$missing" -gt 0 ]; then
  echo "dco-check: $missing commit(s) without the author's sign-off; amend with git commit -s (or git rebase --signoff)" >&2
  exit 1
fi
echo "dco-check: every commit in $base..$head is signed off by its author"
