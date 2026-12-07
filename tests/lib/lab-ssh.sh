#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# The throwaway SSH material of the NETCONF suite (tests/34-netconf;
# ADR 0061 point 9), made for one run and never committed
# (.gitignore): the CP's host key, a client key for the key user with
# its OpenSSH authorized_keys file under keys/<user>, and a known_hosts
# file naming the CP's address with the host key, so every client
# verifies the host by its key and none skips the check.
#
#   lab-ssh.sh <dir> <cp address> <key user>

set -euo pipefail

dir=$1
cp_addr=$2
user=$3
rm -rf "$dir"
mkdir -p "$dir/keys"
ssh-keygen -q -t ed25519 -N '' -f "$dir/host_key"
ssh-keygen -q -t ed25519 -N '' -f "$dir/client_key"
cp "$dir/client_key.pub" "$dir/keys/$user"
echo "$cp_addr $(cut -d' ' -f1,2 "$dir/host_key.pub")" >"$dir/known_hosts"
echo "[$cp_addr]:830 $(cut -d' ' -f1,2 "$dir/host_key.pub")" >>"$dir/known_hosts"
# The CP container reads the host key and the keys directory as root
# through a bind mount; ssh refuses a client key file others can read.
chmod 644 "$dir/host_key" "$dir/host_key.pub" "$dir/keys/$user" "$dir/known_hosts"
chmod 600 "$dir/client_key"
