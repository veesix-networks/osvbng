#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# The cmd/ binaries are wiring: flags, construction, lifecycle (rule
# 6). What a unit test cannot reach, a run of the real binary can, so
# the ratchet runs each one here under GOCOVERDIR (ADR 0027): every
# refusal path once, and one whole life against nothing, ended by
# SIGTERM the way the kubelet ends it. The verdicts are not checked,
# the counters are the point; a binary that hangs is the failure.
#
#   scripts/cmd-runs.sh <bin dir with instrumented osvbng-cp, osvbng-up, yangtree, osvbng, bundle and cycle>

set -uo pipefail
bin=$1
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
export GOCOVERDIR

cp="$bin/osvbng-cp"
up="$bin/osvbng-up"
yt="$bin/yangtree"
cli="$bin/osvbng"
# A directory nobody may write under: opening a store there fails.
ro="$work/ro"
mkdir -p "$ro" && chmod 0500 "$ro"
# A file where a directory is expected.
: > "$work/file"

# run expects the exit code a refusal ends with (the CP's fatal path
# exits 1, the UP logs and returns 0). Anything else (a panic exits 2,
# a timeout 124, a signal above 128) lost its counters, and the ratchet
# failure that follows is only explicable from here.
run() { # expected exit code, then the command
  local want=$1; shift
  local log="$work/$$.$RANDOM.log"
  timeout 20 "$@" >"$log" 2>&1
  local code=$?
  if [ "$code" != "$want" ]; then
    echo "cmd-runs: $* exited $code, expected $want" >&2
    tail -n 5 "$log" >&2
  fi
}
# await waits for a log line in a binary's captured output; a sleep
# would make the counters depend on the runner's speed (ADR 0027).
await() { # logfile pattern
  for _ in $(seq 1 200); do
    grep -q -- "$2" "$1" 2>/dev/null && return 0
    sleep 0.1
  done
  echo "cmd-runs: no \"$2\" in $1 after 20s" >&2
  return 1
}
# life runs a binary until it reports ready, then ends it with SIGTERM.
life() { # readiness pattern, then the command
  local ready=$1; shift
  local log="$work/$$.$RANDOM.log"
  timeout 30 "$@" >"$log" 2>&1 &
  local pid=$!
  await "$log" "$ready"
  kill -TERM "$pid" 2>/dev/null
  wait "$pid" 2>/dev/null
  local code=$?
  if [ "$code" != 0 ]; then
    echo "cmd-runs: $* exited $code after SIGTERM, expected 0" >&2
    tail -n 5 "$log" >&2
  fi
}

run 0 "$cp" -version
run 1 "$cp" -data "$work/file"
# A data directory stamped by a later release (ADR 0098 point 7).
mkdir -p "$work/later" && echo 9 > "$work/later/FORMAT"
run 1 "$cp" -data "$work/later"
# A stamped directory the journal cannot write in: the stamp is read
# and the journal's open is the refusal.
mkdir -p "$work/stamped" && echo 1 > "$work/stamped/FORMAT" && chmod 0500 "$work/stamped"
run 1 "$cp" -data "$work/stamped"
chmod 0700 "$work/stamped"
run 1 "$cp" -data "$work/cp1" -gnmi-listen 0.0.0.0:0
run 1 "$cp" -data "$work/cp4" -gnmi-listen 127.0.0.1:0 -gnmi-insecure-loopback -cpri-listen bad:addr:x
run 1 "$cp" -data "$work/cp5" -gnmi-listen 127.0.0.1:0 -gnmi-insecure-loopback -cpri-listen 127.0.0.1:0 -listen bad:addr:x
run 1 "$cp" -data "$work/cp7" -profile-listen bad:addr:x
life "osvbng-cp serving" "$cp" -data "$work/cp6" -gnmi-listen 127.0.0.1:0 -gnmi-insecure-loopback -cpri-listen 127.0.0.1:0 -listen 127.0.0.1:0
# The configuration store and seed (ADR 0050): an unknown store, a
# seed that cannot be read, then the lab's tests/01 tree seeded on an
# empty store and ignored on the next start over the same one.
run 1 "$cp" -data "$work/cp8" -config-store nope
run 1 "$cp" -data "$work/cp9" -config-seed "$work/nowhere.json"
seed=tests/01-ipoe-punt/config/cp/config.json
life "configuration seeded" "$cp" -data "$work/cp10" -gnmi-listen 127.0.0.1:0 -gnmi-insecure-loopback -cpri-listen 127.0.0.1:0 -listen 127.0.0.1:0 -config-seed "$seed"
life "seed ignored" "$cp" -data "$work/cp10" -gnmi-listen 127.0.0.1:0 -gnmi-insecure-loopback -cpri-listen 127.0.0.1:0 -listen 127.0.0.1:0 -config-seed "$seed"

# -check-config (#860): the stored configuration read under this
# release's schema and nothing started: a file store and a journal one
# that load, a store of no known kind, a journal that cannot be
# opened, and a generation that is not a tree.
run 0 "$cp" -data "$work/cp10" -check-config
run 0 "$cp" -data "$work/cc-journal" -config-store journal -check-config
run 1 "$cp" -data "$work/cc-nope" -config-store nope -check-config
run 1 "$cp" -data "$ro/cc" -config-store journal -check-config
for f in "$work/cp10/config"/*; do echo 'not a generation' > "$f"; done
run 1 "$cp" -data "$work/cp10" -check-config
# -convert-data-to (ADR 0098 point 7): format 2 data whose journal
# cannot be opened is not converted.
mkdir -p "$work/conv" && echo 2 > "$work/conv/FORMAT" && chmod 0500 "$work/conv"
run 1 "$cp" -data "$work/conv" -convert-data-to 1
chmod 0700 "$work/conv"

# A pair on loopback (ADR 0090): a witness and two CPs, one of which
# leads and the other follows, each under a service manager that
# cannot be told it is ready (ADR 0108), which stops neither.
pair="-lease pair -config-store journal -lease-duration 2s -lease-renew-deadline 1500ms -lease-retry-period 300ms -gnmi-insecure-loopback"
timeout 60 "$cp" -lease-witness 127.0.0.1:19604 -data "$work/wit" >"$work/wit.log" 2>&1 &
wit_pid=$!
await "$work/wit.log" "osvbng-cp witness"
NOTIFY_SOCKET="$work/absent" timeout 60 "$cp" -data "$work/pa" $pair -metrics-listen 127.0.0.1:19602 \
  -lease-voters 127.0.0.2:19613,127.0.0.1:19604 -lease-vote-listen 127.0.0.1:19613 -replica-name 127.0.0.1 -ship-listen 127.0.0.1:19623 \
  -gnmi-listen 127.0.0.1:19639 -cpri-listen 127.0.0.1:19601 -listen 127.0.0.1:19600 >"$work/pa.log" 2>&1 &
pa_pid=$!
NOTIFY_SOCKET="$work/absent" timeout 60 "$cp" -data "$work/pb" $pair -metrics-listen 127.0.0.2:19602 \
  -lease-voters 127.0.0.1:19613,127.0.0.1:19604 -lease-vote-listen 127.0.0.2:19613 -replica-name 127.0.0.2 -ship-listen 127.0.0.2:19623 \
  -gnmi-listen 127.0.0.2:19639 -cpri-listen 127.0.0.2:19601 -listen 127.0.0.2:19600 >"$work/pb.log" 2>&1 &
pb_pid=$!
cat_pair() { cat "$work/pa.log" "$work/pb.log" > "$work/pair-both.log" 2>/dev/null; }
for _ in $(seq 1 200); do
  cat_pair
  grep -q "osvbng-cp serving" "$work/pair-both.log" && grep -q "snapshot applied" "$work/pair-both.log" &&
    [ "$(grep -c "telling the service manager" "$work/pair-both.log")" -ge 2 ] && break
  sleep 0.1
done
cat_pair
[ "$(grep -c "telling the service manager" "$work/pair-both.log")" -ge 2 ] || { echo "cmd-runs: the pair did not lead and follow under an absent service manager" >&2; tail -n 3 "$work/pa.log" "$work/pb.log" >&2; }
kill -TERM "$pa_pid" "$pb_pid" "$wit_pid" 2>/dev/null
wait "$pa_pid" "$pb_pid" "$wit_pid" 2>/dev/null

# yangtree: the built-in modules, a directory that has none, a selector
# nothing matches, and modules read from the tree.
run 0 "$yt"
run 1 "$yt" -dir "$work/nowhere"
run 1 "$yt" -model nope.yang
run 0 "$yt" -dir internal -model osvbng-access.yang,osvbng-ipoe

run 0 "$up" -version
run 0 "$up" -data "$ro/mirror"
run 0 "$up" -data "$work/up0" -profile-listen bad:addr:x
run 0 "$up" -data "$work/up1" -dataplane nope
run 0 "$up" -data "$work/up1r" -dataplane mock -routing nope
run 0 "$up" -data "$work/up2" -dataplane mock -cp ""
run 0 "$up" -data "$work/up3" -dataplane mock -cp 127.0.0.1:1 -cp-cpri "127.0.0.1:1,"
# The streams wait for a CP that is away (agent.Dial), so the life is
# ended once the agent is up, with both streams waiting.
life "osvbng-up starting" "$up" -data "$work/up4" -dataplane mock -dataplane-config demo-punt=100ms,demo-port=100ms -routing mock -cp 127.0.0.1:1 -cp-cpri 127.0.0.1:1

# The pair: a CP and a mock UP associating over loopback, demo punts
# flowing up the CPRi into the pipeline. The CP is ended once a punt
# has reached it, with the UP's streams still open, so its stop has to
# cut them; the UP is ended once it has noticed. Both run at debug,
# where the punt and session event lines are, with their profile
# listeners on.
timeout 60 "$cp" -data "$work/pair" -gnmi-listen 127.0.0.1:19339 -gnmi-insecure-loopback \
  -cpri-listen 127.0.0.1:19501 -listen 127.0.0.1:19500 -log-level debug -profile-listen 127.0.0.1:0 >"$work/pair-cp.log" 2>&1 &
cp_pid=$!
await "$work/pair-cp.log" "osvbng-cp serving"
timeout 60 "$up" -data "$work/pair-up" -dataplane mock -dataplane-config demo-punt=100ms,demo-event=100ms,demo-port=100ms \
  -routing mock -routing-config demo-daemons=300ms \
  -cp 127.0.0.1:19500 -cp-cpri 127.0.0.1:19501 -log-level debug -profile-listen 127.0.0.1:0 >"$work/pair-up.log" 2>&1 &
up_pid=$!
await "$work/pair-up.log" '"msg":"welcome"'
# bgpd coming up after the Hello re-associates the UP.
await "$work/pair-up.log" '"msg":"routing protocol answering that the last hello left out, re-associating"'
await "$work/pair-cp.log" '"msg":"punt"'
await "$work/pair-cp.log" '"msg":"session event"'
# osvbng: a usage refusal, then a view read from the running CP.
run 2 "$cli"
run 0 "$cli" -addr 127.0.0.1:19339 show components
# osvbng update is the host tool, not a client of the CP: its usage
# refusal reaches main's other branch, as do install's, host's and
# vm's. bundle: a usage refusal.
run 2 "$cli" update
run 2 "$cli" install
run 2 "$cli" host
run 2 "$cli" vm
run 2 "$bin/bundle"
# cycle: a usage refusal, as bundle.
run 2 "$bin/cycle"
kill -TERM "$cp_pid" 2>/dev/null
wait "$cp_pid" 2>/dev/null || { echo "cmd-runs: pair cp exited $? after SIGTERM" >&2; tail -n 5 "$work/pair-cp.log" >&2; }
await "$work/pair-up.log" "stream ended, retrying"
kill -TERM "$up_pid" 2>/dev/null
wait "$up_pid" 2>/dev/null || { echo "cmd-runs: pair up exited $? after SIGTERM" >&2; tail -n 5 "$work/pair-up.log" >&2; }
exit 0
