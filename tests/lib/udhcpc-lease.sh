#!/bin/sh
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# udhcpc's script for the gateway of tests/59-ipoe-bfd: the lease's
# address on the interface, its router as the default route, and the
# lease as one line a keyword reads (/tmp/lease: address, router, the
# time it was bound or renewed). A lease lost takes the address away,
# as a gateway's does.
case "$1" in
bound | renew)
  ip addr replace "$ip/${mask:-24}" dev "$interface"
  [ -z "${router:-}" ] || ip route replace default via "${router%% *}" dev "$interface"
  echo "$ip ${router%% *} $(date +%s) $1" >/tmp/lease
  ;;
deconfig)
  ip addr flush dev "$interface" scope global
  rm -f /tmp/lease
  ;;
esac
