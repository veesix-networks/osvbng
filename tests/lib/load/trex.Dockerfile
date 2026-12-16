# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# What TRex needs around it on a lab node (design/load.md). TRex itself
# is its release archive, mounted at /opt/trex. Ubuntu 24.04 for its
# rdma-core: TRex's mlx5 driver wants libmlx5's MLX5_1.24, which 22.04's
# does not have.
FROM ubuntu:24.04
RUN apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq \
      python3 python3-setuptools iproute2 pciutils kmod rdma-core libibverbs1 \
      ibverbs-providers libnuma1 libmnl0 net-tools ethtool tcpdump >/dev/null \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /opt/trex
