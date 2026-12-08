#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# The development cycle's sync (ADR 0063 point 2): builds the binaries
# on the host and puts them into the standing lab's running containers,
# so a change reaches the lab in seconds instead of an image build and
# a redeploy. The CP container is stopped, given the binaries and
# started (its data directory is a host bind, so it resumes its
# journal); the UP agent gets the binary by rename and SIGTERM, which
# the entrypoint's respawn loop answers with the new one while VPP
# keeps forwarding and the new agent adopts it (ADR 0022). With
# --plugins the osvbng-vpp plugins of the last `make vpp-dev` go into
# every UP as well and VPP is restarted, since a .so change needs one.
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
  echo "no running osvbng container: make lab-up suite=<nn-name> first" >&2
  exit 1
fi

bin=.lab/bin
mkdir -p "$bin"
CGO_ENABLED=0 go build -o "$bin/" ./cmd/osvbng-cp ./cmd/osvbng-up ./cmd/osvbng ./cmd/yangtree

# The plugins as the dev build left them in the shared work volume
# (vpp/build/inner-dev.sh): only ours, by the plugin directories of
# the submodule, never VPP's own. From the build's own output
# directory and nowhere else: once a release build has run, the tree
# also holds the copy it staged for the debs (CMakeFiles/debian), which
# a search of the whole tree found first and which a dev build never
# refreshes, so the lab ran the release build's plugin while the fix
# sat beside it (found 2026-11-26 on bng_srg).
if [ -n "$plugins" ]; then
  rm -rf .lab/plugins && mkdir -p .lab/plugins
  names=$(ls vpp/plugins | sed 's/$/_plugin.so/' | tr '\n' ' ')
  docker run --rm -v osvbng-vpp-work-debian13:/work:ro -v "$PWD/.lab/plugins":/out \
    debian:13 sh -c "cd /work/vpp/build-root/build-vpp-native/vpp/lib && for n in $names; do f=\$(find . -path '*/vpp_plugins/*' -name \$n -print -quit); [ -n \"\$f\" ] && cp \$f /out/; done; true"
  ls .lab/plugins/*.so >/dev/null 2>&1 || {
    echo "no plugin .so in the dev build volume: run make vpp-dev first" >&2
    exit 1
  }
fi

for cp in $cps; do
  # docker cp cannot replace a distroless container's running
  # executable in place and the image has no shell to rename one, so
  # the container is stopped around the copy; SIGTERM is its clean
  # exit and the start is the restart the suites already prove.
  docker stop -t 15 "$cp" >/dev/null
  for b in osvbng-cp osvbng yangtree; do docker cp "$bin/$b" "$cp:/usr/bin/$b"; done
  docker start "$cp" >/dev/null
  echo "synced $cp: osvbng-cp, osvbng, yangtree; container restarted"
done

# epoch_count is how many dataplane epochs the agent in a container has
# started, adopted or relaunched alike; wait_epoch waits for one more
# than a count taken before an action. The line is the agent's own, so
# the wait is on the observable, not a sleep. grep -c exits 1 on a
# count of zero, which under set -e would end the script.
epoch_count() { docker logs "$1" 2>&1 | grep -c '"msg":"dataplane epoch started, resyncing"' || true; }
wait_epoch() { # container, count before
  local now
  for _ in $(seq 1 90); do
    now=$(epoch_count "$1")
    [ "$now" -gt "$2" ] && return 0
    sleep 1
  done
  echo "warning: $1 has not started a dataplane epoch after 90 s" >&2
}

for up in $ups; do
  docker cp "$bin/osvbng-up" "$up:/usr/bin/osvbng-up.new"
  docker exec "$up" mv /usr/bin/osvbng-up.new /usr/bin/osvbng-up
  # The agent first: the new one adopts the running VPP (ADR 0022) and
  # a case run before that reads a moving lab.
  epochs=$(epoch_count "$up")
  docker exec "$up" pkill -x osvbng-up
  wait_epoch "$up" "$epochs"
  echo "synced $up: osvbng-up; agent respawned"
  if [ -n "$plugins" ]; then
    dir=$(docker exec "$up" sh -c 'dirname $(find /usr/lib -name bng_punt_plugin.so | head -1)')
    docker exec "$up" mkdir -p /tmp/plugins.new
    for so in .lab/plugins/*.so; do docker cp "$so" "$up:/tmp/plugins.new/"; done
    docker exec "$up" sh -c "mv /tmp/plugins.new/*.so $dir/"
    # Then VPP, under the new agent: the driver relaunches a VPP that
    # exits and reprograms it from its mirror (tests/osvbng.robot Kill
    # VPP). Killing VPP with the old agent still up and the new one
    # adopting mid-launch left the inside interface unprogrammed on
    # tests/42 (2026-11-24): the order is the agent, then VPP.
    epochs=$(epoch_count "$up")
    docker exec "$up" sh -c 'pkill -x vpp_main || pkill -x vpp || true'
    wait_epoch "$up" "$epochs"
    echo "synced $up: plugins; VPP relaunched by the agent"
  fi
  # A VPP restart resets the member's BGP sessions (the loopback's and
  # the VRFs' alike); a case that sends traffic before they are back
  # reads a lab that is still converging. The observable is FRR's own:
  # every configured peer Established again.
  if [ -n "$plugins" ]; then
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
  fi
done
if [ -n "$plugins" ]; then
  # Measured on tests/42 (2026-11-24): 33 s for both members, the first
  # traffic case green two seconds after this returns.
  echo "every VPP relaunched with the dev build's plugins and its BGP peers re-established"
fi

# The CP's first clean audit of every user plane after its restart is
# the point from which a case sees the lab as it was before the sync.
cp_count=$(echo "$cps" | grep -c . || true)
if [ "$cp_count" -gt 0 ]; then
  ups_count=$(echo "$ups" | grep -c . || true)
  first_cp=$(echo "$cps" | head -1)
  started=$(docker inspect -f '{{.State.StartedAt}}' "$first_cp")
  for _ in $(seq 1 60); do
    clean=$(docker logs --since "$started" "$first_cp" 2>&1 | grep -c '"msg":"audit clean"' || true)
    [ "$clean" -ge "$ups_count" ] && break
    sleep 1
  done
  echo "the cp has audited $clean user plane(s) clean since the restart"
fi
