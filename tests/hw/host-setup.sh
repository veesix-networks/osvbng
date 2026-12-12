#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# The lab baseline of a hardware test host (#361, context
# design/test-hosts.md): what the dev box has that the lab suites
# assume, so a suite behaves the same on either. Idempotent; run as
# root on Ubuntu 24.04, then reboot once if it says so (the IOMMU is a
# kernel argument).
#
#   sudo tests/hw/host-setup.sh

set -euo pipefail

# Pins mirror the dev box the suites were written on; bump them there
# first.
DOCKER_VERSION=5:27.5.1-1~ubuntu.24.04~noble
CLAB_VERSION=0.73.0
CLAB_SHA256=e72bd45a9f8d9761660f473f38154c7bb60caabf738a21d15cc60913fd6beee6
# The k3s suites install the charts with the host's helm.
HELM_VERSION=4.3.1
HELM_SHA256=0403a88ae20913d11b10a2467b50087721fea7581736da6b9d3992f5357fe54b

[ "$(id -u)" = 0 ] || { echo "run as root" >&2; exit 1; }
. /etc/os-release
[ "$VERSION_CODENAME" = noble ] || { echo "Ubuntu 24.04 only, found $PRETTY_NAME" >&2; exit 1; }

export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y -qq ca-certificates curl git make jq python3-venv \
  tcpdump lldpd ethtool pciutils numactl >/dev/null
# The release cycle's run puts its result on the commit with gh
# (hw.yml's status steps, scripts/release-gate.sh). Without it the
# job fails at its first step, before any suite.
apt-get install -y -qq gh >/dev/null
# The Debian 13 guest of tests/56 and tests/57 (tests/lib/host-vm.sh):
# the packages are Debian's, so the box they are installed on is a
# guest under KVM whatever the host runs.
apt-get install -y -qq --no-install-recommends qemu-system-x86 qemu-utils xorriso >/dev/null
# DPDK's mlx5 driver works through the kernel's mlx5_ib and ib_uverbs,
# which Ubuntu's cloud image leaves in this package: without them VPP
# and testpmd say "Verbs device not found" (found on the mlx5 host, osvbng
# #506). The cloud image's linux-virtual does not depend on it, so a
# package named for the running kernel is gone at the next kernel:
# the mlx5 host took 6.8.0-151 on 2026-11-30 and came up without either
# module. linux-image-generic depends on the extra modules of every
# kernel it brings.
apt-get install -y -qq linux-image-generic "linux-modules-extra-$(uname -r)" >/dev/null

if ! dpkg -s docker-ce 2>/dev/null | grep -q "^Version: ${DOCKER_VERSION#*:}"; then
  install -m 0755 -d /etc/apt/keyrings
  curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc
  echo "deb [arch=amd64 signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu noble stable" \
    >/etc/apt/sources.list.d/docker.list
  apt-get update -qq
  apt-get install -y -qq --allow-downgrades "docker-ce=$DOCKER_VERSION" \
    "docker-ce-cli=$DOCKER_VERSION" containerd.io docker-buildx-plugin >/dev/null
  apt-mark hold docker-ce docker-ce-cli >/dev/null
fi

if [ "$(containerlab version 2>/dev/null | awk '/version:/ {print $2; exit}')" != "$CLAB_VERSION" ]; then
  deb=$(mktemp --suffix=.deb)
  curl -fsSL -o "$deb" "https://github.com/srl-labs/containerlab/releases/download/v$CLAB_VERSION/containerlab_${CLAB_VERSION}_linux_amd64.deb"
  echo "$CLAB_SHA256  $deb" | sha256sum -c --quiet
  apt-get install -y -qq "$deb" >/dev/null
  rm -f "$deb"
fi

if [ "$(helm version --short 2>/dev/null | cut -d+ -f1)" != "v$HELM_VERSION" ]; then
  tgz=$(mktemp --suffix=.tar.gz)
  curl -fsSL -o "$tgz" "https://get.helm.sh/helm-v$HELM_VERSION-linux-amd64.tar.gz"
  echo "$HELM_SHA256  $tgz" | sha256sum -c --quiet
  tar -xzf "$tgz" -C /usr/local/bin --strip-components=1 linux-amd64/helm
  rm -f "$tgz"
fi

# 2 MiB pages for the UPs' buffer pools (the suites render page-size
# 2M), split by the kernel across both NUMA nodes; the inotify limits
# are the k3s node's (tests/21-k3s-install).
cat >/etc/sysctl.d/60-vbng-lab.conf <<'EOF'
vm.nr_hugepages = 4096
vm.max_map_count = 1048576
fs.inotify.max_user_instances = 8192
fs.inotify.max_user_watches = 1048576
EOF
sysctl -q --system

# The modules a UP node needs at boot (deploy/helm/README.md, node
# prerequisite 3), beside vfio-pci for the NICs. Nothing loads
# mpls_router on demand: a box that had it loaded by hand loses it at
# its next reboot, the CP refuses every mpls-enabled interface there
# and tests/01, 02, 21, 25 and 31 go red (the nightly of 2026-11-30).
# mlx5_ib and ib_uverbs are the two DPDK's mlx5 driver needs, loaded
# on every host so the list is one.
printf '%s\n' vfio-pci tun vhost_net mpls_router mlx5_ib ib_uverbs >/etc/modules-load.d/vbng-lab.conf
modprobe -a vfio-pci tun vhost_net mpls_router mlx5_ib ib_uverbs

# vfio needs the IOMMU on; passthrough mode keeps the host's own
# drivers at full speed. A guest whose virtual IOMMU is narrower than
# 48 bits is the exception: with its driver on, DPDK refuses VPP's
# memory above that width and VPP does not start with any PCI port
# ("Cannot allocate memory" from the EAL, found on the mlx5 host's 39 bit
# virtual IOMMU, vbng #519). Such a host gets the driver off, which
# leaves it the ports that need no vfio: mlx5 and the vdevs.
reboot_needed=no
want='intel_iommu=on iommu=pt'
width=$(dmesg | sed -n 's/.*DMAR: Host address width \([0-9]*\).*/\1/p' | head -1)
if [ -n "$width" ] && [ "$width" -lt 48 ]; then
  want='intel_iommu=off'
  echo "virtual IOMMU of $width bits: the IOMMU driver stays off, no vfio port on this host"
fi
if ! grep -q "${want%% *}" /proc/cmdline; then
  echo "GRUB_CMDLINE_LINUX_DEFAULT=\"\$GRUB_CMDLINE_LINUX_DEFAULT $want\"" \
    >/etc/default/grub.d/60-vbng-lab.cfg
  update-grub >/dev/null 2>&1
  reboot_needed=yes
fi

echo "host baseline done; reboot needed: $reboot_needed"
