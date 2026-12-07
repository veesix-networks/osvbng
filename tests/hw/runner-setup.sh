#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Registers this host as a self-hosted runner of the osvbng repository
# only (#361; never an org runner: the org's Default group admits
# public repositories). Run as root after host-setup.sh, with a
# registration token from an admin of the repo:
#
#   RUNNER_TOKEN=$(gh api -X POST repos/veesix-networks/osvbng/actions/runners/registration-token -q .token)
#   ssh host "sudo RUNNER_TOKEN=$RUNNER_TOKEN tests/hw/runner-setup.sh hw-x520"
#
# The argument is the host's label: hw-x520 and hw-mlx5 are the
# hardware hosts (ADR 0053, labelled osvbng-hw and numa2 as well, hw.yml
# runs on them); osvbng-lab is the dev box (ADR 0063, nightly.yml and
# release.yml run on it). The PR gate runs on a hosted runner (ADR 0094
# point 1), and the submodules are public, so a runner needs no key.

set -euo pipefail

RUNNER_VERSION=2.338.2
RUNNER_SHA256=baebf204307bac6193480852732f0aba2ae97b6c5597c244f4d5558390147c40
RUNNER_USER=ghrunner
REPO_URL=https://github.com/veesix-networks/osvbng

host_label=${1:?usage: $0 <hw-x520|hw-mlx5|osvbng-lab>}
# The runner user's steps below run from here: a checkout under the
# operator's home (the dev box) is a directory it cannot stat, and git
# refuses to run from one.
cd /
runner_dir=actions-runner
runner_name=$(hostname)
case "$host_label" in
  hw-*) labels="osvbng-hw,$host_label,numa2" ;;
  osvbng-lab) labels="osvbng-lab" ;;
  *) echo "unknown host label $host_label" >&2; exit 1 ;;
esac
: "${RUNNER_TOKEN:?RUNNER_TOKEN is required}"
[ "$(id -u)" = 0 ] || { echo "run as root" >&2; exit 1; }

# The suites drive containerlab, robot and tcpdump under sudo, as on
# the dev box.
if ! id "$RUNNER_USER" >/dev/null 2>&1; then
  useradd -m -s /bin/bash -G docker "$RUNNER_USER"
fi
echo "$RUNNER_USER ALL=(ALL) NOPASSWD:ALL" >/etc/sudoers.d/$RUNNER_USER
chmod 0440 /etc/sudoers.d/$RUNNER_USER
home=$(getent passwd "$RUNNER_USER" | cut -d: -f6)

dir=$home/$runner_dir
if [ ! -x "$dir/run.sh" ]; then
  tarball=$(mktemp --suffix=.tar.gz)
  curl -fsSL -o "$tarball" \
    "https://github.com/actions/runner/releases/download/v$RUNNER_VERSION/actions-runner-linux-x64-$RUNNER_VERSION.tar.gz"
  echo "$RUNNER_SHA256  $tarball" | sha256sum -c --quiet
  install -d -o "$RUNNER_USER" -g "$RUNNER_USER" "$dir"
  tar -xzf "$tarball" -C "$dir"
  chown -R "$RUNNER_USER:$RUNNER_USER" "$dir"
  rm -f "$tarball"
fi

if [ ! -f "$dir/.runner" ]; then
  sudo -u "$RUNNER_USER" "$dir/config.sh" --unattended --replace \
    --url "$REPO_URL" --token "$RUNNER_TOKEN" --name "$runner_name" \
    --labels "$labels" --work _work
fi
(cd "$dir" && ./svc.sh install "$RUNNER_USER" >/dev/null 2>&1 || true; ./svc.sh start >/dev/null)
