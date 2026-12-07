# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# The pppd subscriber image for the lab (tests/09-pppoe-cp-restart,
# tests/40-cgnat-icmp): a second PPP oracle beside bngblaster, the
# client v0 suite 33 used for restart survival, and a real Linux stack
# behind the NAT for what a traffic generator cannot do (originate ICMP
# errors, run traceroute, answer Fragmentation Needed, open and listen
# on UDP sockets with python3). The entrypoint and the peer file are
# bound by the topology, so the image is the packages alone. Built by
# tests/build-images.sh as osvbng-pppd:local.

FROM ubuntu:24.04
RUN apt-get update && apt-get install -y --no-install-recommends \
    ppp iproute2 iputils-ping traceroute tcpdump python3 \
    && rm -rf /var/lib/apt/lists/*
