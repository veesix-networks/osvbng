#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# What tests/86-release-update updates from and to: the VM image of the
# last published release as an operator downloads it, checked against
# its published digest, and this checkout as the release after it,
# built the way release.yml builds a bundle and signed with a key made
# for the run, which the box trusts as a self-builder's (ADR 0098
# point 8).
#
#   release-update.sh <out-dir>
#
# In <out-dir> afterwards:
#
#   from               the version of the last release
#   last.qcow2         its image (a link into the cache)
#   candidate.bundle   this checkout as 99.0.0, and its .sig
#   test.pub           the public half of the run's key
#
# OSVBNG_FROM names another release than the last. The VPP debs must be
# in vpp/dist (make vpp-build), FRR's in frr/dist (make frr-build).

set -euo pipefail
cd "$(dirname "$0")/../.."

out=${1:?usage: release-update.sh <out-dir>}
rm -rf "$out" 2>/dev/null || sudo rm -rf "$out"
mkdir -p "$out"
out=$(cd "$out" && pwd)
releases=https://github.com/veesix-networks/osvbng/releases

from=${OSVBNG_FROM:-}
if [ -z "$from" ]; then
  # GitHub answers /latest with the last release that is neither a draft
  # nor a pre-release.
  latest=$(curl -fsSLI -o /dev/null -w '%{url_effective}' "$releases/latest")
  from=${latest##*/v}
fi
echo "$from" > "$out/from"

# Kept between runs beside Debian's image (host-vm.sh); a published
# image never changes.
cache=${OSVBNG_VM_CACHE:-$HOME/.cache/osvbng-vm}
image=osvbng-$from-debian13-amd64.qcow2
if [ ! -f "$cache/$image" ]; then
  mkdir -p "$cache"
  curl -fsSL -m 900 -o "$cache/$image.part" "$releases/download/v$from/$image"
  want=$(curl -fsSL "$releases/download/v$from/$image.sha256" | awk '{print $1}')
  echo "$want  $cache/$image.part" | sha256sum -c --status || {
    echo "the image of $from does not match its published digest" >&2
    rm -f "$cache/$image.part"
    exit 1
  }
  mv "$cache/$image.part" "$cache/$image"
fi
ln -s "$cache/$image" "$out/last.qcow2"

keys=$(go run ./cmd/bundle keygen)
OSVBNG_RELEASE_KEY=$(sed -n 's/^private: //p' <<<"$keys")
export OSVBNG_RELEASE_KEY
sed -n 's/^public: //p' <<<"$keys" > "$out/test.pub"

./deploy/deb/build.sh 99.0.0 "$out/debs" >/dev/null
debs=("$out/debs"/*.deb vpp/dist/libvppinfra_*.deb vpp/dist/vpp_*.deb
  vpp/dist/vpp-plugin-core_*.deb vpp/dist/vpp-plugin-dpdk_*.deb
  frr/dist/frr_*.deb frr/dist/frr-pythontools_*.deb)
./deploy/deb/deps.sh "$out/deps" "${debs[@]}"
# The data format is what release.yml gives, which is
# dataformat.Current.
format=$(sed -n 's/.*-data-format \([0-9]*\).*/\1/p' .github/workflows/release.yml | head -1)
go run ./cmd/bundle create -version 99.0.0 -base debian13 -arch amd64 -data-format "$format" \
  -packages deploy/deb/packages -out "$out/candidate.bundle" "${debs[@]}" "$out/deps"/*.deb
