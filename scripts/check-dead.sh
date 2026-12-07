#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Dead code never merges (ADR 0027). deadcode reports functions no
# main package reaches; tests are not roots, because a function only a
# test calls is dead product code that would otherwise count as
# covered. staticcheck U1000 adds unused unexported identifiers of
# every kind. deadcode exits 0 with findings, so its output is the
# verdict.

set -euo pipefail
cd "$(dirname "$0")/.."

fail=0
findings=$(deadcode ./...)
if [ -n "$findings" ]; then
  echo "$findings"
  fail=1
fi
staticcheck -checks U1000 ./... || fail=1
exit $fail
