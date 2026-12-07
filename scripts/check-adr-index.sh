#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Every ADR file must have a row in context/README.md, and every indexed
# ADR must exist. The context/ workflow depends on the index staying true
# (ADR 0001).

set -euo pipefail
cd "$(dirname "$0")/.."

# context/ is the osvbng-context submodule (ADR 0025) and private, so
# the PR gate does not check it out; osvbng-context's own CI runs this
# check on its content. Locally the submodule is initialized and the
# check runs for real.
if [ ! -f context/README.md ]; then
  echo "adr-check: context submodule not checked out, skipped (osvbng-context CI checks it)"
  exit 0
fi

fail=0
for f in context/decisions/[0-9]*.md; do
  base=$(basename "$f")
  num="${base%%-*}"
  if [ "$num" = "0000" ]; then
    continue
  fi
  if ! grep -q "decisions/$base" context/README.md; then
    echo "missing index row for $base"
    fail=1
  fi
done

while IFS= read -r ref; do
  if [ ! -f "context/$ref" ]; then
    echo "index references missing file $ref"
    fail=1
  fi
done < <(grep -o 'decisions/[0-9a-z.-]*\.md' context/README.md | sort -u)

exit $fail
