#!/bin/bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# UP container entrypoint: wait for the lab links, translate
# environment into driver settings, run the agent in a respawn loop.
# Everything dataplane-shaped (startup.conf rendering, VPP launch and
# supervision, port creation) happens inside the driver (ADR 0015);
# nothing here may run vppctl or write a conf file.
#
# The loop is the lab's supervisor (ADR 0022): the agent can be killed
# and VPP, launched in its own session, keeps forwarding until the next
# agent life adopts it. Under Kubernetes it is the same loop in the
# same single container (ADR 0050 point 6).

set -euo pipefail

OSVBNG_CP=${OSVBNG_CP:-cp:9500}
OSVBNG_CPRI=${OSVBNG_CPRI:-cp:9501}
OSVBNG_NODE_ID=${OSVBNG_NODE_ID:-node-lab-1}
OSVBNG_LOGICAL_UP=${OSVBNG_LOGICAL_UP:-up-lab-1}
# kernel-if:port-role pairs, semicolon separated
OSVBNG_HOST_PORTS=${OSVBNG_HOST_PORTS-eth1:access0}
# DPDK ports (ADR 0052): role:resource pairs whose device the SR-IOV
# device plugin names in PCIDEVICE_<RESOURCE>, role:pci-address pairs
# on a host with no device plugin (ADR 0088 point 4), and for the lab
# kernel-if:role pairs each run as a net_af_packet vdev. Either needs
# the hugepages below.
OSVBNG_DPDK_PORTS=${OSVBNG_DPDK_PORTS:-}
OSVBNG_DPDK_VDEVS=${OSVBNG_DPDK_VDEVS:-}
# The dataplane's sizing (workers, packet buffers, heap) is the CP's,
# user-plane/dataplane in osvbng-user-planes (ADR 0048), never set here.
# How long to run without the CP before session state is deleted
# (TR-459 R-173, ADR 0026); labs shorten it to exercise the case.
OSVBNG_CP_FAULT_WINDOW=${OSVBNG_CP_FAULT_WINDOW:-15m}
# The routing stack (ADR 0038): frr, or none for a UP that runs none.
OSVBNG_ROUTING=${OSVBNG_ROUTING:-frr}
# The agent's log level (info in production; the lab suites run debug
# to read per-event lines, design/cp-performance-and-logging.md) and
# its pprof listener, empty for none.
OSVBNG_LOG_LEVEL=${OSVBNG_LOG_LEVEL:-info}
OSVBNG_PROFILE_LISTEN=${OSVBNG_PROFILE_LISTEN:-}
# The namespace the kernel mirror and FRR share (ADR 0038 point 2);
# the same name is in /etc/frr/daemons.
OSVBNG_NETNS=dataplane
# The main core, an index into the container's cpuset (ADR 0048 point
# 1, ADR 0050 point 8): VPP's main thread and FRR share it, VPP's
# workers poll the next CPUs, and the agent, started here, moves to
# the CPUs the workers leave once it knows how many there are (ADR
# 0102).
OSVBNG_MAIN_CORE=${OSVBNG_MAIN_CORE:-0}
# The buffer pool's hugepage size ("2M", "1G") and the budget in bytes
# it must fit, the pod's limits.hugepages-<size> from the downward API
# (ADR 0050 point 9); both empty runs on the node's default size with
# no budget, as a UP without a hugepage request does.
OSVBNG_HUGEPAGE_SIZE=${OSVBNG_HUGEPAGE_SIZE:-}
OSVBNG_HUGEPAGES=${OSVBNG_HUGEPAGES:-}
# "true": a configuration that leaves the workers unset gets as many as
# the CPUs allow, and not none (ADR 0137).
OSVBNG_AUTO_WORKERS=${OSVBNG_AUTO_WORKERS:-}

# The cpuset as the kernel gives it to this process before anything is
# narrowed: the kubelet's exclusive set under the static CPU manager,
# every CPU on a host without one. The driver launches VPP over all of
# it; the agent and FRR start pinned to the main core so they never
# run on a core a worker polls (HLM-25), and the driver moves the agent
# to the CPUs of the set VPP does not take, if any (ADR 0102). Read
# here because the agent, once pinned, can no longer see the set.
cpus=$(awk '/^Cpus_allowed_list:/ {print $2}' /proc/self/status)
cpu_list=()
for item in ${cpus//,/ }; do
  if [[ $item == *-* ]]; then
    for ((c = ${item%-*}; c <= ${item#*-}; c++)); do cpu_list+=("$c"); done
  else
    cpu_list+=("$item")
  fi
done
main_cpu=${cpu_list[$OSVBNG_MAIN_CORE]:-}
[ -n "$main_cpu" ] || {
  echo "main core $OSVBNG_MAIN_CORE is not an index into cpus $cpus" >&2
  exit 1
}
dataplane_config="launch=true,host-ports=${OSVBNG_HOST_PORTS},netns=${OSVBNG_NETNS}"
dataplane_config+=",cpus=${cpus//,/;},main-core=${OSVBNG_MAIN_CORE}"
[ -n "$OSVBNG_HUGEPAGE_SIZE" ] && dataplane_config+=",hugepage-size=${OSVBNG_HUGEPAGE_SIZE}"
[ -n "$OSVBNG_HUGEPAGES" ] && dataplane_config+=",hugepages=${OSVBNG_HUGEPAGES}"
[ -n "$OSVBNG_AUTO_WORKERS" ] && dataplane_config+=",auto-workers=${OSVBNG_AUTO_WORKERS}"
[ -n "$OSVBNG_DPDK_PORTS" ] && dataplane_config+=",dpdk-ports=${OSVBNG_DPDK_PORTS}"
[ -n "$OSVBNG_DPDK_VDEVS" ] && dataplane_config+=",dpdk-vdevs=${OSVBNG_DPDK_VDEVS}"

# containerlab wires links after the container starts; the driver
# needs them present before it hands them to VPP.
# A role bound to several interfaces names them joined by "+" (ADR
# 0111): each is awaited and prepared as a single one is.
for spec in ${OSVBNG_HOST_PORTS//;/ } ${OSVBNG_DPDK_VDEVS//;/ }; do
  ifnames=${spec%%:*}
  for ifname in ${ifnames//+/ }; do
    for i in $(seq 1 30); do
      ip link show "$ifname" >/dev/null 2>&1 && break
      sleep 1
    done
    ip link show "$ifname" >/dev/null 2>&1 || {
      echo "interface $ifname never appeared" >&2
      exit 1
    }
    # Promiscuous: the interface is the user plane's whole, and VPP
    # reads it through a packet socket, which sees only what the NIC and
    # its driver let through. A real NIC (and virtio) filters by MAC and
    # by VLAN, so without this the frames to a resilience group's
    # virtual MAC and every subscriber's tagged frames never arrive; a
    # veth filters nothing, which is why no container lab showed it
    # (tests/56-host-packages does).
    ip link set "$ifname" up promisc on
  done
done

# The routing stack, started once per container and never by the
# agent (ADR 0038 point 2): watchfrr supervises the daemons in the
# dataplane namespace, so an agent restart or a VPP restart leaves the
# BGP sessions and IGP adjacencies alone (point 10). The agent renders
# frr.conf; until it does, the daemons start from the bare header it
# renders too, so its first frr-reload has nothing to undo.
#
# A restarted container (docker restart, a compose restart policy)
# keeps its filesystem and loses its mounts: the namespace's name is
# then a plain file under /run/netns that no namespace is bound to,
# `ip netns add` refuses it as existing and everything after fails.
# The stale name is removed first (issue #607).
if ! ip netns exec "$OSVBNG_NETNS" true 2>/dev/null; then
  ip netns delete "$OSVBNG_NETNS" 2>/dev/null || true
  ip netns add "$OSVBNG_NETNS"
fi
ip -n "$OSVBNG_NETNS" link set lo up
routing_config=""
if [ "$OSVBNG_ROUTING" = frr ]; then
  printf 'frr defaults traditional\nhostname %s\nlog syslog informational\nservice integrated-vtysh-config\n!\n' \
    "$(hostname)" > /etc/frr/frr.conf
  chown frr:frr /etc/frr/frr.conf
  taskset -c "$main_cpu" /usr/lib/frr/frrinit.sh start
  routing_config="netns=$OSVBNG_NETNS"
fi

# A stop of the container reaches the agent as SIGTERM, so it exits
# through main: deferred closes run and an instrumented lab binary
# writes its coverage (ADR 0027). Bash only delivers a trap while it
# is waiting, hence the background runs.
#
# VPP outlives an agent (ADR 0022) but not the container, whose stop
# kills whatever is left in it. So it is asked to end first, through
# its main loop (src/vlib/unix/main.c, unix_signal_handler), and gets
# to close its devices: an 82599 it put in double VLAN mode keeps the
# mode through every reset short of a power cycle otherwise, and the
# port's virtual functions then receive no frame with two tags
# (osvbng #726). It is not this shell's child, so its end is polled.
#
# However the agent ended: under `set -e` its status would end this
# shell here, with VPP not waited for.
agent_pid=
stop() {
  [ -n "$agent_pid" ] && kill -TERM "$agent_pid" 2>/dev/null || true
  wait "$agent_pid" 2>/dev/null || true
  pkill -TERM -x vpp_main 2>/dev/null || true
  while pkill -0 -x vpp_main 2>/dev/null; do sleep 0.1; done
  exit 0
}
trap stop TERM INT

# taskset execs the agent, so agent_pid is the agent's own.
while true; do
  taskset -c "$main_cpu" osvbng-up -cp "$OSVBNG_CP" -cp-cpri "$OSVBNG_CPRI" \
    -node-id "$OSVBNG_NODE_ID" -logical-up "$OSVBNG_LOGICAL_UP" \
    -data /var/lib/osvbng-up \
    -cp-fault-window "$OSVBNG_CP_FAULT_WINDOW" \
    -dataplane vpp \
    -dataplane-config "$dataplane_config" \
    -routing "$OSVBNG_ROUTING" -routing-config "$routing_config" \
    -log-level "$OSVBNG_LOG_LEVEL" -profile-listen "$OSVBNG_PROFILE_LISTEN" &
  agent_pid=$!
  wait "$agent_pid" || true
  agent_pid=
  echo "osvbng-up exited, respawning" >&2
  sleep 1 &
  wait $!
done
