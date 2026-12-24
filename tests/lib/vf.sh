#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Virtual functions of an Intel card's two ports for a suite
# (tests/83-vf-queues). Run as root.
#
#   vf.sh take <card> <count>   <count> functions on each port, the first of
#                               each on vfio-pci, trusted; prints the two
#   vf.sh give <card>           the ports as they were found
#
# <card> is the card's address without the function, 0000:37:00.

set -euo pipefail
pci=/sys/bus/pci/devices

# The functions made with no driver: a count changes through zero, and a
# kernel driver on each would only be taken off again.
make() {
  echo 0 >"$1/sriov_numvfs"
  echo "$3" >"$1/sriov_drivers_autoprobe"
  echo "$2" >"$1/sriov_numvfs"
}

case "${1:-}" in
take)
  for port in 0 1; do
    dev=$pci/$2.$port keep=/run/osvbng-vf-$2.$port net=$(ls "$pci/$2.$port/net")
    [ -e "$keep" ] || echo "$(cat "$dev/sriov_numvfs") $(cat "$dev/net/$net/mtu")" >"$keep"
    make "$dev" "$3" 0
    # A function is refused a frame size over its port's, and then
    # receives nothing.
    ip link set "$net" mtu "$(ip -d link show "$net" | grep -oE 'maxmtu [0-9]+' | cut -d' ' -f2)" up
    ip link set "$net" vf 0 mac "02:00:5e:83:00:0$port"
    ip link set "$net" vf 0 trust on
    ip link set "$net" vf 0 spoofchk off
    vf=$(basename "$(readlink "$dev/virtfn0")")
    modprobe vfio-pci
    echo vfio-pci >"$pci/$vf/driver_override"
    echo "$vf" >/sys/bus/pci/drivers_probe
    [ "$(basename "$(readlink "$pci/$vf/driver")")" = vfio-pci ]
    echo "$vf"
  done
  ;;
give)
  for port in 0 1; do
    dev=$pci/$2.$port keep=/run/osvbng-vf-$2.$port
    [ -e "$keep" ] || continue
    read -r count mtu <"$keep"
    make "$dev" "$count" 1
    ip link set "$(ls "$dev/net")" mtu "$mtu"
    rm "$keep"
  done
  ;;
*)
  sed -n '6,14p' "$0" >&2
  exit 2
  ;;
esac
