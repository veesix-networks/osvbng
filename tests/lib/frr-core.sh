#!/bin/bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Entrypoint of the lab's core router (ADR 0038 point 13): the pinned
# quay.io/frrouting/frr image, the FRR of docker/Dockerfile.up, with a
# suite's frr.conf and the shared daemons file bound in. containerlab
# wires the links after the container starts, so the interfaces named
# in CORE_LINKS are awaited before FRR comes up and sees them all at
# once; CORE_VRFS ("name:table:member,member ...") makes the VRF-lite
# devices a per-VRF suite (05) peers in. Everything routed is in
# frr.conf; nothing here configures a protocol.
#
#   env CORE_LINKS="eth1 eth2 eth3" CORE_VRFS="customer-a:100:eth2,eth4"
#   CORE_BONDS="bond0:eth1,eth3" (an 802.3ad bond of links, the far end
#   of an aggregated port, tests/61: LACP at the fast rate, made before
#   FRR starts so frr.conf's interface is the bond)
#   CORE_MPLS="eth1 eth3" (the links that carry labels, tests/25)

set -euo pipefail

for ifname in ${CORE_LINKS:-}; do
  for i in $(seq 1 60); do
    ip link show "$ifname" >/dev/null 2>&1 && break
    sleep 1
  done
  ip link show "$ifname" >/dev/null 2>&1 || {
    echo "interface $ifname never appeared" >&2
    exit 1
  }
  ip link set "$ifname" up
done

for spec in ${CORE_BONDS:-}; do
  name=${spec%%:*}
  ip link add "$name" type bond mode 802.3ad lacp_rate fast miimon 100 xmit_hash_policy layer3+4
  for m in $(echo "${spec#*:}" | tr ',' ' '); do
    # A link joins a bond only while it is down.
    ip link set "$m" down
    ip link set "$m" master "$name"
    ip link set "$m" up
  done
  ip link set "$name" up
done

for spec in ${CORE_VRFS:-}; do
  name=${spec%%:*}
  rest=${spec#*:}
  table=${rest%%:*}
  members=${rest#*:}
  ip link add "$name" type vrf table "$table"
  ip link set "$name" up
  for m in ${members//,/ }; do
    ip link set "$m" master "$name"
  done
done

# A label switching router (tests/25): the kernel's label table sized to
# its maximum and labelled input admitted on the named links
# (research/specs/linux/mpls-sysctl.md); zebra's `mpls enable` would
# write the second, the first has no FRR command.
if [ -n "${CORE_MPLS:-}" ]; then
  sysctl -qw net.mpls.platform_labels=1048575
  for ifname in $CORE_MPLS; do
    sysctl -qw "net.mpls.conf.$ifname.input=1"
  done
fi

# Both families forward: the pools and the blaster's networks cross the
# core in IPv6 too since #203.
sysctl -qw net.ipv4.ip_forward=1
sysctl -qw net.ipv6.conf.all.forwarding=1
# vtysh reads this before frr.conf; without it every vtysh call prints a
# complaint ahead of its output, which a JSON parser would choke on.
printf 'service integrated-vtysh-config\n' > /etc/frr/vtysh.conf

exec /usr/lib/frr/docker-start
