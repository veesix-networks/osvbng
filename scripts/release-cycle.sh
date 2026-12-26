#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Starts the release cycle on the Release PR's branch: every suite on
# the lab runner, each NIC's own on the nodes that carry it, the
# acceptance suite on the installed pair after them, and the load leg
# last. Their results land on the Release PR's last commit as
# `release-cycle`, `release-cycle/nic-x520`, `release-cycle/nic-cx5`,
# `release-cycle/acceptance` and `release-cycle/load`, and
# `release-gate` follows them
# (scripts/release-gate.sh); the Release PR merges when it is green. The
# branch is brought up to main first. A commit that reaches main
# afterwards is not in what was tested: the cycle is run again.
#
#   make release-cycle            the Release PR's branch
#   make release-cycle ref=main   any other ref, to see where main stands

set -euo pipefail

repo=${GITHUB_REPOSITORY:-veesix-networks/osvbng}
ref=${1:-}
if [ -z "$ref" ]; then
  ref=$(gh pr list -R "$repo" --state open --json headRefName -q '.[] | select(.headRefName | startswith("release-please--")) | .headRefName' | head -1)
  [ -n "$ref" ] || { echo "no Release PR is open; name a ref: make release-cycle ref=main" >&2; exit 1; }
  # release-please rebuilds the Release PR's branch only when a change
  # that reaches the changelog lands. A test, ci or docs commit leaves
  # the branch on the main before it, and a cycle there runs the suites
  # as they were: the first cycle of 1.1.0 would have failed again on
  # five cases already corrected on main. What is released is main with
  # the release's commit, so main is merged into the branch first and
  # the cycle runs on that.
  behind=$(gh api "repos/$repo/compare/$ref...main" -q .ahead_by)
  if [ "$behind" -gt 0 ]; then
    number=$(gh pr list -R "$repo" --state open --head "$ref" --json number -q '.[0].number')
    was=$(gh api "repos/$repo/branches/$ref" -q .commit.sha)
    gh pr update-branch "$number" -R "$repo"
    for _ in $(seq 30); do
      [ "$(gh api "repos/$repo/branches/$ref" -q .commit.sha)" != "$was" ] && break
      sleep 2
    done
    [ "$(gh api "repos/$repo/branches/$ref" -q .commit.sha)" != "$was" ] || { echo "the Release PR's branch did not take main" >&2; exit 1; }
    echo "the Release PR's branch was $behind commits behind main and now has them"
  fi
fi
# A release has its notes before it is tested, so what is tested is what
# is released (CONTRIBUTING.md, Release notes). Read from the branch the
# cycle runs on, not from this checkout.
if [ -n "${number:-}" ] || number=$(gh pr list -R "$repo" --state open --head "$ref" --json number -q '.[0].number') && [ -n "$number" ]; then
  version=$(gh pr view "$number" -R "$repo" --json title -q .title | sed -nE 's/^chore\(main\): release ([0-9]+\.[0-9]+\.[0-9]+)$/\1/p')
  if [ -n "$version" ] && ! gh api "repos/$repo/contents/release-notes/$version.md?ref=$ref" --silent 2>/dev/null; then
    echo "release-notes/$version.md is not on $ref: write the notes first (CONTRIBUTING.md, Release notes)" >&2
    exit 1
  fi
  # A release is its milestone, and the board says where each issue of
  # it stands (ADR 0122). A card of the milestone that is not Done is
  # work somebody believes is unfinished or a card nobody moved, and
  # either is settled before hours of suites are spent: 1.1.0's cycle
  # was started with two such cards, one finished and one waiting only
  # on the release. Reading the board needs gh's read:project scope.
  if [ -n "$version" ]; then
    owner=${repo%%/*}
    board=$(gh project item-list 6 --owner "$owner" --format json --limit 500 \
      -q ".items[] | select(.milestone.title == \"$version\" and .status != \"Done\") | \"#\(.content.number) \(.status): \(.content.title)\"") || {
      echo "the project board could not be read (gh auth refresh -h github.com -s read:project)" >&2
      exit 1
    }
    if [ -n "$board" ]; then
      echo "cards of milestone $version that are not Done on the board:" >&2
      echo "$board" >&2
      echo "move each to Done or out of the milestone, then start the cycle" >&2
      exit 1
    fi
  fi
fi
# The load leg (ADR 0116 point 2): a patch release holds each access
# protocol steady under traffic; a minor or a major one, and any ref
# named by hand, runs the subscribers a box holds (tests/55-scale-mlx5),
# the limits and the soak as well. Which it is is
# read from the Release PR's title against the last tag.
load=full
if [ -n "${number:-}" ] || number=$(gh pr list -R "$repo" --state open --head "$ref" --json number -q '.[0].number') && [ -n "$number" ]; then
  next=$(gh pr view "$number" -R "$repo" --json title -q .title | grep -oE '[0-9]+\.[0-9]+\.[0-9]+' | head -1 || true)
  last=$(gh api "repos/$repo/releases/latest" -q .tag_name 2>/dev/null | grep -oE '[0-9]+\.[0-9]+\.[0-9]+' || true)
  if [ -n "$next" ] && [ -n "$last" ] && [ "${next%.*}" = "${last%.*}" ]; then
    load=steady
  fi
fi
gh workflow run nightly.yml -R "$repo" --ref "$ref"
gh workflow run hw.yml -R "$repo" --ref "$ref" -f nic=both -f suites=all -f acceptance=true -f load="$load"
echo "the load leg is $load"
echo "release cycle started on $ref: gh run list -R $repo --branch $ref"
