#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Clones the study-only reference repos into refs/ (gitignored). Index
# and license firewall: context/research/reference-repos.md. VPP pins
# to the dataplane target version (feedback rule: dataplane targets
# VPP 26.06).

set -euo pipefail
cd "$(dirname "$0")/.."
mkdir -p refs

clone() {
  local url="$1" dir="$2" ref="${3:-}"
  if [ -d "refs/$dir/.git" ]; then
    echo "refs/$dir already present"
    return
  fi
  git clone --depth 1 ${ref:+--branch "$ref"} "$url" "refs/$dir"
}

clone https://github.com/vyos/vyos-1x.git vyos-1x
clone https://github.com/FRRouting/frr.git frr
clone https://github.com/FDio/vpp.git vpp v26.06
clone https://github.com/rtbrick/bngblaster.git bngblaster
clone https://github.com/cilium/cilium.git cilium
clone https://github.com/FreeRADIUS/freeradius-server.git freeradius-server release_3_2_7
clone https://github.com/accel-ppp/accel-ppp.git accel-ppp
