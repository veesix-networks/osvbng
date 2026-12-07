#!/bin/sh
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# The pppd subscriber of tests/09-pppoe-cp-restart: a dot1q VLAN on the
# access link, the management default route removed so pppd's
# defaultroute points the pings at the session, then pppd as PID 1 with
# the peer file bound at /etc/ppp/peers/osvbng (persist, maxfail 0: it
# stays up across whatever the suite does to the CP). The suite ends
# the session by signalling PID 1, which pppd takes as its own close.

set -eu

vlan="${PPPOE_VLAN:-200}"

elapsed=0
while [ ! -d /sys/class/net/eth1 ]; do
  if [ "$elapsed" -ge 30 ]; then
    echo "subscribers: eth1 never appeared" >&2
    exit 1
  fi
  sleep 1
  elapsed=$((elapsed + 1))
done

ip link set eth1 up
ip route del default 2>/dev/null || true
ip link add link eth1 name "eth1.$vlan" type vlan id "$vlan"
ip link set "eth1.$vlan" up
[ -c /dev/ppp ] || mknod /dev/ppp c 108 0

exec pppd call osvbng
