#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Has a user plane's VPP miss a change to a kernel route, so that only
# linux-cp's synchronization with the kernel can put it right (osvbng
# #1034). VPP is held still (SIGSTOP), the change is made, and routes
# are added and removed in the dataplane's namespace until the kernel
# counts a message dropped at a netlink socket there: the listener's is
# the one nobody reads. Continued, the listener meets the overflow and
# reads the kernel again.
#
# The flood ends on that count, never on a number of routes chosen
# here: how many fill the socket is the host's net.core.rmem_max.
#
#   lcp-miss.sh <up container> <ip route arguments of the change>

set -euo pipefail

up=$1
shift
ns=dataplane
x() { docker exec "$up" "$@"; }

dropped() {
  x ip netns exec $ns awk 'NR > 1 { n += $(NF - 1) } END { print n + 0 }' /proc/net/netlink
}

x sh -c 'for i in $(seq 0 1999); do echo "route add 203.0.$((i / 250)).$((i % 250))/32 proto static dev lo"; done >/tmp/lcp-miss.add
         sed "s/ add / del /; s/ proto.*//" /tmp/lcp-miss.add >/tmp/lcp-miss.del'

pid=$(x pidof vpp)
before=$(dropped)
x kill -STOP "$pid"
trap 'x kill -CONT "$pid"' EXIT
x ip -n $ns "$@"
for _ in $(seq 1 200); do
  x ip -n $ns -batch /tmp/lcp-miss.add
  x ip -n $ns -batch /tmp/lcp-miss.del
  if [ "$(dropped)" -gt "$before" ]; then
    exit 0
  fi
done
echo "lcp-miss: no netlink message was dropped in namespace $ns of $up after 800,000 route changes" >&2
exit 1
