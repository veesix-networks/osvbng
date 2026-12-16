#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Run by osvbng-up.service before the user plane starts: binds the
# DPDK ports of /etc/osvbng/up.env (OSVBNG_DPDK_PORTS, role:address
# pairs) to vfio-pci, at every start, so the binding needs no state of
# its own and survives a reboot or a kernel update. It is the host's
# counterpart of the node unit of the Helm charts
# (deploy/helm/prerequisites/dpdk-ports.sh) and keeps its refusals:
#
#   - a Mellanox ConnectX port runs under DPDK on its kernel driver
#     and is left alone;
#   - a port already on vfio-pci is left alone;
#   - a port whose kernel interface has an address or a route is in
#     use by the host, the management NIC first among them, and is
#     never bound away;
#   - no IOMMU, or vfio's unsafe no-IOMMU mode, is refused;
#   - a port that shares its IOMMU group with a device not named here
#     is refused, bridges aside.
#
# A refusal fails the unit's start with the reason in its journal.

set -euo pipefail

pci=/sys/bus/pci/devices
die() {
  echo "bind-dpdk-ports: $*" >&2
  exit 1
}
driver_of() {
  local link=$pci/$1/driver
  if [ -L "$link" ]; then basename "$(readlink "$link")"; fi
}

bind=()
IFS=';' read -r -a pairs <<<"${OSVBNG_DPDK_PORTS:-}"
for pair in "${pairs[@]}"; do
  [ -n "$pair" ] || continue
  role=${pair%%:*}
  # A role bound to several devices names them joined by "+" (ADR
  # 0111): each is bound as a single one is.
  IFS='+' read -r -a addrs <<<"${pair#*:}"
  for addr in "${addrs[@]}"; do
    [[ "$addr" =~ ^[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]$ ]] || die "port $role: '$addr' is not a PCI address (0000:3b:00.1)"
    [ -e "$pci/$addr" ] || die "port $role: no PCI device $addr"
    case "$(driver_of "$addr")" in
      mlx5_core) ;;
      vfio-pci) echo "$role: $addr on vfio-pci" ;;
      *) bind+=("$addr") ;;
    esac
  done
done
[ ${#bind[@]} -gt 0 ] || exit 0

noiommu=/sys/module/vfio/parameters/enable_unsafe_noiommu_mode
if [ -r "$noiommu" ] && [ "$(cat "$noiommu")" = Y ]; then
  die "vfio's unsafe no-IOMMU mode is on; turn it off and enable the IOMMU"
fi
if [ -z "$(ls -A /sys/kernel/iommu_groups 2>/dev/null)" ]; then
  die "no IOMMU groups: the IOMMU is off. \`osvbng install\` puts intel_iommu=on iommu=pt on the kernel command line; reboot, and enable VT-d or AMD-Vi in the firmware if they are still missing"
fi
modprobe vfio-pci

for addr in "${bind[@]}"; do
  for net in "$pci/$addr"/net/*; do
    [ -e "$net" ] || continue
    ifname=$(basename "$net")
    # The kernel's own fe80::/64 on an interface that is up is not use
    # by the host.
    if [ -n "$(ip -o addr show dev "$ifname" scope global)" ] ||
      [ -n "$(ip route show table all dev "$ifname" 2>/dev/null | grep -v '^local\|^broadcast\|^multicast\|^fe80::/64 ' || true)" ]; then
      die "$addr is $ifname, which has an address or a route: the host uses it"
    fi
  done
  [ -L "$pci/$addr/iommu_group" ] || die "$addr has no IOMMU group"
  for member in "$pci/$addr"/iommu_group/devices/*; do
    m=$(basename "$member")
    [[ " ${bind[*]} " == *" $m "* ]] && continue
    [ "$(driver_of "$m")" = vfio-pci ] && continue
    [[ "$(cat "$pci/$m/class")" == 0x0604* ]] && continue
    die "$addr shares its IOMMU group with $m ($(driver_of "$m")), which is not one of the ports"
  done
done

for addr in "${bind[@]}"; do
  drv=$(driver_of "$addr")
  # driver_override first, so only vfio-pci may take the function
  # whatever probes it next.
  echo vfio-pci > "$pci/$addr/driver_override"
  [ -z "$drv" ] || echo "$addr" > "$pci/$addr/driver/unbind"
  echo "$addr" > /sys/bus/pci/drivers/vfio-pci/bind
  [ "$(driver_of "$addr")" = vfio-pci ] || die "$addr did not bind to vfio-pci"
  echo "$addr bound to vfio-pci (was ${drv:-unbound})"
done
