#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# One holder of a test host at a time. A lab, a VPP build and an image
# build each take things the host has one of: the VPP build volumes and
# the `osvbng-up:local` tag, the address every lab's Redis binds, the
# CP's data directory under /tmp/vbng-lab, the NIC a hardware suite
# drives. Two at once do not fail, they corrupt each other: a build
# retagged the image under a running suite, a suite removed the CP data
# of the lab beside it, a deploy waited 900 s on another lab's address
# and a nightly lost four suites to it. Until this script the rule was
# a paragraph asking every session to look first.
#
# The claim is a file naming its holder. Whoever needs the host takes
# it or is told who has it; nothing is ever destroyed to get it.
#
#   scripts/host-claim.sh take <purpose> [standing]
#   scripts/host-claim.sh release [standing]
#   scripts/host-claim.sh run <purpose> -- <command> [args]
#   scripts/host-claim.sh show
#
# The holder is a checkout (its top directory), so everything one
# checkout does shares its claim: `take` by the holder succeeds again
# (exit 3, "already ours", where a first take exits 0).
#
# A claim is `running` or `standing`. A running claim belongs to a
# process and ends with it: when the process is gone the claim is stale
# and the next taker has it, so a killed build or a cancelled job holds
# nothing. A standing claim is a lab left up on purpose (`make lab-up`)
# and holds until `make lab-down`, which is `release standing`. A
# third kind, `peer`, is written by the other node of a pair while a
# hardware suite there drives this node's ports (tests/lib/peer.sh);
# it is never stale, and is given back by that node.
#
# OSVBNG_HOST_WAIT is how many seconds `take` waits for a host that is
# held before it fails, naming the holder. The default is none for a
# person at a prompt and 1800 in a workflow (Brandon, 2026-12-09: a CI
# job waits, then fails, and takes nothing from under a lab).
# OSVBNG_HOST_CLAIM names the claim file, for a test of this script.
#
# In a workflow the process is the job's Runner.Worker, so one claim
# covers every step and ends with the job however it ends.

set -euo pipefail

claim=${OSVBNG_HOST_CLAIM:-/run/osvbng-host.claim}
lock=$claim.lock
owner=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
default_wait=0
[ -n "${GITHUB_ACTIONS:-}" ] && default_wait=1800
wait_s=${OSVBNG_HOST_WAIT:-$default_wait}

# The process a running claim belongs to: the job's Runner.Worker in a
# workflow, else the caller of this script (make, a suite's runner).
claim_pid() {
  local pid=$PPID
  if [ -n "${GITHUB_ACTIONS:-}" ]; then
    local p=$PPID
    while [ "$p" -gt 1 ]; do
      if [ "$(cat "/proc/$p/comm" 2>/dev/null)" = "Runner.Worker" ]; then
        pid=$p
        break
      fi
      p=$(awk '{print $4}' "/proc/$p/stat" 2>/dev/null || echo 1)
    done
  fi
  echo "$pid"
}

field() { sudo sed -n "s/^$1=//p" "$claim" 2>/dev/null | head -1; }

describe() {
  echo "$(field purpose) ($(field kind)) by $(field user) from $(field owner) since $(field since)"
}

# try_take is one attempt under the lock: 0 taken, 3 already ours, 1 held.
try_take() {
  local purpose=$1 kind=$2 pid=$3
  sudo flock "$lock" bash -s -- "$claim" "$owner" "$purpose" "$kind" "$pid" "$(id -un)" <<'EOF'
claim=$1 owner=$2 purpose=$3 kind=$4 pid=$5 user=$6
write() {
  printf 'owner=%s\nuser=%s\npurpose=%s\nkind=%s\npid=%s\nsince=%s\n' \
    "$owner" "$user" "$purpose" "$kind" "$pid" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" > "$claim"
}
if [ ! -f "$claim" ]; then
  write
  exit 0
fi
held_owner=$(sed -n 's/^owner=//p' "$claim")
held_kind=$(sed -n 's/^kind=//p' "$claim")
held_pid=$(sed -n 's/^pid=//p' "$claim")
if [ "$held_owner" = "$owner" ]; then
  # A standing lab stays standing whatever else its checkout does; a
  # running claim whose process is gone is taken over, and one that
  # becomes a standing lab is written as one.
  if [ "$held_kind" = running ] && { [ "$kind" = standing ] || [ ! -d "/proc/$held_pid" ]; }; then
    write
  fi
  exit 3
fi
if [ "$held_kind" = running ] && [ ! -d "/proc/$held_pid" ]; then
  write
  exit 0
fi
exit 1
EOF
}

take() {
  local purpose=${1:?usage: host-claim.sh take <purpose> [standing]} kind=${2:-running}
  local pid waited=0 rc
  pid=$(claim_pid)
  while true; do
    rc=0
    try_take "$purpose" "$kind" "$pid" || rc=$?
    if [ "$rc" != 1 ]; then
      return "$rc"
    fi
    if [ "$waited" -ge "$wait_s" ]; then
      echo "host-claim: this host is held: $(describe)" >&2
      if [ "$wait_s" -gt 0 ]; then
        echo "host-claim: waited $waited s for it" >&2
      fi
      if [ "$(field kind)" = standing ]; then
        echo "host-claim: a standing lab is released by \`make lab-down suite=<its suite>\` in its checkout" >&2
      fi
      if [ "$(field kind)" = peer ]; then
        echo "host-claim: the node it names drives this one's far ports for a hardware suite; its suite's reset gives it back (tests/lib/peer.sh)" >&2
      fi
      return 1
    fi
    if [ "$waited" = 0 ]; then
      echo "host-claim: waiting up to $wait_s s for the host: $(describe)" >&2
    fi
    sleep 10
    waited=$((waited + 10))
  done
}

# release drops this checkout's claim: a running one always, a standing
# one only when asked for by name (lab-down), so the end of a case run
# on a standing lab does not give the lab's host away.
release() {
  local what=${1:-running}
  sudo flock "$lock" bash -s -- "$claim" "$owner" "$what" <<'EOF'
claim=$1 owner=$2 what=$3
[ -f "$claim" ] || exit 0
[ "$(sed -n 's/^owner=//p' "$claim")" = "$owner" ] || exit 0
if [ "$(sed -n 's/^kind=//p' "$claim")" = standing ] && [ "$what" != standing ]; then
  exit 0
fi
rm -f "$claim"
EOF
}

case "${1:-}" in
  take)
    shift
    take "$@"
    ;;
  release)
    shift
    release "$@"
    ;;
  show)
    if sudo test -f "$claim"; then describe; else echo "free"; fi
    ;;
  run)
    purpose=${2:?usage: host-claim.sh run <purpose> -- <command>}
    shift 2
    [ "${1:-}" = "--" ] && shift
    rc=0
    take "$purpose" || rc=$?
    case "$rc" in
      0)
        cmd_rc=0
        "$@" || cmd_rc=$?
        release
        exit "$cmd_rc"
        ;;
      3) exec "$@" ;;
      *) exit 1 ;;
    esac
    ;;
  *)
    echo "usage: $0 take <purpose> [standing] | release [standing] | run <purpose> -- <command> | show" >&2
    exit 1
    ;;
esac
