#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# Phase 1 step 2 exit on a fresh compose rig (make down, make up): drive the
# whole configuration over gnmic (system, a VRF, a port and a circuit),
# read it back, prove the target check, assert convergence over gNMI
# (system/state/converged true and every component at the running
# generation with an empty diff in system/components, CFG-46, OS-24;
# the mock UP associated at the same generation in the user-planes
# state, OS-25; migration step 6 of design/cp-config-and-reconcile.md),
# see the circuit placed on the mock UP, and prove the
# disruptive-commit refusal: a handover change without an impact
# acknowledgement is FailedPrecondition (ADR 0022, CFG-45).
#
# gnmic runs as a container inside the CP container's network
# namespace, so the loopback-only plaintext listener stays loopback.

set -euo pipefail
cd "$(dirname "$0")"

GNMIC_IMAGE=${GNMIC_IMAGE:-ghcr.io/openconfig/gnmic:0.49.0}
PROM_IMAGE=${PROM_IMAGE:-prom/prometheus:v3.5.0}
NAME=bng-compose-1

cp_container=$(docker compose ps -q cp)
if [ -z "$cp_container" ]; then
  echo "check: the cp service is not running (make up)"
  exit 1
fi

gnmic() {
  docker run --rm --network "container:$cp_container" -v "$PWD":/cfg:ro "$GNMIC_IMAGE" \
    -a 127.0.0.1:9339 --insecure "$@"
}

fail() { echo "check: $*"; exit 1; }

# Log counts are taken before an action and waited on afterwards: the
# rig's volume keeps generations across restarts (config.File), so the
# generation numbers are not fixed.
count_log() { docker compose logs "$1" 2>/dev/null | grep -c "$2" || true; }
wait_count() { # service pattern previous-count
  for _ in $(seq 1 60); do
    [ "$(count_log "$1" "$2")" -gt "$3" ] && return 0
    sleep 0.25
  done
  return 1
}

echo "capabilities"
caps=$(gnmic capabilities)
for m in osvbng-system osvbng-network-instances osvbng-access osvbng-routing osvbng-routing-policy; do
  grep -q "$m" <<<"$caps" || fail "$m not advertised"
done

# state_leaf reads one leaf of type STATE; prints the value as gnmic
# decoded it (the line after "values", keyed by the path without its
# keys), empty when the leaf is absent.
state_leaf() {
  gnmic get --type state --path "$1" -e json_ietf 2>/dev/null | sed -n '/"values"/{n;p}' | sed 's/^[^:]*: *//; s/,$//' || true
}
wait_leaf() { # path expected
  for _ in $(seq 1 60); do
    [ "$(state_leaf "$1")" = "$2" ] && return 0
    sleep 0.25
  done
  echo "check: $1 reads $(state_leaf "$1"), want $2"
  return 1
}

echo "set configuration"
placed=$(count_log up '"msg":"apply","type":"attachment_circuit"')
routed=$(count_log up '"msg":"apply","type":"bgp_neighbor"')
grouped=$(count_log up '"msg":"apply","type":"srg"')
gnmic set --update-path / --update-file /cfg/config.json >/dev/null

echo "get system"
gnmic get --path /system/config --encoding json_ietf | grep -q "\"name\": \"$NAME\"" || fail "name not read back"

echo "target check"
gnmic get --path /system/config/name --target "$NAME" >/dev/null || fail "own target refused"
if gnmic get --path /system/config/name --target other >/dev/null 2>&1; then
  fail "a foreign target was accepted"
fi

echo "convergence"
wait_leaf "/system/state/converged" true || fail "the instance did not converge"
gen=$(state_leaf "/system/components/component[name=system]/state/applied-generation" | tr -d '"')
[ -n "$gen" ] || fail "no applied generation for the system component"
components=$(gnmic get --type state --path /system/components -e json_ietf)
for c in system user-planes network-instances access routing subscriber-management ipam aaa radius ipoe pppoe; do
  grep -q "\"name\": \"$c\"" <<<"$components" || fail "component $c missing from system/components"
done
grep -q '"last-diff-size": 0' <<<"$components" || fail "no component reports an empty diff"
if grep -q '"last-error"' <<<"$components"; then
  fail "a component reports an error: $components"
fi
echo "user-plane state"
# The UP's generations are the SCi's (the entities the CP placed), not
# the configuration's, reported after every applied batch (UPS-15):
# the UP is converged when its mirror holds what it applied and the
# placement moved both past the empty sync (ADR 0022.4).
up=/user-planes/user-plane[name=up-compose-1]/state
wait_leaf "$up/associated" true || fail "the mock UP is not associated in state"
[ "$(state_leaf "$up/dataplane")" = '"mock"' ] || fail "the UP's dataplane is not mock"
wait_leaf "$up/pending-dataplane-restart" false || fail "a restart is pending on a fresh rig"
for _ in $(seq 1 60); do
  applied=$(state_leaf "$up/applied-generation")
  [ -n "$applied" ] && [ "$applied" != '"0"' ] && [ "$applied" = "$(state_leaf "$up/mirror-generation")" ] && break
  sleep 0.25
done
[ -n "$applied" ] && [ "$applied" != '"0"' ] || fail "the mock UP reports applied generation ${applied:-none} after placement"
[ "$applied" = "$(state_leaf "$up/mirror-generation")" ] || fail "the mock UP's applied generation $applied does not match its mirror"

echo "cli"
# The product's CLI in the CP image over the loopback dev listener
# (ADR 0044 point 10, OS-37): the components view lists every
# component, the user-planes view the mock UP associated.
cli=$(docker exec "$cp_container" /usr/bin/osvbng show components) || fail "osvbng show components failed"
for c in system user-planes access ipam radius ipoe pppoe; do
  grep -q "^$c " <<<"$cli" || fail "component $c missing from osvbng show components: $cli"
done
cli=$(docker exec "$cp_container" /usr/bin/osvbng show user-planes) || fail "osvbng show user-planes failed"
grep -Eq '^up-compose-1 +true +mock ' <<<"$cli" || fail "osvbng show user-planes: $cli"
# The rig runs without a Lease: the one replica of its shard (ADR 0055).
cli=$(docker exec "$cp_container" /usr/bin/osvbng show replica) || fail "osvbng show replica failed"
grep -q '^role: SINGLE$' <<<"$cli" || fail "osvbng show replica: $cli"

echo "placement"
wait_count up '"msg":"apply","type":"attachment_circuit"' "$placed" || fail "circuit ac-1 never reached the UP"
# The routing entities (ADR 0038): the mock advertises every protocol,
# so the instance's neighbor and the group carrying the pool's prefix
# reach it.
wait_count up '"msg":"apply","type":"bgp_neighbor"' "$routed" || fail "the bgp neighbor never reached the UP"
wait_count up '"msg":"apply","type":"srg"' "$grouped" || fail "the resilience group never reached the UP"

echo "metrics"
# One scrape of /metrics on the CP's loopback (ADR 0044 point 9, OS-36)
# from the pinned Prometheus image, which carries wget and promtool:
# the exposition passes promtool's checks and the session count sums
# to the subscribers list over gNMI. The mock UP punts on its own
# timer, so the two reads are retried until they agree.
scrape() {
  docker run --rm --network "container:$cp_container" --entrypoint wget "$PROM_IMAGE" -qO- http://127.0.0.1:9502/metrics
}
body=$(scrape) || fail "the scrape failed"
lint=$(docker run --rm -i --entrypoint promtool "$PROM_IMAGE" check metrics <<<"$body" 2>&1) || fail "promtool check metrics: $lint"
grep -q '^osvbng_component_runs_total{component="ipam"}' <<<"$body" || fail "no component series in the scrape"
for _ in $(seq 1 20); do
  sessions=$(scrape | awk '/^osvbng_subscriber_sessions[{ ]/ {n += $NF} END {print n + 0}')
  listed=$(gnmic get --type state --path /subscriber-management/subscribers -e json_ietf 2>/dev/null | grep -c '"status"' || true)
  [ "$sessions" = "$listed" ] && break
  sleep 0.5
done
[ "$sessions" = "$listed" ] || fail "the scrape counts $sessions sessions, the subscribers tree lists $listed"
echo "metrics: $sessions sessions in the scrape and the tree"

echo "disruptive commit refused"
if out=$(gnmic set --update-path / --update-file /cfg/handover-change.json 2>&1); then
  fail "a handover change committed without an acknowledgement"
fi
grep -q "not acknowledged" <<<"$out" || fail "refusal did not name the impact: $out"

echo "launch settings refused by the mock"
# ADR 0048: a launch setting is dataplane-restart, refused without the
# acknowledgement; acknowledged it is staged and placed on the UP, and
# the mock, which starts no process, refuses the entity by name and
# never reads pending (ULS-8).
if out=$(gnmic set --update-path / --update-file /cfg/launch-settings.json 2>&1); then
  fail "a launch setting committed without an acknowledgement"
fi
grep -q "dataplane-restart" <<<"$out" || fail "refusal did not name dataplane-restart: $out"
refused=$(count_log cp 'takes no launch settings')
../../tests/lib/configure-cp.sh "$cp_container" --acknowledge dataplane-restart launch-settings.json ||
  fail "the acknowledged launch setting was refused"
wait_count cp 'takes no launch settings' "$refused" || fail "the mock did not refuse the launch settings"
wait_leaf "$up/pending-dataplane-restart" false || fail "a restart is pending on a UP that refused the settings"

echo "dataplane restart refused for the mock"
# ADR 0049 point 5: the mock's Hello lacks dataplane_restart, so the
# CP refuses the action before anything is sent (DPR-3), acknowledged
# or not.
if out=$(../../tests/lib/gnmi-action.sh "$cp_container" \
  "/user-planes/user-plane[name=up-compose-1]/restart-dataplane" '{"acknowledge-disruption": true}' 2>&1); then
  fail "the mock's dataplane restart was accepted: $out"
fi
grep -q "does not restart its dataplane" <<<"$out" || fail "the refusal did not name the capability: $out"

echo "check: PASS"
