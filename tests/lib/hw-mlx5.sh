#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Host plumbing for tests/44-hw-mlx5 on the mlx5 host's ConnectX-5 (context
# design/test-hosts.md): port 0 (enp1s0np0, 0000:01:00.0) is up1's,
# port 1 (enp2s0np1, 0000:02:00.0) is the far end of the one trunk that
# joins them and a port of the access bridge. Run as root by the
# suite's keywords.
#
#   hw-mlx5.sh reset                  both ports as host-setup.sh left them
#   hw-mlx5.sh segment <bridge>       the far port into the access bridge,
#                                     both ports held at 100G
#   hw-mlx5.sh port-in <container>    port 0's netdev into the k3s node's netns
#   hw-mlx5.sh send <dst> <src> <tags> <count>
#                                     raw frames out of the far port
#   hw-mlx5.sh send-held <dst> <src> <tags> <count>
#                                     the same while up1's VPP is stopped
#   hw-mlx5.sh carrier <down|up>      port 0's carrier, from the far port
#
# Nothing here binds a driver: an mlx5 port stays on mlx5_core (ADR
# 0052 amendment of 2026-11-30 point 2, MLX-1).

set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
port=enp1s0np0
pci=/sys/bus/pci/devices/0000:01:00.0
far=enp2s0np1

carrier_of() {
  cat "/sys/class/net/$1/carrier" 2>/dev/null || echo 0
}

# The far port's carrier held for a second: the link trains for about
# four seconds after a speed change and the first LOWER_UP is not
# always the last.
wait_far_carrier() {
  local held=0
  for i in $(seq 1 200); do
    if [ "$(carrier_of "$far")" = 1 ]; then
      held=$((held + 1))
    else
      held=0
    fi
    [ "$held" -ge 10 ] && return 0
    sleep 0.1
  done
  echo "hw-mlx5: $far has no carrier" >&2
  return 1
}

case "${1:-}" in
  reset)
    # Port 0 comes home by itself when the namespace that held it goes,
    # admin down; a destroy still in flight is waited for. It comes
    # home under the name it had there: the role name when the k3s
    # node was destroyed with up1's pod still running (no CNI delete
    # ran to rename it), so it is found by its PCI address and given
    # its own name back.
    for i in $(seq 1 40); do
      [ -n "$(ls "$pci/net" 2>/dev/null)" ] && break
      sleep 0.25
    done
    name=$(ls "$pci/net" 2>/dev/null | head -1)
    [ -n "$name" ] || {
      echo "hw-mlx5: $port is not in the host's namespace" >&2
      exit 1
    }
    if [ "$name" != "$port" ]; then
      # The attachment kept the netdev's own name as an alternative
      # name and an alias, and a rename to one's own altname is
      # refused ("File exists").
      ip link set "$name" down
      ip link property del dev "$name" altname "$port" 2>/dev/null || true
      ip link set "$name" name "$port"
      ip link set "$port" alias ""
    fi
    # The MTU is the last DataplanePort's, set through the PMD.
    ip link set "$port" mtu 1500
    # "autoneg on" alone puts back the full advertisement the segment
    # step narrowed.
    ip link set "$port" up
    ethtool -s "$port" autoneg on
    ip link set "$far" nomaster
    ip link set "$far" promisc off
    ip link set "$far" up
    ethtool -s "$far" autoneg on
    ethtool -K "$far" rxvlan on txvlan on rx-vlan-filter on
    # The far port is kept admin down between runs (its laser stays on:
    # the firmware's KEEP_ETH_LINK_UP).
    ip link set "$far" down
    ;;
  segment)
    # The access segment: blaster and up2 reach up1 through the bridge
    # and the trunk. The bridge passes both tag stacks and IPv6
    # multicast untouched, so no VLAN filtering and no snooping; the
    # far port neither strips nor filters a tag and is promiscuous,
    # since a mlx5 PF drops what misses its steering table and the
    # subscribers' MACs are not its own.
    ip link set "$2" type bridge vlan_filtering 0 mcast_snooping 0
    ip link set "$far" up
    ip link set "$far" promisc on
    ethtool -K "$far" rxvlan off txvlan off rx-vlan-filter off
    ip link set "$far" master "$2"
    # Both ports advertise 100G alone. With its full advertisement port
    # 0 follows whatever speed the far port is forced to within five
    # seconds, and the carrier loss of the link event case would end by
    # itself (measured 2026-11-30: 40G, 10G and 1G were all followed).
    ethtool -s "$port" speed 100000 autoneg on
    ethtool -s "$far" speed 100000 autoneg on
    wait_far_carrier
    ;;
  port-in)
    # The k3s node is a container with a namespace of its own, and the
    # chart's host-device attachment moves the port's netdev from the
    # node's namespace into the pod's (MLX-3): on a real node the
    # netdev is simply there, here it is put there first.
    pid=$(docker inspect -f '{{.State.Pid}}' "$2")
    ip link set "$port" netns "$pid"
    ;;
  send)
    # A packet socket on a bridge port transmits on the wire, past the
    # bridge: the frames reach port 0 whatever the bridge has learned,
    # so what VPP counts is what the port's own filter passed.
    python3 -I "$here/raw-frames.py" "$far" "$2" "$3" "$4" "$5"
    ;;
  send-held)
    # The frames arrive while nothing polls the port, so what VPP
    # counts once it runs again is what the receive ring held
    # (MLX-15). up1's VPP is the one in a pod: the k3s node is a
    # container, so the host sees the process, and up2's is not under
    # kubepods. The trap lets VPP go whatever the send did.
    vpp=""
    for p in $(pgrep -x vpp_main); do
      if grep -q kubepods "/proc/$p/cgroup"; then
        vpp=$p
      fi
    done
    [ -n "$vpp" ] || {
      echo "hw-mlx5: no vpp in a pod on this host" >&2
      exit 1
    }
    trap 'kill -CONT "$vpp"' EXIT
    kill -STOP "$vpp"
    python3 -I "$here/raw-frames.py" "$far" "$2" "$3" "$4" "$5"
    sleep 0.2
    ;;
  carrier)
    # The lever, measured 2026-11-30. The far port's admin state, a
    # devlink reload of it and its unbind from mlx5_core all leave port
    # 0's carrier up (the firmware keeps the link, KEEP_ETH_LINK_UP),
    # and mstlink --port_state DN is refused for the same reason. A
    # speed port 0 does not advertise does drop it, within 40 ms of the
    # call, and it stays down until the far port is back at 100G.
    case "$2" in
      down)
        ethtool -s "$far" speed 40000 autoneg off
        ;;
      up)
        ethtool -s "$far" speed 100000 autoneg on
        wait_far_carrier
        ;;
      *)
        echo "hw-mlx5: carrier down or up" >&2
        exit 2
        ;;
    esac
    ;;
  *)
    sed -n '11,20p' "$0" >&2
    exit 2
    ;;
esac
