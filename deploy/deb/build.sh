#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Builds osvbng's own debs for a host install (ADR 0098 point 2), four
# packages whose boundaries are what an update restarts:
#
#   osvbng            the CLI with `install` and `update`, yangtree
#   osvbng-cp         the control plane and its unit      (CP restart)
#   osvbng-up         the agent binary, nothing else      (agent respawn,
#                                                          VPP keeps forwarding)
#   osvbng-dataplane  the supervisor, the unit, FRR's     (user plane restart)
#                     files; depends on the VPP debs and
#                     FRR at exact versions
#
# With plain dpkg-deb: the binaries are static, so there is nothing for
# debhelper to compute. No maintainer script starts, stops or restarts
# a daemon on an install or an update; the update tool decides that
# from the package list. Removing osvbng-dataplane is the one
# exception: its prerm stops the user plane and removes its kernel
# devices (deploy/deb/dataplane.prerm).
#
#   deploy/deb/build.sh <version> <out-dir>
#
# The VPP debs must be in vpp/dist (make vpp-build): osvbng-dataplane
# names their version.

set -euo pipefail
cd "$(dirname "$0")/../.."

version=${1:?usage: deploy/deb/build.sh <version> <out-dir>}
out=${2:?usage: deploy/deb/build.sh <version> <out-dir>}
arch=amd64
vpp_deb=$(ls vpp/dist/vpp_*.deb 2>/dev/null | head -1)
[ -n "$vpp_deb" ] || { echo "no VPP debs in vpp/dist: run make vpp-build first" >&2; exit 1; }
vpp_version=$(dpkg-deb -f "$vpp_deb" Version)

# FRR as the release was tested (ADR 0038 point 2): osvbng's own build
# from the frr/ submodule (ADR 0117), the debs docker/Dockerfile.up
# installs.
frr_deb=$(ls frr/dist/frr_*.deb 2>/dev/null | head -1)
[ -n "$frr_deb" ] || { echo "no FRR debs in frr/dist: run make frr-build first" >&2; exit 1; }
frr_version=$(dpkg-deb -f "$frr_deb" Version)

# osvbng-dataplane is versioned by its content, not by the release: a
# release that changes neither its files nor the VPP and FRR debs under
# it ships the same osvbng-dataplane, so an update restarts no user
# plane for it. The version is the latest of when its own inputs last
# changed and the VPP and FRR debs' build revisions (all
# yyyymmddhhmm.hash in UTC, so they sort as strings), which needs the
# history: a shallow checkout is refused.
own_revision=$(TZ=UTC git log -1 --date=format-local:%Y%m%d%H%M --format=%cd.%h -- \
  docker/up-entrypoint.sh docker/frr-daemons docker/frr-restart.sh \
  deploy/deb/osvbng-up.service deploy/deb/up.env deploy/deb/dataplane.preinst \
  deploy/deb/dataplane.prerm deploy/deb/bind-dpdk-ports.sh)
# Shallow is a property of this commit's history, not of the clone: a
# clone that fetched some other branch shallow still has all of ours.
shallow=$(git rev-parse --git-common-dir)/shallow
if [ -z "$own_revision" ] || { [ -s "$shallow" ] && git rev-list HEAD | grep -q -x -F -f "$shallow"; }; then
  echo "cannot date the dataplane package's inputs: needs this commit's full git history" >&2
  exit 1
fi
vpp_revision=${vpp_version##*+osvbng}
[ "$vpp_revision" != "$vpp_version" ] || { echo "VPP debs carry no osvbng revision: $vpp_version" >&2; exit 1; }
frr_revision=${frr_version##*+osvbng}
[ "$frr_revision" != "$frr_version" ] || { echo "FRR debs carry no osvbng revision: $frr_version" >&2; exit 1; }
dataplane_version=$own_revision
[[ "$vpp_revision" > "$dataplane_version" ]] && dataplane_version=$vpp_revision
[[ "$frr_revision" > "$dataplane_version" ]] && dataplane_version=$frr_revision

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$out"

CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -ldflags "-s -w -X main.version=$version" \
  -o "$work/bin/" ./cmd/osvbng-cp ./cmd/osvbng-up ./cmd/osvbng ./cmd/yangtree

# control <package> <version> <description> [<field: value> ...]
control() {
  local pkg=$1 ver=$2 desc=$3
  shift 3
  mkdir -p "$work/$pkg/DEBIAN"
  {
    echo "Package: $pkg"
    echo "Version: $ver"
    echo "Architecture: $arch"
    echo "Maintainer: The osvbng Authors <https://github.com/veesix-networks/osvbng>"
    echo "Section: net"
    echo "Priority: optional"
    echo "Homepage: https://docs.osvbng.v6n.io"
    local field
    for field in "$@"; do echo "$field"; done
    echo "Description: $desc"
  } > "$work/$pkg/DEBIAN/control"
}

# Files under /etc are conffiles: dpkg keeps the operator's copy across
# an update.
conffiles() {
  local pkg=$1
  (cd "$work/$pkg" && find etc -type f | sed 's|^|/|') > "$work/$pkg/DEBIAN/conffiles"
}

pack() {
  local pkg=$1 ver
  ver=$(sed -n 's/^Version: //p' "$work/$pkg/DEBIAN/control")
  install -D -m 0644 LICENSE "$work/$pkg/usr/share/doc/$pkg/copyright"
  dpkg-deb --root-owner-group -b "$work/$pkg" "$out/${pkg}_${ver}_${arch}.deb" >/dev/null
  echo "$out/${pkg}_${ver}_${arch}.deb"
}

control osvbng "$version" "osvbng command line: configuration, install and update"
install -D -m 0755 "$work/bin/osvbng" "$work/osvbng/usr/bin/osvbng"
install -D -m 0755 "$work/bin/yangtree" "$work/osvbng/usr/bin/yangtree"
pack osvbng

control osvbng-cp "$version" "osvbng control plane" \
  "Depends: osvbng (= $version), redis-server"
install -D -m 0755 "$work/bin/osvbng-cp" "$work/osvbng-cp/usr/bin/osvbng-cp"
install -D -m 0644 deploy/deb/osvbng-cp.service "$work/osvbng-cp/usr/lib/systemd/system/osvbng-cp.service"
install -D -m 0644 deploy/deb/cp.env "$work/osvbng-cp/etc/osvbng/cp.env"
conffiles osvbng-cp
pack osvbng-cp

control osvbng-up "$version" "osvbng user plane agent" \
  "Depends: osvbng-dataplane"
install -D -m 0755 "$work/bin/osvbng-up" "$work/osvbng-up/usr/bin/osvbng-up"
pack osvbng-up

# Exact versions: the plugins are built into this VPP (ADR 0012), and
# FRR's rendered configuration is proven against this FRR.
control osvbng-dataplane "$dataplane_version" "osvbng user plane: VPP, FRR and their supervisor" \
  "Depends: vpp (= $vpp_version), vpp-plugin-core (= $vpp_version), vpp-plugin-dpdk (= $vpp_version), frr (= $frr_version), frr-pythontools (= $frr_version), iproute2, util-linux"
install -D -m 0755 docker/up-entrypoint.sh "$work/osvbng-dataplane/usr/lib/osvbng/up-supervisor"
install -D -m 0755 docker/frr-restart.sh "$work/osvbng-dataplane/usr/bin/frr-restart"
install -D -m 0755 deploy/deb/bind-dpdk-ports.sh "$work/osvbng-dataplane/usr/lib/osvbng/bind-dpdk-ports"
install -D -m 0644 docker/frr-daemons "$work/osvbng-dataplane/usr/share/osvbng/frr-daemons"
install -D -m 0644 deploy/deb/osvbng-up.service "$work/osvbng-dataplane/usr/lib/systemd/system/osvbng-up.service"
install -D -m 0644 deploy/deb/up.env "$work/osvbng-dataplane/etc/osvbng/up.env"
install -D -m 0755 deploy/deb/dataplane.preinst "$work/osvbng-dataplane/DEBIAN/preinst"
install -D -m 0755 deploy/deb/dataplane.prerm "$work/osvbng-dataplane/DEBIAN/prerm"
conffiles osvbng-dataplane
pack osvbng-dataplane
