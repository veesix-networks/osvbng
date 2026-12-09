#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Destroys a standing lab (ADR 0063 point 2): the suite's topology and
# the host bridges it names as bridge nodes, which the suite's setup
# created and its kept teardown left. Logs are not captured here; a
# kept run captured them at its end.
#
#   make lab-down suite=42-cgnat-standalone

set -euo pipefail
cd "$(dirname "$0")/.."

suite=${1:?usage: $0 tests/<nn-name>}
# A lab is named by its suite, not by who deployed it, so on a host
# another checkout holds this would destroy that checkout's lab: it
# stops here instead. The standing claim of this checkout's lab ends
# with the lab (scripts/host-claim.sh).
scripts/host-claim.sh take "lab-down $(basename "$suite")" || [ $? = 3 ] || exit 1
trap 'scripts/host-claim.sh release standing' EXIT
topology=$(ls "$suite"/*.clab.yml 2>/dev/null | head -1 || true)
# A suite that runs on another suite's topology (tests/12 on tests/03's)
# has none of its own: its ${lab-file} names it. Without this the script
# stopped here and the lab stayed up, holding the address every lab's
# Redis takes, and the next deploy on the box hung on it (2026-11-27,
# the nightly among them).
if [ -z "$topology" ]; then
  borrowed=$(sed -n 's|^\${lab-file}  *\${CURDIR}/||p' "$suite"/*.robot 2>/dev/null | head -1 || true)
  [ -n "$borrowed" ] && [ -f "$suite/$borrowed" ] && topology="$suite/$borrowed"
fi
# The box of the host suites (tests/host.robot) is a guest under KVM,
# with taps on the topology's bridges where it has ports
# (tests/lib/host-vm.sh). tests/58-host-image has a guest and no
# topology.
if grep -q 'host\.robot' "$suite"/*.robot 2>/dev/null; then
  tests/lib/host-vm.sh down /tmp/vbng-lab/host-packages/vm || true
  [ -n "$topology" ] || { echo "lab $(basename "$suite") down"; exit 0; }
fi
[ -n "$topology" ] || { echo "no topology under $suite" >&2; exit 1; }

# A suite whose product is deploy/box's compose project (tests/49)
# keeps its settings in box.env: the project and its volumes go first.
if [ -f "$suite/box.env" ]; then
  sudo docker compose --env-file "$suite/box.env" -f deploy/box/docker-compose.yml down -v || true
fi

# The box of tests/56-host-packages is a guest under KVM with taps on
# the topology's bridges (tests/lib/host-vm.sh).
if grep -q 'host\.robot' "$suite"/*.robot 2>/dev/null; then
  tests/lib/host-vm.sh down /tmp/vbng-lab/host-packages/vm || true
fi

sudo containerlab destroy -t "$topology" --cleanup || true
python3 - "$topology" <<'PY' | while read -r bridge; do sudo ip link del "$bridge" 2>/dev/null || true; echo "bridge $bridge deleted"; done
import sys, yaml
with open(sys.argv[1]) as f:
    topo = yaml.safe_load(f)
for name, node in (topo.get("topology", {}).get("nodes") or {}).items():
    if (node or {}).get("kind") == "bridge":
        print(name)
PY
echo "lab $(basename "$suite") down"
