#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Downloads the FRR debs a release bundle carries (ADR 0098 point 4):
# FRR at the pinned version and whatever else of its install comes
# from FRR's own repository and not from Debian (libyang), so a host
# needs no third-party repository to install or update. Resolved by
# apt inside a debian:13 container, so the set is exactly what apt
# would fetch from deb.frrouting.org on a clean host.
#
#   deploy/deb/fetch-frr.sh <out-dir>

set -euo pipefail
cd "$(dirname "$0")/../.."

out=${1:?usage: deploy/deb/fetch-frr.sh <out-dir>}
version=$(cat deploy/deb/frr-version)
mkdir -p "$out"
out=$(cd "$out" && pwd)

timeout 15m docker run --rm -v "$out":/out -e VERSION="$version" -e OWNER="$(id -u):$(id -g)" debian:13 bash -c '
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq --no-install-recommends ca-certificates curl gnupg >/dev/null
curl -fsSL -m 60 https://deb.frrouting.org/frr/keys.gpg | gpg --dearmor -o /usr/share/keyrings/frrouting.gpg
echo "deb [signed-by=/usr/share/keyrings/frrouting.gpg] https://deb.frrouting.org/frr trixie frr-10.7" > /etc/apt/sources.list.d/frr.list
apt-get update -qq
cd /out
# apt verifies each download against the signed index.
apt-get install -y --no-install-recommends --print-uris "frr=$VERSION" "frr-pythontools=$VERSION" |
  awk -F"[ '"'"']" "/deb.frrouting.org/ {print \$2, \$4}" |
  while read -r uri name; do
    apt-get download -qq "${name%%_*}=$(echo "$name" | cut -d_ -f2 | sed "s/%3a/:/g; s/%7e/~/g")"
  done
for f in *%7e*; do [ -e "$f" ] && mv "$f" "${f//%7e/\~}"; done
chown "$OWNER" /out/*.deb
'
ls -1 "$out"/*.deb
