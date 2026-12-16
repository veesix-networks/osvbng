#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Host plumbing for tests/23-hw-x520 and tests/57-host-packages-x520
# on the X520 of an osvbng-dut node (ADR 0107, context
# design/test-hosts.md): ens2f0 is the UPs' port, cabled to the peer
# node's 10G port 0; the peer patches that port to its 10G port 1,
# whose cable brings the frames back to ens2f1, the subscribers' port
# (tests/lib/peer.sh). Run as root by the suites' keywords.
#
#   hw-x520.sh node <conf>                 the node unit with a phase's config
#   hw-x520.sh reset                       ens2f0 back on ixgbe as the node keeps
#                                          it, the peer unpatched and released
#   hw-x520.sh patch                       the peer taken and patched
#   hw-x520.sh access-in <container>       patch, then ens2f1 into the
#                                          container's netns
#   hw-x520.sh far <container> <cmd...>    a command in that netns
#   hw-x520.sh far-down                    the far end of ens2f0 down on the
#                                          peer; prints when, on its clock
#   hw-x520.sh far-up                      the same up (peer.sh link)
#   hw-x520.sh send <container> <dst> <src> <tags> <count>
#                                          raw frames out of ens2f1 there
#   hw-x520.sh fill <vf> <count>           VF <vf> of ens2f0 on ixgbevf holding
#                                          <count> extra unicast MACs
#   hw-x520.sh unfill <vf>                 its MACs gone, the VF back on vfio-pci
#
# The node unit is deploy/helm/prerequisites/dpdk-ports.sh as shipped:
# what the suite proves of it is what an operator's node runs.

set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/../.." && pwd)
pci=/sys/bus/pci/devices
pf0=0000:37:00.0
far=ens2f1
peer=$here/peer.sh

pid_of() {
  docker inspect -f '{{.State.Pid}}' "$1"
}

case "${1:-}" in
  node)
    "$repo/deploy/helm/prerequisites/dpdk-ports.sh" "$2"
    ;;
  reset)
    # The reverse of both phases, so the node is as osvbng-dut keeps
    # it: the PF on ixgbe with its netdev, VFs probing kernel drivers
    # again by default, and the node's own VFs once none is held (the
    # UPs are gone). The peer is given back last.
    dev=$pci/$pf0
    if [ "$(basename "$(readlink "$dev/driver" 2>/dev/null)")" = vfio-pci ]; then
      echo "$pf0" >"$dev/driver/unbind"
    fi
    if [ -n "$(cat "$dev/driver_override" 2>/dev/null | grep -v '(null)')" ]; then
      printf '\n' >"$dev/driver_override"
    fi
    if [ ! -e "$dev/driver" ]; then
      echo "$pf0" >/sys/bus/pci/drivers/ixgbe/bind
    fi
    for i in $(seq 1 20); do
      [ -e "$dev/sriov_numvfs" ] && [ -n "$(ls "$dev/net" 2>/dev/null)" ] && break
      sleep 0.5
    done
    if [ "$(cat "$dev/sriov_numvfs")" != 0 ]; then
      echo 0 >"$dev/sriov_numvfs"
    fi
    echo 1 >"$dev/sriov_drivers_autoprobe"
    if systemctl cat osvbng-dut-vfs >/dev/null 2>&1; then
      systemctl restart osvbng-dut-vfs
    fi
    ip link set "$(ls "$dev/net")" mtu 1500 allmulticast off up
    # ens2f1 comes home when blaster's namespace goes, with the
    # settings access-in gave it.
    if [ -e "/sys/class/net/$far" ]; then
      ip link set "$far" promisc off
      ethtool -K "$far" rxvlan on txvlan on rx-vlan-filter on
    fi
    "$peer" unpatch "$pf0"
    "$peer" release
    ;;
  patch)
    "$peer" take "the far end of $(hostname)'s X520"
    "$peer" patch "$pf0"
    ;;
  access-in)
    "$0" patch
    # blaster's raw socket sees the tags as sent: no receive VLAN strip
    # or filter on the ixgbe PF (its filter drops a VID nothing on the
    # host registered), promiscuous for the subscribers' MACs.
    pid=$(pid_of "$2")
    ip link set "$far" netns "$pid"
    nsenter -t "$pid" -n ip link set "$far" up
    nsenter -t "$pid" -n ip link set "$far" promisc on
    nsenter -t "$pid" -n ethtool -K "$far" rxvlan off txvlan off rx-vlan-filter off
    # The carrier from ip, not sysfs: nsenter keeps the host's sysfs
    # mount, which lists the host namespace's netdevs only.
    for i in $(seq 1 40); do
      nsenter -t "$pid" -n ip -o link show "$far" | grep -q LOWER_UP && exit 0
      sleep 0.25
    done
    echo "hw-x520: $far has no carrier in $2" >&2
    exit 1
    ;;
  far)
    pid=$(pid_of "$2")
    shift 2
    nsenter -t "$pid" -n "$@"
    ;;
  far-down | far-up)
    "$peer" link "$pf0" "${1#far-}"
    ;;
  send)
    pid=$(pid_of "$2")
    nsenter -t "$pid" -n python3 -I "$here/raw-frames.py" "$far" "$3" "$4" "$5" "$6"
    ;;
  fill)
    # The PF's MAC filter pool is shared by all its VFs (ixgbe_sriov.c
    # ixgbe_set_vf_macvlan), so a spare VF on the kernel's ixgbevf
    # holding unicast MACs uses it up for the UPs' VFs. Each MAC is
    # added as the kernel adds any (dev_uc_add through a self fdb
    # entry), ixgbevf writing its list to the PF.
    vf=$(basename "$(readlink "$pci/$pf0/virtfn$2")")
    printf ixgbevf >"$pci/$vf/driver_override"
    [ ! -e "$pci/$vf/driver" ] || echo "$vf" >"$pci/$vf/driver/unbind"
    echo "$vf" >/sys/bus/pci/drivers/ixgbevf/bind
    # udev renames the netdev from ethN a moment after it appears.
    udevadm settle
    dev=$(ls "$pci/$vf/net")
    ip link set "$dev" up
    for i in $(seq 1 "$3"); do
      bridge fdb add "$(printf '02:00:5e:00:7f:%02x' "$i")" dev "$dev" self permanent
    done
    ;;
  unfill)
    vf=$(basename "$(readlink "$pci/$pf0/virtfn$2")")
    if [ -e "$pci/$vf/driver" ]; then
      echo "$vf" >"$pci/$vf/driver/unbind"
    fi
    printf vfio-pci >"$pci/$vf/driver_override"
    echo "$vf" >/sys/bus/pci/drivers/vfio-pci/bind
    ;;
  *)
    sed -n '13,27p' "$0" >&2
    exit 2
    ;;
esac
