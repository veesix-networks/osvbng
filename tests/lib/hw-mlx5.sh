#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Host plumbing for the ConnectX-5 suites (tests/44-hw-mlx5,
# 49-box-compose, 55-scale-mlx5) on an osvbng-dut node (ADR 0107,
# context design/test-hosts.md): port 0 (ens1f0np0, 0000:12:00.0) is
# up1's, cabled to the peer node's port 0. The peer patches that port
# to its 10G port 1, whose cable comes back to this node's 10G port 1
# (0000:37:00.1, the far port), a port of the access bridge
# (tests/lib/peer.sh). Run as root by the suites' keywords.
#
#   hw-mlx5.sh reset                  both ports as the node keeps them,
#                                     the peer unpatched and released
#   hw-mlx5.sh segment <bridge>       the peer taken and patched, the far
#                                     port into the access bridge, port 0
#                                     and its far end held at 100G
#   hw-mlx5.sh far-netdev             the far port's name on this node
#   hw-mlx5.sh port-in <container>    port 0's netdev into the k3s node's netns
#   hw-mlx5.sh send <dst> <src> <tags> <count>
#                                     raw frames out of the far port
#   hw-mlx5.sh send-held <dst> <src> <tags> <count>
#                                     the same while up1's VPP is stopped
#   hw-mlx5.sh carrier <down|up>      port 0's carrier, from its far end
#
# Nothing here binds a driver: an mlx5 port stays on mlx5_core (ADR
# 0052 amendment of 2026-11-30 point 2, MLX-1).

set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
peer=$here/peer.sh
port=ens1f0np0
port_pci=0000:12:00.0
pci=/sys/bus/pci/devices/$port_pci
# The 10G card differs between the nodes (an X520 on one, an X710 on
# the other), and so does its port's name.
far=$(ls /sys/bus/pci/devices/0000:37:00.1/net)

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
    ethtool -K "$far" rxvlan on txvlan on rx-vlan-filter on 2>/dev/null || true
    ip link set "$far" up
    # Port 0's VFs back as the node keeps them.
    if systemctl cat osvbng-dut-vfs >/dev/null 2>&1; then
      systemctl restart osvbng-dut-vfs
    fi
    "$peer" unpatch "$port_pci"
    "$peer" release
    ;;
  segment)
    # The access segment: blaster and up2 reach up1 through the bridge,
    # the far port and the peer. The bridge passes both tag stacks and
    # IPv6 multicast untouched, so no VLAN filtering and no snooping;
    # the far port neither strips nor filters a tag and is promiscuous,
    # since the subscribers' MACs are not its own.
    "$peer" take "the far end of $(hostname)'s ConnectX-5 port 0"
    "$peer" patch "$port_pci"
    # The SR-IOV device plugin offers no PF that has VFs, and the node
    # gives every port some (osvbng-dut): port 0 has none while the
    # suite holds it, as a PF handed whole to a UP would on a node.
    echo 0 >"$pci/sriov_numvfs"
    ip link set "$2" type bridge vlan_filtering 0 mcast_snooping 0
    ip link set "$far" up
    ip link set "$far" promisc on
    ethtool -K "$far" rxvlan off txvlan off rx-vlan-filter off 2>/dev/null || true
    ip link set "$far" master "$2"
    # Both ends of port 0's cable advertise 100G alone. With its full
    # advertisement port 0 follows whatever speed its far end is forced
    # to within five seconds, and the carrier loss of the link event
    # case would end by itself (measured 2026-11-30: 40G, 10G and 1G
    # were all followed).
    ethtool -s "$port" speed 100000 autoneg on
    "$peer" ethtool "$port_pci" speed 100000 autoneg on
    "$peer" link "$port_pci" up >/dev/null
    ;;
  far-netdev)
    echo "$far"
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
    # The lever, measured 2026-11-30. A ConnectX port's admin state, a
    # devlink reload and its unbind from mlx5_core all leave the far
    # end's carrier up (the firmware keeps the link, KEEP_ETH_LINK_UP),
    # and mstlink --port_state DN is refused for the same reason. A
    # speed port 0 does not advertise does drop it, within 40 ms of the
    # call, and it stays down until the far end is back at 100G.
    case "$2" in
      down)
        "$peer" ethtool "$port_pci" speed 40000 autoneg off
        ;;
      up)
        "$peer" ethtool "$port_pci" speed 100000 autoneg on
        "$peer" link "$port_pci" up >/dev/null
        ;;
      *)
        echo "hw-mlx5: carrier down or up" >&2
        exit 2
        ;;
    esac
    ;;
  *)
    sed -n '14,26p' "$0" >&2
    exit 2
    ;;
esac
