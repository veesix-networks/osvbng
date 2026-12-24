#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Regenerates the committed VPP binapi bindings (ADR 0013). The input is
# always the ADR 0012 build container's own artifacts, never a system
# VPP and never a local tree: bindings generated against a different VPP
# than the one we ship are a silent ABI mismatch, which is the failure
# class both ADRs exist to prevent.
#
# Run after changing a plugin .api file or the VPP pin, and commit the
# result in the same PR. CI cannot check this (building VPP in CI is
# ruled out by the minutes policy), so the review does.

set -euo pipefail
cd "$(dirname "$0")/.."
# The build container, its volumes and the plugin sources belong to the
# vpp/ submodule (osvbng-vpp, ADR 0025); this script only reads them.
source vpp/build/builder.sh

# Bindings live with the driver that owns them, not in gen/ beside the
# CP-UP contract: they are one dataplane's private vocabulary, and
# nothing outside internal/dataplane/vpp may import them (ADR 0013).
OUT=internal/dataplane/vpp/binapi
IMPORT_PREFIX=github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi

# What the agent actually calls. Transitive imports are pulled in by the
# generator; adding a call site means adding its API file here.
API_FILES=(
  # af_packet carries the lab host interfaces the driver creates
  # itself (ADR 0015).
  af_packet
  interface
  # ip carries ip_table_add_del_v2 and sw_interface_set_table for the
  # Vrf and CoreInterface entities.
  ip
  bng_punt
  bng_srg
  # bng_pppoe programs the PppoeSession entity and the echo offload
  # (ADR 0034); bng_ipoe the IpoeSession entity and the circuit's
  # anti-spoof filter (ADR 0036).
  bng_pppoe
  bng_ipoe
  # bng_l2tp programs the L2tpTunnel and L2tpSession entities, a
  # PppoeSession's handoff member and an L2TP-transport circuit
  # (design/l2tp.md, "The driver").
  bng_l2tp
  # vxlan programs the VxlanTerminator entity on osvbng-vpp's patched
  # plugin (ADR 0091 point 1, design/vxlan.md).
  vxlan
  # bng_l2gw programs an L2GW circuit's arming and the L2gwCircuit
  # lines (ADR 0091 point 5, design/l2gw.md).
  bng_l2gw
  # bng_qos answers the policer capability the Hello advertises (ADR
  # 0060); its types ride the two session plugins' adds.
  bng_qos
  # cgnat programs the NatPool and NatMapping entities and answers the
  # nat_modes capability (ADR 0062).
  cgnat
  # lcp is linux-cp's pair API: the kernel mirror of a CoreInterface
  # (ADR 0038 point 7) and the pair dump adoption reads.
  lcp
  # mpls carries sw_interface_set_mpls_enable for CoreInterface.mpls_
  # enabled and the interface dump adoption reads (ADR 0057 point 5).
  mpls
  # bond makes one port of the devices a node binds to a role, and lacp
  # reads each member's state for the port's status (ADR 0111).
  bond
  lacp
  # vlib says which CPU each worker is on, for the load a user plane shows
  # (ADR 0134).
  vlib
  # Dump requests need memclnt's control ping to terminate a stream, so
  # the generated rpc code imports it whether or not we call it directly.
  memclnt
)

if ! docker volume inspect "$WORK_VOL" >/dev/null 2>&1; then
  echo "no VPP work volume: run make vpp-build first" >&2
  exit 1
fi

STAGE=$(mktemp -d)
trap 'rm -rf "$STAGE"' EXIT

# Our plugin names come from this tree, not from the container: inside
# it they are symlinks into a mount only the build scripts provide, so a
# glob there finds nothing.
PLUGINS=()
for dir in vpp/plugins/*/; do
  [ -f "$dir/CMakeLists.txt" ] || continue
  PLUGINS+=("$(basename "$dir")")
done

# The install tree carries core and upstream-plugin api json; our own
# plugins are only in the build tree until VPP is installed, so they are
# copied in beside them.
docker run --rm -v "$WORK_VOL":/work -v "$STAGE":/out "$IMG" bash -c '
set -euo pipefail
api=/work/vpp/build-root/install-vpp-native/vpp/share/vpp/api
if [ ! -d "$api" ]; then
  echo "no api json in the work volume: run make vpp-build first" >&2
  exit 1
fi
cp -r "$api"/* /out/
for name in "$@"; do
  # Every api file of the plugin directory: a plugin may carry a
  # types file beside its messages (bng_qos_types.api), which the
  # bindings of the plugins importing it need under its own name.
  # No apostrophe in here: this script is one single-quoted string.
  found=$(find /work/vpp/build-root/build-vpp-native -path "*/plugins/${name}/*" \
    -name "*.api.json" -print)
  if [ -z "$found" ]; then
    # A plugin with no .api is legitimate (pure datapath, no control
    # surface); one whose api json has simply not been built yet is
    # not, and shows up as a generator failure on the allowlist below.
    echo "note: ${name} has no api json in the build tree, skipping" >&2
    continue
  fi
  cp $found /out/plugins/
done
chmod -R a+rw /out' -- "${PLUGINS[@]}"

rm -rf "$OUT"
mkdir -p "$OUT"

# Stamp the generated files with the VPP the bindings actually came
# from; provenance is the whole point of ADR 0013, and the generator
# writes "unknown" when it cannot work it out from a bare api directory.
VPP_VERSION=$(docker run --rm -v "$WORK_VOL":/work "$IMG" \
  git -C /work/vpp describe --tags --always --dirty)
export VPP_VERSION

GENERATOR="$(go env GOPATH)/bin/binapi-generator"
if [ ! -x "$GENERATOR" ]; then
  echo "binapi-generator not installed: run make tools" >&2
  exit 1
fi

# Generated code is byte-tied to the generator, so the pinned version in
# the Makefile is the one that must have produced what we commit.
"$GENERATOR" \
  --input="$STAGE" \
  --output-dir="$OUT" \
  --import-prefix="$IMPORT_PREFIX" \
  --no-source-path-info \
  "${API_FILES[@]}"

gofmt -w "$OUT"
echo "generated:"
ls "$OUT"
