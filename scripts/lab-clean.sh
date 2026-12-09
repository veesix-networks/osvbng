#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Removes every osvbng lab from this host: the nightly runs it before
# its suites and as its teardown (.github/workflows/nightly.yml). Only
# the osvbng labs go: the box runs other projects' containers too.
#
# It takes the host first (scripts/host-claim.sh) and removes nothing
# of a host another checkout holds: a job waits for the host and then
# fails naming the holder, it does not take a lab from under a session.
# What it removes is then what a cancelled run of this checkout left.

set -uo pipefail
cd "$(dirname "$0")/.."

scripts/host-claim.sh take "lab-clean" || [ $? = 3 ] || exit 1

# A deploy a suite started in the background and never waited for
# outlives the job and holds the deploy lock (tests/29 on the first
# nightly, 2026-11-25: the next run's every suite waited out the
# lock); this checkout's deploys die here.
sudo pkill -f "containerlab deploy -t $PWD/tests/" || true
for topology in tests/[0-9][0-9]-*/*.clab.yml; do
  sudo containerlab destroy -t "$topology" --cleanup >/dev/null 2>&1 || true
done
# The guest of the host suites (tests/host.robot) and its taps.
tests/lib/host-vm.sh down /tmp/vbng-lab/host-packages/vm >/dev/null 2>&1 || true
for bridge in $(ip -o link show type bridge | awk -F': ' '{print $2}' | grep -E '^osvbng-(acc|core)'); do
  sudo ip link del "$bridge" || true
done
