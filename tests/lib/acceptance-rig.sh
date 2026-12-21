#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# The plumbing of tests/60-acceptance on both nodes (context design/
# m2-acceptance.md, "The rig"): the functions of the real ports each
# box, bngblaster and the core take, the management bridge on L4, and
# box B's guest on the peer node. Run as root on node A by the suite's
# keywords; node B is reached as the user who ran sudo, through
# osvbng-dut's `ssh peer`, as tests/lib/peer.sh does.
#
#   acceptance-rig.sh take                 hold node B (a peer claim)
#   acceptance-rig.sh functions            every function the rig uses
#                                          prepared, on both nodes
#   acceptance-rig.sh box-a-devices        box A's functions, as host-vm.sh
#                                          takes them
#   acceptance-rig.sh mgmt                 the PF of L4 in osvbng-acc-mgmt
#                                          on both nodes, the bridge's
#                                          traffic accepted, node A's
#                                          station address on it
#   acceptance-rig.sh machinery <prefix> <sessions>
#                                          the L1 and L3 functions into
#                                          bngblaster's and the core's
#                                          namespaces, bngblaster's
#                                          subscriber MACs in its
#                                          function's filter, the management
#                                          addresses of the witness,
#                                          RADIUS and the CGNAT log
#                                          collector (<prefix> names the
#                                          containers: clab-<lab>-)
#   acceptance-rig.sh put-b <file> <dir>   a file of node A into <dir> on B
#   acceptance-rig.sh box-b <host-vm.sh args...>
#                                          host-vm.sh on node B, with the
#                                          OSVBNG_VM_* of this environment
#                                          and box B's functions
#   acceptance-rig.sh down                 box B's guest gone, both nodes'
#                                          functions and L4 back as
#                                          osvbng-dut keeps them, both
#                                          work directories removed,
#                                          node B given back
#
# Like cards sit in like slots, so a PCI address names a port on both
# nodes (osvbng-dut inventory/lab).

set -euo pipefail
# root's tools, whatever PATH the suite was started with
PATH=$PATH:/usr/sbin:/sbin

here=$(cd "$(dirname "$0")" && pwd)
pci=/sys/bus/pci/devices
access=0000:12:00.0 # ConnectX-5 port 0, L1
core=0000:37:00.0   # 10G port 0, L3
mgmt=0000:37:00.1   # 10G port 1, L4
bridge=osvbng-acc-mgmt
# Box B's work directory on node B: host-vm.sh and the image are put
# there, and its guest directory is under it.
remote=/tmp/vbng-lab/acceptance
user=${SUDO_USER:-$(id -un)}

# The functions below run on either node: node A calls them, node B
# receives them with the script that calls them.
node_lib() {
  cat <<'EOF'
pci=/sys/bus/pci/devices
vf_of() { basename "$(readlink "$pci/$1/virtfn$2")"; }
pf_dev() { ls "$pci/$1/net"; }
# A function trusted with spoof checking off: bngblaster sends from
# every subscriber's MAC, a box answers from its group's virtual MAC.
trust() { ip link set "$(pf_dev "$1")" vf "$2" trust on spoofchk off; }
# What the charts' node unit does to a PF whose VFs carry a UP's ports
# (deploy/helm/prerequisites/dpdk-ports.sh): its largest MTU, or the
# 82599 disables a VF's receive when the guest asks for a frame above
# the PF's ("VF max_frame 1522 out of range": the box sent and heard
# nothing), and all-multicast, without which a trusted VF's is not.
pf_for_vfs() {
  local dev
  dev=$(pf_dev "$1")
  ip link set "$dev" mtu "$(ip -d link show "$dev" | grep -o 'maxmtu [0-9]*' | cut -d' ' -f2)"
  ip link set "$dev" allmulticast on up
}
to_vfio() {
  local vf
  vf=$(vf_of "$1" "$2")
  modprobe vfio-pci
  if [ "$(basename "$(readlink "$pci/$vf/driver" 2>/dev/null)")" != vfio-pci ]; then
    [ ! -e "$pci/$vf/driver" ] || echo "$vf" >"$pci/$vf/driver/unbind"
    echo vfio-pci >"$pci/$vf/driver_override"
    echo "$vf" >/sys/bus/pci/drivers/vfio-pci/bind
  fi
}
in_bridge() {
  local dev
  dev=$(pf_dev "$1")
  ip link show "$2" >/dev/null 2>&1 || ip link add "$2" type bridge
  ip link set "$2" up
  ip link set "$dev" master "$2" up
  # Docker's FORWARD policy is drop and br_netfilter is on, so what is
  # bridged is dropped unless accepted (ADR 0107's amendment).
  iptables -C DOCKER-USER -i "$2" -o "$2" -j ACCEPT 2>/dev/null ||
    iptables -I DOCKER-USER -i "$2" -o "$2" -j ACCEPT
}
# Both ports' functions gone and made again by the node's own unit, so
# nothing of the run's (trust, vfio-pci, a renamed netdev) is left; L4
# out of the bridge.
reset_node() {
  local p vf dev
  for p in "$@"; do
    for link in "$pci/$p"/virtfn*; do
      [ -e "$link" ] || continue
      vf=$(basename "$(readlink "$link")")
      if [ "$(basename "$(readlink "$pci/$vf/driver" 2>/dev/null)")" = vfio-pci ]; then
        echo "$vf" >"$pci/$vf/driver/unbind"
      fi
      printf '\n' >"$pci/$vf/driver_override"
    done
    echo 0 >"$pci/$p/sriov_numvfs"
    ip link set "$(pf_dev "$p")" mtu 1500 allmulticast off
  done
  dev=$(pf_dev "$MGMT")
  ip link set "$dev" nomaster 2>/dev/null || true
  while iptables -D DOCKER-USER -i "$BRIDGE" -o "$BRIDGE" -j ACCEPT 2>/dev/null; do :; done
  systemctl restart osvbng-dut-vfs
}
EOF
}

eval "$(node_lib)"

# A script for node B: the library, its settings, then the commands.
on_b() {
  { node_lib; printf 'MGMT=%s BRIDGE=%s\n' "$mgmt" "$bridge"; cat; } |
    sudo -u "$user" ssh peer "sudo bash -s"
}

case "${1:-}" in
take)
  "$here/peer.sh" take "box B of tests/60-acceptance"
  ;;
functions)
  # Node A: VF 0 of each port stays on its kernel driver for bngblaster
  # and the core router, VF 1 goes to box A.
  for p in "$access" "$core"; do
    pf_for_vfs "$p"
    trust "$p" 0
    trust "$p" 1
    to_vfio "$p" 1
  done
  on_b <<EOF
set -e
for p in $access $core; do
  pf_for_vfs "\$p"
  trust "\$p" 0
  to_vfio "\$p" 0
done
EOF
  ;;
box-a-devices)
  echo "$(vf_of "$access" 1) $(vf_of "$core" 1)"
  ;;
mgmt)
  MGMT=$mgmt BRIDGE=$bridge in_bridge "$mgmt" "$bridge"
  # Node A is the pair's management station (ACC-10): gnmic, the EMS
  # and the metrics scrape reach both boxes from this address.
  ip addr replace 172.30.60.1/24 dev "$bridge"
  on_b <<EOF
set -e
in_bridge $mgmt $bridge
EOF
  ;;
machinery)
  prefix=$2
  move() { # <port> <container>: VF 0's netdev in as eth1, promiscuous
    local dev pid
    dev=$(ls "$pci/$(vf_of "$1" 0)/net")
    pid=$(docker inspect -f '{{.State.Pid}}' "$2")
    if ! nsenter -t "$pid" -n ip link show eth1 >/dev/null 2>&1; then
      ip link set "$dev" netns "$pid"
      nsenter -t "$pid" -n ip link set "$dev" name eth1
    fi
    nsenter -t "$pid" -n ip link set eth1 promisc on up
  }
  move "$access" "${prefix}subscribers"
  move "$core" "${prefix}core"
  # Box A's access function is on the same ConnectX-5 as bngblaster's,
  # and the e-switch forwards a unicast frame between two functions of
  # one port by the receiver's MAC filter: a destination no function
  # holds leaves by the wire, promiscuous or not. So box A's OFFER,
  # Reply and PADO to a subscriber's MAC never reached bngblaster until
  # each subscriber's MAC was in its function's filter, as a box holds
  # its group's virtual MAC in its own. bngblaster 0.9.30 gives session
  # i the MAC 02:00:<mac-modifier, 0>:<i, three bytes>
  # (bbl_sessions_init); <sessions> is its config's sessions.count.
  # The function's filter holds 128 unicast addresses. The kernel takes
  # any number and drops what does not fit, saying so only in its log
  # ("mdev UC list size (N) > (128) max vport list size"), so a count
  # the filter cannot hold is refused here.
  if (($3 > 127)); then
    echo "bngblaster's function holds 127 subscriber MACs, not $3" >&2
    exit 1
  fi
  pid=$(docker inspect -f '{{.State.Pid}}' "${prefix}subscribers")
  for ((i = 1; i <= $3; i++)); do
    mac=$(printf '02:00:00:%02x:%02x:%02x' $((i >> 16 & 255)) $((i >> 8 & 255)) $((i & 255)))
    # add refuses a MAC already there (dev_uc_add_excl), a rerun's case.
    # grep reads the whole list: one that left at its first match would
    # end bridge with SIGPIPE, which pipefail reports as a failure.
    nsenter -t "$pid" -n bridge fdb add "$mac" dev eth1 self permanent 2>/dev/null ||
      nsenter -t "$pid" -n bridge fdb show dev eth1 | grep "^$mac " >/dev/null
  done
  for c in witness:172.30.60.2 freeradius:172.30.60.3 collector:172.30.60.4; do
    pid=$(docker inspect -f '{{.State.Pid}}' "$prefix${c%%:*}")
    nsenter -t "$pid" -n ip addr replace "${c#*:}/24" dev eth1
  done
  ;;
put-b)
  sudo -u "$user" ssh peer "$(printf 'sudo mkdir -p %q && sudo chown %q %q' "$3" "$user" "$3")"
  sudo -u "$user" ssh peer "cat > $(printf '%q' "$3/$(basename "$2")")" <"$2"
  ;;
box-b)
  shift
  devices=$(on_b <<EOF
echo "\$(vf_of $access 0) \$(vf_of $core 0)"
EOF
  )
  # host-vm.sh runs as the user there, as on node A: it calls sudo for
  # QEMU and the taps itself, and keeps Debian's image in its cache.
  # The Debian base host-vm.sh starts from, which it cannot read from
  # the checkout there.
  . "$here/../../deploy/deb/base.env"
  sudo -u "$user" ssh peer "$(printf '%q ' env \
    DEBIAN_IMAGE_BUILD="$DEBIAN_IMAGE_BUILD" DEBIAN_IMAGE_SHA512="$DEBIAN_IMAGE_SHA512" \
    OSVBNG_VM_PASSTHROUGH="$devices" \
    OSVBNG_VM_BASE="${OSVBNG_VM_BASE:-}" \
    OSVBNG_VM_MGMT="${OSVBNG_VM_MGMT:-}" \
    OSVBNG_VM_NAME="${OSVBNG_VM_NAME:-}" \
    bash "$remote/host-vm.sh" "$@")"
  ;;
down)
  sudo -u "$user" ssh peer "bash $remote/host-vm.sh down $remote/box-b" 2>/dev/null || true
  # The nodes' /tmp is tmpfs: the image and the bundles left there hold
  # memory until the next run.
  on_b <<EOF || true
reset_node $access $core
ip link del $bridge 2>/dev/null || true
rm -rf $remote
EOF
  MGMT=$mgmt BRIDGE=$bridge reset_node "$access" "$core"
  # Node A's work directory is the same path, box A's guest already
  # down by the caller.
  rm -rf "$remote"
  "$here/peer.sh" release
  ;;
*)
  sed -n '6,37p' "$0" >&2
  exit 2
  ;;
esac
