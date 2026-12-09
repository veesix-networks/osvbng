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
# and nothing of osvbng starts in it. It is Debian's cloud image in
# every other way: it takes its hostname, users and SSH keys from
# cloud-init on first boot and has no password of its own. Whoever
# boots it runs `osvbng install` there, which asks the node's settings
# and finishes from the bundle the image keeps.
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

# A booted guest back to an image: what was copied in and what this
# boot made (the build's own login, the host keys, the machine id,
# cloud-init's record of having run), so the first boot of a copy is
# a first boot. Root's password is locked again, as Debian ships it.
"$vm" ssh "$dir" '
set -e
find /root -maxdepth 1 -type f ! -name ".*" -delete
apt-get clean
rm -rf /var/lib/apt/lists/*
cloud-init clean --logs --seed >/dev/null
usermod -p "*" root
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
