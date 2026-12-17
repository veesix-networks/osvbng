# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""The load rig's generator side (ADR 0112, design/load.md).

Runs beside a TRex server. It brings subscribers up on TRex's port 0,
the access side, offers a mix of packet sizes through the box in both
directions with port 1 as the core side, and writes every trial it ran
to one JSON file (LOAD-18). A run is described by a spec, a JSON file:

    {"name": "...", "subscribers": 1000, "access": "ipoe" | "pppoe", "vlans": [200],
     "mix": "imix", "profile": "steady" | "ramp" | "search" | "churn",
     "phases": [{"name": "...", "gbps": 10, "seconds": 60}],
     "search": {"max_gbps": 50, "trial_seconds": 10, "final_seconds": 60,
                "loss_goals": [0, 0.005], "precision": 0.02},
     "churn": {"subscribers": 500, "per_second": 50, "hold_seconds": 5}}

A rate is layer 1 gigabits a second offered in each direction, so the
frame gap and preamble are counted as the wire counts them.
"""

import json
import struct
import sys
import threading
import time

sys.path.insert(0, '/opt/trex/automation/trex_control_plane/interactive')
sys.path.insert(0, '/opt/load')

from trex.stl.api import *                                    # noqa: E402,F401,F403
from trex.common.services.trex_service_int import ServiceCtx  # noqa: E402

from trex_ipoe import IPoE, Release                           # noqa: E402
from trex_pppoe import PPPoE, Hangup                          # noqa: E402

ACCESS, CORE = 0, 1
FAR_FIRST, FAR_LAST = '48.0.0.1', '48.0.255.254'
CORE_ADDRESS, CORE_NEXT_HOP = '10.100.0.2', '10.100.0.1'

# rfc6985 section 5, a custom IMIX: sizes as the frame is on the core
# side, untagged, with their weights. The largest is the path's MTU
# (LOAD-6); 1518 is 1500 octets of IP.
MIXES = {
    'imix': [(64, 7), (594, 4), (1518, 1)],
    '64': [(64, 1)], '128': [(128, 1)], '256': [(256, 1)], '512': [(512, 1)],
    '1024': [(1024, 1)], '1280': [(1280, 1)], '1518': [(1518, 1)],
}
# What a PPPoE subscriber's frame carries before its IP packet
# (rfc2516 section 4 and 6: six octets of header, two of PPP protocol),
# and the tags of each access circuit of the suite's configuration.
PPPOE_HEADER = 8
VLANS = {'ipoe': [200], 'pppoe': [100, 7]}
LATENCY_PPS = 1000
PG_UP, PG_DOWN = 11, 12


def ip_int(a):
    p = [int(x) for x in a.split('.')]
    return (p[0] << 24) | (p[1] << 16) | (p[2] << 8) | p[3]


def mac_of(index):
    # Locally administered; the index is the low three octets, which is
    # what the streams' field engine writes.
    return '02:a0:00:%02x:%02x:%02x' % ((index >> 16) & 255, (index >> 8) & 255, index & 255)


class Rig(object):
    def __init__(self, spec):
        self.spec = spec
        self.access = spec.get('access', 'ipoe')
        self.pppoe = self.access == 'pppoe'
        # Inside PPPoE the largest packet is 1492 octets (rfc2516
        # section 7), so the mix's largest frame is eight shorter: the
        # path's MTU still (LOAD-6).
        self.mix = [(min(size, 1518 - PPPOE_HEADER) if self.pppoe else size, weight)
                    for size, weight in MIXES[spec.get('mix', 'imix')]]
        self.vlans = spec.get('vlans', VLANS[self.access])
        self.encap = 4 * len(self.vlans) + (PPPOE_HEADER if self.pppoe else 0)
        # TRex's server sends its client nothing while it starts or
        # stops thousands of streams, and the client's default gives
        # the connection up after five seconds of that: across 65,000
        # subscribers it is sometimes longer.
        self.c = STLClient(server='127.0.0.1', sync_timeout=60, async_timeout=60)
        self.result = {'spec': spec, 'started': time.time(), 'phases': [], 'events': []}
        self.bound = []
        self.gateway_mac = None
        self.overhead = 0.0

    # ----- setup -----

    def connect(self):
        c = self.c
        c.connect()
        c.reset(ports=[ACCESS, CORE])
        info = c.get_server_system_info()
        ver = c.get_server_version()
        self.result['generator'] = {
            'trex': ver.get('version'), 'cores': info.get('dp_core_count'),
            'core_type': info.get('core_type'), 'hostname': info.get('hostname'),
            'ports': [{'driver': p.get('driver'), 'description': p.get('description'),
                       'speed_gbps': p.get('speed'), 'numa': p.get('numa'), 'pci': p.get('pci_addr')}
                      for p in info.get('ports', [])]}
        c.set_service_mode(ports=[ACCESS, CORE], enabled=True)
        c.set_l3_mode(port=CORE, src_ipv4=CORE_ADDRESS, dst_ipv4=CORE_NEXT_HOP)
        self.core_mac = c.get_port_attr(CORE)['arp']

    def bring_up(self, first_index, count, pps=2000):
        """Bind `count` subscribers from MAC index `first_index`. Returns
        those bound; the caller decides whether a shortfall fails."""
        kind = PPPoE if self.pppoe else IPoE
        subs = [kind(mac_of(i), self.vlans, index=i) for i in range(first_index, first_index + count)]
        t0 = time.time()
        # A few thousand at a time: one context's capture holds the
        # replies of everything it runs, ten thousand frames of them. A
        # PPPoE subscriber is a dozen frames where an IPoE one is two.
        step = 500 if self.pppoe else 2000
        for at in range(0, len(subs), step):
            ServiceCtx(self.c, ACCESS).run(subs[at:at + step], pps=pps)
        bound = [s for s in subs if s.ip]
        took = time.time() - t0
        event = {'t': t0, 'event': 'bring_up', 'asked': count, 'bound': len(bound), 'seconds': round(took, 2),
                 'per_second': round(len(bound) / took, 1) if took else None}
        stopped = {}
        for s in subs:
            if not s.ip and getattr(s, 'failed', None):
                stopped[s.failed] = stopped.get(s.failed, 0) + 1
        if stopped:
            event['stopped_at'] = stopped
        self.result['events'].append(event)
        return bound

    # ----- streams -----

    def _vm(self, writes, ip_at):
        # Offsets by number: a PPPoE frame's IP packet is past a header
        # the builder does not find by name.
        return STLScVmRaw(writes + [
            STLVmFlowVar('port', min_value=1025, max_value=65000, size=2, op='random'),
            STLVmWrFlowVar(fv_name='port', pkt_offset=ip_at + 20),
            STLVmFixIpv4(offset=ip_at)])

    # One stream stands for every subscriber, whatever order the box
    # gave out its addresses in: what is a subscriber's own in a frame
    # is a list with one entry a subscriber, and the lists of a stream
    # step as one, packet by packet. Every core walks them from their
    # start, which keeps them in step on each. A range per stream was
    # the first shape, one stream for each run of subscribers whose MAC
    # and address rose together: a box that answered a thousand
    # subscribers out of order made hundreds of streams of them, and
    # TRex offers less than it is asked and in bursts across that many.
    EACH = dict(op='inc', split_to_cores=False)
    # TRex takes a request of a megabyte: a stream's lists hold this
    # many subscribers, and a larger population is a few streams.
    LIST = 16000

    def _streams(self, make):
        parts = [self.bound[at:at + self.LIST] for at in range(0, len(self.bound), self.LIST)]
        return [make(part, size, weight * float(len(part)) / len(self.bound))
                for part in parts for size, weight in self.mix]

    def _up(self, subs, size, pps, flow_stats=None):
        first = subs[0]
        tags_at = len(Ether())
        ip_at = tags_at + self.encap
        packet = IP(src=first.ip, dst=FAR_FIRST) / UDP(sport=1025, dport=12)
        # The size is the core side's; the access frame carries the
        # tags and, for PPPoE, its header before the packet.
        packet = packet / (max(0, size - 4 - len(Ether()) - len(packet)) * 'x')
        last = 0x8864 if self.pppoe else 0x0800
        base = Ether(src=first.mac, dst=self.gateway_mac, type=0x8100 if self.vlans else last)
        for i, vid in enumerate(self.vlans):
            base = base / Dot1Q(vlan=vid, type=last if i == len(self.vlans) - 1 else 0x8100)
        writes = [
            # The MAC's low octets are the subscriber's index (mac_of).
            STLVmFlowVar('mac', value_list=[x.index for x in subs], size=4, **self.EACH),
            STLVmWrFlowVar(fv_name='mac', pkt_offset=8),
            STLVmFlowVar('sub', value_list=[ip_int(x.ip) for x in subs], size=4, **self.EACH),
            STLVmWrFlowVar(fv_name='sub', pkt_offset=ip_at + 12),
            STLVmFlowVar('far', min_value=FAR_FIRST, max_value=FAR_LAST, size=4, op='random'),
            STLVmWrFlowVar(fv_name='far', pkt_offset=ip_at + 16)]
        if self.pppoe:
            # rfc2516 section 6: version and type 1, CODE 0, the
            # session's id, LENGTH the PPP protocol and the packet,
            # protocol 0x0021. The box draws each session id at random
            # (LPP-10), so it is a third list beside the MAC's and the
            # address's, stepped with them.
            base = base / Raw(struct.pack('!BBHHH', 0x11, 0, first.session, len(packet) + 2, 0x0021))
            writes += [
                STLVmFlowVar('session', value_list=[x.session for x in subs], size=2, **self.EACH),
                STLVmWrFlowVar(fv_name='session', pkt_offset=tags_at + 4 * len(self.vlans) + 2)]
        return STLStream(packet=STLPktBuilder(pkt=base / packet, vm=self._vm(writes, ip_at)),
                         mode=STLTXCont(pps=pps), flow_stats=flow_stats)

    def _down(self, subs, size, pps, flow_stats=None):
        base = Ether(dst=self.core_mac) / IP(src=FAR_FIRST, dst=subs[0].ip) / UDP(sport=1025, dport=12)
        vm = self._vm([
            STLVmFlowVar('sub', value_list=[ip_int(x.ip) for x in subs], size=4, **self.EACH),
            STLVmWrFlowVar(fv_name='sub', pkt_offset='IP.dst'),
            STLVmFlowVar('far', min_value=FAR_FIRST, max_value=FAR_LAST, size=4, op='random'),
            STLVmWrFlowVar(fv_name='far', pkt_offset='IP.src')], len(Ether()))
        pad = max(0, size - 4 - len(base)) * 'x'
        return STLStream(packet=STLPktBuilder(pkt=base / pad, vm=vm), mode=STLTXCont(pps=pps), flow_stats=flow_stats)

    def load_streams(self):
        c = self.c
        c.remove_all_streams(ports=[ACCESS, CORE])
        up, down = self._streams(self._up), self._streams(self._down)
        c.add_streams(up, ports=[ACCESS])
        c.add_streams(down, ports=[CORE])
        # The mean frame on each side, for turning a wire rate into a
        # multiplier of the streams' base rates.
        total = float(sum(w for _, w in self.mix))
        self.mean_core = sum(s * w for s, w in self.mix) / total
        self.mean_access = self.mean_core + self.encap
        self.base_pps = total
        self.result['streams'] = {'per_direction': len(up),
                                  'mean_frame_core': round(self.mean_core, 1),
                                  'mean_frame_access': round(self.mean_access, 1)}
        # One stream a direction carries sequence numbers and send
        # times at a fixed low rate: latency, and loss counted a frame
        # at a time, beside the totals the ports count.
        lat_up = self._up(self.bound[:self.LIST], 256, LATENCY_PPS, STLFlowLatencyStats(pg_id=PG_UP))
        lat_down = self._down(self.bound[:self.LIST], 256, LATENCY_PPS, STLFlowLatencyStats(pg_id=PG_DOWN))
        self.latency_profile = ([lat_up], [lat_down])

    def pps_for(self, gbps):
        # The same packet rate each way, set by the access side, whose
        # frames are the longer: neither link is asked for more than
        # the rate named (rfc2544 section 14).
        return gbps * 1e9 / ((self.mean_access + 20) * 8)

    # ----- one trial -----

    def trial(self, name, gbps, seconds, sample=True):
        c = self.c
        pps = self.pps_for(gbps)
        mult = pps / self.base_pps
        c.clear_stats()
        samples, stop = [], threading.Event()

        def sampler():
            while not stop.is_set():
                try:
                    st = c.get_stats(ports=[ACCESS, CORE])
                    samples.append({'t': time.time(),
                                    'up_tx': st[ACCESS]['opackets'], 'up_rx': st[CORE]['ipackets'],
                                    'down_tx': st[CORE]['opackets'], 'down_rx': st[ACCESS]['ipackets'],
                                    'up_tx_bytes': st[ACCESS]['obytes'], 'up_rx_bytes': st[CORE]['ibytes'],
                                    'down_tx_bytes': st[CORE]['obytes'], 'down_rx_bytes': st[ACCESS]['ibytes'],
                                    'cpu': st['global']['cpu_util'], 'queue_full': st['global']['queue_full']})
                except Exception as e:                        # a missed sample is a gap, not a failed trial
                    samples.append({'t': time.time(), 'error': str(e)[:80]})
                stop.wait(1.0)

        th = threading.Thread(target=sampler)
        t0 = time.time()
        c.start(ports=[ACCESS, CORE], mult=str(mult), duration=seconds, force=True)
        if sample:
            th.start()
        c.wait_on_traffic(ports=[ACCESS, CORE])
        t1 = time.time()
        stop.set()
        if sample:
            th.join()
        time.sleep(2)                                         # rfc2544 section 23 d: residual frames
        st = c.get_stats()
        phase = {'name': name, 'offered_gbps': gbps, 'offered_pps': round(pps), 'seconds': seconds,
                 't_start': t0, 't_end': t1, 'samples': samples,
                 'generator': {'cpu_util': st['global']['cpu_util'], 'queue_full': st['global']['queue_full']}}
        for d, a, b, pg in (('upstream', ACCESS, CORE, PG_UP), ('downstream', CORE, ACCESS, PG_DOWN)):
            tx, rx = st[a]['opackets'], st[b]['ipackets']
            ent = {'tx': tx, 'rx': rx, 'lost': tx - rx, 'loss_ratio': (tx - rx) / float(tx) if tx else None,
                   'tx_bytes': st[a]['obytes'], 'rx_bytes': st[b]['ibytes'],
                   'tx_errors': st[a].get('oerrors'), 'rx_errors': st[b].get('ierrors'),
                   'mpps': round(tx / 1e6 / seconds, 4),
                   # The generator's octets include the FCS; the wire adds
                   # the preamble and the gap, 20 octets a frame.
                   'gbps_l1': round((st[a]['obytes'] + 20.0 * tx) * 8 / 1e9 / seconds, 3)}
            fs = st.get('flow_stats', {}).get(pg)
            lat = st.get('latency', {}).get(pg)
            if fs:
                ftx, frx = fs['tx_pkts']['total'], fs['rx_pkts']['total']
                ent['probe'] = {'tx': ftx, 'rx': frx, 'lost': ftx - frx}
                # In its software mode TRex does not count a probe
                # that arrives behind a tag (the downstream one, on the
                # access port): none is counted though the port
                # received every frame. That is no loss, and it is not
                # reported as one.
                if frx == 0 and ftx > 0 and (tx - rx) < ftx / 2:
                    ent['probe'] = {'tx': ftx, 'rx': None, 'lost': None, 'uncounted': True}
            if lat:
                l, e = lat.get('latency', {}), lat.get('err_cntrs', {})
                ent['latency_usec'] = {'min': l.get('total_min'), 'average': l.get('average'),
                                       'max': l.get('total_max'), 'jitter': l.get('jitter'),
                                       'histogram': l.get('histogram')}
                ent['probe_errors'] = {'dropped': e.get('dropped'), 'out_of_order': e.get('out_of_order'),
                                       'duplicate': e.get('dup')}
            phase[d] = ent
        # The generator kept the rate when, second by second, it sent
        # at the rate asked: the median of its own samples through the
        # trial, which the time TRex takes to start and stop thousands
        # of streams does not touch (a minute across 65,000 subscribers
        # takes it 62 seconds and more, at the rate asked throughout).
        # A trial too short to have samples falls back on its wall
        # time, less that start and stop time as the warm-up measured
        # it. The frame count alone says nothing, and `queue_full` is
        # retries, in the hundreds of millions on trials that kept
        # their rate.
        wall = t1 - t0
        phase['generator']['seconds_taken'] = round(wall, 2)
        good = [x for x in samples if 'up_tx' in x]
        rates = {'up_tx': [], 'down_tx': []}
        for a, b in zip(good[1:-1], good[2:-1]):
            for k in rates:
                if b['t'] > a['t']:
                    rates[k].append((b[k] - a[k]) / (b['t'] - a['t']))
        if all(len(v) >= 3 for v in rates.values()):
            mid = {k: sorted(v)[len(v) // 2] for k, v in rates.items()}
            phase['generator']['median_pps'] = {k: round(v) for k, v in mid.items()}
            phase['generator']['short'] = any(v < 0.985 * pps for v in mid.values())
        else:
            phase['generator']['short'] = wall > seconds * 1.01 + 0.3 + self.overhead
        phase['generator']['short'] = phase['generator']['short'] or \
            any(phase[d]['tx'] < 0.999 * pps * seconds for d in ('upstream', 'downstream'))
        for d in ('upstream', 'downstream'):
            phase[d]['mpps'] = round(phase[d]['tx'] / 1e6 / wall, 4)
            phase[d]['gbps_l1'] = round((phase[d]['tx_bytes'] + 20.0 * phase[d]['tx']) * 8 / 1e9 / wall, 3)
        self.result['phases'].append(phase)
        self.log(name, gbps, seconds, phase)
        time.sleep(5)                                         # rfc2544 section 23 e: the device restabilizes
        return phase

    def log(self, name, gbps, seconds, p):
        print(json.dumps({'phase': name, 'gbps': gbps, 'seconds': seconds,
                          'up_loss': p['upstream']['loss_ratio'], 'down_loss': p['downstream']['loss_ratio'],
                          'up_mpps': p['upstream']['mpps'], 'generator_short': p['generator']['short']}),
              file=sys.stderr, flush=True)

    def start_traffic_mode(self):
        """Out of service mode for traffic, with the latency streams
        beside the load."""
        c = self.c
        c.set_service_mode(ports=[ACCESS, CORE], enabled=False)
        c.add_streams(self.latency_profile[0], ports=[ACCESS])
        c.add_streams(self.latency_profile[1], ports=[CORE])

    def hang_up(self):
        """Every PPPoE session ended from the subscriber's side: with
        no echo from the box (research/load-pppoe.md, option 1) a
        session left standing is there for the next run, whose
        subscribers have the same MACs."""
        c = self.c
        c.remove_all_streams(ports=[ACCESS, CORE])
        c.set_service_mode(ports=[ACCESS, CORE], enabled=True)
        t0 = time.time()
        for at in range(0, len(self.bound), 500):
            ServiceCtx(c, ACCESS).run([Hangup(s) for s in self.bound[at:at + 500]], pps=2000)
        self.result['events'].append({'t': t0, 'event': 'hang_up', 'sessions': len(self.bound),
                                      'seconds': round(time.time() - t0, 2)})

    # ----- profiles -----

    def phases(self):
        for ph in self.spec['phases']:
            self.trial(ph.get('name', '%gG' % ph['gbps']), ph['gbps'], ph['seconds'])

    def search(self):
        """rfc2544 26.1 by binary search, once for each loss goal
        (ADR 0112 point 4): the highest rate whose loss ratio in both
        directions is within the goal, confirmed by one full-length
        trial (rfc2544 section 24)."""
        s = self.spec['search']
        out = []
        for goal in s.get('loss_goals', [0, 0.005]):
            lo, hi, trials = 0.0, float(s['max_gbps']), []

            def ok(p):
                return all(p[d]['loss_ratio'] is not None and p[d]['loss_ratio'] <= goal and p[d]['lost'] >= -1000
                           for d in ('upstream', 'downstream')) and not p['generator']['short']

            rate = hi
            while True:
                p = self.trial('search goal %g at %.2fG' % (goal, rate), rate, s.get('trial_seconds', 10), sample=False)
                trials.append({'gbps': rate, 'passed': ok(p), 'generator_short': p['generator']['short']})
                if ok(p):
                    lo = rate
                else:
                    hi = rate
                if lo == float(s['max_gbps']) or (hi - lo) <= s.get('precision', 0.02) * hi:
                    break
                rate = (lo + hi) / 2.0
            final = None
            while lo > 0:
                p = self.trial('confirm goal %g at %.2fG' % (goal, lo), lo, s.get('final_seconds', 60))
                final = {'gbps': lo, 'passed': ok(p), 'phase': p['name']}
                if final['passed']:
                    break
                # The long trial lost where the short ones did not:
                # step down by the search's own precision and confirm
                # again, so the figure is always one a full trial held.
                lo = lo * (1 - s.get('precision', 0.02))
            # The answer is the box's only if the rate above it failed
            # by losing frames. Where it failed because the generator
            # could not offer it, the box held all it was given
            # (LOAD-13, LOAD-15).
            above = [t for t in trials if not t['passed'] and t['gbps'] > lo]
            bounded = bool(above) and min(above, key=lambda t: t['gbps'])['generator_short']
            out.append({'loss_goal': goal, 'bounded_by_generator': bounded,
                        'throughput_gbps': lo if final and final['passed'] else 0.0,
                        'throughput_pps': round(self.pps_for(lo)) if final and final['passed'] else 0,
                        'reached_max': lo == float(s['max_gbps']), 'trials': trials, 'confirmed_by': final})
        self.result['search'] = out

    def churn(self):
        """Traffic on the held population while others are set up and
        torn down (LOAD-14). The churning subscribers carry no traffic:
        what is measured is what their setup costs the ones that do."""
        ch = self.spec['churn']
        c = self.c
        if self.pppoe:
            # TRex's filtered service mode passes DHCP, not PPPoE.
            raise ValueError('the churn profile is IPoE\'s')
        first = self.bound[-1].index + 1000
        stats = {'cycles': 0, 'asked': 0, 'bound': 0, 'released': 0, 'bind_seconds': []}
        stop = threading.Event()

        # The same connection as the load: a port has one owner, and a
        # second client taking it leaves the first unable to end its
        # trial. The port passes DHCP to the services while it sends
        # (TRex's filtered service mode, mask DHCP), set while idle.
        c.set_service_mode(ports=[ACCESS], enabled=False, filtered=True, mask=4)
        # The client's own check wants full service mode before it will
        # capture or push; the server serves both in filtered mode,
        # which is what the mode is for.
        c._is_service_req = lambda: False

        def churner():
            batch = max(1, min(int(ch['per_second']), ch['subscribers']))
            try:
                while not stop.is_set():
                    t0 = time.time()
                    subs = [IPoE(mac_of(first + i), self.vlans, index=first + i) for i in range(batch)]
                    ServiceCtx(c, ACCESS).run(subs, pps=2000)
                    got = [s for s in subs if s.ip]
                    stats['asked'] += len(subs)
                    stats['bound'] += len(got)
                    stats['bind_seconds'].append(round(time.time() - t0, 3))
                    stop.wait(ch.get('hold_seconds', 2))
                    if got:
                        ServiceCtx(c, ACCESS).run([Release(s) for s in got], pps=2000)
                        stats['released'] += len(got)
                    stats['cycles'] += 1
                    left = 1.0 - (time.time() - t0)
                    if left > 0:
                        stop.wait(left)
            except Exception as e:                            # the trial's own counts still stand
                stats['error'] = str(e)[:200]

        for ph in self.spec['phases']:
            with_churn = ph.get('churn', True)
            th = threading.Thread(target=churner)
            stop.clear()
            if with_churn:
                th.start()
            p = self.trial(ph.get('name', '%gG' % ph['gbps']), ph['gbps'], ph['seconds'])
            stop.set()
            # In the software mode this profile needs, TRex counts the
            # probe that arrives behind a tag in part or not at all
            # (none of 60,000 with no churn, 14,316 with it, while the
            # port received every frame): its count is not offered as
            # one. The box's ports are the count downstream.
            pr = p['downstream'].get('probe')
            if pr:
                p['downstream']['probe'] = {'tx': pr['tx'], 'rx': None, 'lost': None, 'uncounted': True}
                p['downstream'].pop('latency_usec', None)
                p['downstream'].pop('probe_errors', None)
            if with_churn:
                th.join()
                p['churn'] = dict(stats)
                for k in ('cycles', 'asked', 'bound', 'released'):
                    stats[k] = 0
                stats['bind_seconds'] = []
                stats.pop('error', None)

    def run(self):
        self.connect()
        self.bound = self.bring_up(1, self.spec['subscribers'])
        if len(self.bound) != self.spec['subscribers']:
            self.result['failed'] = 'bound %d of %d subscribers' % (len(self.bound), self.spec['subscribers'])
            return self.finish(1)
        self.gateway_mac = self.bound[0].server_mac
        self.result['subscribers'] = {'bound': len(self.bound), 'first': self.bound[0].ip, 'last': self.bound[-1].ip,
                                      'access': self.access, 'gateway_mac': self.gateway_mac}
        if self.pppoe:
            self.result['subscribers']['session_ids'] = len(set(s.session for s in self.bound))
        else:
            self.result['subscribers']['lease_seconds'] = self.bound[0].lease
        self.load_streams()
        self.start_traffic_mode()
        # A short trial at a rate nothing loses at, before anything is
        # measured: the box's neighbour and flow state are in place
        # (rfc2544 section 23 a and b).
        warm = self.trial('warm-up', min(1.0, self.spec.get('warm_gbps', 1.0)), 5, sample=False)
        self.overhead = max(0.0, warm['generator']['seconds_taken'] - 5)
        self.result['generator']['start_stop_seconds'] = round(self.overhead, 2)
        self.result['phases'] = []
        profile = self.spec.get('profile', 'steady')
        if profile == 'search':
            self.search()
        elif profile == 'churn':
            self.churn()
        else:
            self.phases()
        if self.pppoe:
            self.hang_up()
        return self.finish(0)

    def finish(self, rc):
        self.result['finished'] = time.time()
        try:
            self.c.disconnect()
        except Exception:                                     # the result is what matters at this point
            pass
        json.dump(self.result, sys.stdout)
        return rc


if __name__ == '__main__':
    sys.exit(Rig(json.load(open(sys.argv[1]))).run())
