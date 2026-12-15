#!/bin/sh
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# The access switch of tests/61-port-aggregation: the far end of an
# aggregated port. The links named in LAG_MEMBERS become one 802.3ad
# bond, the kernel's LACP at the fast rate, bridged with the links in
# LAG_PORTS, where the subscribers are. The bridge forwards a frame's
# tags as they came. containerlab wires the links after the container
# starts, so each is awaited.
#
#   env LAG_MEMBERS="eth1 eth2" LAG_PORTS="eth3" LAG_MTU=1600

set -eu

for ifname in $LAG_MEMBERS $LAG_PORTS; do
  i=0
  until ip link show "$ifname" >/dev/null 2>&1; do
    i=$((i + 1))
    [ "$i" -lt 60 ] || { echo "interface $ifname never appeared" >&2; exit 1; }
    sleep 1
  done
done

ip link add bond0 type bond mode 802.3ad lacp_rate fast miimon 100 xmit_hash_policy layer3+4
for ifname in $LAG_MEMBERS; do
  # A link joins a bond only while it is down.
  ip link set "$ifname" down
  ip link set "$ifname" mtu "${LAG_MTU:-1500}"
  ip link set "$ifname" master bond0
  ip link set "$ifname" up
done
ip link set bond0 mtu "${LAG_MTU:-1500}"
ip link add br0 type bridge
ip link set br0 mtu "${LAG_MTU:-1500}"
ip link set bond0 master br0
for ifname in $LAG_PORTS; do
  ip link set "$ifname" mtu "${LAG_MTU:-1500}"
  ip link set "$ifname" master br0
  ip link set "$ifname" up
done
ip link set bond0 up
ip link set br0 up
# A bridge would otherwise swallow the group addresses a subscriber's
# protocols use; LACP's own (01:80:c2:00:00:02) ends at the bond below
# it and is never the bridge's to forward.
echo 0 > /sys/class/net/br0/bridge/multicast_snooping

exec sleep infinity
