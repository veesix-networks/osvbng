#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# One steady load case from the box node (ADR 0116, osvbng #711): BNG
# Blaster with DPDK on the peer node brings a protocol's subscribers
# up, holds the mix on every one of them and says what was lost.
#
#   blaster.sh run <access> <gbps> <sessions> <seconds> <out-dir>
#   blaster.sh down
#
# BLASTER_PCI names the generator's two ports, the access side first
# (the ConnectX-5's unless given); BLASTER_IO=kernel runs every case
# through their kernel interfaces, for a card BNG Blaster's image has
# no DPDK driver bound for, at the rate one thread of the kernel path
# carries.
#
# The result is BNG Blaster's own report, <out-dir>/report.json, with
# the box's and the generator's port counts before and after beside
# it. The peer is reached as `ssh peer`, as run.sh reaches it.

set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
PEER=${PEER:-peer}
IMAGE=${BLASTER_IMAGE:-veesixnetworks/bngblaster:1.3.0-dpdk}
PCI=${BLASTER_PCI:-0000:12:00.0,0000:12:00.1}

user=${SUDO_USER:-$(id -un)}
if [ "$user" = root ]; then
  user=$(stat -c %U "$here")
fi
as_user() { if [ "$(id -un)" = "$user" ]; then "$@"; else sudo -u "$user" "$@"; fi; }
peer() { as_user ssh -o BatchMode=yes "$PEER" "$@"; }
cli() { peer "sudo docker exec blaster bngblaster-cli /run/blaster.sock $*"; }

case "${1:-}" in
run)
  access=$2 gbps=$3 sessions=$4 seconds=$5 out=$6
  mkdir -p "$out"
  # A case whose frames are past what BNG Blaster's DPDK port sends
  # (it leaves the port at the driver's default MTU) runs through the
  # generator's kernel interfaces, their MTU raised for the run. Slow,
  # which such a case does not mind: it asks whether a frame passes.
  kernel=
  if [ "$access" = pppoe-full ] || [ "${BLASTER_IO:-}" = kernel ]; then
    kernel=$(peer "for p in ${PCI//,/ }; do n=\$(ls /sys/bus/pci/devices/\$p/net); sudo ip link set \$n mtu 1600 up; printf '%s ' \$n; done")
  fi
  # shellcheck disable=SC2086
  python3 "$here/blaster_config.py" "$access" "$gbps" "$sessions" $kernel > "$out/blaster.json" 2> "$out/offered-pps"
  # Written on the peer as root: whoever ran the rig there last, a
  # session's user or a runner's, owns what is in the directory.
  peer 'sudo mkdir -p /srv/trex/blaster && sudo rm -f /srv/trex/blaster/report.json /srv/trex/blaster/blaster.log'
  peer 'sudo tee /srv/trex/blaster/blaster.json > /dev/null' < "$out/blaster.json"
  peer 'sudo tee /srv/trex/blaster/node.sh > /dev/null' < "$here/node.sh"
  # No pause frames either way and each port's count before, as run.sh
  # has them for TRex and for the same reason: the generator's ports
  # here, the box's by the user plane itself (ADR 0115).
  peer 'sudo bash /srv/trex/blaster/node.sh flow-control-off'
  # Nothing else on the CPUs its threads poll on, those of
  # blaster_config.py's cpusets, 1 to 12 (node.sh cpus-away).
  peer 'sudo bash /srv/trex/blaster/node.sh cpus-away 1-13' > /dev/null
  # Nothing else's memory on the node the generator receives on, as
  # run.sh has it for TRex: a ConnectX port discards what it cannot
  # write to the host when something else uses that node's memory
  # (node.sh memory-away).
  peer 'sudo bash /srv/trex/blaster/node.sh memory-away 1-13' > /dev/null
  "$here/node.sh" pause > "$out/pause-box-before.json"
  peer 'sudo bash /srv/trex/blaster/node.sh pause' > "$out/pause-generator-before.json"
  # A run that died leaves its hugepage files, and the next finds no
  # memory on the card's NUMA node.
  peer "sudo docker rm -f blaster trex >/dev/null 2>&1 || true; sudo rm -f /dev/hugepages/rtemap_*
    sudo docker run -d --name blaster --privileged --network host \
      -v /dev/hugepages:/dev/hugepages -v /sys:/sys -v /dev/infiniband:/dev/infiniband -v /srv/trex/blaster:/work \
      $IMAGE bngblaster -C /work/blaster.json -S /run/blaster.sock -J /work/report.json -L /work/blaster.log -l info >/dev/null"
  # Whether BNG Blaster logged a line within three minutes, and lives.
  logged() {
    for _ in $(seq 1 90); do
      if peer "grep -q '$1' /srv/trex/blaster/blaster.log 2>/dev/null"; then return 0; fi
      peer 'sudo docker inspect -f "{{.State.Running}}" blaster 2>/dev/null | grep -q true' || return 1
      sleep 2
    done
    return 1
  }
  # The traffic starts when every session is up (osvbng #891). The box
  # holds its workers for each change of a session, up to 0.7 ms on a
  # ConnectX-5, and drops nothing: its rings keep what arrives. It then
  # sends what it kept at line rate out of both ports, 200 Gb/s into a
  # generator whose two ports share one PCIe 3.0 slot, and the
  # generator's card discards what it cannot write to its host. With
  # sessions coming up under traffic that was 50 to 6,600 frames a run,
  # all in the first three seconds, and with traffic after them none;
  # the workers held 4 ms by hand, no session changing, was 33,000 a
  # port.
  up=0
  if logged 'ALL SESSIONS ESTABLISHED' && cli traffic-start > /dev/null && logged 'ALL STREAM TRAFFIC FLOWS VERIFIED'; then
    up=1
  fi
  if [ "$up" = 1 ]; then
    sleep "$seconds"
    # Traffic first, then the sessions: BNG Blaster otherwise sends
    # upstream for two seconds into sessions it has released, which
    # the box drops and counts.
    cli traffic-stop > /dev/null
    sleep 3
  fi
  cli test-stop > /dev/null 2>&1 || true
  # BNG Blaster clears 16 calls a second of an L2TP tunnel (measured,
  # osvbng #882), so a thousand in one take 62 seconds. Killed before it
  # is done, it leaves the box a tunnel the next run's first calls meet.
  for _ in $(seq 1 $((60 + sessions / 16))); do
    peer 'sudo docker inspect -f "{{.State.Running}}" blaster 2>/dev/null | grep -q true' || break
    sleep 1
  done
  peer 'sudo docker logs blaster 2>&1 | tail -n 40' > "$out/blaster.out" || true
  peer 'sudo docker rm -f blaster >/dev/null 2>&1; sudo rm -f /dev/hugepages/rtemap_*' || true
  if [ -n "$kernel" ]; then
    peer "for n in $kernel; do sudo ip link set \$n mtu 1500; done" || true
  fi
  peer 'cat /srv/trex/blaster/blaster.log' > "$out/blaster.log" || true
  "$here/node.sh" pause > "$out/pause-box-after.json"
  peer 'sudo bash /srv/trex/blaster/node.sh pause' > "$out/pause-generator-after.json"
  if [ "$up" != 1 ]; then
    echo "the subscribers and their flows did not all come up; BNG Blaster's log:" >&2
    tail -n 8 "$out/blaster.log" >&2 || true
    tail -n 5 "$out/blaster.out" >&2 || true
    exit 1
  fi
  peer 'cat /srv/trex/blaster/report.json' > "$out/report.json"
  ;;
down)
  peer 'sudo docker rm -f blaster >/dev/null 2>&1; sudo rm -f /dev/hugepages/rtemap_*' || true
  peer '[ -f /srv/trex/blaster/node.sh ] && sudo bash /srv/trex/blaster/node.sh restore > /dev/null' || true
  ;;
*)
  echo "usage: $0 run <access> <gbps> <sessions> <seconds> <out-dir> | down" >&2
  exit 1
  ;;
esac
