#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# The releases tests/56-host-packages installs and updates between,
# built from this checkout the way release.yml builds a release's
# (deploy/deb/build.sh, deploy/deb/deps.sh, cmd/bundle), and
# signed with a key made for the run: the box trusts it as a
# self-builder's, from /etc/osvbng/release-keys (ADR 0098 point 8).
#
#   host-bundles.sh <out-dir>
#
# Every bundle carries the Debian packages its debs need above the
# cloud image (ADR 0126), and small packages of the test's own,
# osvbng-e2e-*, which stand for a dependency that a later release
# adds, upgrades or no longer needs. In <out-dir> afterwards:
#
#   first.bundle    0.0.1, what the box is installed from; carries
#                   osvbng-e2e-a 1 and osvbng-e2e-b 1
#   second.bundle   0.0.2, the same dataplane and dependencies: an
#                   update to it restarts the control plane and the
#                   agent only
#   broken.bundle   0.0.3, whose osvbng-cp exits at once
#   deps.bundle     0.0.4, osvbng-e2e-a upgraded to 2, osvbng-e2e-b
#                   gone and osvbng-e2e-c added: a dataplane restart
#   floor.bundle    0.0.5, carrying osvbng-e2e-floor, which needs a
#                   libc6 no Debian 13 has
#   conf.bundle     0.0.6, built with the e2econf tag: its agent
#                   renders one more startup.conf option, which VPP
#                   reads only at its next start
#   later.bundle    0.0.7, built with the e2elater and requestprobe
#                   tags: its control plane reads fields of every
#                   session's kept request at restore (ADR 0128),
#                   writes data format 3 and loads a module with a leaf
#                   the first release's configuration lacks
#   altered.bundle  second.bundle with one byte changed, under
#                   second.bundle's signature
#   test.pub        the public half of the run's key
#   osvbng          the command, as the first release ships it
#
# The VPP debs must be in vpp/dist (make vpp-build), FRR's in
# frr/dist (make frr-build). Needs docker (deploy/deb/deps.sh).

set -euo pipefail
cd "$(dirname "$0")/../.."

out=${1:?usage: host-bundles.sh <out-dir>}
# What another account's run left there is removed as root.
rm -rf "$out" 2>/dev/null || sudo rm -rf "$out"
mkdir -p "$out"
out=$(cd "$out" && pwd)

keys=$(go run ./cmd/bundle keygen)
OSVBNG_RELEASE_KEY=$(sed -n 's/^private: //p' <<<"$keys")
export OSVBNG_RELEASE_KEY
sed -n 's/^public: //p' <<<"$keys" > "$out/test.pub"

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

dataplane=(vpp/dist/libvppinfra_*.deb vpp/dist/vpp_*.deb vpp/dist/vpp-plugin-core_*.deb
  vpp/dist/vpp-plugin-dpdk_*.deb frr/dist/frr_*.deb frr/dist/frr-pythontools_*.deb)

# e2e <name> <version> [<depends>]: one of the test's own packages.
mkdir -p "$out/e2e"
e2e() {
  local dir=$work/$1-$2
  mkdir -p "$dir/DEBIAN"
  {
    echo "Package: $1"
    echo "Version: $2"
    echo "Architecture: all"
    echo "Maintainer: The osvbng Authors <https://github.com/veesix-networks/osvbng>"
    [ -z "${3:-}" ] || echo "Depends: $3"
    echo "Description: a dependency tests/56-host-packages moves between releases"
  } > "$dir/DEBIAN/control"
  dpkg-deb --root-owner-group -b "$dir" "$out/e2e/${1}_${2}_all.deb" >/dev/null
}
e2e osvbng-e2e-a 1
e2e osvbng-e2e-a 2
e2e osvbng-e2e-b 1
e2e osvbng-e2e-c 1
e2e osvbng-e2e-floor 1 "libc6 (>= 99)"

# bundle <name> <version> <e2e deb>...: debs/<version>, the resolved
# dependencies and the test's packages into <name>.bundle, checked
# against deploy/deb/packages and the test's packages as the release
# is against the list alone. FORMAT is the data format the release
# writes, 2 unless said.
bundle() {
  local name=$1 version=$2 list=$work/packages-$1
  shift 2
  cp deploy/deb/packages "$list"
  local deb
  for deb in "$@"; do
    echo "$(dpkg-deb -f "$deb" Package) up MIT -" >> "$list"
  done
  go run ./cmd/bundle create -version "$version" -base debian13 -arch amd64 -data-format "${FORMAT:-2}" \
    -packages "$list" -out "$out/$name.bundle" \
    "$out/debs/$version"/*.deb "${dataplane[@]}" "$out/deps"/*.deb "$@"
}

for version in 0.0.1 0.0.2 0.0.3 0.0.4 0.0.5; do
  ./deploy/deb/build.sh "$version" "$out/debs/$version" >/dev/null
done
# The later releases differ from the first by a build tag alone
# (#860): what a real one changes in its code, these change by tag.
GOFLAGS=-tags=e2econf ./deploy/deb/build.sh 0.0.6 "$out/debs/0.0.6" >/dev/null
GOFLAGS=-tags=e2elater,requestprobe ./deploy/deb/build.sh 0.0.7 "$out/debs/0.0.7" >/dev/null
# The dependencies are those of the first release's debs: every
# release here has the same.
./deploy/deb/deps.sh "$out/deps" "$out/debs/0.0.1"/*.deb "${dataplane[@]}"

# The broken release: its control plane's executable is replaced in
# the built package, so the unit starts it and it is gone at once. It
# passes the update's configuration check (#860), so what refuses it
# is the health check after the install (UPD-5).
cp_deb=$out/debs/0.0.3/osvbng-cp_0.0.3_amd64.deb
dpkg-deb -R "$cp_deb" "$work/cp"
printf '#!/bin/sh\ncase "$*" in *-check-config*) exit 0 ;; esac\necho "this release does not start" >&2\nexit 1\n' > "$work/cp/usr/bin/osvbng-cp"
dpkg-deb --root-owner-group -b "$work/cp" "$cp_deb" >/dev/null

e=$out/e2e
bundle first 0.0.1 "$e/osvbng-e2e-a_1_all.deb" "$e/osvbng-e2e-b_1_all.deb"
bundle second 0.0.2 "$e/osvbng-e2e-a_1_all.deb" "$e/osvbng-e2e-b_1_all.deb"
bundle broken 0.0.3 "$e/osvbng-e2e-a_1_all.deb" "$e/osvbng-e2e-b_1_all.deb"
bundle deps 0.0.4 "$e/osvbng-e2e-a_2_all.deb" "$e/osvbng-e2e-c_1_all.deb"
bundle floor 0.0.5 "$e/osvbng-e2e-a_1_all.deb" "$e/osvbng-e2e-b_1_all.deb" "$e/osvbng-e2e-floor_1_all.deb"
bundle conf 0.0.6 "$e/osvbng-e2e-a_1_all.deb" "$e/osvbng-e2e-b_1_all.deb"
FORMAT=3 bundle later 0.0.7 "$e/osvbng-e2e-a_1_all.deb" "$e/osvbng-e2e-b_1_all.deb"

cp "$out/second.bundle" "$out/altered.bundle"
cp "$out/second.bundle.sig" "$out/altered.bundle.sig"
# One byte in the middle of the archive, wherever that falls.
size=$(stat -c %s "$out/altered.bundle")
printf '\377' | dd of="$out/altered.bundle" bs=1 seek=$((size / 2)) conv=notrunc status=none
cmp -s "$out/second.bundle" "$out/altered.bundle" && {
  # The byte was 0xff already.
  printf '\000' | dd of="$out/altered.bundle" bs=1 seek=$((size / 2)) conv=notrunc status=none
}

dpkg-deb --fsys-tarfile "$out/debs/0.0.1/osvbng_0.0.1_amd64.deb" | tar -x -C "$work" ./usr/bin/osvbng
install -m 0755 "$work/usr/bin/osvbng" "$out/osvbng"
