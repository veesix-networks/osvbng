#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# The charts' smoke gate (ADR 0050, HLM-1 to HLM-4): helm lint and
# helm template of both charts against their schemas, the refusals the
# templates and schemas promise, and a package of each, so a chart that
# would not install or publish fails `make ci`. The install itself is
# the k3s suite's (tests/21-k3s-install), local only.

set -euo pipefail
cd "$(dirname "$0")/.."

cp_chart=deploy/helm/osvbng-cp
up_chart=deploy/helm/osvbng-up
up_values=$up_chart/ci/lint-values.yaml
dpdk_values=$up_chart/ci/dpdk-values.yaml
seed=tests/01-ipoe-punt/config/cp/config.json

helm lint --strict "$cp_chart" --set-file config.seed="$seed"
helm lint --strict "$up_chart" -f "$up_values"
helm lint --strict "$up_chart" -f "$dpdk_values"
helm lint --strict "$up_chart" -f "$up_chart/ci/mlx5-values.yaml"
helm template osvbng-cp "$cp_chart" --set-file config.seed="$seed" >/dev/null
helm template osvbng-cp "$cp_chart" --set gnmi.tlsSecretName=t --set gnmi.usersSecretName=u >/dev/null
helm template osvbng-cp "$cp_chart" --set gnmi.tlsSecretName=t --set gnmi.usersSecretName=u --set gnmi.clientCASecretName=c | grep -q -- '-gnmi-client-ca=/etc/osvbng-cp/client-ca/ca.crt'
# The NETCONF listener (ADR 0061 point 9): with a host key and the gNMI
# users the users file is mounted even without gNMI TLS and reaches
# NETCONF on its own flag, never -gnmi-users (the loopback gNMI listener
# stays unauthenticated for kubectl exec <pod> -- osvbng); with a keys
# Secret the directory is passed, and the Service appears; nothing of it
# by default.
render=$(helm template osvbng-cp "$cp_chart" --set netconf.hostKeySecretName=h --set gnmi.usersSecretName=u)
for want in '-netconf-listen=:830' '-netconf-host-key=/etc/osvbng-cp/netconf/host_key' '-netconf-users=/etc/osvbng-cp/users/users' 'name: osvbng-cp-netconf'; do
  grep -qF -- "$want" <<<"$render" || { echo "the netconf render lacks $want" >&2; exit 1; }
done
for stray in '- -netconf-authorized-keys-dir' '- -gnmi-users'; do
  if grep -qF -- "$stray" <<<"$render"; then
    echo "the netconf render without gNMI TLS or a keys Secret passes $stray" >&2
    exit 1
  fi
done
render=$(helm template osvbng-cp "$cp_chart" --set netconf.hostKeySecretName=h --set netconf.authorizedKeysSecretName=k --set gnmi.tlsSecretName=t --set gnmi.usersSecretName=u)
grep -qF -- '-netconf-authorized-keys-dir=/etc/osvbng-cp/authorized-keys' <<<"$render" || { echo "the netconf render lacks the keys directory" >&2; exit 1; }
[ "$(grep -cF -- '-gnmi-users=/etc/osvbng-cp/users/users' <<<"$render")" = 1 ] || { echo "the users file is passed to gNMI twice or not at all" >&2; exit 1; }
[ "$(grep -cF -- '-netconf-users=/etc/osvbng-cp/users/users' <<<"$render")" = 1 ] || { echo "the users file is passed to NETCONF twice or not at all" >&2; exit 1; }
if helm template osvbng-cp "$cp_chart" | grep -qE 'netconf'; then
  echo "the default render has a NETCONF listener" >&2
  exit 1
fi
# The dynamic authorization port (ADR 0056 point 3): UDP on the SCi
# Service and the container, the client's source kept on a Service
# that leaves the cluster, nothing of it by default.
render=$(helm template osvbng-cp "$cp_chart" --set das.enabled=true --set service.type=NodePort)
[ "$(grep -c '^ *protocol: UDP' <<<"$render")" = 2 ] && grep -q '^  externalTrafficPolicy: Local' <<<"$render" || {
  echo "the das render lacks its UDP ports or externalTrafficPolicy Local" >&2
  exit 1
}
render=$(helm template osvbng-cp "$cp_chart" --set das.enabled=true)
if grep -q '^  externalTrafficPolicy:' <<<"$render"; then
  echo "a ClusterIP Service was given externalTrafficPolicy" >&2
  exit 1
fi
if helm template osvbng-cp "$cp_chart" | grep -qE '^ *(- name: das|protocol: UDP)'; then
  echo "the default render exposes the das port" >&2
  exit 1
fi
helm template osvbng-up "$up_chart" -f "$up_values" >/dev/null
helm template osvbng-up "$up_chart" -f "$up_values" --set hugepages.size= --set hugepages.amount= >/dev/null

refused() {
  if out=$(helm template x "$@" 2>&1); then
    echo "helm template $* rendered, expected a refusal" >&2
    exit 1
  fi
  echo "refused as expected: ${out%%$'\n'*}"
}
# A UP without its logical UP, CP or ports; a fractional CPU count the
# static CPU manager would not make exclusive; half a hugepage request;
# gNMI TLS without credentials.
refused "$up_chart"
refused "$up_chart" -f "$up_values" --set cpus=1.5
refused "$up_chart" -f "$up_values" --set hugepages.amount=
refused "$cp_chart" --set gnmi.tlsSecretName=t
refused "$cp_chart" --set gnmi.clientCASecretName=c
# A NETCONF host key with nobody to authenticate, and keys without a
# host key (ADR 0061 point 9).
refused "$cp_chart" --set netconf.hostKeySecretName=h
refused "$cp_chart" --set netconf.authorizedKeysSecretName=k
# DPDK ports (ADR 0052 points 2 and 8): hugepages required, a role is
# one kind, neither a role nor a resource twice, and a resource name the
# device plugin accepts. Each must be refused for its own reason.
refused_for() {
  local why=$1
  shift
  refused "$@"
  grep -qF -- "$why" <<<"$out" || {
    echo "helm template $* was refused, but not for: $why" >&2
    echo "$out" >&2
    exit 1
  }
}
refused_for "value must be one of '2Mi', '1Gi'" "$up_chart" -f "$dpdk_values" --set hugepages.size= --set hugepages.amount=
refused_for "'anyOf' failed" "$up_chart" -f "$dpdk_values" --set-json 'ports=[{"role":"access0"}]'
refused_for "role access0 is listed twice" "$up_chart" -f "$dpdk_values" --set ports[1].role=access0
refused_for "resource veesix.net/access0 is given to two roles" "$up_chart" -f "$dpdk_values" \
  --set-json 'ports=[{"role":"access0","resource":"veesix.net/access0"},{"role":"access1","resource":"veesix.net/access0"}]'
refused_for "/ports/0/resource" "$up_chart" -f "$dpdk_values" --set ports[0].resource=veesix.net/access-0

# The DPDK render: one device of the role's resource requested equal to
# its limit, the role in dpdk-ports, and only the af_packet port with a
# NetworkAttachmentDefinition, a networks entry and a host-ports pair.
expect() {
  if ! grep -qF -- "$1" <<<"$render"; then
    echo "the DPDK render lacks: $1" >&2
    exit 1
  fi
}
render=$(helm template osvbng-up "$up_chart" -f "$dpdk_values")
[ "$(grep -cF 'veesix.net/access0: "1"' <<<"$render")" = 2 ] || {
  echo "the DPDK render does not request and limit one veesix.net/access0" >&2
  exit 1
}
expect 'value: "access0:veesix.net/access0"'
expect 'value: "core0:core0"'
expect 'hugepages-1Gi: "2Gi"'
expect 'networks: "[{\"interface\":\"core0\",'
[ "$(grep -c '^kind: NetworkAttachmentDefinition' <<<"$render")" = 1 ] || {
  echo "the DPDK render has a NetworkAttachmentDefinition for its DPDK port" >&2
  exit 1
}
render=$(helm template osvbng-up "$up_chart" -f "$dpdk_values" \
  --set-json 'ports=[{"role":"access0","resource":"veesix.net/access0"},{"role":"core0","resource":"veesix.net/core0"}]')
if grep -qE 'k8s.v1.cni.cncf.io/networks|^kind: NetworkAttachmentDefinition' <<<"$render"; then
  echo "an all-DPDK render still asks Multus for attachments" >&2
  exit 1
fi
expect 'value: "access0:veesix.net/access0;core0:veesix.net/core0"'
if grep -qF 'NET_RAW' <<<"$render"; then
  echo "a render with no mlx5 port holds NET_RAW" >&2
  exit 1
fi
expect 'add: ["NET_ADMIN","SYS_ADMIN","IPC_LOCK","SYS_NICE"]'

# The mlx5 render (ADR 0052 amendment of 2026-11-30, MLX-3 to MLX-6): a
# port with a resource and a device is a DPDK port whose netdev moves
# in beside its resource, so it is in dpdk-ports and never in
# host-ports, has an attachment of its own, and the pod holds NET_RAW.
render=$(helm template osvbng-up "$up_chart" -f "$up_chart/ci/mlx5-values.yaml")
[ "$(grep -cF 'veesix.net/access0: "1"' <<<"$render")" = 2 ] || {
  echo "the mlx5 render does not request and limit one veesix.net/access0" >&2
  exit 1
}
expect 'value: "access0:veesix.net/access0"'
expect 'value: "core0:core0"'
expect 'networks: "[{\"interface\":\"access0\",'
expect '\"device\":\"ens2f0np0\"'
expect 'add: ["NET_ADMIN","SYS_ADMIN","IPC_LOCK","SYS_NICE","NET_RAW","SYS_RAWIO"]'
[ "$(grep -c '^kind: NetworkAttachmentDefinition' <<<"$render")" = 2 ] || {
  echo "the mlx5 render lacks the attachment of its mlx5 port or of its af_packet port" >&2
  exit 1
}
echo "helm-check: the DPDK ports render and refuse as ADR 0052 says"

# The aggregated render (ADR 0111 amendment of 2026-12-15): a port with
# members is one binding of its role with the members joined by "+", in
# order; each DPDK member requests one device of its own resource, each
# kernel member has an attachment and is <role>-<n> in the pod.
lag_values=$up_chart/ci/lag-values.yaml
helm lint --strict "$up_chart" -f "$lag_values"
render=$(helm template osvbng-up "$up_chart" -f "$lag_values")
expect 'value: "access0:veesix.net/access0a+veesix.net/access0b"'
expect 'value: "core0-0+core0-1:core0"'
for r in access0a access0b; do
  [ "$(grep -cF "veesix.net/$r: \"1\"" <<<"$render")" = 2 ] || {
    echo "the aggregated render does not request and limit one veesix.net/$r" >&2
    exit 1
  }
done
expect 'networks: "[{\"interface\":\"core0-0\",\"name\":\"osvbng-up-core0-0\"},{\"interface\":\"core0-1\",\"name\":\"osvbng-up-core0-1\"}]"'
expect '\"device\":\"ens1f1\"'
[ "$(grep -c '^kind: NetworkAttachmentDefinition' <<<"$render")" = 2 ] || {
  echo "the aggregated render lacks an attachment for each kernel member" >&2
  exit 1
}
# Refused: one member, members beside the port's own device, members of
# two kinds, a resource given to two members, a role too long for its
# members' interface names, and DPDK members without hugepages.
refused_for "/ports/0/members" "$up_chart" -f "$lag_values" --set-json 'ports=[{"role":"access0","members":[{"resource":"veesix.net/a"}]}]'
refused_for "role core0 has members, so its devices are theirs" "$up_chart" -f "$lag_values" --set ports[1].device=ens1f2
refused_for "role core0 mixes members" "$up_chart" -f "$lag_values" --set ports[1].members[0].resource=veesix.net/core0a
refused_for "resource veesix.net/access0a is given to two roles" "$up_chart" -f "$lag_values" --set ports[0].members[1].resource=veesix.net/access0a
refused_for "role handoff-north0 is too long" "$up_chart" -f "$lag_values" --set ports[1].role=handoff-north0
refused_for "value must be one of '2Mi', '1Gi'" "$up_chart" -f "$lag_values" --set hugepages.size= --set hugepages.amount=
echo "helm-check: an aggregated port renders and refuses as ADR 0111 says"

out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT
helm package -d "$out" "$cp_chart" "$up_chart" >/dev/null
echo "helm-check: both charts lint, render and package"
