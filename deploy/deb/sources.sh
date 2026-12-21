#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Packs the source of every Debian package a release's image and
# bundle redistribute into one tar (ADR 0126 point 7), from
# snapshot.debian.org by exact name and version, so what is published
# is the source of the binaries shipped and not of whatever Debian
# holds on the day.
#
#   deploy/deb/sources.sh <list> <out.tar>
#
# <list> is a source package and its version a line, as
# deploy/image/build.sh writes it beside the image (<image>.sources)
# from the built guest's dpkg. Each file is checked against the
# SHA-1 snapshot.debian.org names it by.

set -euo pipefail

list=${1:?usage: deploy/deb/sources.sh <list> <out.tar>}
out=${2:?usage: deploy/deb/sources.sh <list> <out.tar>}
api=https://snapshot.debian.org

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/src"

while read -r name version; do
  [ -n "$name" ] || continue
  # Each source file by its hash: srcfiles lists them, fileinfo names
  # each hash's file.
  curl -fsS -m 60 --retry 3 "$api/mr/package/$name/$version/srcfiles?fileinfo=1" > "$work/info.json" || {
    echo "snapshot.debian.org has no source $name $version" >&2
    exit 1
  }
  python3 - "$work/info.json" <<'EOF' > "$work/files"
import json, sys
info = json.load(open(sys.argv[1]))
for h in info["result"]:
    names = {f["name"] for f in info["fileinfo"][h["hash"]]}
    for n in sorted(names):
        print(h["hash"], n)
EOF
  mkdir -p "$work/src/$name"
  while read -r hash file; do
    [ -f "$work/src/$name/$file" ] && continue
    curl -fsS -m 1800 --retry 3 -o "$work/src/$name/$file" "$api/file/$hash"
    echo "$hash  $work/src/$name/$file" | sha1sum -c --status || {
      echo "$name: $file does not match its hash" >&2
      exit 1
    }
  done < "$work/files"
done < "$list"

cp "$list" "$work/src/SOURCES"
tar -C "$work/src" -cf "$out" .
