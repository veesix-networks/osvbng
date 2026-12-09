#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# The releases tests/56-host-packages installs and updates between,
# built from this checkout the way release.yml builds a release's
# (deploy/deb/build.sh, deploy/deb/fetch-frr.sh, cmd/bundle), and
# signed with a key made for the run: the box trusts it as a
# self-builder's, from /etc/osvbng/release-keys (ADR 0098 point 8).
#
#   host-bundles.sh <out-dir>
#
# In <out-dir> afterwards:
#
#   first.bundle    0.0.1, what the box is installed from
#   second.bundle   0.0.2, the same dataplane packages: an update to it
#                   restarts the control plane and the agent only
#   broken.bundle   0.0.3, whose osvbng-cp exits at once
#   altered.bundle  second.bundle with one byte changed, under
#                   second.bundle's signature
#   test.pub        the public half of the run's key
#   osvbng          the command, as the first release ships it
#
# The VPP debs must be in vpp/dist (make vpp-build).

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

./deploy/deb/fetch-frr.sh "$out/frr" >/dev/null

# bundle <name> <version>: debs/<version> into <name>.bundle.
bundle() {
  go run ./cmd/bundle create -version "$2" -base debian13 -arch amd64 -data-format 1 \
    -out "$out/$1.bundle" \
    "$out/debs/$2"/*.deb vpp/dist/libvppinfra_*.deb vpp/dist/vpp_*.deb \
    vpp/dist/vpp-plugin-core_*.deb vpp/dist/vpp-plugin-dpdk_*.deb "$out/frr"/*.deb
}

for version in 0.0.1 0.0.2 0.0.3; do
  ./deploy/deb/build.sh "$version" "$out/debs/$version" >/dev/null
done

# The broken release: its control plane's executable is replaced in
# the built package, so the unit starts it and it is gone at once.
cp_deb=$out/debs/0.0.3/osvbng-cp_0.0.3_amd64.deb
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
dpkg-deb -R "$cp_deb" "$work/cp"
printf '#!/bin/sh\necho "this release does not start" >&2\nexit 1\n' > "$work/cp/usr/bin/osvbng-cp"
dpkg-deb --root-owner-group -b "$work/cp" "$cp_deb" >/dev/null

bundle first 0.0.1
bundle second 0.0.2
bundle broken 0.0.3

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
