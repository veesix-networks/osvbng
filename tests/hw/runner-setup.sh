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
# hardware hosts (ADR 0053, labelled vbng-hw and numa2 as well, hw.yml
# runs on them); vbng-lab is the dev box (ADR 0063, nightly.yml runs
# the release cycle on it); vbng-ci is the PR gate's runner on the dev
# box, one per repository named by the second argument (osvbng,
# osvbng-context, osvbng-vpp), each with a registration token of its own
# repository:
#
#   RUNNER_TOKEN=$(gh api -X POST repos/veesix-networks/osvbng-context/actions/runners/registration-token -q .token)
#   sudo RUNNER_TOKEN=$RUNNER_TOKEN tests/hw/runner-setup.sh vbng-ci osvbng-context
#
# The jobs check out the private submodules (context, vpp) over SSH
# with one read-only deploy key per repository, generated here and
# printed for the operator to add (a deploy key serves one repo).

set -euo pipefail

RUNNER_VERSION=2.338.2
RUNNER_SHA256=baebf204307bac6193480852732f0aba2ae97b6c5597c244f4d5558390147c40
RUNNER_USER=ghrunner
REPO_URL=https://github.com/veesix-networks/osvbng

host_label=${1:?usage: $0 <hw-x520|hw-mlx5|vbng-lab|vbng-ci> [repo]}
# The runner user's steps below run from here: a checkout under the
# operator's home (the dev box) is a directory it cannot stat, and git
# refuses to run from one.
cd /
runner_dir=actions-runner
runner_name=$(hostname)
case "$host_label" in
  hw-*) labels="vbng-hw,$host_label,numa2" ;;
  vbng-lab) labels="vbng-lab" ;;
  vbng-ci)
    # The PR gate's runner (ADR 0053 amendment of 2026-11-27: no job
    # of ours runs on a GitHub-hosted runner). One runner per
    # repository, beside the box's vbng-lab runner and under the same
    # user, so a PR's ci.yml does not queue behind a nightly: a
    # runner takes one job at a time. Its own directory and name,
    # since a runner is registered to one repository.
    repo=${2:-osvbng}
    case "$repo" in
      osvbng|osvbng-context|osvbng-vpp) ;;
      *) echo "unknown repository $repo" >&2; exit 1 ;;
    esac
    labels="vbng-ci"
    REPO_URL=https://github.com/veesix-networks/$repo
    runner_dir=actions-runner-ci-$repo
    runner_name=$(hostname)-ci-$repo
    ;;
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
# Ubuntu's daily unattended upgrade ends in needrestart, which restarts
# every service using a library it replaced. That stopped the dev box's
# runner 47 minutes into a release cycle on 2026-12-12: the job was
# cancelled, its teardown skipped and its lab left up. A runner is
# restarted by hand, between jobs.
mkdir -p /etc/needrestart/conf.d
cat >/etc/needrestart/conf.d/50-actions-runner.conf <<'EOF'
$nrconf{override_rc}{qr(^actions\.runner\.)} = 0;
EOF
home=$(getent passwd "$RUNNER_USER" | cut -d: -f6)

# Submodule URLs are git@github.com:veesix-networks/<repo>.git; each
# is rewritten to a host alias carrying that repo's key.
sudo -u "$RUNNER_USER" bash -s <<'EOF'
set -euo pipefail
mkdir -p ~/.ssh && chmod 700 ~/.ssh
for repo in osvbng-vpp osvbng-context; do
  [ -f ~/.ssh/id_$repo ] || ssh-keygen -q -t ed25519 -N "" -C "$(hostname)-$repo" -f ~/.ssh/id_$repo
  git config --global url."git@github-$repo:veesix-networks/$repo.git".insteadOf \
    "git@github.com:veesix-networks/$repo.git"
done
cat >~/.ssh/config <<'CFG'
Host github-vbng-vpp
  HostName github.com
  User git
  IdentityFile ~/.ssh/id_vbng-vpp
  IdentitiesOnly yes
Host github-vbng-context
  HostName github.com
  User git
  IdentityFile ~/.ssh/id_vbng-context
  IdentitiesOnly yes
CFG
ssh-keyscan -t ed25519 github.com 2>/dev/null >~/.ssh/known_hosts
EOF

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

for repo in osvbng-vpp osvbng-context; do
  echo "deploy key for $repo: $(cat "$home/.ssh/id_$repo.pub")"
done
