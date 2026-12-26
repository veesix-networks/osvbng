#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# One load run from the box node (design/load.md): the generator on
# the peer node, the box's counters sampled here, and the parts merged
# into one result file with its report.
#
#   run.sh generator-up            TRex on the peer, in its container
#                                  (TREX_FLAGS=--software for the churn profile:
#                                  TRex passes DHCP to its services beside the
#                                  load only in that mode)
#   run.sh generator-down
#   run.sh run <spec.json> <out-dir> <up-container>
#
# The peer is reached as `ssh peer` (osvbng-dut, tests/lib/peer.sh).
# TRex's release archive is on the peer under /srv/trex (the image is
# built from trex.Dockerfile here on first use).

set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
PEER=${PEER:-peer}
TREX_VERSION=${TREX_VERSION:-v3.08}
TREX_CORES=${TREX_CORES:-20}
# The card at both ends, by its address without the function: the like
# cards sit in like slots on the lab's two nodes. 0000:37:00 is the
# box's X520 and the generator's X710.
export LOAD_CARD=${LOAD_CARD:-0000:12:00}

# Whose `ssh peer` it is: the user who ran sudo. A suite started under
# sudo runs its keywords' own sudo as root, so SUDO_USER is root there,
# and root has no peer alias: the user is then this checkout's owner
# (tests/lib/peer.sh does the same).
user=${SUDO_USER:-$(id -un)}
if [ "$user" = root ]; then
  user=$(stat -c %U "$here")
fi
as_user() { if [ "$(id -un)" = "$user" ]; then "$@"; else sudo -u "$user" "$@"; fi; }
peer() { as_user ssh -o BatchMode=yes "$PEER" "$@"; }

push() { # the rig's files to the peer and into the container
  # Written on the peer as root: whoever ran the rig there last, a
  # session's user or a runner's, owns what is in the directory.
  tar -C "$here" -cf - loadrig.py trex_ipoe.py vpp_sampler.py trex.Dockerfile trex_cfg.yaml node.sh |
    peer 'sudo mkdir -p /srv/trex/load && sudo tar -C /srv/trex/load -xf - --no-same-owner'
}

case "${1:-}" in
generator-up)
  push
  peer "set -e
    cd /srv/trex
    [ -d $TREX_VERSION ] || curl -fsS https://trex-tgn.cisco.com/trex/release/$TREX_VERSION.tar.gz | sudo tar xzf -
    sudo docker image inspect osvbng-trex:$TREX_VERSION >/dev/null 2>&1 || sudo docker build -q -t osvbng-trex:$TREX_VERSION -f load/trex.Dockerfile load
    # The ports' own MACs: the card delivers nothing addressed to another.
    sudo LOAD_CARD=$LOAD_CARD bash load/node.sh take-card
    set -- \$(sudo LOAD_CARD=$LOAD_CARD bash load/node.sh card-macs); m0=\$1; m1=\$2
    sed -e \"s/12:00/${LOAD_CARD#0000:}/g\" -e \"s/@MAC0@/\$m0/\" -e \"s/@MAC1@/\$m1/\" load/trex_cfg.yaml | sudo tee trex_cfg.yaml > /dev/null
    sudo docker rm -f trex >/dev/null 2>&1 || true
    # The generator's ports discard as the box's do when something
    # else uses the memory of the node TRex receives on (node.sh
    # memory-away): a churn run lost 26 frames at the generator's own
    # port that way. Its CPUs are the trex_cfg.yaml's, 1 to 13.
    # Nothing else runs on them either (cpus-away).
    sudo bash load/node.sh cpus-away 1-13
    sudo bash load/node.sh memory-away 1-13
    sudo docker run -d --name trex --privileged --network host \
      -v /srv/trex/$TREX_VERSION:/opt/trex -v /srv/trex/trex_cfg.yaml:/etc/trex_cfg.yaml:ro -v /srv/trex/load:/opt/load:ro \
      -v /dev/hugepages:/dev/hugepages -v /sys:/sys -v /lib/modules:/lib/modules:ro -v /dev/infiniband:/dev/infiniband \
      osvbng-trex:$TREX_VERSION ./t-rex-64 -i -c $TREX_CORES --no-ofed-check --no-scapy-server ${TREX_FLAGS:-} >/dev/null
    for i in \$(seq 1 60); do sudo docker logs trex 2>&1 | grep -q 'Link Up' && break; sleep 2; done
    sudo docker logs trex 2>&1 | grep -c 'Link Up - speed' | grep -qx 2"
  echo "generator up"
  ;;
generator-down)
  # Its hugepages stay as files when it is killed, and a user plane started
  # there next finds none free.
  peer 'sudo docker rm -f trex >/dev/null 2>&1 || true; sudo sh -c "cat /proc/[0-9]*/maps 2>/dev/null | grep -q /dev/hugepages/rtemap_ || find /dev/hugepages -maxdepth 1 -name \"rtemap_*\" -delete"; [ -f /srv/trex/load/node.sh ] && sudo bash /srv/trex/load/node.sh restore >/dev/null || true; [ -f /srv/trex/load/node.sh ] && sudo LOAD_CARD='"$LOAD_CARD"' bash /srv/trex/load/node.sh give-card'
  echo "generator down"
  ;;
run)
  spec=$2 out=$3 up=$4
  mkdir -p "$out"
  push
  peer 'sudo tee /srv/trex/load/spec.json > /dev/null' < "$spec"
  # The two nodes' clocks, so the box's samples sit on the generator's
  # time line: the box's clock less the peer's, the ssh round trip halved.
  a=$(date +%s.%N); g=$(peer 'date +%s.%N'); b=$(date +%s.%N)
  offset=$(python3 -c "print(round(($a + $b) / 2 - $g, 4))")
  # No pause frames either way: the generator's ports are turned off
  # here, the box's by the user plane itself (ADR 0115), which
  # merge.py then holds the run to with each port's count before it.
  peer 'sudo LOAD_CARD='"$LOAD_CARD"' bash /srv/trex/load/node.sh flow-control-off'
  "$here/node.sh" pause > "$out/pause-box-before.json"
  peer 'sudo LOAD_CARD='"$LOAD_CARD"' bash /srv/trex/load/node.sh pause' > "$out/pause-generator-before.json"
  rm -f "$out/sampler.jsonl"
  python3 "$here/vpp_sampler.py" "$up" "$out/sampler.jsonl" 1 &
  sampler=$!
  trap 'kill $sampler 2>/dev/null || true' EXIT
  sleep 4
  rc=0
  # The box's statistics are on its loopback (vpp_sampler.py); the
  # generator reads them there through this connection, to tell the
  # control frames of a trial from its traffic.
  as_user ssh -o BatchMode=yes -o ExitOnForwardFailure=yes -R 127.0.0.1:19482:127.0.0.1:9482 "$PEER" \
    'sudo docker exec trex python3 -W ignore /opt/load/loadrig.py /opt/load/spec.json' > "$out/generator.json" 2> "$out/generator.log" || rc=$?
  sleep 6
  kill "$sampler" 2>/dev/null || true
  wait "$sampler" 2>/dev/null || true
  trap - EXIT
  # A generator that died wrote no result, or TRex's client wrote its
  # last warning where the result goes: say so with what each said
  # last, and keep TRex's own log, which the next generator-up removes.
  if ! python3 -c 'import json,sys; json.load(open(sys.argv[1]))' "$out/generator.json" 2>/dev/null; then
    peer 'sudo docker logs trex 2>&1 | tail -n 300' > "$out/trex.log" 2>&1 || true
    echo "the generator wrote no result (exit $rc); its log, then TRex's:" >&2
    tail -n 5 "$out/generator.log" >&2
    grep -iE "assert|error|abort|signal|core dump" "$out/trex.log" | tail -n 5 >&2 || true
    exit 1
  fi
  "$here/node.sh" context > "$out/node.json"
  peer 'LOAD_CARD='"$LOAD_CARD"' bash /srv/trex/load/node.sh context' > "$out/generator-node.json"
  "$here/node.sh" pause > "$out/pause-box-after.json"
  peer 'sudo LOAD_CARD='"$LOAD_CARD"' bash /srv/trex/load/node.sh pause' > "$out/pause-generator-after.json"
  # As the checkout's owner: git refuses a tree another user owns.
  commit=$(as_user git -C "$here" describe --always --dirty 2>/dev/null || echo unknown)
  python3 "$here/merge.py" "$out/generator.json" "$out/sampler.jsonl" "$out/node.json" "$out/generator-node.json" "$commit" "$offset" "$out/result.json"
  python3 "$here/report.py" "$out/result.json" "$out/report.html"
  exit $rc
  ;;
*)
  echo "usage: $0 generator-up | generator-down | run <spec.json> <out-dir> <up-container>" >&2
  exit 1
  ;;
esac
