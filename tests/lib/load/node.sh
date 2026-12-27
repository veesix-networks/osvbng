#!/usr/bin/env bash
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

# The box node's CPUs for a load run (design/load.md, LOAD-10): the
# user plane's CPUs are cleared of everything else for as long as the
# run lasts, and given back afterwards. An installed host isolates them
# on its kernel command line (docs/deploy/packages.md); a lab node is
# shared with other suites and the runners, so the rig does what can be
# undone without a reboot: every other process is confined to the
# remaining CPUs, unit by unit, and device interrupts are
# steered off the user plane's. Kernel threads bound to a CPU and the
# timer tick stay, which a run's context records as "runtime".
#
#   node.sh isolate <cpulist> [siblings-off]     e.g. 1-13, before the user plane starts
#   node.sh cpus-away <cpulist>                  the rest of the host off those CPUs, on a host isolated at boot
#   node.sh memory-away <cpulist>                the rest of the host's memory off the user plane's node
#   node.sh restore
#   node.sh context               the node's facts for a result file, as JSON

set -euo pipefail

state=/run/osvbng-load-node
# The card under load, by its address without the function (run.sh).
card=${LOAD_CARD:-0000:12:00}

expand() { # a kernel CPU list as one number a line
  echo "$1" | tr ',' '\n' | while IFS=- read -r a b; do seq "$a" "${b:-$a}"; done
}

units() { # every running service and scope but the user plane's own
  systemctl list-units --type=service,scope --state=running --no-legend --plain | awk '{print $1}' | grep -v -F "$1" || true
}

ranges() { # a list of CPUs as the kernel and systemd write one
  python3 -c '
import sys
out = []
for c in sorted(int(c) for c in sys.argv[1].split(",")):
    if out and out[-1][1] == c - 1:
        out[-1][1] = c
    else:
        out.append([c, c])
print(",".join(str(a) if a == b else "%d-%d" % (a, b) for a, b in out))' "$1"
}

around() { # the CPUs that are neither in a list nor beside one that is
  local all sibs
  all=$(cat /sys/devices/system/cpu/online)
  sibs=$(for c in $(expand "$1"); do expand "$(cat /sys/devices/system/cpu/cpu"$c"/topology/thread_siblings_list 2>/dev/null || echo "$c")"; done | sort -un | paste -sd,)
  comm -23 <(expand "$all" | sort) <(expand "$sibs" | sort) | sort -n | paste -sd,
}

case "${1:-}" in
cpus-away)
  # A host isolated on its kernel command line (isolcpus) keeps its
  # processes off those CPUs only for as long as nothing sets their
  # affinity, and a unit given a cpuset has every CPU in it, isolated
  # or not. Docker's daemons then ran on the polling CPUs of both lab
  # nodes, and what each command left the kernel to do ran there after
  # it (osvbng #891, 2026-12-26): containerd took the first worker's
  # CPU for up to 2.3 ms at a time, and a receive thread of the
  # generator lost its own for 12.5 ms, 14,916 frames that no port
  # counts. So a run says where everything else may be, before what
  # polls is started.
  want=$2
  rest=$(around "$want")
  [ -n "$rest" ] || { echo "no CPU would be left for the system" >&2; exit 1; }
  echo "$rest" > "$state.rest"
  for unit in $(units none) user.slice; do
    # A container that was given CPUs of its own keeps them: the user
    # plane's, standing from an earlier run, has these.
    if [ "${unit#docker-}" != "$unit" ]; then
      has=$(cat /sys/fs/cgroup/system.slice/"$unit"/cpuset.cpus 2>/dev/null)
      [ -z "$has" ] || [ "$has" = "$(cat /sys/devices/system/cpu/online)" ] || continue
    fi
    systemctl set-property --runtime "$unit" AllowedCPUs="$rest" 2>/dev/null || true
  done
  echo "everything but what has CPUs of its own on cpus $rest"
  ;;
isolate)
  want=$2
  # An isolation that is standing is undone first. The case that
  # isolates runs again on a standing lab (ADR 0063), and a second
  # pass took what the first had set for the host's own: the first
  # one's keep-awake loop was never stopped, and restore put timer
  # migration back to off. Two such loops were found on a lab node on
  # 2026-12-27, two and three days old, on the CPU every container
  # lab's VPP runs on, and tests/32-ipoe-qos failed twelve cases
  # beside them in a release cycle.
  [ ! -f "$state" ] || bash "$0" restore > /dev/null
  all=$(cat /sys/devices/system/cpu/online)
  # The hyperthreads beside the user plane's CPUs go with them: a
  # sibling at work takes cycles from the core it shares.
  sibs=$(for c in $(expand "$want"); do expand "$(cat /sys/devices/system/cpu/cpu"$c"/topology/thread_siblings_list)"; done | sort -un | paste -sd,)
  rest=$(comm -23 <(expand "$all" | sort) <(expand "$sibs" | sort) | sort -n | paste -sd,)
  [ -n "$rest" ] || { echo "no CPU would be left for the system" >&2; exit 1; }
  echo "$want" > "$state"
  echo "$rest" > "$state.rest"
  # Unit by unit, never the slice: the user plane's container will be
  # a scope of system.slice, and a limit on the slice would take its
  # threads off the very CPUs being cleared for them. This runs
  # before the user plane starts, so every unit running now is one to
  # move away.
  for unit in $(units none); do
    systemctl set-property --runtime "$unit" AllowedCPUs="$rest" 2>/dev/null || true
  done
  systemctl set-property --runtime user.slice AllowedCPUs="$rest"
  # Interrupts that may move are moved; one bound to its CPU by its
  # driver refuses the write and is left.
  for irq in /proc/irq/[0-9]*; do
    echo "$rest" > "$irq/smp_affinity_list" 2>/dev/null || true
  done
  # The kernel's own periodic work stays where it was first queued and
  # re-arms itself there: on this node the video output's polling
  # (drm_kms_helper output_poll_execute, up to 8 ms every 10 s) and the
  # disk event polling sat on the first worker's CPU and took it for
  # milliseconds at a time, which a worker at 3 million packets a
  # second loses frames to (measured 2026-12-15, design/load.md).
  # Neither a cpuset nor an affinity moves a queued work or a timer; a
  # CPU going offline does, and it comes back with nothing on it.
  # And nothing drifts back. The kernel has the timers of its idle
  # CPUs expired by one that is awake (kernel/time/timer_migration.c),
  # and a polling worker is always awake: the first worker's CPU
  # became that one, and every delayed work in the system was queued
  # on it. Traced there on 2026-12-15: conntrack's gc_worker for 5.4
  # ms every 61 s and the video output's polling for 1.1 ms every 10
  # s, each a burst of missed frames. So one of the system's own CPUs
  # is kept awake from before the user plane starts, at the lowest
  # priority, and holds the role for as long as the run lasts. The
  # sysctl is turned off as well; on this kernel it does not stop
  # the hand-over by itself.
  first=${rest%%,*}
  nohup taskset -c "$first" nice -n 19 sh -c 'while :; do :; done' >/dev/null 2>&1 &
  echo $! > "$state.awake"
  cat /proc/sys/kernel/timer_migration > "$state.timer_migration"
  echo 0 > /proc/sys/kernel/timer_migration
  # The kernel's unbound work (conntrack's garbage collection, eight
  # milliseconds at a time, among others) runs on any CPU its work
  # queues allow, a worker's included: a stall on both ports every
  # sixty seconds came from that. They are given the system's CPUs.
  cat /sys/devices/virtual/workqueue/cpumask > "$state.wq"
  # A mask in the kernel's form: 32 bits a group, commas between.
  python3 -c "import sys; h = '%x' % sum(1 << int(c) for c in sys.argv[1].split(',')); h = h.zfill((len(h) + 7) // 8 * 8); print(','.join(h[i:i + 8] for i in range(0, len(h), 8)))" "$rest" > /sys/devices/virtual/workqueue/cpumask
  # All of them down before any comes back: what one sheds must land
  # on a CPU of the system's, not on its neighbour in the set.
  for c in $(expand "$sibs"); do echo 0 > /sys/devices/system/cpu/cpu"$c"/online; done
  for c in $(expand "$sibs"); do echo 1 > /sys/devices/system/cpu/cpu"$c"/online; done
  # Asked for by name, the sibling hyperthreads are left offline for
  # the run, so a worker has its core's whole pipeline to itself.
  if [ "${3:-}" = siblings-off ]; then
    for c in $(comm -23 <(expand "$sibs" | sort) <(expand "$want" | sort)); do
      echo 0 > /sys/devices/system/cpu/cpu"$c"/online
    done
    echo "siblings-off" >> "$state"
  fi
  echo "isolated cpus $want with their siblings ($sibs), the system on $rest"
  ;;
memory-away)
  # A ConnectX port writes what it receives into the user plane's
  # memory, and those writes share the memory channels of that NUMA
  # node with everything else that touches memory there. When
  # something else takes the bandwidth the card cannot hand frames to
  # the host and discards them at the port (rx_discards_phy, VPP's
  # rx-miss 0), on a box whose workers and queues had room. Measured
  # 2026-12-20 (design/load.md, osvbng #810) at 30 Gb/s each way on a
  # node with three of its six channels a socket populated: fourteen
  # processes writing into the user plane's node from the other
  # socket's CPUs lost 143 million frames a port in thirty seconds and
  # none writing into the other node; a pull request's `make ci` on
  # the node lost a few hundred to a few thousand in five builds of
  # seven, and none in seven with its memory held to the other node.
  # That was the soak's last sporadic loss: a CI job or a build
  # landing on the box node.
  #
  # So every other unit's memory is held to the nodes the user plane
  # is not on, for as long as the run lasts, whatever isolated the
  # CPUs. The box's control plane and Redis are among them. A host
  # with one node has nowhere to send it and is left as it is.
  want=$2
  mine=$(for c in $(expand "$want"); do basename "$(ls -d /sys/devices/system/cpu/cpu"$c"/node* | head -1)" | sed 's/node//'; done | sort -un | paste -sd,)
  others=$(comm -23 <(expand "$(cat /sys/devices/system/node/online)" | sort) <(expand "$mine" | sort) | sort -n | paste -sd,)
  if [ -z "$others" ]; then
    echo "one memory node: nothing to move"
    exit 0
  fi
  echo "$others" > "$state.mems"
  for unit in $(units none) user.slice; do
    # A unit that was given the user plane's CPUs is the user plane,
    # standing from an earlier run: its memory stays where it is.
    [ "$(cat /sys/fs/cgroup/system.slice/"$unit"/cpuset.cpus 2>/dev/null)" = "$want" ] && continue
    systemctl set-property --runtime "$unit" AllowedMemoryNodes="$others" 2>/dev/null || true
  done
  echo "memory of everything but the user plane on node $others, the user plane on node $mine"
  ;;
restore)
  for f in /sys/devices/system/cpu/cpu[0-9]*/online; do
    [ "$(cat "$f")" = 1 ] || echo 1 > "$f"
  done
  all=$(cat /sys/devices/system/cpu/online)
  # The CPUs a host keeps from its processes at boot are not given to
  # them here: a unit whose cpuset names one runs on it, which undid
  # both lab nodes' isolation until their next boot (cpus-away). The
  # slice the containers are in has them all, for the one that polls.
  isolated=$(cat /sys/devices/system/cpu/isolated)
  rest=$all
  [ -z "$isolated" ] || rest=$(around "$isolated")
  for unit in $(units none) user.slice init.scope; do
    if [ "${unit#docker-}" != "$unit" ]; then
      # A container is given back what a run took from it, no more.
      taken=$(systemctl show -p AllowedCPUs --value "$unit" | tr ' ' ',')
      [ -f "$state.rest" ] && [ "$taken" = "$(ranges "$(cat "$state.rest")")" ] || continue
      systemctl set-property --runtime "$unit" AllowedCPUs="$all" 2>/dev/null || true
      continue
    fi
    systemctl set-property --runtime "$unit" AllowedCPUs="$rest" 2>/dev/null || true
  done
  rm -f "$state.rest"
  systemctl set-property --runtime system.slice AllowedCPUs="$all" 2>/dev/null || true
  for irq in /proc/irq/[0-9]*; do
    echo "$all" > "$irq/smp_affinity_list" 2>/dev/null || true
  done
  if [ -f "$state.awake" ]; then
    kill "$(cat "$state.awake")" 2>/dev/null || true
    rm -f "$state.awake"
  fi
  if [ -f "$state.wq" ]; then
    cat "$state.wq" > /sys/devices/virtual/workqueue/cpumask
    rm -f "$state.wq"
  fi
  if [ -f "$state.timer_migration" ]; then
    cat "$state.timer_migration" > /proc/sys/kernel/timer_migration
    rm -f "$state.timer_migration"
  fi
  if [ -f "$state.mems" ]; then
    nodes=$(cat /sys/devices/system/node/online)
    for unit in $(units none) user.slice system.slice init.scope; do
      systemctl set-property --runtime "$unit" AllowedMemoryNodes="$nodes" 2>/dev/null || true
    done
    rm -f "$state.mems"
  fi
  rm -f "$state"
  echo "restored"
  ;;
flow-control-off)
  # rfc2544 section 26.1 counts what the device loses. With pause
  # frames on, as mlx5 ports come up, a box past its limit slows the
  # generator and loses nothing: the run reads as the generator's
  # ceiling. Both ends turn it off, and `pause` is what merge.py holds
  # a run to.
  #
  # A ConnectX card cuts a port's receive buffer from 262,016 to
  # 20,352 bytes when pause is turned off, and the port then discards
  # under load what the host had room for (ADR 0115's amendment,
  # osvbng #842). The user plane gives its own ports the whole buffer
  # back; this does for the ports it runs on, the generator's.
  for pci in $card.0 $card.1; do
    for dev in /sys/bus/pci/devices/$pci/net/*; do
      [ -e "$dev" ] || continue
      name=$(basename "$dev")
      ethtool -A "$name" autoneg off rx off tx off 2>/dev/null || true
      total=$(dcb buffer show dev "$name" 2>/dev/null | sed -n 's/^total-size \([0-9]*\)b.*/\1/p')
      [ -n "$total" ] && dcb buffer set dev "$name" buffer-size "0:$total" 2>/dev/null || true
    done
  done
  ;;
pause)
  # The pause frames each port has sent and received, whether it
  # would send or obey one, and how much of its receive buffer its
  # frames are held in.
  python3 - "$card" <<'PY'
import glob, json, os, re, subprocess, sys
out = {}
for pci in (sys.argv[1] + '.0', sys.argv[1] + '.1'):
    for dev in glob.glob('/sys/bus/pci/devices/%s/net/*' % pci):
        name = os.path.basename(dev)
        stats = subprocess.run(['ethtool', '-S', name], capture_output=True, text=True).stdout
        conf = subprocess.run(['ethtool', '-a', name], capture_output=True, text=True).stdout
        def n(k):
            m = re.search(r'\b%s: (\d+)' % k, stats)
            return int(m.group(1)) if m else None
        buf = subprocess.run(['dcb', 'buffer', 'show', 'dev', name], capture_output=True, text=True).stdout
        size, total = re.search(r'buffer-size 0:(\d+)b', buf), re.search(r'total-size (\d+)b', buf)
        out[pci] = {'sent': n('tx_pause_ctrl_phy'), 'received': n('rx_pause_ctrl_phy'),
                    'discarded': n('rx_discards_phy'),
                    'rx': bool(re.search(r'RX:\s+on', conf)), 'tx': bool(re.search(r'TX:\s+on', conf)),
                    'buffer': int(size.group(1)) if size else None,
                    'buffer_total': int(total.group(1)) if total else None}
print(json.dumps(out))
PY
  ;;
take-card)
  # An Intel card's two ports to vfio-pci, as DPDK wants them, with what
  # they were written down first; a ConnectX stays on its driver. The
  # virtual functions the node keeps are gone while the ports are taken.
  for pci in $card.0 $card.1; do
    dev=/sys/bus/pci/devices/$pci keep=/run/osvbng-load-$pci
    [ "$(basename "$(readlink "$dev/driver")")" = mlx5_core ] && continue
    [ -e "$keep" ] && continue
    # each by itself, so that one that cannot be read ends this here: a port
    # with no driver yet, being given back, was written down as having none
    # and could not be given back again
    driver=$(readlink "$dev/driver")
    net=$(ls "$dev/net")
    vfs=$(cat "$dev/sriov_numvfs")
    mtu=$(cat "$dev/net/$net/mtu")
    mac=$(cat "$dev/net/$net/address")
    echo "${driver##*/} $net $vfs $mtu $mac" > "$keep"
    echo 0 > "$dev/sriov_numvfs"
    echo "$pci" > "$dev/driver/unbind"
    echo vfio-pci > "$dev/driver_override"
    echo "$pci" > /sys/bus/pci/drivers_probe
  done
  ;;
give-card)
  # The reverse, held to what was written down.
  for pci in $card.0 $card.1; do
    dev=/sys/bus/pci/devices/$pci keep=/run/osvbng-load-$pci
    [ -e "$keep" ] || continue
    read -r driver net vfs mtu mac < "$keep"
    [ -e "$dev/driver" ] && echo "$pci" > "$dev/driver/unbind"
    echo > "$dev/driver_override"
    echo "$pci" > "/sys/bus/pci/drivers/$driver/bind"
    for _ in $(seq 50); do [ -d "$dev/net/$net" ] && break; sleep 0.2; done
    ip link set "$net" mtu "$mtu" up
    [ "$vfs" -gt 0 ] && echo "$vfs" > "$dev/sriov_numvfs"
    [ "$(cat "$dev/net/$net/address") $(cat "$dev/sriov_numvfs")" = "$mac $vfs" ] || { echo "$pci is not as it was: $(cat "$keep")" >&2; exit 1; }
    rm "$keep"
  done
  # An X710 keeps what TRex wrote to it: the fields it hashes and its
  # flow director's masks are the card's, and outlive the driver. IPv6 to
  # a virtual function then arrived on one queue, and the L2TP rules
  # missed untagged frames. A global reset puts both ports back.
  reset=/sys/kernel/debug/i40e/$card.0/command
  if [ -e "$reset" ]; then
    up=
    for pci in $card.0 $card.1; do
      net=$(ls "/sys/bus/pci/devices/$pci/net")
      [ "$(cat "/sys/class/net/$net/carrier" 2>/dev/null)" = 1 ] && up="$up $net"
    done
    echo globr > "$reset"
    sleep 1 # the links fall some tenths after the write
    for net in $up; do
      for _ in $(seq 50); do [ "$(cat "/sys/class/net/$net/carrier" 2>/dev/null)" = 1 ] && break; sleep 0.2; done
    done
  fi
  ;;
card-macs)
  # The two ports' own addresses, whichever driver holds them.
  for pci in $card.0 $card.1; do
    if [ -e "/run/osvbng-load-$pci" ]; then awk '{print $5}' "/run/osvbng-load-$pci"; else cat /sys/bus/pci/devices/$pci/net/*/address; fi
  done
  ;;
context)
  python3 - "$state" "$card" <<'PY'
import json, os, re, subprocess, sys
def sh(c):
    return subprocess.run(c, shell=True, capture_output=True, text=True).stdout.strip()
def pair(rx, text):
    m = re.search(rx, text)
    return [m.group(1).strip(), m.group(2)] if m else None
lscpu = dict(l.split(':', 1) for l in sh('lscpu').splitlines() if ':' in l)
lscpu = {k.strip(): v.strip() for k, v in lscpu.items()}
out = {
    'hostname': sh('hostname'),
    'cpu_model': lscpu.get('Model name'),
    'sockets': lscpu.get('Socket(s)'), 'cores_per_socket': lscpu.get('Core(s) per socket'),
    'threads_per_core': lscpu.get('Thread(s) per core'),
    'cpu_max_mhz': lscpu.get('CPU max MHz'), 'bogomips': lscpu.get('BogoMIPS'),
    'tsc_khz': sh("dmesg 2>/dev/null | grep -m1 -o 'tsc: Refined TSC clocksource calibration: [0-9.]* MHz' | grep -o '[0-9.]* MHz'") or None,
    'kernel': sh('uname -r'), 'cmdline': sh('cat /proc/cmdline'),
    'governor': sh('cat /sys/devices/system/cpu/cpu1/cpufreq/scaling_governor 2>/dev/null') or None,
    'hugepages_2m': sh('cat /sys/kernel/mm/hugepages/hugepages-2048kB/nr_hugepages'),
    'isolation': ('runtime, cpus ' + ', '.join(open(sys.argv[1]).read().split())) if os.path.exists(sys.argv[1]) else 'none',
    'nics': [],
}
for pci in (sys.argv[2] + '.0', sys.argv[2] + '.1'):
    if not os.path.exists('/sys/bus/pci/devices/' + pci):
        continue
    lnk = sh("lspci -vv -s %s 2>/dev/null | grep -E 'LnkCap:|LnkSta:'" % pci)
    out['nics'].append({
        'pci': pci, 'device': sh('lspci -s %s | cut -d: -f3-' % pci).strip(),
        'numa': sh('cat /sys/bus/pci/devices/%s/numa_node' % pci),
        'link_capable': pair(r'LnkCap:.*?Speed ([^,]+), Width (x\d+)', lnk),
        'link_now': pair(r'LnkSta:\s*Speed ([^,(]+).*?Width (x\d+)', lnk),
    })
print(json.dumps(out))
PY
  ;;
*)
  echo "usage: $0 isolate <cpulist> [siblings-off] | cpus-away <cpulist> | memory-away <cpulist> | restore | take-card | give-card | card-macs | context | flow-control-off | pause" >&2
  exit 1
  ;;
esac
