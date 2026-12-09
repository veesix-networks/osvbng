#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Starts the release cycle on the Release PR's branch: every suite on
# the dev box and each hardware host's own. Their results land on the
# Release PR's last commit as `release-cycle`, `release-cycle/hw-x520`
# and `release-cycle/hw-mlx5`, and `release-gate` follows them
# (scripts/release-gate.sh); the Release PR merges when it is green. A
# commit that reaches main afterwards moves the Release PR, and the
# cycle is run again on what will be released.
#
#   make release-cycle            the Release PR's branch
#   make release-cycle ref=main   any other ref, to see where main stands

set -euo pipefail

repo=${GITHUB_REPOSITORY:-veesix-networks/osvbng}
ref=${1:-}
if [ -z "$ref" ]; then
  ref=$(gh pr list -R "$repo" --state open --json headRefName -q '.[] | select(.headRefName | startswith("release-please--")) | .headRefName' | head -1)
  [ -n "$ref" ] || { echo "no Release PR is open; name a ref: make release-cycle ref=main" >&2; exit 1; }
fi
gh workflow run nightly.yml -R "$repo" --ref "$ref"
gh workflow run hw.yml -R "$repo" --ref "$ref" -f host=both -f suites=all
echo "release cycle started on $ref: gh run list -R $repo --branch $ref"
