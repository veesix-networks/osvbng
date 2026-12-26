#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Builds the three images the layer-3 labs need. Prerequisites: make
# vpp-build has filled vpp/dist in the submodule (the UP image installs
# those debs, ADR 0012's one-artifact-set rule), and make frr-build has
# filled frr/dist (osvbng's FRR, ADR 0117).

set -euo pipefail
cd "$(dirname "$0")/.."

# The image tags are the host's, shared by every checkout on it, so the
# build holds the host while it runs (scripts/host-claim.sh): a build
# beside another checkout's suite retagged the image that suite's next
# container started from.
if [ -z "${OSVBNG_HOST_CLAIMED:-}" ]; then
  exec env OSVBNG_HOST_CLAIMED=1 scripts/host-claim.sh run "image build" -- tests/build-images.sh "$@"
fi

ls vpp/dist/vpp_*.deb >/dev/null 2>&1 || {
  echo "vpp/dist is empty: run make vpp-build first" >&2
  exit 1
}
# The UP image records the VPP core its debs came from, which the plugin
# sync checks (scripts/lab-sync.sh); a dist from before the record has
# none, and one release build writes it.
[ -s vpp/dist/vpp-core ] || {
  echo "vpp/dist has no vpp-core record: run make vpp-build" >&2
  exit 1
}
# The UP image installs osvbng's own FRR build (ADR 0117).
ls frr/dist/frr_*.deb frr/dist/frr-pythontools_*.deb >/dev/null 2>&1 || {
  echo "frr/dist has no FRR debs: run make frr-build first" >&2
  exit 1
}

# Some of archive.ubuntu.com's addresses accept a connection and then
# send nothing (seen from every host on 2026-11-10), and apt waits on
# them indefinitely: a hardware run sat 25 minutes in apt-get update.
# Each build is bounded and retried; the layer cache keeps the steps
# that finished, so a retry resumes at the stuck one with a fresh DNS
# pick.
build() {
  local attempt
  for attempt in 1 2 3; do
    timeout 20m docker build "$@" && return 0
    echo "docker build $* failed or stalled (attempt $attempt)" >&2
  done
  return 1
}

# Lab binaries are coverage-instrumented (ADR 0027): the topology
# mounts a GOCOVERDIR and the suites harvest it into .cover/lab/.
build -t osvbng-dev:latest -f docker/Dockerfile --build-arg GOFLAGS=-cover .
build -t osvbng-up:local -f docker/Dockerfile.up --build-arg GOFLAGS=-cover .

# The image is published and pulled; only when the pull fails is it
# built from a bngblaster-docker clone beside this checkout, or the one
# BNGBLASTER_DOCKER names.
if ! docker image inspect veesixnetworks/bngblaster:0.9.30 >/dev/null 2>&1; then
  docker pull veesixnetworks/bngblaster:0.9.30 ||
    build -t veesixnetworks/bngblaster:0.9.30 \
      "${BNGBLASTER_DOCKER:-../bngblaster-docker}"
fi

# The pppd subscriber (tests/09-pppoe-cp-restart), a second PPP oracle;
# the packages alone, so the build is the layer cache after the first.
build -t osvbng-pppd:local tests/pppd

# The upstream DHCPv4 server of tests/14-dhcp-relay-proxy (ADR 0039
# point 8): Kea 3, our own recipe in tests/kea; the packages alone, so
# the build is the layer cache after the first.
build -t osvbng-kea:local tests/kea

# The LAC oracle of tests/46-l2tp-lns (design/l2tp.md "The lab"):
# xl2tpd with pppd on Debian 12, the build research/l2tp.md read; the
# packages alone, so the build is the layer cache after the first.
build -t osvbng-xl2tpd:local tests/xl2tpd

# The lab's core router (ADR 0038 point 13, tests/lib/frr-core.sh): the
# FRR project's image at the release docker/Dockerfile.up pins, so the
# core speaks the same FRR as the members. Docker Hub's frrouting/frr
# stopped at 8.4.1; the releases live on quay.io.
FRR_CORE_IMAGE=quay.io/frrouting/frr:10.7.1
# Every third-party image a topology names: the topologies deploy with
# image-pull-policy Never, so one missing locally (pruned, a fresh
# box) fails a suite at deploy before any test runs.
# The k3s node and the OCI registry are tests/21-k3s-install's; the
# images the node runs inside (Multus, the device plugin) it pulls
# itself.
for image in "$FRR_CORE_IMAGE" alpine:3.20 redis:7-alpine freeradius/freeradius-server:3.2.7 python:3.12-alpine \
  veesixnetworks/bngblaster:1.3.0-dpdk \
  rancher/k3s:v1.36.5-k3s1 registry:2.8.3; do
  if ! docker image inspect "$image" >/dev/null 2>&1; then
    docker pull "$image"
  fi
done
# The second NETCONF client of tests/34-netconf (ADR 0061 point 14):
# netopeer2-cli in the sysrepo project's image, which publishes one
# tag, so the pull is by digest (netopeer2 2.8.21, pushed 2025-05-16)
# and the topology names the tag.
NETOPEER2_DIGEST=sha256:efc408c392a2970f211227ba3a79fe157281e3d2914b8c4298095e6be4f4fe91
if ! docker image inspect sysrepo/netopeer2:latest >/dev/null 2>&1; then
  docker pull "sysrepo/netopeer2@$NETOPEER2_DIGEST"
  docker tag "sysrepo/netopeer2@$NETOPEER2_DIGEST" sysrepo/netopeer2:latest
fi
echo "images ready"
