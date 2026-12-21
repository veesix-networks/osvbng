#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# The Debian 13 guest tests/56-host-packages installs osvbng on (ADR
# 0098 point 11): Debian's own cloud image under KVM, a fresh overlay
# disk per run, three virtio NICs. The first is QEMU's user network,
# the guest's default route (apt reaches Debian through it) with SSH
# forwarded from the host's loopback; the other two are taps on the
# host bridges named, the access and the core ports of the box. The
# serial console is a UNIX socket (console.sock) for host-console.py
# and is logged to serial.log.
#
#   host-vm.sh up <dir> [<access bridge> <core bridge>]
#   host-vm.sh running <dir>            exit 0 when the guest's QEMU runs
#   host-vm.sh halt <dir>               power the guest off, keep its disk
#   host-vm.sh power-off <dir>          the guest's power lost: QEMU killed
#                                       where it stands, everything of the
#                                       guest's kept
#   host-vm.sh power-on <dir>           a guest that lost power or was
#                                       halted, started again on its disk
#   host-vm.sh is-off <dir>             exit 0 when the guest has a disk
#                                       and no QEMU
#   host-vm.sh wait <dir> [seconds]     until SSH answers and cloud-init is done
#   host-vm.sh ssh <dir> <command>      as root in the guest
#   host-vm.sh put <dir> <file>... <guest dir>
#   host-vm.sh password <dir>           root's password on the console
#   host-vm.sh down <dir>
#
# Without the bridges the guest has the first NIC alone, which is all
# deploy/image/build.sh needs of it; OSVBNG_VM_BASE names another
# image than Debian's to start from (a built osvbng image).
#
# What tests/60-acceptance's boxes add (context design/m2-acceptance.md,
# "The rig"), each from the environment of `up`:
#
#   OSVBNG_VM_PASSTHROUGH  devices of this host given whole to the guest,
#                          PCI addresses separated by spaces, in the
#                          guest's slots 3, 4, ... in that order
#   OSVBNG_VM_MGMT         "<bridge> <address/prefix>": a NIC after them
#                          on the bridge, the address the guest's own
#   OSVBNG_VM_NAME         the guest's hostname (bng1)
#
# QEMU and the taps are root's (sudo): the runner's account is not in
# the kvm group. Everything else in <dir> is the caller's.

set -euo pipefail

# Debian's image by its dated build, so a run does not change under a
# suite when Debian publishes the next one: the base a release is
# built on (deploy/deb/base.env, ADR 0126).
# Run from a checkout it reads the file; copied alone to another node
# (tests/60's box B, by tests/lib/acceptance-rig.sh) it is handed the
# two values in its environment.
base_env=$(dirname "$0")/../../deploy/deb/base.env
# shellcheck source=../../deploy/deb/base.env
[ ! -f "$base_env" ] || . "$base_env"
IMAGE_BUILD=${DEBIAN_IMAGE_BUILD:-}
IMAGE_URL=https://cloud.debian.org/images/cloud/trixie/$IMAGE_BUILD/debian-13-genericcloud-amd64-$IMAGE_BUILD.qcow2
IMAGE_SHA512=${DEBIAN_IMAGE_SHA512:-}
# The download is kept between runs, per account.
CACHE=${OSVBNG_VM_CACHE:-$HOME/.cache/osvbng-vm}
SSH_PORT=2456
TAP_ACCESS=osvbng-vm-acc
TAP_CORE=osvbng-vm-core
TAP_MGMT=osvbng-vm-mgmt

cmd=${1:?usage: host-vm.sh up|running|halt|power-off|power-on|is-off|wait|ssh|put|password|down <dir> ...}
dir=${2:?usage: host-vm.sh $cmd <dir> ...}
shift 2

ssh_opts=(-o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR
  -o ConnectTimeout=5 -o BatchMode=yes -i "$dir/key")

running() {
  [ -f "$dir/qemu.pid" ] && sudo kill -0 "$(sudo cat "$dir/qemu.pid")" 2>/dev/null
}

image() {
  [ -n "$IMAGE_BUILD" ] && [ -n "$IMAGE_SHA512" ] || {
    echo "no Debian image named: deploy/deb/base.env, or DEBIAN_IMAGE_BUILD and DEBIAN_IMAGE_SHA512 in the environment" >&2
    exit 1
  }
  local file=$CACHE/debian-13-genericcloud-amd64-$IMAGE_BUILD.qcow2
  if [ ! -f "$file" ]; then
    mkdir -p "$CACHE"
    curl -fsSL -m 900 -o "$file.part" "$IMAGE_URL"
    echo "$IMAGE_SHA512  $file.part" | sha512sum -c --status || {
      echo "the Debian image does not match its digest: $IMAGE_URL" >&2
      rm -f "$file.part"
      exit 1
    }
    mv "$file.part" "$file"
  fi
  echo "$file"
}

# QEMU as `up` composed it, one argument a line in qemu.args, so
# power-on starts the same machine: the taps and the functions on
# vfio-pci outlive a QEMU, and the seed's instance id is the one the
# disk has seen, so cloud-init does nothing a second time.
start() {
  local args
  mapfile -t args <"$dir/qemu.args"
  sudo qemu-system-x86_64 "${args[@]}"
  sudo chown "$(id -u)" "$dir/console.sock" "$dir/serial.log"
}

down() {
  if running; then
    sudo kill "$(sudo cat "$dir/qemu.pid")" 2>/dev/null || true
    for _ in $(seq 1 20); do running || break; sleep 0.5; done
    running && sudo kill -9 "$(sudo cat "$dir/qemu.pid")" 2>/dev/null || true
  fi
  sudo ip link del "$TAP_ACCESS" 2>/dev/null || true
  sudo ip link del "$TAP_CORE" 2>/dev/null || true
  sudo ip link del "$TAP_MGMT" 2>/dev/null || true
  sudo rm -rf "$dir"
}

case "$cmd" in
up)
  access_bridge=${1:-}
  core_bridge=${2:-}
  base=${OSVBNG_VM_BASE:-$(image)}
  down
  mkdir -p "$dir"
  ssh-keygen -q -t ed25519 -N '' -f "$dir/key"
  # The console's login. Made for the run and gone with <dir>; the
  # guest is reachable from this host's loopback only.
  head -c 12 /dev/urandom | base64 | tr -d '/+=' > "$dir/password"
  mkdir "$dir/seed"
  name=${OSVBNG_VM_NAME:-bng1}
  printf 'instance-id: osvbng-host-%s\nlocal-hostname: %s\n' "$(date +%s)" "$name" > "$dir/seed/meta-data"
  cat > "$dir/seed/user-data" <<EOF
#cloud-config
hostname: $name
disable_root: false
ssh_pwauth: false
users:
  - name: root
    lock_passwd: false
    ssh_authorized_keys:
      - $(cat "$dir/key.pub")
chpasswd:
  expire: false
  users:
    - {name: root, password: $(cat "$dir/password"), type: text}
growpart: {mode: auto, devices: ['/']}
EOF
  seed=("$dir/seed/user-data" "$dir/seed/meta-data")
  mgmt=()
  if [ -n "${OSVBNG_VM_MGMT:-}" ]; then
    read -r mgmt_bridge mgmt_address <<<"$OSVBNG_VM_MGMT"
    # Two boxes share the management segment across the nodes, so the
    # NIC's MAC is the address's last octet's, unique on it.
    octet=${mgmt_address%/*}
    mgmt_mac=$(printf '52:54:00:60:00:%02x' "${octet##*.}")
    # A seed's network-config replaces cloud-init's fallback (DHCP on
    # the first NIC), so the first NIC is named here too.
    cat > "$dir/seed/network-config" <<EOF
version: 2
ethernets:
  mgmt-user:
    match: {macaddress: "52:54:00:56:00:10"}
    dhcp4: true
  mgmt-pair:
    match: {macaddress: "$mgmt_mac"}
    addresses: [$mgmt_address]
EOF
    seed+=("$dir/seed/network-config")
    sudo ip tuntap add dev "$TAP_MGMT" mode tap
    sudo ip link set "$TAP_MGMT" master "$mgmt_bridge" up
    mgmt=(-netdev "tap,id=pair,ifname=$TAP_MGMT,script=no,downscript=no"
      -device "virtio-net-pci,netdev=pair,mac=$mgmt_mac")
  fi
  xorriso -as mkisofs -quiet -o "$dir/seed.iso" -V cidata -J -r "${seed[@]}" 2>"$dir/xorriso.log"
  qemu-img create -q -f qcow2 -F qcow2 -b "$base" "$dir/disk.qcow2" 12G
  ports=()
  if [ -n "$access_bridge" ]; then
    for pair in "$TAP_ACCESS:$access_bridge" "$TAP_CORE:${core_bridge:?core bridge}"; do
      sudo ip tuntap add dev "${pair%%:*}" mode tap
      sudo ip link set "${pair%%:*}" master "${pair##*:}" up
    done
    ports=(-netdev "tap,id=acc,ifname=$TAP_ACCESS,script=no,downscript=no"
      -device virtio-net-pci,netdev=acc,mac=52:54:00:56:00:01
      -netdev "tap,id=core,ifname=$TAP_CORE,script=no,downscript=no"
      -device virtio-net-pci,netdev=core,mac=52:54:00:56:00:02)
  fi
  # A device of this host given to the guest whole (it is on vfio-pci
  # here), behind a virtual IOMMU so the guest can put it on vfio-pci
  # itself: the q35 machine, the IOMMU with the interrupt remapping
  # and caching mode a guest's vfio needs, and 48 address bits (VPP's
  # DPDK does not run behind the default 39, context design/
  # test-hosts.md).
  machine=()
  if [ -n "${OSVBNG_VM_PASSTHROUGH:-}" ]; then
    machine=(-machine q35,kernel-irqchip=split
      -device intel-iommu,intremap=on,caching-mode=on,aw-bits=48)
    # After the first NIC: cloud-init gives the guest's default route
    # to the first interface it finds.
    for device in $OSVBNG_VM_PASSTHROUGH; do
      ports+=(-device "vfio-pci,host=$device")
    done
  fi
  ports+=("${mgmt[@]}")
  printf '%s\n' -enable-kvm -cpu host -smp 4 -m 6144 -display none -daemonize \
    "${machine[@]}" \
    -pidfile "$dir/qemu.pid" \
    -chardev "socket,id=con,path=$dir/console.sock,server=on,wait=off,logfile=$dir/serial.log,logappend=on" \
    -serial chardev:con \
    -drive "file=$dir/disk.qcow2,if=virtio" -drive "file=$dir/seed.iso,media=cdrom" \
    -netdev "user,id=mgmt,hostfwd=tcp:127.0.0.1:$SSH_PORT-:22" -device virtio-net-pci,netdev=mgmt,mac=52:54:00:56:00:10 \
    "${ports[@]}" >"$dir/qemu.args"
  start
  ;;
power-off)
  # What a power failure is to the guest: no shutdown, no flush, its
  # units killed with it (tests/60-acceptance ACC-11). SIGKILL, since
  # QEMU answers SIGTERM by stopping in order.
  running || { echo "the guest is not running" >&2; exit 1; }
  sudo kill -9 "$(sudo cat "$dir/qemu.pid")"
  for _ in $(seq 1 20); do running || exit 0; sleep 0.5; done
  echo "the guest's QEMU did not die" >&2
  exit 1
  ;;
power-on)
  running && { echo "the guest is running" >&2; exit 1; }
  start
  ;;
is-off)
  [ -f "$dir/disk.qcow2" ] && ! running
  ;;
halt)
  # A clean power off from inside, so the disk is whole; <dir> stays.
  ssh "${ssh_opts[@]}" -p "$SSH_PORT" root@127.0.0.1 'systemctl poweroff' || true
  for _ in $(seq 1 120); do running || exit 0; sleep 1; done
  echo "the guest did not power off" >&2
  exit 1
  ;;
running)
  running
  ;;
wait)
  for _ in $(seq 1 "${1:-180}"); do
    if ssh "${ssh_opts[@]}" -p "$SSH_PORT" root@127.0.0.1 'cloud-init status --wait >/dev/null 2>&1; true' 2>/dev/null; then
      exit 0
    fi
    sleep 1
  done
  echo "the guest did not answer SSH" >&2
  exit 1
  ;;
ssh)
  ssh "${ssh_opts[@]}" -p "$SSH_PORT" root@127.0.0.1 "$@"
  ;;
put)
  scp -q "${ssh_opts[@]}" -P "$SSH_PORT" "${@:1:$#-1}" "root@127.0.0.1:${*: -1}"
  ;;
password)
  cat "$dir/password"
  ;;
down)
  down
  ;;
*)
  echo "host-vm.sh: unknown command $cmd" >&2
  exit 2
  ;;
esac
