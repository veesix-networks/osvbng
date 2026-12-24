#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Builds the VM image of a release (ADR 0098 point 10): Debian 13's
# own cloud image booted under KVM, the release installed in it by
# `osvbng install --packages-only`, the same code that installs a
# host, and the disk written out as one qcow2. No second set of
# provisioning scripts exists: what follows the install here is only
# what makes a booted guest an image again (its identity removed).
#
#   deploy/image/build.sh <bundle> <osvbng command> <out.qcow2> [<key.pub>]
#
# The image holds every package of the bundle and no node settings,
# and nothing of osvbng starts in it. Its login is the user `osvbng`
# with the password `osvbng` (ADR 0100): sudo, on the console only,
# since the image's SSH takes keys alone, and with the password
# expired so the first login must change it. A published password
# that nobody has to change, or that works over the network, is how
# appliances get owned. cloud-init still runs on first boot, so a
# seed's hostname, users and keys are taken as with Debian's image.
# Whoever boots it runs `sudo osvbng install` there, which asks the
# node's settings and finishes from the bundle the image keeps.
#
# <key.pub> is for a bundle signed with another key than the
# project's: a self-builder's, installed in the image under
# /etc/osvbng/release-keys (ADR 0098 point 8).
#
# Needs KVM, qemu-img, xorriso and sudo, as tests/lib/host-vm.sh does.

set -euo pipefail
cd "$(dirname "$0")/../.."

bundle=${1:?usage: deploy/image/build.sh <bundle> <osvbng command> <out.qcow2> [<key.pub>]}
command=${2:?usage: deploy/image/build.sh <bundle> <osvbng command> <out.qcow2> [<key.pub>]}
out=${3:?usage: deploy/image/build.sh <bundle> <osvbng command> <out.qcow2> [<key.pub>]}
key=${4:-}

vm=tests/lib/host-vm.sh
dir=$(mktemp -d /tmp/osvbng-image.XXXXXX)
trap '"$vm" down "$dir" >/dev/null 2>&1 || true' EXIT

"$vm" up "$dir"
"$vm" wait "$dir" 300
"$vm" put "$dir" "$bundle" "$bundle.sig" "$command" /root/
if [ -n "$key" ]; then
  "$vm" put "$dir" "$key" /root/
  "$vm" ssh "$dir" "install -D -m 0644 /root/$(basename "$key") /etc/osvbng/release-keys/$(basename "$key")"
fi
"$vm" ssh "$dir" "cd /root && ./$(basename "$command") install --bundle $(basename "$bundle") --packages-only"

# Debian's generic kernel in place of the cloud image's: the cloud
# kernel carries the drivers of virtual NICs and few of real ones (no
# i40e, iavf or ice), and the image's ports are real NICs passed
# through (osvbng #621). The installer names a port by the driver it
# is on, so a function with none is refused. The cloud kernel is the
# one running, so its removal is told not to stop for that. It comes
# from the snapshot the release's dependencies came from (ADR 0126
# point 5), so two builds of one release hold the same kernel; the
# image's own sources stay Debian's, for the operator's updates.
. deploy/deb/base.env
printf 'deb [check-valid-until=no] http://snapshot.debian.org/archive/debian/%s trixie main\ndeb [check-valid-until=no] http://snapshot.debian.org/archive/debian-security/%s trixie-security main\n' \
  "$DEBIAN_SNAPSHOT" "$DEBIAN_SNAPSHOT" > "$dir.snapshot.list"
"$vm" put "$dir" "$dir.snapshot.list" /root/snapshot.list
rm -f "$dir.snapshot.list"
"$vm" ssh "$dir" '
set -e
export DEBIAN_FRONTEND=noninteractive
snapshot="-o Dir::Etc::SourceList=/root/snapshot.list -o Dir::Etc::SourceParts=/dev/null"
apt-get $snapshot update -q >/dev/null
apt-get $snapshot install -y -q linux-image-amd64 >/dev/null
echo "linux-base linux-base/removing-running-kernel boolean false" | debconf-set-selections
apt-get purge -y -q linux-image-cloud-amd64 "linux-image-*-cloud-amd64" >/dev/null
apt-get autoremove -y -q --purge >/dev/null
ls /boot/vmlinuz-* | grep -v cloud >/dev/null
'

# The source of every Debian package the image holds, by name and
# version, for the release to publish beside it (ADR 0126 point 7):
# osvbng's, VPP's and FRR's own are this project's and not Debian's.
# osvbng's are several (osvbng-cp, osvbng-up, osvbng-dataplane): left
# in the list, the release's source step asked Debian's archive for
# them and stopped the release (the dry run of 1.1.0).
"$vm" ssh "$dir" "dpkg-query -W -f '\${source:Package} \${source:Version}\n' | sort -u" |
  grep -vE '^(osvbng(-[a-z]+)*|vpp|frr) ' > "$out.sources"

# A booted guest back to an image: what was copied in and what this
# boot made (the build's own login, the host keys, the machine id,
# cloud-init's record of having run), so the first boot of a copy is
# a first boot. Root's password is locked again, as Debian ships it.
# (The script below is in single quotes: no apostrophe in it.)
"$vm" ssh "$dir" '
set -e
find /root -maxdepth 1 -type f ! -name ".*" -delete
apt-get clean
rm -rf /var/lib/apt/lists/*
cloud-init clean --logs --seed >/dev/null
usermod -p "*" root
# The login of the image, as the header says: chage -d 0 is the
# forced change, and the drop-in sorts before any cloud-init writes.
useradd -m -s /bin/bash -G sudo osvbng
echo "osvbng:osvbng" | chpasswd
chage -d 0 osvbng
printf "PasswordAuthentication no\n" > /etc/ssh/sshd_config.d/40-osvbng-image.conf
rm -f /root/.ssh/authorized_keys /etc/ssh/ssh_host_*
truncate -s 0 /etc/machine-id
rm -f /var/lib/dbus/machine-id
journalctl --rotate >/dev/null 2>&1 && journalctl --vacuum-time=1s >/dev/null 2>&1
rm -f /root/.bash_history
fstrim -a || true
sync
# The login this ran over is gone with the key: the guest powers
# itself off, and halt below only waits for it.
nohup sh -c "sleep 1; systemctl poweroff" >/dev/null 2>&1 &
'
"$vm" halt "$dir" 2>/dev/null

# One file with no backing image, compressed.
mkdir -p "$(dirname "$out")"
sudo qemu-img convert -c -O qcow2 "$dir/disk.qcow2" "$out.part"
sudo chown "$(id -u):$(id -g)" "$out.part"
mv "$out.part" "$out"
echo "$out"
