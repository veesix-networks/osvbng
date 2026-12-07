#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Loads the kernel modules the kernel data path of tests/46-l2tp-lns
# needs on the lab host (design/l2tp.md "The lab" and "Open until the
# implementation issues"): l2tp_ppp, the PPPoL2TP socket xl2tpd hands a
# session to, with l2tp_core and l2tp_netlink under it. containerlab
# nodes share the host's kernel and none is privileged, so a node
# cannot load them itself. Idempotent: a module that is loaded is left
# alone, so the suite's setup runs this on a standing lab too. Exits
# non-zero naming the first module it could not load; the suite's
# kernel case fails on that by name and the userspace cases run
# regardless.
#
#   l2tp-modules.sh

set -euo pipefail

for module in l2tp_core l2tp_netlink l2tp_ppp; do
  if [ -d "/sys/module/$module" ]; then
    continue
  fi
  if ! sudo -n modprobe "$module"; then
    echo "cannot load $module on $(uname -r): the kernel data path of tests/46-l2tp-lns needs l2tp_core, l2tp_netlink and l2tp_ppp" >&2
    exit 1
  fi
done
echo "l2tp_core l2tp_netlink l2tp_ppp loaded"
