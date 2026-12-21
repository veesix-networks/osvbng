#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Downloads the Debian packages a bundle's debs need that Debian's
# cloud image does not hold (ADR 0126 point 2), at the versions of the
# snapshot deploy/deb/base.env names, into <out-dir>.
#
#   deploy/deb/deps.sh <out-dir> <deb>...
#
# A Debian 13 container is given the cloud image's own package set
# (the image's manifest, published beside it), from the snapshot; apt
# then works out what the debs need beyond it and downloads only
# that. Which packages may come out is not decided here: `bundle
# create -packages deploy/deb/packages` refuses a set that differs
# from the reviewed list. Needs docker.

set -euo pipefail
cd "$(dirname "$0")/../.."
. deploy/deb/base.env

out=${1:?usage: deploy/deb/deps.sh <out-dir> <deb>...}
shift
[ $# -gt 0 ] || { echo "usage: deploy/deb/deps.sh <out-dir> <deb>..." >&2; exit 2; }

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$out" "$work/debs"
cp "$@" "$work/debs/"

manifest=https://cloud.debian.org/images/cloud/trixie/$DEBIAN_IMAGE_BUILD/debian-13-genericcloud-amd64-$DEBIAN_IMAGE_BUILD.json
curl -fsSL -m 120 "$manifest" | python3 -c '
import json, sys
for p in json.load(sys.stdin)["items"][0]["data"]["packages"]:
    print(p["name"])' > "$work/base"
[ -s "$work/base" ] || { echo "the cloud image's manifest lists no packages: $manifest" >&2; exit 1; }

cat > "$work/resolve.sh" <<EOF
set -euo pipefail
rm -f /etc/apt/sources.list.d/*
cat > /etc/apt/sources.list.d/snapshot.sources <<S
Types: deb
URIs: http://snapshot.debian.org/archive/debian/$DEBIAN_SNAPSHOT
Suites: trixie trixie-updates
Components: main
Check-Valid-Until: no

Types: deb
URIs: http://snapshot.debian.org/archive/debian-security/$DEBIAN_SNAPSHOT
Suites: trixie-security
Components: main
Check-Valid-Until: no
S
apt-get update -qq
# The image's set, less what a container cannot boot or does not need
# to: none of it is a dependency of osvbng's debs.
grep -vE '^(linux-image|grub|shim|systemd-boot|efibootmgr)' /w/base | \
  xargs env DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends >/dev/null
rm -f /var/cache/apt/archives/*.deb
env DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends --download-only /w/debs/*.deb >/dev/null
cp /var/cache/apt/archives/*.deb /w/out/ 2>/dev/null || true
chown -R $(id -u):$(id -g) /w/out
EOF
mkdir -p "$work/out"
docker run --rm -v "$work:/w" debian:trixie bash /w/resolve.sh
cp "$work"/out/*.deb "$out/" 2>/dev/null || true
for f in "$out"/*.deb; do
  [ -e "$f" ] || break
  echo "$(dpkg-deb -f "$f" Package) $(dpkg-deb -f "$f" Version)"
done
