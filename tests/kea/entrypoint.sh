#!/bin/bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# containerlab wires a node's links after its process starts and runs
# the node's exec lines (the addresses and the routes) after that, while
# Kea refuses a configuration naming an interface that does not exist
# yet and opens no socket on one without an address. Each daemon whose
# configuration is mounted waits for the listening interface to carry a
# global address of its family (a link-local appears with the link, the
# global one with the exec line Kea binds), then runs; with both, the
# container lives as long as both do (a daemon that dies ends the node,
# so a suite sees it rather than a silent server). bash for wait -n.

iface=${KEA_INTERFACE:-eth1}

await() { # family (inet or inet6)
  i=0
  until ip addr show dev "$iface" scope global 2>/dev/null | grep -q "$1 "; do
    i=$((i + 1))
    if [ "$i" -ge 120 ]; then
      echo "interface $iface never got an $1 address" >&2
      exit 1
    fi
    sleep 1
  done
}

v4=/etc/kea/kea-dhcp4.conf
v6=/etc/kea/kea-dhcp6.conf
if [ ! -f "$v4" ] && [ ! -f "$v6" ]; then
  echo "no kea configuration mounted at $v4 or $v6" >&2
  exit 1
fi
if [ -f "$v4" ] && [ ! -f "$v6" ]; then
  await inet
  exec kea-dhcp4 -c "$v4"
fi
if [ -f "$v6" ] && [ ! -f "$v4" ]; then
  await inet6
  exec kea-dhcp6 -c "$v6"
fi
await inet
await inet6
kea-dhcp4 -c "$v4" &
kea-dhcp6 -c "$v6" &
wait -n
exit $?
