#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Lab coverage (ADR 0027), the Robot keywords Reset Coverage and
# Harvest Coverage call it (command form at the end). The cp and up1
# containers run binaries built with -cover and write their counters
# into /tmp/osvbng-lab/cover/<node> (the topology's GOCOVERDIR bind) on
# every clean exit, one file per process life. A suite resets the
# directories before its first deploy and harvests them at the end
# into .cover/lab/<suite>-<node>, which scripts/cover.sh converts and
# merges into the baseline's full column. Nothing here is CI.

# COVER_NODES names the instrumented containers a suite runs (default
# cp up1); the two-UP suites set it before sourcing.
COVER_HOST=/tmp/osvbng-lab/cover

cover_reset() {
  sudo rm -rf "$COVER_HOST"
  for node in ${COVER_NODES:-cp up1}; do sudo mkdir -p "$COVER_HOST/$node"; done
}

# A kept lab's deploy (ADR 0063) resets nothing, since another standing
# lab's processes write into these directories, but the topology binds
# one per node and containerlab refuses a bind path that is not there:
# a node name the box has not run before (tests/43's up3) needs its
# directory made.
cover_ensure() {
  for node in ${COVER_NODES:-cp up1}; do sudo mkdir -p "$COVER_HOST/$node"; done
}

cover_harvest() { # suite name
  local dest
  dest="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)/.cover/lab"
  for node in ${COVER_NODES:-cp up1}; do
    ls "$COVER_HOST/$node"/covcounters.* >/dev/null 2>&1 || {
      echo "cover: no counters from $node (binary not instrumented or never exited cleanly)" >&2
      continue
    }
    mkdir -p "$dest"
    rm -rf "$dest/$1-$node"
    sudo cp -r "$COVER_HOST/$node" "$dest/$1-$node"
    sudo chown -R "$(id -u):$(id -g)" "$dest/$1-$node"
    echo "cover: $(ls "$dest/$1-$node" | grep -c covcounters) $node process lives harvested to .cover/lab/$1-$node"
  done
}

# Command form for the Robot harness: reset "<nodes>" and
# harvest <suite> "<nodes>".
if [ "${BASH_SOURCE[0]}" = "$0" ]; then
  case "${1:-}" in
    reset) COVER_NODES=${2:-} cover_reset ;;
    ensure) COVER_NODES=${2:-} cover_ensure ;;
    harvest) COVER_NODES=${3:-} cover_harvest "$2" ;;
    *) echo "usage: $0 reset \"<nodes>\" | ensure \"<nodes>\" | harvest <suite> \"<nodes>\"" >&2; exit 1 ;;
  esac
fi
