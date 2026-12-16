#!/usr/bin/env python3
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""The box's own counters through a load run (design/load.md, LOAD-18).

    vpp_sampler.py <up-container> <out.jsonl> [interval-seconds]

Two sources, kept apart because one of them stops the workers:

- VPP's statistics segment, through vpp_prometheus_export, read every
  interval. It is shared memory the workers write and nobody locks, so
  reading it costs a trial nothing: packets by worker and by port,
  what a port missed or dropped, the vector size, the buffer pool.
- `show runtime`, the per-node calls, vectors and clocks, and
  `show hardware-interfaces`, which makes VPP read what the ports
  missed from their driver now instead of at its ten second poll. VPP stops
  its workers at a barrier to copy them, long enough to lose frames at
  a rate near the box's limit, so it is never asked for while traffic
  flows. While the ports are idle the counters are cleared every
  interval; a trial is seen as the ports' rate rising, after which
  nothing is asked until the rate has fallen again, and then the
  counters are read once. They cover the trial and at most an
  interval of idle polling either side of it.

One JSON object a line: {"kind": "sample", ...} and {"kind":
"runtime", ...}. Stops on SIGTERM.
"""

import glob
import json
import os
import re
import signal
import subprocess
import sys
import time
import urllib.request

URL = 'http://127.0.0.1:9482/metrics'
PATTERNS = ['^/sys', '^/if', '^/buffer-pools']
BUSY_PPS = 20000        # above the control traffic of an idle box, far below any trial
LINE = re.compile(r'^(_[a-z0-9_]+?)(?:\{(.*)\})? ([0-9.eE+-]+)$')
IF_KEYS = {'_if_rx_packets': 'rx_packets', '_if_tx_packets': 'tx_packets', '_if_drops': 'drops',
           '_if_rx_miss': 'rx_miss', '_if_rx_no_buf': 'rx_no_buf', '_if_rx_error': 'rx_error',
           '_if_tx_error': 'tx_error', '_if_punt': 'punt'}


def vppctl(container, command):
    return subprocess.run(['docker', 'exec', container, 'vppctl', '-s', '/run/vpp/cli.sock', command],
                          capture_output=True, text=True, timeout=20).stdout


def port_devices(container):
    """The kernel's name for each DPDK port by its role: an mlx5 port
    stays the kernel's too, and only the kernel counts what the port
    itself discarded."""
    env = subprocess.run(['docker', 'exec', container, 'printenv', 'OSVBNG_DPDK_PORTS'],
                         capture_output=True, text=True).stdout.strip()
    out = {}
    for part in filter(None, env.split(';')):
        role, _, pci = part.partition(':')
        devs = glob.glob('/sys/bus/pci/devices/%s/net/*' % pci.split('+')[0])
        if devs:
            out[role] = os.path.basename(devs[0])
    return out


def phy_discards(dev):
    """Frames the port received and had no room for before any queue:
    rx_discards_phy. VPP's rx-miss is the queues' count (the PMD's
    out_of_buffer) and does not hold these; with flow control off they
    are where a box past its limit loses most of what it loses.

    Asked once at the start and once after each trial, never on a
    timer. Asked every second, the query itself cost frames when it
    met traffic: half an hour at 30 Gb/s each way lost a few hundred
    to twenty thousand frames in one or two moments with nothing on
    the workers' CPUs, and asked every idle second it still met the
    first moment of a trial now and then. Without it, none."""
    text = subprocess.run(['ethtool', '-S', dev], capture_output=True, text=True).stdout
    m = re.search(r'rx_discards_phy: (\d+)', text)
    return int(m.group(1)) if m else 0


def read_phy(devices, phy):
    for role, dev in devices.items():
        phy[role] = phy_discards(dev)


def stamp(sample, phy):
    for role, n in phy.items():
        if role in sample['interfaces']:
            sample['interfaces'][role]['rx_phy_discards'] = n


def scrape():
    text = urllib.request.urlopen(URL, timeout=5).read().decode()
    names, per_if, threads, sys_, buffers, by_thread = {}, {}, {}, {}, {}, {}
    for line in text.splitlines():
        m = LINE.match(line)
        if not m:
            continue
        name, labels, value = m.group(1), m.group(2) or '', float(m.group(3))
        lab = dict(re.findall(r'(\w+)="([^"]*)"', labels))
        if name == '_if_names_info':
            names[lab['index']] = lab['name']
        elif name in IF_KEYS:
            e = per_if.setdefault(lab['interface'], {})
            e[IF_KEYS[name]] = e.get(IF_KEYS[name], 0) + value
            if name == '_if_rx_packets':
                by_thread.setdefault(lab['thread'], {})[lab['interface']] = value
        elif name == '_sys_vector_rate_per_worker':
            # The exporter labels the worker "interface"; thread is
            # always 0 on this vector.
            threads.setdefault(lab['interface'], {})['vector_rate'] = value
        elif name == '_sys_loops_per_worker':
            threads.setdefault(lab['interface'], {})['loops'] = value
        elif name.startswith('_buffer_pools_'):
            buffers[name.rsplit('_', 1)[1]] = value
        elif name in ('_sys_input_rate', '_sys_num_worker_threads', '_sys_heartbeat'):
            sys_[name[5:]] = value
    # A worker's packets are what it took in on the ports themselves:
    # VPP counts an upstream packet on its port and again on the
    # circuit's sub-interface, and summing every interface counts it
    # twice.
    ports = [i for i, n in names.items() if n in ('access0', 'core0')]
    for th, per in by_thread.items():
        threads.setdefault(th, {})['rx_packets'] = sum(per.get(i, 0) for i in ports)
    interfaces = {names[i]: c for i, c in per_if.items() if i in names and names[i] in ('access0', 'core0')}
    return {'kind': 'sample', 't': time.time(), 'threads': threads, 'interfaces': interfaces,
            'buffers': buffers, 'sys': sys_}


def parse_runtime(text):
    threads, th = {}, None
    for line in text.splitlines():
        m = re.match(r'^Thread (\d+) ', line)
        if m:
            th = threads.setdefault(m.group(1), {})
            continue
        p = line.split()
        # Name State Calls Vectors Suspends Clocks Vectors/Call; the
        # state is one or two words.
        if th is None or len(p) < 7 or not p[-1].replace('.', '').replace('e', '').replace('+', '').replace('-', '').isdigit():
            continue
        try:
            calls, vectors, clocks = int(p[-5]), int(p[-4]), float(p[-2])
        except ValueError:
            continue
        if vectors > 0:
            # The column is clocks a vector; the total is what adds up
            # across threads.
            th[p[0]] = {'calls': calls, 'vectors': vectors, 'clocks': clocks * vectors}
    return threads


def main():
    container, out = sys.argv[1], open(sys.argv[2], 'a', buffering=1)
    interval = float(sys.argv[3]) if len(sys.argv) > 3 else 1.0
    stop = []
    signal.signal(signal.SIGTERM, lambda *a: stop.append(1))
    signal.signal(signal.SIGINT, lambda *a: stop.append(1))
    subprocess.run(['docker', 'exec', container, 'pkill', '-x', 'vpp_prometheus_'], capture_output=True)
    subprocess.Popen(['docker', 'exec', '-d', container, 'vpp_prometheus_export', '-s', '/run/vpp/stats.sock'] + PATTERNS)
    time.sleep(2)
    ver = vppctl(container, 'show version').strip()
    out.write(json.dumps({'kind': 'context', 't': time.time(), 'vpp_version': ver,
                          'threads': vppctl(container, 'show threads'),
                          'buffers': vppctl(container, 'show buffers')}) + '\n')
    devices, phy = port_devices(container), {}
    read_phy(devices, phy)
    prev, busy, since = None, False, None
    while not stop:
        t0 = time.time()
        try:
            s = scrape()
        except Exception as e:                                 # the exporter restarts with VPP; a gap, not an end
            out.write(json.dumps({'kind': 'error', 't': t0, 'error': str(e)[:120]}) + '\n')
            time.sleep(interval)
            continue
        pps = 0
        if prev:
            dt = s['t'] - prev['t']
            rx = sum(c.get('rx_packets', 0) for c in s['interfaces'].values())
            prx = sum(c.get('rx_packets', 0) for c in prev['interfaces'].values())
            pps = (rx - prx) / dt if dt > 0 else 0
        # The ports' own discards as last read (phy_discards): once
        # before anything is offered and once after each trial, which
        # is every moment they can have changed.
        stamp(s, phy)
        out.write(json.dumps(s) + '\n')
        if prev:
            if pps > BUSY_PPS and not busy:
                busy, since = True, prev['t']
            elif pps <= BUSY_PPS and busy:
                busy = False
                out.write(json.dumps({'kind': 'runtime', 't_start': since, 't_end': s['t'],
                                      'threads': parse_runtime(vppctl(container, 'show runtime'))}) + '\n')
                # VPP reads what a port missed from its driver every ten
                # seconds only, so a trial's misses can reach the
                # statistics after the next trial has begun. Printing
                # the ports makes it read them now; the sample after
                # that is the one a trial is closed with.
                vppctl(container, 'show hardware-interfaces')
                time.sleep(0.3)
                try:
                    settled = scrape()
                    read_phy(devices, phy)
                    stamp(settled, phy)
                    settled['settled'] = True
                    out.write(json.dumps(settled) + '\n')
                    s = settled
                except Exception:                              # the next sample will do
                    pass
            if not busy:
                vppctl(container, 'clear runtime')
        prev = s
        left = interval - (time.time() - t0)
        if left > 0:
            time.sleep(left)
    subprocess.run(['docker', 'exec', container, 'pkill', '-x', 'vpp_prometheus_'], capture_output=True)


if __name__ == '__main__':
    main()
