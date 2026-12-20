#!/usr/bin/env python3
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""One result file from a load run's parts (LOAD-18).

    merge.py generator.json sampler.jsonl box-node.json generator-node.json commit clock-offset out.json

The generator's trials, the box's samples and the two nodes' facts
become one file, with each trial given the box's own counts over it
and the run judged valid or not: a figure is the box's only where the
generator, the box's ports and the box's graph agree on where every
frame went (design/load.md, "Three counts").
"""

import json
import os
import sys

# Frames a trial may differ by between two counters that are read a
# moment apart or carry the neighbours' own frames (ARP, LLDP, the
# probes in flight).
SLACK = 2000


def main():
    gen = json.load(open(sys.argv[1]))
    lines = [json.loads(l) for l in open(sys.argv[2]) if l.strip()]
    offset = float(sys.argv[6])            # box clock minus generator clock, seconds
    samples = [l for l in lines if l['kind'] == 'sample']
    runtime = [l for l in lines if l['kind'] == 'runtime']
    context = next((l for l in lines if l['kind'] == 'context'), {})
    for s in samples:
        s['t'] -= offset
    for r in runtime:
        r['t_start'] -= offset
        r['t_end'] -= offset
    problems, notes = [], []
    for p in gen.get('phases', []):
        before = [s for s in samples if s['t'] <= p['t_start'] - 0.5]
        # The sample the sampler took once the trial's traffic had
        # stopped and the ports' missed counts had been read afresh;
        # any later one where it saw no end (a trial too light to
        # notice).
        after = [s for s in samples if s['t'] >= p['t_end'] and s.get('settled')] or \
                [s for s in samples if s['t'] >= p['t_end'] + 2.5]
        if not before or not after:
            problems.append('%s: the box was not sampled on both sides of the trial' % p['name'])
            continue
        a, b = before[-1], after[0]
        box = {}
        for name in ('access0', 'core0'):
            box[name] = {k: b['interfaces'][name].get(k, 0) - a['interfaces'][name].get(k, 0)
                         for k in b['interfaces'][name]}
        p['box'] = box
        for d, inn, out in (('upstream', 'access0', 'core0'), ('downstream', 'core0', 'access0')):
            sent, got = p[d]['tx'], p[d]['rx']
            # What the port discarded before any queue (the kernel's
            # rx_discards_phy) is the box's loss as much as what a
            # queue missed: the workers did not drain it.
            phy = box[inn].get('rx_phy_discards', 0)
            ahead = sent - box[inn]['rx_packets'] - box[inn]['rx_miss'] - phy
            # VPP counts a frame as sent before the port's ring takes
            # it: one the ring had no room for is in tx_packets and in
            # tx_error, and never reached the wire (1518 octet frames
            # at 50 Gb/s each way, where transmit is what gives).
            put = box[out]['tx_packets'] - box[out]['tx_error']
            behind = put - got
            p[d]['box_lost'] = box[inn]['rx_packets'] + box[inn]['rx_miss'] + phy - put
            # What the box's ports say they failed to take in or put
            # out: the loss that is the box's whatever else the trial
            # carried (a churn trial's ports also count the frames of
            # the subscribers being set up, which are not forwarded).
            p[d]['box_missed'] = box[inn]['rx_miss'] + phy + box[inn]['rx_no_buf'] + box[out]['tx_error']
            p[d]['unaccounted_before_box'] = ahead
            p[d]['unaccounted_after_box'] = behind
            if abs(ahead) > SLACK:
                problems.append('%s %s: %d frames the generator sent are in no counter of the box' % (p['name'], d, ahead))
            if behind > SLACK:
                problems.append('%s %s: the box sent %d frames the generator did not count' % (p['name'], d, behind))
        # A trial the generator could not offer at its rate is not the
        # box's figure, and says so on its own row; it does not unmake
        # the trials beside it (a ramp is written to outgrow any one
        # generator).
        if p['generator'].get('short'):
            notes.append('%s: the generator could not offer the rate' % p['name'])
    gen['box'] = {'context': {'vpp_version': context.get('vpp_version'), 'threads': context.get('threads')},
                  'samples': samples, 'runtime': runtime}
    gen['node'] = json.load(open(sys.argv[3]))
    gen['generator_node'] = json.load(open(sys.argv[4]))
    gen['commit'] = sys.argv[5]
    gen['clock_offset'] = offset
    # Flow control: a pause frame sent by either end during the run
    # means a sender was slowed in place of a frame being lost, and
    # the counts above are then not what the box forwards.
    here = os.path.dirname(os.path.abspath(sys.argv[7]))
    pause = {}
    for side in ('box', 'generator'):
        try:
            before = json.load(open(os.path.join(here, 'pause-%s-before.json' % side)))
            after = json.load(open(os.path.join(here, 'pause-%s-after.json' % side)))
        except (IOError, ValueError):
            problems.append('the %s node\'s pause counters were not read' % side)
            continue
        pause[side] = {}
        for port, a in after.items():
            b = before.get(port, {})
            sent = (a.get('sent') or 0) - (b.get('sent') or 0)
            discarded = (a.get('discarded') or 0) - (b.get('discarded') or 0)
            pause[side][port] = {'sent': sent, 'enabled': bool(a.get('rx') or a.get('tx')), 'rx_discards': discarded,
                                 'receive_buffer': a.get('buffer'), 'receive_buffer_total': a.get('buffer_total')}
            # A ConnectX port with pause off is left a thirteenth of
            # its receive buffer by the card unless it is given back
            # (ADR 0115's amendment): what it then discards is the
            # buffer's doing, not the limit of what forwards.
            if a.get('buffer') is not None and a.get('buffer_total') and a['buffer'] < a['buffer_total']:
                problems.append('the %s port %s holds %d of its %d bytes of receive buffer'
                                % (side, port, a['buffer'], a['buffer_total']))
            # The generator's own port dropping what the box sent it
            # reads as the box's loss in the generator's count.
            if side == 'generator' and discarded:
                problems.append('the generator port %s discarded %d frames it received: its loss, not the box\'s' % (port, discarded))
            if sent:
                problems.append('the %s port %s sent %d pause frames: flow control slowed the other end' % (side, port, sent))
            if a.get('rx') or a.get('tx'):
                problems.append('flow control is on at the %s port %s' % (side, port))
    gen['flow_control'] = pause
    gen['valid'] = {'ok': not problems, 'reason': '; '.join(problems[:3]), 'problems': problems, 'notes': notes}
    json.dump(gen, open(sys.argv[7], 'w'))
    print(json.dumps(gen['valid']))


if __name__ == '__main__':
    main()
