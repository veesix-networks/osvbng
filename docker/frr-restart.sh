#!/bin/bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# watchfrr's restart command (watchfrr_options in docker/frr-daemons):
# FRR's own `watchfrr.sh restart <daemon>`, which stops the daemon if it
# still runs and starts it again. For bgpd it first decides whether the
# new bgpd may claim its forwarding preserved, graceful restart's
# Forwarding State bit (rfc4724 section 3; ADR 0038 point 11 as amended
# for #639): only when the bgpd it replaces died on its own.
#
# A bgpd watchfrr restarts while it still runs (unresponsive past
# watchfrr's timeout) is stopped by frrcommon.sh's daemon_stop with
# SIGINT, and a bgpd that exits on SIGINT or SIGTERM withdraws every
# route it installed from zebra on the way out (bgp_delete,
# bgp_cleanup_routes), so the kernel and VPP's FIB through linux-cp
# lose them: the bgpd that follows must not claim F. A bgpd that died
# on its own (killed, crashed) withdrew nothing and zebra keeps its
# routes as a graceful restart client's. FRR handles a signal only when
# its event loop runs, so a hung bgpd can exit on that SIGINT after
# watchfrr has killed this job (its restart timeout) and before a later
# one starts: the pid signalled is recorded, and a later job that finds
# that pid dead does not take its clean exit for a death. No pid file is
# no evidence, so no claim.

set -u

# still_runs: the process exists and has not begun to exit. watchfrr
# starts this at a daemon's death (ADR 0140), which it learns from the
# closed connection, and the kernel closes a dying process's files before
# the process is gone: the pid alone would take a killed bgpd for a
# running one. Field 9 of /proc/<pid>/stat is the task's flags, counted
# from after the name, and 0x4 is PF_EXITING.
still_runs() {
  local stat fields
  stat=$(cat "/proc/$1/stat" 2>/dev/null) || return 1
  read -ra fields <<< "${stat##*) }"
  [ "${fields[0]}" != Z ] && (( (fields[6] & 4) == 0 ))
}

daemon=$1
if [ "$daemon" = bgpd ]; then
  run=/var/run/frr
  pid=$(cat "$run/bgpd.pid" 2>/dev/null || true)
  if [ -n "$pid" ] && still_runs "$pid"; then
    echo "$pid" > "$run/bgpd.signalled"
  elif [ -n "$pid" ] && [ "$pid" != "$(cat "$run/bgpd.signalled" 2>/dev/null || true)" ]; then
    # docker/frr-daemons starts this bgpd with -K.
    export OSVBNG_BGPD_FORWARDING_PRESERVED=1
  fi
fi
# watchfrr runs this from inside the dataplane namespace it entered at
# start (--netns in docker/frr-daemons), and its children inherit it.
# Run by hand through `docker exec`, it starts in the container's own
# namespace, and a daemon started there sees none of the kernel mirror:
# zebra comes up with no routes and the member's routing stays down
# until the user plane restarts. Entering the namespace again is a
# no-op from inside it.
exec nsenter --net=/run/netns/dataplane /usr/lib/frr/watchfrr.sh restart "$daemon"
