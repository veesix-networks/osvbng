#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Host plumbing for tests/62-hw-lag on an osvbng-dut node with the X520
# (ADR 0107, context design/test-hosts.md): both physical functions of
# the card are the two links of one aggregated port (ADR 0111), cabled
# to the peer node's two 10G ports, which the peer bonds
# (tests/lib/peer.sh bond). Run as root by the suite's keywords.
#
#   hw-lag.sh bind <dpdk-ports>   the node's VFs gone and the functions of
#                                 the binding on vfio-pci, by the packages'
#                                 own script (deploy/deb/bind-dpdk-ports.sh)
#   hw-lag.sh far <cidr>          the peer taken and its two ports bonded
#                                 with the address; prints the bond's MAC
#   hw-lag.sh reset               both functions back on their kernel driver with the
#                                 node's VFs, the peer's bond gone and the
#                                 peer released
#
# The carrier and the LACP of one far link are peer.sh's own (`link`,
# `bonded`), named by the PCI address, which is the same on both nodes.

set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/../.." && pwd)
pci=/sys/bus/pci/devices
pfs="0000:37:00.0 0000:37:00.1"
peer=$here/peer.sh

case "${1:-}" in
  bind)
    for pf in $pfs; do
      if [ "$(cat "$pci/$pf/sriov_numvfs" 2>/dev/null || echo 0)" != 0 ]; then
        echo 0 >"$pci/$pf/sriov_numvfs"
      fi
    done
    OSVBNG_DPDK_PORTS=$2 "$repo/deploy/deb/bind-dpdk-ports.sh"
    ;;
  far)
    "$peer" take "tests/62-hw-lag"
    # shellcheck disable=SC2086
    "$peer" bond "$2" $pfs
    ;;
  reset)
    for pf in $pfs; do
      dev=$pci/$pf
      if [ "$(basename "$(readlink "$dev/driver" 2>/dev/null)")" = vfio-pci ]; then
        echo "$pf" >"$dev/driver/unbind"
      fi
      if [ -n "$(grep -v '(null)' "$dev/driver_override" 2>/dev/null)" ]; then
        printf '\n' >"$dev/driver_override"
      fi
      # Back on the kernel driver the card itself names, ixgbe for the
      # X520 and i40e for an X710: a run with the box on the X710 was
      # left with no driver at all (osvbng #712).
      if [ ! -e "$dev/driver" ]; then
        driver=$(modprobe -R "$(cat "$dev/modalias")" 2>/dev/null | head -1)
        echo "$pf" >"/sys/bus/pci/drivers/${driver:-ixgbe}/bind"
      fi
      for _ in $(seq 1 20); do
        [ -e "$dev/sriov_numvfs" ] && [ -n "$(ls "$dev/net" 2>/dev/null)" ] && break
        sleep 0.5
      done
      ip link set "$(ls "$dev/net")" mtu 1500 up
    done
    if systemctl cat osvbng-dut-vfs >/dev/null 2>&1; then
      systemctl restart osvbng-dut-vfs
    fi
    # shellcheck disable=SC2086
    "$peer" unbond $pfs
    "$peer" release
    ;;
  *)
    sed -n '12,19p' "$0" >&2
    exit 2
    ;;
esac
