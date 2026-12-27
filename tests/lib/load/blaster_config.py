#!/usr/bin/env python3
# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""BNG Blaster's configuration for one steady load case (ADR 0116,
osvbng #711): `blaster_config.py <access> <gbps> <sessions>`, and
with `<access-if> <core-if>` after them the same case through the
generator's kernel interfaces in place of DPDK.

The subscribers of one access circuit of tests/66-load-mlx5's
configuration on the first port, the core side on the second, both
under DPDK, and the mix of packet sizes on every session in both
directions at a rate that makes `gbps` of layer 1 each way.
"""

import json
import sys

PCI_ACCESS, PCI_CORE = '0000:12:00.0', '0000:12:00.1'

# Packet lengths as BNG Blaster takes them, layer 3, with the mix's
# weights (ADR 0112 point 5). Its shortest stream packet is 76 octets,
# so the mix's 64 octet frame is a 94 octet one here; the largest is
# what the access protocol carries.
SHORT, MIDDLE = 76, 576
WEIGHTS = (7, 4, 1)

# What each case is on the wire: the circuit's tags, the octets its
# encapsulation puts before the IP packet on the access side, and the
# largest IP packet.
CASES = {
    'ipoe': {'tags': [200], 'encap': 0, 'mtu': 1500},
    # Four short of PPPoE's 1492: BNG Blaster leaves its DPDK port at
    # the driver's default MTU, which on a ConnectX port is a frame of
    # 1522 octets, and the full packet behind two tags is 1526.
    'pppoe': {'tags': [100, 7], 'encap': 8, 'mtu': 1488},
    # The same two circuits with IPv6 beside IPv4: an address and a
    # delegated prefix by DHCPv6 for IPoE, an address by SLAAC and a
    # prefix by DHCPv6 inside PPP. The streams are IPv6 alone, half to
    # the address and half into the prefix.
    'ipoe6': {'tags': [200], 'encap': 0, 'mtu': 1500, 'v6': True},
    'pppoe6': {'tags': [100, 7], 'encap': 8, 'mtu': 1488, 'v6': True},
    # PPPoE's whole 1492 octets behind two tags, a frame of 1526: what
    # a port sized for one tag drops (osvbng #712). Run through the
    # generator's kernel interfaces, whose MTU the run raises.
    'pppoe-full': {'tags': [100, 7], 'encap': 8, 'mtu': 1492},
    # The box as LAC: PPPoE subscribers of the circuit behind tags 100
    # and 8, tunnelled to four LNSs which BNG Blaster is. The packet
    # leaves the box inside IP, UDP, L2TP and PPP, 40 octets more, on
    # a 1500 octet core.
    'l2tp-lac': {'tags': [100, 8], 'encap': 8, 'mtu': 1400},
    # The box as LNS: the calls of four LACs, which BNG Blaster is,
    # arrive on the core port and the subscribers' traffic leaves by
    # it, so the access port carries nothing.
    'l2tp-lns': {'tags': [], 'encap': 40, 'mtu': 1400},
}
# Every protocol at once on the box's two ports, a quarter of the
# subscribers and of the rate each (osvbng #882): what the card is told
# for one has to leave the others where they were.
TOGETHER = ('ipoe', 'pppoe', 'l2tp-lac', 'l2tp-lns')
# A tunnelled case has four peers, and `-one` after its name has one: a
# single tunnel then carries every call.
PEERS = 4
# What BNG Blaster takes back from one tunnel, layer 1 gigabits a second:
# to its card the tunnel is one flow, which one of its receive threads
# has whole, so the direction the box sends into a single tunnel is held
# here. The other, which the box receives and the case is about, is not.
ONE_TUNNEL_BACK = 5.0
# The last octet of the first LAC of each case with the box as LNS, in
# the configuration's peer prefix 10.100.9.16/28: the four of the
# four-peer case, the one of the single tunnel, and the one of every
# protocol at once. Each case has addresses of its own because an LNS
# keeps a closed tunnel for a full retransmission cycle (rfc2661 5.7; 47
# s at osvbng's defaults), BNG Blaster opens every run with the same
# tunnel id, and an SCCRQ from the address and id of a tunnel still kept
# is that tunnel's duplicate. The single tunnel's case started 14 s
# after the four-peer case closed its own from 10.100.9.20: the first
# five SCCRQs were dropped, the sixth was taken as BNG Blaster gave the
# tunnel up at 30 s, and 200 of its 1,000 sessions never came up
# (osvbng #993).
LACS = {'l2tp-lns': 20, 'l2tp-lns-one': 24, 'together': 25}
PPP = {'authentication': {'username': 'user1', 'password': 'test', 'timeout': 10, 'retry': 10},
       'lcp': {'conf-request-timeout': 5, 'conf-request-retry': 10, 'keepalive-interval': 30, 'keepalive-retry': 3},
       'ipcp': {'enable': True}, 'ip6cp': {'enable': False}}


def link(pci, tx, rx):
    # Three threads each way a port, each on a CPU of its own among
    # those the generator node keeps from its kernel: what held 6.2
    # million packets a second each way with none lost at the
    # generator. Past about 8 million its receive threads drop.
    return {'interface': pci, 'io-mode': 'dpdk', 'tx-threads': len(tx), 'tx-cpuset': tx,
            'rx-threads': len(rx), 'rx-cpuset': rx}


def together(gbps, sessions, kernel=None):
    """TOGETHER as one BNG Blaster, its sessions shared round robin over
    the access interfaces as it shares them itself."""
    n = len(TOGETHER)
    doc, pps = None, 0
    for group, access in enumerate(TOGETHER, 1):
        one, rate = config(access + '-one' if access.startswith('l2tp') else access, gbps / n, sessions // n, kernel)
        pps += rate
        for n, client in enumerate(one.get('l2tp-client', [])):
            client['client-address'] = '10.100.9.%d' % (LACS['together'] + n)
        one['interfaces']['access'][0]['stream-group-id'] = group
        for stream in one['streams']:
            stream.update({'stream-group-id': group, 'name': '%s-%s' % (access, stream['name'])})
        if doc is None:
            doc = one
            continue
        doc['interfaces']['access'] += one['interfaces']['access']
        doc['streams'] += one['streams']
        for key in one:
            doc.setdefault(key, one[key])
        doc['sessions'].update({k: v for k, v in one['sessions'].items() if k not in doc['sessions']})
    doc['sessions']['count'] = sessions
    return doc, pps


def config(access, gbps, sessions, kernel=None):
    if access == 'together':
        return together(gbps, sessions, kernel)
    peers = PEERS
    lac = LACS.get(access, 0)
    if access.endswith('-one'):
        access, peers = access[:-len('-one')], 1
    case = CASES[access]
    lengths = (SHORT, MIDDLE, case['mtu'])
    total = float(sum(WEIGHTS))
    # The mean frame on the access side, the longer of the two: 14 of
    # Ethernet, 4 a tag, the encapsulation, the packet and 4 of FCS,
    # with 20 of preamble and gap on the wire.
    mean = sum((14 + 4 * len(case['tags']) + case['encap'] + n + 4) * w for n, w in zip(lengths, WEIGHTS)) / total
    pps = gbps * 1e9 / ((mean + 20) * 8)
    v6 = case.get('v6', False)
    kind = 'pppoe' if access == 'pppoe-full' else access.rstrip('6')
    ACCESS, CORE = kernel or (PCI_ACCESS, PCI_CORE)
    network = {'interface': CORE, 'address': '10.100.0.2/24', 'gateway': '10.100.0.1'}
    if v6:
        network.update({'address-ipv6': '2001:db8:ffff::2/64', 'gateway-ipv6': '2001:db8:ffff::1'})
    if access == 'l2tp-lns':
        circuit = {'interface': CORE, 'type': 'pppol2tp', 'l2tp-client-group-id': 1, 'vlan-mode': 'N:1',
                   'outer-vlan': 100, 'authentication-protocol': 'CHAP', 'stream-group-id': 1}
    else:
        circuit = {'interface': ACCESS, 'network-interface': CORE, 'type': 'ipoe' if kind == 'ipoe' else 'pppoe',
                   'vlan-mode': 'N:1', 'outer-vlan': case['tags'][0], 'stream-group-id': 1}
        if len(case['tags']) > 1:
            circuit['inner-vlan'] = case['tags'][1]
    # One stream a size for IPv4; for IPv6 one to the subscriber's
    # address and one into its prefix, each at half the size's rate.
    types = [('ipv6', 0.5), ('ipv6pd', 0.5)] if v6 else [('ipv4', 1.0)]
    # Of the rate, each way. What the box sends into the tunnel is the
    # subscribers' upstream as a LAC and their downstream as an LNS.
    rates = [('both', 1.0)]
    if peers == 1 and gbps > ONE_TUNNEL_BACK:
        back = ONE_TUNNEL_BACK / gbps
        rates = [('upstream', back), ('downstream', 1.0)] if access == 'l2tp-lac' else [('upstream', 1.0), ('downstream', back)]
    doc = {
        'interfaces': {
            'network': [network],
            'access': [circuit]},
        'sessions': {'count': sessions, 'max-outstanding': 200, 'start-rate': 200},
        'streams': [{'name': '%s-%d%s' % (t, n, '' if d == 'both' else '-' + d), 'stream-group-id': 1, 'type': t, 'direction': d,
                     'pps': round(pps * r / sessions * w / total * share, 2), 'length': n, 'network-interface': CORE}
                    for n, w in zip(lengths, WEIGHTS) for t, share in types for d, r in rates],
        'dhcpv6': {'enable': v6},
        # blaster.sh starts the traffic when every session is up.
        'traffic': {'autostart': False}}
    if not kernel:
        doc['interfaces'].update({'io-slots': 32768, 'links': [link(ACCESS, [1, 2, 3], [4, 5, 6]),
                                                             link(CORE, [7, 8, 9], [10, 11, 12])]})
    if kind == 'ipoe':
        doc['dhcp'] = {'enable': True, 'retry': 30}
        doc['ipoe'] = {'ipv6': v6}
    else:
        doc['ppp'] = dict(PPP, ip6cp={'enable': v6})
    if circuit['type'] == 'pppoe':
        circuit['authentication-protocol'] = 'CHAP'
        doc['pppoe'] = {'reconnect': False, 'discovery-timeout': 5, 'discovery-retry': 10, 'host-uniq': True}
    if access.startswith('l2tp'):
        # BNG Blaster 1.3.0 gives a tunnel 30 seconds to close from when
        # it has ended the last session, clears 16 calls a second of what
        # still waits by then, and leaves without its StopCCN when that is
        # not enough. At its own 400 a second a tunnel of a thousand calls
        # was left with 296, and the next run's tunnel, with the same id,
        # was a duplicate to the box until its hellos went unanswered
        # (osvbng #891). At 50 the clears keep up with the ends.
        doc['sessions']['stop-rate'] = 50
    # The tunnels' names and addresses are the configuration's: its
    # tunnel set lns-scale for the LAC, the peers of its tunnel group
    # tg-scale at srg-lns's local address for the LNS.
    if access == 'l2tp-lac':
        doc['l2tp-server'] = [{'name': 'lns-%d' % i, 'address': '10.100.9.%d' % (9 + i), 'receive-window-size': 64}
                              for i in range(1, peers + 1)]
    if access == 'l2tp-lns':
        # LCP starts when the ICCN is acknowledged, as tests/55 has it
        # and for its reason (ADR 0087).
        doc['l2tp-client'] = [{'group-id': 1, 'name': 'lac-%d' % i, 'network-interface': CORE,
                               'client-address': '10.100.9.%d' % (lac + i - 1), 'server-address': '192.0.2.2',
                               'receive-window-size': 64, 'lcp-start': 'iccn-ack'} for i in range(1, peers + 1)]
    # The mean of the two directions, which is what the suite holds the
    # generator to.
    return doc, pps * (1 + min(r for _, r in rates)) / 2


if __name__ == '__main__':
    doc, pps = config(sys.argv[1], float(sys.argv[2]), int(sys.argv[3]), tuple(sys.argv[4:6]) or None)
    json.dump(doc, sys.stdout, indent=1)
    print(round(pps), file=sys.stderr)
