# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# The LAC oracle of tests/46-l2tp-lns (design/l2tp.md "The lab"):
# xl2tpd with pppd as its own PPP client, the one implementation on the
# rig that plays a LAC (research/l2tp.md "xl2tpd"). Debian 12 and not
# the pppd image's Ubuntu: the research note read xl2tpd 1.3.18 as
# Debian 12 packages it (1.3.18-1, built with USE_KERNEL, so it takes
# the kernel's pppol2tp data path unless `force userspace` is set) with
# ppp 2.4.9, and every fact the suite leans on is that build's.
# iproute2, ping and tcpdump are for the suite's own reads, procps for
# its signals, python3 for tests/lib/udp-tool.py and rs-send.py. The
# configuration and the options files are bound by the topology and
# xl2tpd is started by the suite, so the image is the packages alone.
# Built by tests/build-images.sh as osvbng-xl2tpd:local.
#
# wide-dhcpv6-client is the DHCPv6 client beside pppd (vbng #593, ADR
# 0087 point 26): dhcp6c speaks DHCPv6 and nothing else, so the Router
# Solicitation, SLAAC and the default route stay the kernel's and the
# suite's SLAAC case still proves the kernel. Its package asks which
# interfaces to listen on and would start its init script on eth0; the
# frontend is noninteractive, the image's policy-rc.d refuses the
# start, a lab node runs no init, and the init script's interface list
# is emptied, which is how the package says the client is deactivated.
# dhcp6c runs only when the suite starts it, on ppp0, with the
# dhcp6c.conf the topology binds.

FROM debian:12-slim
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    xl2tpd ppp iproute2 iputils-ping tcpdump procps python3 wide-dhcpv6-client \
    && sed -i 's/^INTERFACES=.*/INTERFACES=""/' /etc/default/wide-dhcpv6-client \
    && rm -rf /var/lib/apt/lists/*
