#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# The development cycle's sync (ADR 0063 point 2): builds the binaries
# on the host and puts into the standing lab's running containers only
# what changed since the last sync into that container, so a change
# reaches the lab in seconds instead of an image build and a redeploy.
# A UP agent gets its binary by rename and SIGTERM, which the
# entrypoint's respawn loop answers with the new one while VPP keeps
# forwarding and the new agent adopts it (ADR 0022). The CP container
# is stopped, given the binaries and started (its data directory is a
# host bind, so it resumes its journal). With --plugins the osvbng-vpp
# plugins of the last `make vpp-dev` go into every UP as well, and VPP
# is restarted when one of them changed, since a .so change needs one.
# Built without -cover: the development cycle measures nothing.
#
#   make lab-sync              the Go binaries
#   make lab-sync SYNC_ARGS=--plugins

set -euo pipefail
cd "$(dirname "$0")/.."

plugins=
for arg in "$@"; do
  case "$arg" in
    --plugins) plugins=1 ;;
    *) echo "usage: $0 [--plugins]" >&2; exit 1 ;;
  esac
done

cps=$(docker ps --filter ancestor=osvbng-dev:latest --format '{{.Names}}')
ups=$(docker ps --filter ancestor=osvbng-up:local --format '{{.Names}}')
if [ -z "$cps$ups" ]; then
  echo "no running osvbng container: make lab-case suite=<nn-name> case=<glob> deploys one" >&2
  exit 1
fi

bin=.lab/bin
mkdir -p "$bin"
CGO_ENABLED=0 go build -o "$bin/" ./cmd/osvbng-cp ./cmd/osvbng-up ./cmd/osvbng ./cmd/yangtree

# What a container already holds is recorded per container id, so a
# redeployed container (a new id, the image's binaries) gets every file
# once and an unchanged binary costs no restart. The image's own
# binaries are never trusted to match the tree: they were built with
# -cover from whatever commit the image was built at.
changed() { # container, file: true when the file differs from the last one synced there
  local id stamp
  id=$(docker inspect -f '{{.Id}}' "$1")
  stamp=".lab/synced/$id/$(basename "$2")"
  [ "$(cat "$stamp" 2>/dev/null || true)" != "$(sha256sum <"$2")" ]
}
synced() { # container, file
  local id
  id=$(docker inspect -f '{{.Id}}' "$1")
  mkdir -p ".lab/synced/$id"
  sha256sum <"$2" >".lab/synced/$id/$(basename "$2")"
}

# The plugins as the dev build left them in its work volume
# (vpp/build/inner-dev.sh): only ours, by the plugin directories of
# the submodule, never VPP's own. The volume's name is the build's own
# (vpp/build/builder.sh), read rather than repeated: a copy of it here
# went stale when the builder moved to Debian 13 and the sync found no
# plugin at all. From the build's own output directory and nowhere
# else: once a release build has run, the tree also holds the copy it
# staged for the debs (CMakeFiles/debian), which a search of the whole
# tree found first and which a dev build never refreshes, so the lab
# ran the release build's plugin while the fix sat beside it (found
# 2026-11-26 on bng_srg).
if [ -n "$plugins" ]; then
  # The builder's own image reads the volume: the dev build that filled
  # it left that image here, so the copy pulls nothing.
  read -r work_vol builder < <(cd vpp && bash -c 'source build/builder.sh && echo "$WORK_VOL $IMG"')
  rm -rf .lab/plugins && mkdir -p .lab/plugins
  names=$(ls vpp/plugins | sed 's/$/_plugin.so/' | tr '\n' ' ')
  docker run --rm --network none -v "$work_vol":/work:ro -v "$PWD/.lab/plugins":/out \
    "$builder" sh -c "cat /work/vpp/.osvbng-core >/out/core 2>/dev/null; cd /work/vpp/build-root/build-vpp-native/vpp/lib && for n in $names; do f=\$(find . -path '*/vpp_plugins/*' -name \$n -print -quit); [ -n \"\$f\" ] && cp \$f /out/; done; true"
  ls .lab/plugins/*.so >/dev/null 2>&1 || {
    echo "no plugin .so in $work_vol: run make vpp-dev first" >&2
    exit 1
  }
  # A plugin built against one VPP core and loaded into a VPP of
  # another can fail in ways no error names. The dev build's core is
  # recorded in its tree and the image's beside its debs (osvbng-vpp
  # build/builder.sh core_id); every UP is checked before any is
  # touched.
  built=$(cat .lab/plugins/core 2>/dev/null || echo unknown)
  for up in $ups; do
    running=$(docker exec "$up" cat /usr/share/osvbng/vpp-core 2>/dev/null || echo unknown)
    if [ "$built" = unknown ] || [ "$built" != "$running" ]; then
      echo "$up runs VPP core $running and the plugins were built against $built: make vpp-build, tests/build-images.sh, then redeploy" >&2
      exit 1
    fi
  done
fi

# epoch_count is how many times the agent in a container has attached
# to its dataplane and put its mirror back, adopted or relaunched
# alike; wait_epoch waits for one more than a count taken before an
# action. The lines are the agent's own, so the wait is on the
# observable, not a sleep: "mirror re-applied" ends an adopt, "epoch
# started" a relaunch. "epoch started, resyncing" alone missed an
# agent that attached before the control plane welcomed it (#851).
# grep -c exits 1 on a count of zero, which under set -e would end the
# script.
epoch_count() { docker logs "$1" 2>&1 | grep -cE '"msg":"dataplane (adopted, mirror re-applied|epoch started)' || true; }
wait_epoch() { # container, count before
  local now
  for _ in $(seq 1 450); do
    now=$(epoch_count "$1")
    [ "$now" -gt "$2" ] && return 0
    sleep 0.2
  done
  echo "warning: $1 has not started a dataplane epoch after 90 s" >&2
}
now() { date -u +%Y-%m-%dT%H:%M:%S.%NZ; }

# The UPs first, then the CP: an agent swap or a CP restart each make
# the UP associate again, and with the CP last every UP's final
# association starts after the CP's start, so the wait at the end
# counts each UP once.
since=
reassociating=0
vpp_restarted=
for up in $ups; do
  if changed "$up" "$bin/osvbng-up"; then
    docker cp "$bin/osvbng-up" "$up:/usr/bin/osvbng-up.new"
    docker exec "$up" mv /usr/bin/osvbng-up.new /usr/bin/osvbng-up
    # The agent first: the new one adopts the running VPP (ADR 0022) and
    # a case run before that reads a moving lab.
    epochs=$(epoch_count "$up")
    since=${since:-$(now)}
    docker exec "$up" pkill -x osvbng-up
    wait_epoch "$up" "$epochs"
    synced "$up" "$bin/osvbng-up"
    reassociating=$((reassociating + 1))
    echo "synced $up: osvbng-up; agent respawned"
  fi
  if [ -n "$plugins" ]; then
    new=
    for so in .lab/plugins/*.so; do
      changed "$up" "$so" && new="$new $so"
    done
    if [ -n "$new" ]; then
      dir=$(docker exec "$up" sh -c 'dirname $(find /usr/lib -name bng_punt_plugin.so | head -1)')
      docker exec "$up" mkdir -p /tmp/plugins.new
      for so in $new; do docker cp "$so" "$up:/tmp/plugins.new/"; done
      docker exec "$up" sh -c "mv /tmp/plugins.new/*.so $dir/"
      # Then VPP, under the new agent: the driver relaunches a VPP that
      # exits and reprograms it from its mirror (tests/osvbng.robot Kill
      # VPP). Killing VPP with the old agent still up and the new one
      # adopting mid-launch left the inside interface unprogrammed on
      # tests/42 (2026-11-24): the order is the agent, then VPP.
      epochs=$(epoch_count "$up")
      docker exec "$up" sh -c 'pkill -x vpp_main || pkill -x vpp || true'
      wait_epoch "$up" "$epochs"
      for so in $new; do synced "$up" "$so"; done
      vpp_restarted="$vpp_restarted $up"
      echo "synced $up:$(for so in $new; do printf ' %s' "$(basename "$so")"; done); VPP relaunched by the agent"
    fi
  fi
done

# A VPP restart resets the member's BGP sessions (the loopback's and
# the VRFs' alike); a case that sends traffic before they are back
# reads a lab that is still converging. The observable is FRR's own:
# every configured peer Established again. Measured on tests/42
# (2026-11-24): 33 s for both members.
for up in $vpp_restarted; do
  pending=1
  for _ in $(seq 1 120); do
    pending=$(docker exec "$up" vtysh -c 'show bgp vrf all summary json' 2>/dev/null | python3 -c '
import json, sys
try:
    d = json.load(sys.stdin)
except Exception:
    print(1); sys.exit()
n = 0
for vrf in d.values():
    for af in vrf.values():
        for peer in (af.get("peers") or {}).values():
            if peer.get("state") != "Established":
                n += 1
print(n)' 2>/dev/null || echo 1)
    [ "$pending" = 0 ] && break
    sleep 1
  done
  [ "$pending" = 0 ] || echo "warning: $up still has $pending BGP peer(s) not Established after 120 s" >&2
done

for cp in $cps; do
  files=
  for b in osvbng-cp osvbng yangtree; do
    changed "$cp" "$bin/$b" && files="$files $b"
  done
  [ -n "$files" ] || continue
  # docker cp cannot replace a distroless container's running
  # executable in place and the image has no shell to rename one, so
  # the container is stopped around the copy; SIGTERM is its clean
  # exit and the start is the restart the suites already prove.
  docker stop -t 15 "$cp" >/dev/null
  for b in $files; do docker cp "$bin/$b" "$cp:/usr/bin/$b"; done
  since=$(now)
  docker start "$cp" >/dev/null
  for b in $files; do synced "$cp" "$bin/$b"; done
  reassociating=$(echo "$ups" | grep -c . || true)
  echo "synced $cp:$files; container restarted"
done

# The lab is where it was before the sync once every UP that associated
# again has had its full sync acknowledged by the CP (internal/cp's
# "sync ack", once per association): from then the UP holds the CP's
# state. Not the first "audit clean", which only proves the same thing
# on the lab's audit tick, ten seconds later. Counted over every CP,
# since in a pair only the leader serves the UPs.
if [ "$reassociating" -gt 0 ] && [ -n "$cps" ]; then
  acks=0
  for _ in $(seq 1 300); do
    acks=0
    for cp in $cps; do
      n=$(docker logs --since "$since" "$cp" 2>&1 | grep -c '"msg":"sync ack"' || true)
      acks=$((acks + n))
    done
    [ "$acks" -ge "$reassociating" ] && break
    sleep 0.2
  done
  if [ "$acks" -ge "$reassociating" ]; then
    echo "the cp has acknowledged the full sync of $acks user plane(s)"
  else
    echo "warning: $acks of $reassociating user plane(s) have their full sync acknowledged after 60 s" >&2
  fi
fi
[ -n "$since$vpp_restarted" ] || echo "nothing changed since the last sync"
