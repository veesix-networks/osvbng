#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# The node half of a DPDK port (ADR 0052 point 3, DPP-8, DPP-9, DPP-11,
# DPP-21): creates the VFs, sets each VF trusted with spoof checking off
# and no port VLAN, and binds the chosen functions to vfio-pci by
# driver_override, so the SR-IOV device plugin finds them on vfio-pci
# and the unprivileged UP pod never binds a driver. Run as root by
# dpdk-ports.service at every boot, before the kubelet; VFs do not
# survive a reboot and driver_override does not either.
#
#   dpdk-ports.sh [--dry-run] [config]     (default /etc/osvbng/dpdk-ports.conf)
#
# The config names every function it touches, one per line, nothing
# found by class or vendor (DPP-9):
#
#   vfs <pf-interface> <count>   VFs 0 to count-1 of the PF, each to vfio-pci;
#                                the PF stays on its kernel driver, admin up
#   pf <pci-address>             a whole function to vfio-pci (a PF, virtio-net)
#
# --dry-run reads the node and prints every write it would make.

set -euo pipefail

dry=0
if [ "${1:-}" = --dry-run ]; then
  dry=1
  shift
fi
conf=${1:-/etc/osvbng/dpdk-ports.conf}
pci=/sys/bus/pci/devices

die() {
  echo "dpdk-ports: $*" >&2
  exit 1
}

# put writes a sysfs attribute; run runs a command that changes the
# node. In a dry run both only print.
put() {
  if [ "$dry" = 1 ]; then
    echo "would write '$1' to $2"
  else
    printf '%s' "$1" >"$2"
  fi
}
run() {
  if [ "$dry" = 1 ]; then
    echo "would run $*"
  else
    "$@"
  fi
}

driver_of() {
  local link=$pci/$1/driver
  if [ -L "$link" ]; then basename "$(readlink "$link")"; fi
}

[ -r "$conf" ] || die "cannot read $conf"

# No IOMMU means no vfio isolation; the unsafe no-IOMMU mode is refused,
# never enabled (DPP-11, vfio.md "VFIO NOIOMMU mode").
noiommu=/sys/module/vfio/parameters/enable_unsafe_noiommu_mode
if [ -r "$noiommu" ] && [ "$(cat "$noiommu")" = Y ]; then
  die "vfio's unsafe no-IOMMU mode is on; turn it off and enable the IOMMU (deploy/helm/README.md)"
fi
if [ -z "$(ls -A /sys/kernel/iommu_groups 2>/dev/null)" ]; then
  die "no IOMMU groups: enable the IOMMU on the kernel command line (deploy/helm/README.md)"
fi
run modprobe vfio-pci

vf_lines=()
bind=()
while read -r kind a b extra; do
  case "$kind" in
    "" | "#"*) continue ;;
  esac
  [ -z "${extra:-}" ] || die "trailing words on: $kind $a $b $extra"
  case "$kind" in
    vfs)
      [[ "$b" =~ ^[1-9][0-9]*$ ]] || die "vfs $a: count '$b' is not a positive number"
      vf_lines+=("$a $b")
      ;;
    pf)
      [ -z "$b" ] || die "pf $a: trailing '$b'"
      [[ "$a" =~ ^[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]$ ]] || die "pf '$a' is not a pci address (0000:3b:00.1)"
      [ -e "$pci/$a" ] || die "pf $a: no such device"
      bind+=("$a")
      ;;
    *) die "unknown line '$kind' in $conf (vfs or pf)" ;;
  esac
done <"$conf"

# A function whose kernel interface carries an address or a route is in
# use by the node, the management NIC first among them; it is refused,
# never bound away (DPP-9, up-node-lifecycle.md "management is sacred").
for addr in "${bind[@]}"; do
  for net in "$pci/$addr"/net/*; do
    [ -e "$net" ] || continue
    ifname=$(basename "$net")
    # The kernel's own fe80::/64 on any interface that is up is not use
    # by the node (found on the X520's PF, #344).
    if [ -n "$(ip -o addr show dev "$ifname" scope global)" ] ||
      [ -n "$(ip route show table all dev "$ifname" 2>/dev/null | grep -v '^local\|^broadcast\|^multicast\|^fe80::/64 ' || true)" ]; then
      die "pf $addr is $ifname, which has an address or a route: the node uses it"
    fi
  done
done

for line in "${vf_lines[@]}"; do
  read -r pf count <<<"$line"
  for i in $(seq 1 30); do
    [ -e "/sys/class/net/$pf" ] && break
    sleep 1
  done
  dev=/sys/class/net/$pf/device
  [ -e "$dev" ] || die "vfs $pf: no such interface"
  [ -r "$dev/sriov_totalvfs" ] || die "vfs $pf: the device exposes no SR-IOV (sriov_totalvfs)"
  total=$(cat "$dev/sriov_totalvfs")
  [ "$count" -le "$total" ] || die "vfs $pf: $count VFs asked, the device offers $total"
  current=$(cat "$dev/sriov_numvfs")
  if [ "$current" != "$count" ]; then
    # No kernel VF driver probes the new VFs (pci-iov-howto.md); each is
    # bound straight to vfio-pci below. The kernel refuses one non-zero
    # count over another, so a different count goes through zero, which
    # fails while a UP pod holds a VF: delete the pod first.
    put 0 "$dev/sriov_drivers_autoprobe"
    [ "$current" = 0 ] || put 0 "$dev/sriov_numvfs"
    put "$count" "$dev/sriov_numvfs"
  fi
  # A VF has no link while its PF is down on the ixgbe, i40e and ice
  # families.
  run ip link set "$pf" up
  # The PF's MTU caps its VFs': on the 82599 the PF refuses a VF frame
  # over 1518 bytes while its own MTU is 1500 (kernel ixgbe
  # ixgbe_set_vf_lpe), and the port shares one MTU, the largest set
  # (dpdk nic-ixgbe.md "MTU setting"), so a 1500 byte port carrying two
  # tags is refused on a VF. At its maximum the PF leaves each VF's MTU
  # to the UP, where the CP sets it (ADR 0052 point 4).
  maxmtu=$(ip -d link show dev "$pf" | grep -o 'maxmtu [0-9]*' | cut -d' ' -f2)
  if [ -n "$maxmtu" ] && [ "$(cat "/sys/class/net/$pf/mtu")" != "$maxmtu" ]; then
    run ip link set "$pf" mtu "$maxmtu"
  fi
  # A trusted VF's all-multicast takes effect only while its PF is
  # all-multicast too: on the 82599 the port's multicast filter runs
  # before the VF's (measured on the X520, #344: ff02::2 reached a
  # trusted all-multicast VF only with the PF all-multicast), and
  # without it a VF never sees the subscribers' RS or DHCPv6 Solicit.
  run ip link set "$pf" allmulticast on
  for ((n = 0; n < count; n++)); do
    # The VF transmits from a group's virtual MAC and the subscribers'
    # tags (DPP-21): trust for the extra MACs, no spoof check on the
    # source, no port VLAN (802.1ad needs none, kernel-intel-ice.md).
    run ip link set "$pf" vf "$n" trust on spoofchk off vlan 0
    if [ -L "$dev/virtfn$n" ]; then
      bind+=("$(basename "$(readlink "$dev/virtfn$n")")")
    elif [ "$dry" = 1 ]; then
      echo "would bind VF $n of $pf once it exists"
    else
      die "vfs $pf: VF $n did not appear (virtfn$n)"
    fi
  done
done

# Every device of an IOMMU group goes to vfio together (vfio.md "Groups,
# Devices, and IOMMUs"); a group holding a device this config does not
# name is refused, bridges aside, rather than unusable at VPP's start.
for addr in "${bind[@]}"; do
  [ -L "$pci/$addr/iommu_group" ] || die "$addr has no IOMMU group"
  for member in "$pci/$addr"/iommu_group/devices/*; do
    m=$(basename "$member")
    [[ " ${bind[*]} " == *" $m "* ]] && continue
    [ "$(driver_of "$m")" = vfio-pci ] && continue
    [[ "$(cat "$pci/$m/class")" == 0x0604* ]] && continue
    die "$addr shares its IOMMU group with $m ($(driver_of "$m")), which the config does not name"
  done
done

for addr in "${bind[@]}"; do
  drv=$(driver_of "$addr")
  if [ "$drv" = vfio-pci ]; then
    echo "$addr on vfio-pci"
    continue
  fi
  # driver_override first, so only vfio-pci may take the function
  # whatever probes it next (sysfs-bus-pci.md).
  put vfio-pci "$pci/$addr/driver_override"
  [ -z "$drv" ] || put "$addr" "$pci/$addr/driver/unbind"
  put "$addr" /sys/bus/pci/drivers/vfio-pci/bind
  if [ "$dry" = 0 ]; then
    [ "$(driver_of "$addr")" = vfio-pci ] || die "$addr did not bind to vfio-pci"
    echo "$addr bound to vfio-pci (was ${drv:-unbound})"
  fi
done
