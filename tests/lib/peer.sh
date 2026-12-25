#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# The far end of a hardware suite's port, on the peer node (ADR 0107,
# context design/test-hosts.md). Every cable crosses the two nodes, so
# the port a UP holds is wired to a port of the peer, and the frames
# come back to this node over the spare 10G link (L4): the peer patches
# the far port to its own 10G port 1 with tc, a cable through a box,
# with no learning and no filter of its own. Run as root by the
# suites' plumbing (tests/lib/hw-x520.sh, hw-mlx5.sh); the commands
# reach the peer as the user who ran sudo, through osvbng-dut's
# `ssh peer`.
#
#   peer.sh take <purpose>        hold the peer's host claim for this node
#   peer.sh release               give it back, if this node holds it
#   peer.sh patch <pci>           the peer's <pci> joined to its L4 port
#   peer.sh unpatch <pci>         both ports back as the node keeps them
#   peer.sh link <pci> <up|down>  the peer's <pci> set down or up, printing
#                                 when on the peer's clock (the nodes keep
#                                 time by NTP); up returns once its
#                                 carrier has held for a second
#   peer.sh ethtool <pci> <args>  ethtool -s on the peer's <pci>
#   peer.sh bond <cidr> <pci>...  the peer's <pci>s as one 802.3ad bond,
#                                 LACP at the fast rate, with the address:
#                                 the far end of an aggregated port
#                                 (tests/62-hw-lag); prints the bond's MAC
#   peer.sh unbond <pci>...       the bond gone, the ports as the node
#                                 keeps them
#   peer.sh bonded <pci> <yes|no> the peer's <pci> put into the bond or
#                                 taken out of it with its link left up:
#                                 a far end that stops speaking LACP
#   peer.sh bond-state            the bond as the peer's kernel reports it
#   peer.sh probe <pci> <dst-mac>  tests/lib/spread-probe.py's frames out of
#                                 the peer's <pci>, to a MAC address: every
#                                 kind of frame a card has to spread
#                                 (tests/82-card-spread)
#   peer.sh flow <pci> <dst-mac> <count>  one flow of the script's out of it
#   peer.sh flood <pci> <dst-mac> <seconds>  the same flow from the peer's
#                                 kernel (pktgen, eight threads of the
#                                 card's NUMA node), more than any worker
#                                 takes; says how many packets were sent
#
# A PCI address names a port on both nodes: the lab's two machines put
# like cards in like slots (osvbng-dut inventory/lab), so the far end
# of this node's 0000:12:00.0 is the peer's 0000:12:00.0.

set -euo pipefail

# The return path: 10G port 1 on both nodes (the X520's on one, the
# X710's on the other), cabled to each other as L4.
l4=0000:37:00.1
claim=/run/osvbng-host.claim
me=$(hostname)

# Whose `ssh peer` it is: the user who ran sudo. A suite started under
# sudo runs its keywords' own sudo as root, so SUDO_USER is root there,
# and root has no peer alias: the user is then this checkout's owner.
user=${SUDO_USER:-$(id -un)}
if [ "$user" = root ]; then
  user=$(stat -c %U "$(dirname "$0")")
fi

# ssh joins its arguments into one command line for the peer's shell,
# so each is quoted for it.
on_peer() {
  sudo -u "$user" ssh peer "sudo bash -s -- $(printf '%q ' "$@")"
}

case "${1:-}" in
  take)
    # The peer's claim says which node uses it, in host-claim.sh's
    # format, so a lab there is refused naming this node. Its kind is
    # `peer`: no process on the peer holds it, so it is never stale;
    # this node's own claim is what keeps two of its runs apart, and
    # either may take it over from the other.
    on_peer "$claim" "peer of $me" "$2" "$user" <<'EOF'
claim=$1 owner=$2 purpose=$3 user=$4
exec 9>"$claim.lock"
flock 9
if [ -f "$claim" ]; then
  held_owner=$(sed -n 's/^owner=//p' "$claim")
  held_kind=$(sed -n 's/^kind=//p' "$claim")
  held_pid=$(sed -n 's/^pid=//p' "$claim")
  if [ "$held_owner" != "$owner" ] && ! { [ "$held_kind" = running ] && [ ! -d "/proc/$held_pid" ]; }; then
    echo "peer: $(hostname) is held: $(sed -n 's/^purpose=//p' "$claim") by $(sed -n 's/^user=//p' "$claim") from $held_owner" >&2
    exit 1
  fi
fi
printf 'owner=%s\nuser=%s\npurpose=%s\nkind=peer\npid=0\nsince=%s\n' \
  "$owner" "$user" "$purpose" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" >"$claim"
EOF
    ;;
  release)
    on_peer "$claim" "peer of $me" <<'EOF'
claim=$1 owner=$2
exec 9>"$claim.lock"
flock 9
[ -f "$claim" ] || exit 0
[ "$(sed -n 's/^owner=//p' "$claim")" = "$owner" ] && rm -f "$claim"
exit 0
EOF
    ;;
  patch | unpatch)
    on_peer "$1" "$2" "$l4" <<'EOF'
set -eu
what=$1
ifs=""
for p in "$2" "$3"; do
  ifs="$ifs $(ls /sys/bus/pci/devices/$p/net)"
done
set -- $ifs
a=$1 b=$2
for dev in "$a" "$b"; do
  tc qdisc del dev "$dev" ingress 2>/dev/null || true
done
if [ "$what" = patch ]; then
  # Everything that arrives leaves by the other port as it came: both
  # promiscuous for the subscribers' MACs, no VLAN strip or filter so
  # both tag stacks pass, and the largest frame either port takes.
  for dev in "$a" "$b"; do
    ip link set "$dev" mtu "$(ip -d link show "$dev" | grep -o 'maxmtu [0-9]*' | cut -d' ' -f2)"
    ip link set "$dev" promisc on up
    ethtool -K "$dev" rxvlan off txvlan off rx-vlan-filter off >/dev/null 2>&1 || true
    # An X710 keeps its link up when it is set down unless told not
    # to, so the far port's admin state would not reach the carrier.
    ethtool --set-priv-flags "$dev" link-down-on-close on >/dev/null 2>&1 || true
    tc qdisc add dev "$dev" ingress
  done
  tc filter add dev "$a" ingress matchall action mirred egress redirect dev "$b"
  tc filter add dev "$b" ingress matchall action mirred egress redirect dev "$a"
else
  for dev in "$a" "$b"; do
    ip link set "$dev" promisc off mtu 1500 up
    ethtool -K "$dev" rxvlan on txvlan on rx-vlan-filter on >/dev/null 2>&1 || true
    ethtool --set-priv-flags "$dev" link-down-on-close off >/dev/null 2>&1 || true
    # A speed a suite forced is given back as the full advertisement.
    ethtool -s "$dev" autoneg on 2>/dev/null || true
  done
fi
EOF
    ;;
  bond)
    shift
    on_peer "$@" <<'EOF'
cidr=$1
shift
ip link del osvbng-lag 2>/dev/null || true
ip link add osvbng-lag type bond mode 802.3ad lacp_rate fast miimon 100 xmit_hash_policy layer3+4
for pci in "$@"; do
  dev=$(ls /sys/bus/pci/devices/$pci/net)
  # An X710 keeps its link up when it is set down unless told not to,
  # so a suite's `link down` would not reach the other end's carrier.
  ethtool --set-priv-flags "$dev" link-down-on-close on >/dev/null 2>&1 || true
  # A link joins a bond only while it is down.
  ip link set "$dev" down
  ip link set "$dev" master osvbng-lag
  ip link set "$dev" up
done
ip link set osvbng-lag mtu 9000 up
ip addr replace "$cidr" dev osvbng-lag
cat /sys/class/net/osvbng-lag/address
EOF
    ;;
  unbond)
    shift
    on_peer "$@" <<'EOF'
ip link del osvbng-lag 2>/dev/null || true
for pci in "$@"; do
  dev=$(ls /sys/bus/pci/devices/$pci/net)
  ethtool --set-priv-flags "$dev" link-down-on-close off >/dev/null 2>&1 || true
  ip link set "$dev" mtu 1500 up
done
EOF
    ;;
  bonded)
    on_peer "$2" "$3" <<'EOF'
dev=$(ls /sys/bus/pci/devices/$1/net)
if [ "$2" = yes ]; then
  ip link set "$dev" down
  ip link set "$dev" master osvbng-lag
else
  ip link set "$dev" nomaster
fi
ip link set "$dev" up
EOF
    ;;
  probe)
    # The script goes to the peer on its standard input: the peer has
    # no checkout. Its port is found by address, as everywhere here.
    sudo -u "$user" ssh peer "dev=\$(ls /sys/bus/pci/devices/$2/net | head -1); sudo ip link set \$dev up; sudo python3 -I - send \$dev $3" \
      <"$(dirname "$0")/spread-probe.py"
    ;;
  flow)
    sudo -u "$user" ssh peer "dev=\$(ls /sys/bus/pci/devices/$2/net | head -1); sudo ip link set \$dev up; sudo python3 -I - flow \$dev $3 $4" \
      <"$(dirname "$0")/spread-probe.py"
    ;;
  flood)
    on_peer "$2" "$3" "$4" <<'EOF'
dev=$(ls /sys/bus/pci/devices/$1/net | head -1)
node=$(cat /sys/bus/pci/devices/$1/numa_node)
[ "$node" -ge 0 ] || node=0
sudo ip link set "$dev" up
sudo modprobe pktgen
trap 'sudo rmmod pktgen' EXIT
set_to() { echo "$2" | sudo tee "/proc/net/pktgen/$1" >/dev/null; }
i=0 devs=""
for cpu in $(lscpu -p=CPU,NODE | awk -F, -v n="$node" '$2 == n {print $1}' | head -8); do
  set_to "kpktgend_$cpu" "add_device $dev@$cpu"
  for put in "count 0" "delay 0" "clone_skb 100000" "burst 16" "pkt_size 60" "queue_map_min $i" "queue_map_max $i" \
    "dst_mac $2" "src_mac 02:aa:bb:cc:dd:ee" "src_min 10.9.8.7" "src_max 10.9.8.7" "dst_min 192.0.2.9" "dst_max 192.0.2.9" \
    "udp_src_min 4000" "udp_src_max 4000" "udp_dst_min 5000" "udp_dst_max 5000"; do
    set_to "$dev@$cpu" "$put"
  done
  devs="$devs $dev@$cpu" i=$((i + 1))
done
# the write returns when it is interrupted, or when they are done: never
sudo timeout -s INT "$3" sh -c 'echo start > /proc/net/pktgen/pgctrl' || true
for d in $devs; do sudo cat "/proc/net/pktgen/$d"; done | awk '/pkts-sofar/ {n += $2} END {print n}'
EOF
    ;;
  bond-state)
    on_peer <<'EOF'
cat /proc/net/bonding/osvbng-lag
EOF
    ;;
  link)
    on_peer "$2" "$3" <<'EOF'
dev=$(ls /sys/bus/pci/devices/$1/net)
date +%s.%N
ip link set "$dev" "$2"
[ "$2" = up ] || exit 0
held_carrier() {
  # The link trains for some seconds after a raise or a speed change,
  # and the first carrier is not always the last.
  held=0
  for i in $(seq 1 200); do
    if [ "$(cat "/sys/class/net/$dev/carrier" 2>/dev/null)" = 1 ]; then
      held=$((held + 1))
    else
      held=0
    fi
    [ "$held" -ge 10 ] && return 0
    sleep 0.1
  done
  echo "peer: $dev on $(hostname) has no carrier" >&2
  return 1
}
held_carrier
EOF
    ;;
  ethtool)
    pci=$2
    shift 2
    on_peer "$pci" "$@" <<'EOF'
dev=$(ls /sys/bus/pci/devices/$1/net)
shift
ethtool -s "$dev" "$@"
EOF
    ;;
  *)
    sed -n '16,25p' "$0" >&2
    exit 2
    ;;
esac
