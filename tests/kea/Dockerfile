# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# The lab's upstream DHCP servers and oracles (ADR 0039 point 8, ADR
# 0040 point 8; design/dhcpv4-relay-and-proxy.md, design/dhcpv6-ipoe.md
# "The lab (#204)"): ISC Kea 3 from ISC's kea-3-0 repository on debian
# 12, kea-dhcp4 and kea-dhcp6. The configurations are bind mounted at
# /etc/kea/kea-dhcp4.conf and /etc/kea/kea-dhcp6.conf by the topology,
# each daemon started only when its file is there; the lease files the
# suites read live under /var/lib/kea (persistent memfiles with
# store-extended-info, so each lease carries the relay-agent-info or
# the relay-info the server received).

FROM debian:12-slim

RUN apt-get update && apt-get install -y --no-install-recommends \
    curl ca-certificates gnupg iproute2 procps \
    && curl -1sLf 'https://dl.cloudsmith.io/public/isc/kea-3-0/setup.deb.sh' | bash \
    && apt-get update && apt-get install -y --no-install-recommends \
    isc-kea-dhcp4-server isc-kea-dhcp6-server \
    && rm -rf /var/lib/apt/lists/* \
    && mkdir -p /var/lib/kea /run/kea && chmod 0777 /var/lib/kea /run/kea

# The entrypoint waits for the listening interface (KEA_INTERFACE,
# default eth1) to carry an address of each family a daemon needs before
# that daemon starts: containerlab wires the links and runs the node's
# exec lines after the process is up, and Kea refuses an interface it
# cannot see.
COPY entrypoint.sh /entrypoint.sh
RUN chmod +x /entrypoint.sh

CMD ["/entrypoint.sh"]
