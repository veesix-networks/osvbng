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
# deploy/box's compose project on real ports, with no topology
# (tests/62-hw-lag on two vfio ports, tests/66-load-mlx5 and
# tests/67-load-steady with a generator on the peer). The project goes
# first and by its name, whatever settings file the run gave it: the
# user plane holds a vfio port's device, and handing the port back to
# its kernel driver waits for as long as it does (a lab-down that
# reset the X520 under a running box stood for nine hours). Then what
# the suite took is given back.
if grep -q 'hw-lag\.sh\|lib/load' "$suite"/*.robot 2>/dev/null; then
  sudo docker compose -p osvbng down -v || true
  if grep -q 'lib/load' "$suite"/*.robot; then
    sudo tests/lib/load/run.sh generator-down || true
    sudo tests/lib/load/blaster.sh down || true
    sudo tests/lib/peer.sh release || true
    sudo tests/lib/load/node.sh restore || true
  fi
  if grep -q 'hw-lag\.sh' "$suite"/*.robot; then
    # Only ports left on vfio-pci are handed back; a run on a card
    # that stays on its kernel driver left none.
    if [ "$(id -u)" = 0 ]; then timeout 120 tests/lib/hw-lag.sh reset; else sudo -E timeout 120 tests/lib/hw-lag.sh reset; fi
  fi
  echo "lab $(basename "$suite") down"
  exit 0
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

# tests/60-acceptance's boxes are guests, box B's on the peer node, and
# its real ports' functions are given back on both nodes after the
# containers holding some of them are gone (tests/lib/acceptance-rig.sh).
rig=
if grep -q 'acceptance-rig\.sh' "$suite"/*.robot 2>/dev/null; then
  rig=tests/lib/acceptance-rig.sh
  tests/lib/host-vm.sh down /tmp/vbng-lab/acceptance/box-a || true
fi

# A suite whose user plane is a pod on a real port (tests/23-hw-x520)
# has its namespace deleted first, as its own teardown does: the pod's
# VPP then ends through its main loop and takes the X520's PF out of
# the two-tag mode, which the card keeps through every reset and which
# would leave the next suite's virtual functions deaf to two tags (ADR
# 0130 point 6). Destroying the node alone kills that VPP.
var() { sed -n "s|^\${$1}  *||p" "$suite"/*.robot 2>/dev/null | head -1; }
ns=$(var up-ns)
if [ -n "$ns" ] && [ -n "$(var k3s)" ]; then
  sudo docker exec "clab-$(var lab-name)-k3s" kubectl delete namespace "$ns" --wait=true --timeout=90s || true
fi

sudo containerlab destroy -t "$topology" --cleanup || true
# What a hardware suite took of the node and of its peer is given back
# by its own helper's reset, as its teardown does once the containers
# that held the ports are gone. Without it a lab taken down here left
# the peer node held and the card as the suite had it (2026-12-31).
hw=$(var hw | sed -n 's|^\${CURDIR}/\.\./lib/||p')
if [ -n "$hw" ] && [ -x "tests/lib/$hw" ]; then
  if [ "$(id -u)" = 0 ]; then timeout 300 "tests/lib/$hw" reset || true; else sudo -E timeout 300 "tests/lib/$hw" reset || true; fi
fi
if [ -n "$rig" ]; then
  # Root, as the suite runs it; sudo from root would name root as the
  # user who reaches the peer, and only the node's own user can.
  if [ "$(id -u)" = 0 ]; then "$rig" down; else sudo -E "$rig" down; fi
fi
# The bridge nodes, read with awk: the lab nodes' python3 has no
# PyYAML, and the bridges stayed. A node is a four-space key under
# topology.nodes, its kind six spaces in (every topology here).
awk '/^  nodes:/ {n = 1; next} n && /^  [a-z]/ {n = 0}
  n && /^    [^ #][^:]*:[ ]*$/ {sub(/^ +/, ""); sub(/:.*/, ""); node = $0}
  n && /^      kind: bridge/ {print node}' "$topology" |
  while read -r bridge; do sudo ip link del "$bridge" 2>/dev/null || true; echo "bridge $bridge deleted"; done
echo "lab $(basename "$suite") down"
