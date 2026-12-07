#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Requirement ledgers (ADR 0024) are the mechanical half of "research
# before code": every row is a MUST or SHOULD from a spec, and a row
# marked done must name the test that proves it. This check fails CI
# when a ledger lies by shape: a done row without evidence, evidence
# naming a Go test that does not exist, a status outside the allowed
# set, or an id defined twice across all ledgers.
#
# Ledger shape, in any context/research or context/design markdown:
#   ## Requirement ledger
#   | Id | Requirement | Source | Status | Evidence |
# Rows of the template file itself are ignored.

set -euo pipefail

# Trim with parameter expansion, not xargs: an apostrophe in a cell
# ("the agent's") is an unmatched quote to xargs.
trim() { local s="$1"; s="${s#"${s%%[![:space:]]*}"}"; s="${s%"${s##*[![:space:]]}"}"; printf "%s" "$s"; }
cd "$(dirname "$0")/.."

# Same stance as check-adr-index.sh: the ledgers live in the private
# context submodule, which the PR gate does not check out. osvbng-context's
# CI checks the ledger shape; only this tree can also verify that the
# Go tests a ledger names exist, which it does whenever the submodule
# is initialized.
if [ ! -f context/README.md ]; then
  echo "ledger-check: context submodule not checked out, skipped (osvbng-context CI checks the shape)"
  exit 0
fi

fail=0
declare -A seen
# Counted by hand: expanding an empty associative array trips set -u on
# the bash this box runs, and a tree with no ledgers yet is the normal
# state until the first research note lands.
n_reqs=0
ledger_files=""

while IFS= read -r file; do
  ledger_files="$ledger_files $file"
  in_ledger=0
  while IFS= read -r line; do
    case "$line" in
      "## Requirement ledger"*) in_ledger=1; continue ;;
      "## "*) in_ledger=0; continue ;;
    esac
    [ "$in_ledger" = 1 ] || continue
    [[ "$line" == "|"* ]] || continue
    # Split on pipes; cells are trimmed. Header and separator rows are
    # recognised by their first cell.
    IFS='|' read -r _ id req src status evidence _ <<<"$line"
    id=$(trim "$id"); status=$(trim "$status")
    evidence=$(trim "$evidence")
    case "$id" in Id|---|"") continue ;; esac
    if [ -n "${seen[$id]:-}" ]; then
      echo "$file: ledger id $id already defined in ${seen[$id]}"
      fail=1
    fi
    seen[$id]=$file
    n_reqs=$((n_reqs + 1))
    case "$status" in
      open|done|deferred|n/a) ;;
      *) echo "$file: $id has status '$status' (allowed: open, done, deferred, n/a)"; fail=1 ;;
    esac
    if [ "$status" != open ] && { [ -z "$evidence" ] || [ "$evidence" = "-" ]; }; then
      echo "$file: $id is $status with no evidence"
      fail=1
    fi
    # Every Go test the evidence names must exist somewhere in the tree.
    for t in $(echo "$evidence" | grep -o 'Test[A-Za-z0-9_]*' || true); do
      if ! grep -rq "func $t(" --include='*_test.go' . ; then
        echo "$file: $id names $t, which is not a Go test in this tree"
        fail=1
      fi
    done
  done < "$file"
done < <(grep -l '^## Requirement ledger' context/research/*.md context/design/*.md 2>/dev/null \
         | grep -v '0000-research-note-template.md' || true)

if [ "$fail" = 0 ]; then
  n_files=$(echo $ledger_files | wc -w)
  echo "ledger-check: $n_reqs requirements across $n_files ledgers, all well formed"
fi
exit $fail
