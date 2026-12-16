# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""An IPoE subscriber as a TRex service: a DHCPv4 client behind VLAN tags.

TRex's own DHCP service sends untagged frames; a subscriber of an
access circuit is behind one or two tags (ADR 0112, design/load.md).
This is the client of rfc2131 as far as a load test needs it: one
allocation from INIT to BOUND, and the record of what was bound.
"""

import random

from scapy.layers.dhcp import BOOTP, DHCP
from scapy.layers.inet import IP, UDP
from scapy.layers.l2 import Dot1Q, Ether

from trex.common.services.trex_service import Service, ServiceFilter


def tagged(ether, vlans):
    for vid in vlans:
        ether = ether / Dot1Q(vlan=vid)
    return ether


class IPoEFilter(ServiceFilter):
    """Replies are owned by transaction id (rfc2131 4.4.1: a reply whose
    xid does not match the client's is discarded)."""

    def __init__(self):
        self.by_xid = {}

    def add(self, service):
        self.by_xid[service.xid] = service

    def lookup(self, pkt):
        frame = Ether(pkt)
        if BOOTP not in frame:
            return []
        s = self.by_xid.get(frame[BOOTP].xid)
        return [s] if s else []

    def get_bpf_filter(self):
        # A tagged frame is matched only past its tags; one clause a
        # depth, as TRex's own ARP and ICMP filters do.
        return 'udp port 68 or (vlan and udp port 68) or (vlan and udp port 68)'


class IPoE(Service):
    """One subscriber. After run(), `ip`, `server_mac` and `gateway` are
    set when the lease was acknowledged, and `ip` is None otherwise."""

    def __init__(self, mac, vlans, index=0, verbose_level=Service.ERROR):
        super(IPoE, self).__init__(verbose_level)
        self.mac = mac
        self.vlans = list(vlans)
        self.index = index
        self.xid = random.getrandbits(32)
        self.ip = None
        self.server_mac = None
        self.server_id = None
        self.gateway = None
        self.lease = None

    def get_filter_type(self):
        return IPoEFilter

    def is_prom_required(self):
        # Replies are unicast to the subscriber's MAC, which is not the
        # port's.
        return True

    def _request(self, options):
        # rfc2131 Table 5: op BOOTREQUEST, ciaddr 0 before a lease,
        # chaddr the client's hardware address, the BROADCAST flag
        # clear since the client receives unicast; 4.4.1: broadcast to
        # 255.255.255.255 and the server port.
        chaddr = bytes.fromhex(self.mac.replace(':', ''))
        # A packet object with both addresses set, never its bytes:
        # TRex sends raw bytes from the port's own MAC to the port's
        # configured destination (push_packets).
        return (tagged(Ether(src=self.mac, dst='ff:ff:ff:ff:ff:ff'), self.vlans) /
                IP(src='0.0.0.0', dst='255.255.255.255') /
                UDP(sport=68, dport=67) /
                BOOTP(op=1, chaddr=chaddr, xid=self.xid, flags=0) /
                DHCP(options=options + ['end']))

    @staticmethod
    def _options(frame):
        return {o[0]: o[1] for o in frame[DHCP].options if isinstance(o, tuple)}

    def run(self, pipe):
        for _ in range(5):
            yield pipe.async_tx_pkt(self._request([('message-type', 'discover')]))
            pkts = yield pipe.async_wait_for_pkt(3)
            offers = [Ether(p['pkt']) for p in pkts]
            offers = [f for f in offers if DHCP in f and self._options(f).get('message-type') == 2]
            if not offers:
                continue
            offer = offers[0]
            opts = self._options(offer)
            # rfc2131 Table 5: a DHCPREQUEST after SELECTING MUST carry
            # the server identifier and the requested address, with
            # ciaddr still 0 (4.3.2).
            yield pipe.async_tx_pkt(self._request([('message-type', 'request'),
                                                   ('server_id', opts['server_id']),
                                                   ('requested_addr', offer[BOOTP].yiaddr)]))
            pkts = yield pipe.async_wait_for_pkt(3)
            acks = [Ether(p['pkt']) for p in pkts]
            acks = [f for f in acks if DHCP in f and self._options(f).get('message-type') == 5]
            if not acks:
                continue
            ack = acks[0]
            self.ip = ack[BOOTP].yiaddr
            self.server_mac = ack[Ether].src
            self.server_id = opts['server_id']
            self.gateway = self._options(ack).get('router')
            self.lease = self._options(ack).get('lease_time')
            return


class Release(Service):
    """The end of a bound subscriber's lease: one DHCPRELEASE."""

    def __init__(self, bound, verbose_level=Service.ERROR):
        super(Release, self).__init__(verbose_level)
        self.bound = bound
        self.xid = random.getrandbits(32)

    def get_filter_type(self):
        return IPoEFilter

    def run(self, pipe):
        b = self.bound
        # rfc2131 4.4.6 and Table 5: unicast to the server, ciaddr the
        # address released, the server identifier present, no
        # requested address and no reply to wait for.
        chaddr = bytes.fromhex(b.mac.replace(':', ''))
        yield pipe.async_tx_pkt(tagged(Ether(src=b.mac, dst=b.server_mac), b.vlans) /
                                IP(src=b.ip, dst=b.server_id) /
                                UDP(sport=68, dport=67) /
                                BOOTP(op=1, chaddr=chaddr, xid=self.xid, ciaddr=b.ip, flags=0) /
                                DHCP(options=[('message-type', 'release'), ('server_id', b.server_id), 'end']))
        b.ip = None
