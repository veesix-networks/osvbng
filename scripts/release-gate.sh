#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Sets the status `release-gate` on a commit from the five statuses of
# the release cycle: every suite on the lab runner (`release-cycle`,
# nightly.yml), each NIC's own on the nodes that carry it
# (`release-cycle/nic-x520`, `release-cycle/nic-cx5`, hw.yml; ADR 0107)
# the acceptance suite on the installed pair
# (`release-cycle/acceptance`, hw.yml; context design/m2-acceptance.md)
# and the load leg (`release-cycle/load`, hw.yml; ADR 0116).
# It is success when all five are,
# failure when one failed, pending otherwise. Each run of the cycle
# calls it as its last step, so the gate follows whichever ends last.
#
# `release-gate` is the one status main requires of every pull request.
# An ordinary pull request is given it at once (release-gate.yml: it is
# not a release). The Release PR is opened by the Actions token, which
# starts no workflow, so it has no `release-gate` until the cycle has
# passed on its last commit, and cannot merge before (Brandon,
# 2026-12-09: no scheduled full run; the full cycle before a release).
#
#   scripts/release-gate.sh <sha> [<context> <state>]
#
# A leg names the status it has just set: GitHub's read of a commit's
# statuses straight after a write can miss it (seen once on
# 2026-12-13, a first `pending` read back as absent), and the leg that
# ends last would leave the gate pending on a cycle that passed.
#
# Needs GH_TOKEN with statuses: write and GITHUB_REPOSITORY.

set -euo pipefail

sha=${1:?usage: release-gate.sh <sha> [<context> <state>]}
own=${2:-}
own_state=${3:-}
repo=${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is not set}

# The gate is the Release PR's: a leg dispatched by hand on any other
# commit sets its own status and leaves `release-gate` alone. Without
# this a load leg run on an ordinary pull request (#725, 2026-12-21)
# read the four legs it had not run as pending and took back the
# success release-gate.yml had given that pull request, which then
# could not merge.
# The Release PR is found as scripts/release-cycle.sh finds it.
release=$(gh pr list -R "$repo" --state open --json headRefName,headRefOid \
  -q '.[] | select(.headRefName | startswith("release-please--")) | .headRefOid' | head -1)
if [ -z "$release" ] || [ "$sha" != "$release" ]; then
  echo "release-gate on ${sha::8}: left alone, not the Release PR's commit"
  exit 0
fi

statuses=$(gh api "repos/$repo/commits/$sha/status" -q '.statuses[] | "\(.context) \(.state)"')
state=success
summary=
for context in release-cycle release-cycle/nic-x520 release-cycle/nic-cx5 release-cycle/acceptance release-cycle/load; do
  s=$(awk -v c="$context" '$1 == c {print $2; exit}' <<<"$statuses")
  [ "$context" = "$own" ] && s=$own_state
  s=${s:-not run}
  summary="$summary${summary:+, }${context#release-cycle/} $s"
  case "$s" in
    success) ;;
    failure | error) state=failure ;;
    *) [ "$state" = success ] && state=pending ;;
  esac
done
gh api "repos/$repo/statuses/$sha" -f state="$state" -f context=release-gate \
  -f description="${summary:0:140}" > /dev/null
echo "release-gate on ${sha::8}: $state ($summary)"
