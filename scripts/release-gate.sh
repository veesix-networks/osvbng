#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Sets the release cycle's statuses on the Release PR's commit from the
# cycle's records (ADR 0141): one for each leg, `release-cycle` (every
# lab suite and the ratchet, lab.yml), `release-cycle/nic-x520` and
# `release-cycle/nic-cx5` (each NIC's own suites, hw.yml; ADR 0107),
# `release-cycle/acceptance` (context design/m2-acceptance.md) and
# `release-cycle/load` (ADR 0116), and `release-gate` over all of them.
# A leg is success when each of its units has a passing record for the
# commit's product and the unit's own files, whichever run gave it,
# failure when one failed, pending while one has not run. Every run of
# the cycle calls this as its last step, and `make release-cycle` when
# it has dispatched what was missing, so the statuses follow the
# records onto a commit no run started on: a fix to one suite moves the
# Release PR's commit, and the legs it did not touch are green there
# at once.
#
# `release-gate` is the one status main requires of every pull request.
# An ordinary pull request is given it at once (release-gate.yml: it is
# not a release). The Release PR is opened by the Actions token, which
# starts no workflow, so it has no `release-gate` until the cycle has
# passed for its last commit, and cannot merge before (Brandon,
# 2026-12-09: no scheduled full run; the full cycle before a release).
# release.yml reads the five leg statuses again before it publishes.
#
#   scripts/release-gate.sh <sha>
#
# Needs GH_TOKEN with statuses: write, GITHUB_REPOSITORY, and the
# commit in the checkout.

set -euo pipefail
cd "$(dirname "$0")/.."

sha=${1:?usage: release-gate.sh <sha>}
repo=${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is not set}

# The gate is the Release PR's: a leg dispatched by hand on any other
# commit leaves these statuses alone. Without this a load leg run on an
# ordinary pull request (#725, 2026-12-21) read the four legs it had
# not run as pending and took back the success release-gate.yml had
# given that pull request, which then could not merge.
# The Release PR is found as scripts/release-cycle.sh finds it.
release=$(gh pr list -R "$repo" --state open --json headRefName,headRefOid \
  -q '.[] | select(.headRefName | startswith("release-please--")) | .headRefOid' | head -1)
if [ -z "$release" ] || [ "$sha" != "$release" ]; then
  echo "release-gate on ${sha::8}: left alone, not the Release PR's commit"
  exit 0
fi

git cat-file -e "$sha^{commit}" 2>/dev/null || git fetch -q origin "$sha"
dir=${RUNNER_TEMP:-$(mktemp -d)}/records
# Read afresh: another leg's run may have recorded since this job
# fetched.
./scripts/cycle-records.sh fetch "$dir"
load=$(./scripts/cycle-records.sh load)
run=${GITHUB_RUN_ID:+${GITHUB_SERVER_URL:-https://github.com}/$repo/actions/runs/$GITHUB_RUN_ID}
set_status() { # context, leg
  local state summary
  # gate exits 1 while the leg is not green; its line is the answer.
  read -r state summary < <(go run ./cmd/cycle gate -ref "$sha" -records "$dir/records" -load "$load" ${2:+-leg "$2"} || true)
  gh api "repos/$repo/statuses/$sha" -f state="${state:?the records could not be read}" -f context="$1" \
    -f description="${summary:0:140}" ${run:+-f target_url="$run"} > /dev/null
  echo "$1 on ${sha::8}: $state ($summary)"
}
set_status release-cycle lab
set_status release-cycle/nic-x520 nic-x520
set_status release-cycle/nic-cx5 nic-cx5
set_status release-cycle/acceptance acceptance
set_status release-cycle/load load
set_status release-gate ""
