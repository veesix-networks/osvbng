# Copyright 2026 The osvbng Authors
# Licensed under the GNU Affero General Public License v3.0 or later.
# SPDX-License-Identifier: AGPL-3.0-or-later

"""A PPPoE subscriber as a TRex service (research/load-pppoe.md).

TRex has no PPPoE client. This is the host of rfc2516 and the peer of
rfc1661 as far as a load test needs them: discovery, LCP, PAP or CHAP
as the box asks, IPCP for one IPv4 address, and the end of a session.
What it leaves out is what a box under load never sends it (LCP codes
past Echo-Reply, an address it would refuse).
"""

import hashlib
import random
import struct

from scapy.layers.l2 import Dot1Q, Ether
from scapy.packet import Raw

from trex.common.services.trex_service import Service, ServiceFilter

DISCOVERY, SESSION = 0x8863, 0x8864
PADI, PADO, PADR, PADS, PADT = 0x09, 0x07, 0x19, 0x65, 0xa7
SERVICE_NAME, AC_COOKIE, RELAY_SESSION_ID = 0x0101, 0x0104, 0x0110
LCP, PAP, CHAP, IPCP = 0xc021, 0xc023, 0xc223, 0x8021
CONF_REQ, CONF_ACK, CONF_NAK, CONF_REJ, TERM_REQ, TERM_ACK = 1, 2, 3, 4, 5, 6
PROTO_REJ, ECHO_REQ, ECHO_REP = 8, 9, 10
OPT_MRU, OPT_AUTH, OPT_MAGIC = 1, 3, 5
OPT_ADDRESS = 3
CHAP_MD5 = struct.pack('!HB', CHAP, 5)
# rfc2516 section 7: the MRU MUST NOT be negotiated over 1492.
MRU = 1492
RESTART = 3.0                                                 # rfc1661 4.6, the Restart timer's default
BROADCAST = 'ff:ff:ff:ff:ff:ff'


def mac_bytes(mac):
    return bytes.fromhex(mac.replace(':', ''))


def mac_text(b):
    return ':'.join('%02x' % x for x in b)


def options(data):
    """The options of a Configure packet, as (type, value) in order."""
    out = []
    while len(data) >= 2 and 2 <= data[1] <= len(data):
        out.append((data[0], data[2:data[1]]))
        data = data[data[1]:]
    return out


def packed(opts):
    return b''.join(struct.pack('!BB', t, len(v) + 2) + v for t, v in opts)


class Frame(object):
    """A received frame past its tags: None from parse() when it is not
    PPPoE."""

    @staticmethod
    def parse(pkt):
        if len(pkt) < 20:
            return None
        f = Frame()
        f.dst, f.src = pkt[0:6], pkt[6:12]
        at = 12
        (etype,) = struct.unpack_from('!H', pkt, at)
        while etype in (0x8100, 0x88a8) and len(pkt) >= at + 6:
            at += 4
            (etype,) = struct.unpack_from('!H', pkt, at)
        if etype not in (DISCOVERY, SESSION) or len(pkt) < at + 8:
            return None
        f.etype = etype
        vt, f.code, f.session, length = struct.unpack_from('!BBHH', pkt, at + 2)
        # rfc2516 section 4: version and type are both 1, and LENGTH is
        # the payload's, which a padded frame runs past.
        if vt != 0x11:
            return None
        f.payload = pkt[at + 8:at + 8 + length]
        return f

    def tags(self):
        out, data = [], self.payload
        while len(data) >= 4:
            t, n = struct.unpack_from('!HH', data)
            out.append((t, data[4:4 + n]))
            data = data[4 + n:]
        return out


class PPPoEFilter(ServiceFilter):
    """Every frame to a subscriber is unicast to its MAC (rfc2516 5.2,
    5.4 and section 6), so the MAC is what owns it."""

    def __init__(self):
        self.by_mac = {}

    def add(self, service):
        self.by_mac[mac_bytes(service.mac)] = service

    def lookup(self, pkt):
        s = self.by_mac.get(bytes(pkt[0:6]))
        return [s] if s else []

    def get_bpf_filter(self):
        # A tagged frame is matched only past its tags; one clause a
        # depth, as IPoEFilter does.
        e = '(ether proto 0x8863 or ether proto 0x8864)'
        return '%s or (vlan and %s) or (vlan and %s)' % (e, e, e)


class Subscriber(Service):
    """What the services of one subscriber share: its frames."""

    def __init__(self, mac, vlans, verbose_level=Service.ERROR):
        super(Subscriber, self).__init__(verbose_level)
        self.mac = mac
        self.vlans = list(vlans)
        self.server_mac = None
        self.session = 0

    def get_filter_type(self):
        return PPPoEFilter

    def is_prom_required(self):
        return True

    def _frame(self, dst, etype, code, session, payload):
        # A packet object with both addresses set, never its bytes, as
        # trex_ipoe.py has it. Padded to the Ethernet minimum, which
        # LENGTH tells the receiver to ignore.
        body = struct.pack('!BBHH', 0x11, code, session, len(payload)) + payload
        pkt = Ether(src=self.mac, dst=dst, type=etype if not self.vlans else 0x8100)
        for i, vid in enumerate(self.vlans):
            last = i == len(self.vlans) - 1
            pkt = pkt / Dot1Q(vlan=vid, type=etype if last else 0x8100)
        body += b'\0' * max(0, 60 - 14 - 4 * len(self.vlans) - len(body))
        return pkt / Raw(body)

    def _ppp(self, proto, code, ident, data):
        # rfc2516 section 6: ethertype 0x8864, CODE 0, the SESSION_ID of
        # the PADS on every frame (LPP-2); the payload is the PPP
        # protocol and its packet, with no address or control field.
        ppp = struct.pack('!HBBH', proto, code, ident, len(data) + 4) + data
        return self._frame(self.server_mac, SESSION, 0, self.session, ppp)


class PPPoE(Subscriber):
    """One subscriber. After run(), `ip`, `session` and `server_mac` are
    set when IPCP opened, and `ip` is None otherwise with `failed`
    saying where it stopped."""

    def __init__(self, mac, vlans, index=0, user='user1', password='test', verbose_level=Service.ERROR):
        super(PPPoE, self).__init__(mac, vlans, verbose_level)
        self.index = index
        self.user, self.password = user.encode(), password.encode()
        self.ip = None
        self.failed = None
        self.magic = random.getrandbits(32) or 1
        self.ident = random.getrandbits(8)
        # LCP: what we ask for, and where each half stands.
        self.lcp_options = [(OPT_MRU, struct.pack('!H', MRU)), (OPT_MAGIC, struct.pack('!I', self.magic))]
        self.lcp_ident = None
        self.lcp_acked = False                                # the box acknowledged our request
        self.lcp_agreed = False                               # we acknowledged the box's
        self.auth = None                                      # the protocol the box's request named
        self.authenticated = False
        self.pap_ident = None
        self.address = b'\0\0\0\0'
        self.ipcp_ident = None
        self.ipcp_acked = False
        self.ipcp_agreed = False

    def _next(self):
        self.ident = (self.ident + 1) & 0xff
        return self.ident

    # ----- discovery -----

    def _discover(self, pipe, dst, code, tags, want):
        yield pipe.async_tx_pkt(self._frame(dst, DISCOVERY, code, 0,
                                            b''.join(struct.pack('!HH', t, len(v)) + v for t, v in tags)))
        end = pipe.env.now + RESTART
        while pipe.env.now < end:
            pkts = yield pipe.async_wait_for_pkt(end - pipe.env.now)
            for p in pkts or []:
                f = Frame.parse(p['pkt'])
                if f and f.etype == DISCOVERY and f.code == want:
                    return f
        return None

    def run(self, pipe):
        for _ in range(5):
            # rfc2516 5.1: the PADI goes to the broadcast address with
            # SESSION_ID 0 and exactly one Service-Name tag; an empty
            # one asks for any service (LPP-1).
            pado = yield from self._discover(pipe, BROADCAST, PADI, [(SERVICE_NAME, b'')], PADO)
            if not pado:
                continue
            self.server_mac = mac_text(pado.src)
            # rfc2516 5.3: the PADR is unicast to the concentrator
            # chosen, SESSION_ID 0, exactly one Service-Name tag.
            # Appendix A: an AC-Cookie or a Relay-Session-Id received
            # MUST come back unmodified.
            back = [(t, v) for t, v in pado.tags() if t in (AC_COOKIE, RELAY_SESSION_ID)]
            pads = yield from self._discover(pipe, self.server_mac, PADR, [(SERVICE_NAME, b'')] + back, PADS)
            # rfc2516 5.4: a PADS that refuses carries SESSION_ID 0.
            if pads and pads.session:
                self.session = pads.session
                break
        if not self.session:
            self.failed = 'discovery'
            return
        yield from self._negotiate(pipe)

    # ----- the session stage -----

    def _lcp_request(self):
        self.lcp_ident = self._next()
        return self._ppp(LCP, CONF_REQ, self.lcp_ident, packed(self.lcp_options))

    def _pap_request(self):
        # rfc1334 2.2.1: Code 1, the Peer-ID and the Password each
        # behind its length.
        self.pap_ident = self._next()
        return self._ppp(PAP, 1, self.pap_ident,
                         bytes([len(self.user)]) + self.user + bytes([len(self.password)]) + self.password)

    def _ipcp_request(self):
        # rfc1332 3.3: the address wanted, or zero to be given one.
        self.ipcp_ident = self._next()
        return self._ppp(IPCP, CONF_REQ, self.ipcp_ident, packed([(OPT_ADDRESS, self.address)]))

    def _opened(self):
        return self.lcp_acked and self.lcp_agreed

    def _after_lcp(self):
        """What follows LCP reaching Opened, once."""
        if self.auth == PAP:
            return [self._pap_request()]
        if self.auth is None:
            self.authenticated = True
            return [self._ipcp_request()]
        return []                                             # CHAP: the box challenges

    def _outstanding(self):
        """The request the Restart timer sends again (rfc1661 4.6;
        rfc1334 2.2.1: the Authenticate-Request MUST be repeated until
        a reply is received). A retransmission keeps its identifier
        (rfc1661 5.1)."""
        if not self.lcp_acked:
            return [self._ppp(LCP, CONF_REQ, self.lcp_ident, packed(self.lcp_options))]
        if not self._opened():
            return []
        if not self.authenticated:
            return [self._pap_request()] if self.auth == PAP else []
        if not self.ipcp_acked:
            return [self._ppp(IPCP, CONF_REQ, self.ipcp_ident, packed([(OPT_ADDRESS, self.address)]))]
        return []

    def _lcp(self, code, ident, data):
        was = self._opened()
        out = []
        if code == CONF_REQ:
            opts = options(data)
            # rfc1661 5.4: options not recognizable are returned in a
            # Configure-Reject, unmodified and in their order. rfc2516
            # section 7 adds the ones never to accept: the FCS
            # alternatives, ACFC and the ACCM are among everything but
            # the three kept here (LPP-3, LPP-4).
            unknown = [o for o in opts if o[0] not in (OPT_MRU, OPT_AUTH, OPT_MAGIC)]
            auths = [v for t, v in opts if t == OPT_AUTH]
            bad_auth = [v for v in auths if v != struct.pack('!H', PAP) and v != CHAP_MD5]
            if unknown:
                out.append(self._ppp(LCP, CONF_REJ, ident, packed(unknown)))
                self.lcp_agreed = False
            elif bad_auth:
                # rfc1661 5.3: a recognizable option with a value not
                # acceptable is returned in a Configure-Nak with one
                # that is.
                out.append(self._ppp(LCP, CONF_NAK, ident, packed([(OPT_AUTH, CHAP_MD5)])))
                self.lcp_agreed = False
            else:
                # rfc1661 5.2: the acknowledged options are returned
                # unchanged.
                out.append(self._ppp(LCP, CONF_ACK, ident, data))
                self.auth = struct.unpack('!H', auths[0][:2])[0] if auths else None
                self.lcp_agreed = True
        elif code == CONF_ACK:
            # rfc1661 5.2: the identifier MUST match the last request's
            # and the options MUST be its own (LPP-5).
            if ident == self.lcp_ident and data == packed(self.lcp_options):
                self.lcp_acked = True
        elif code == CONF_NAK and ident == self.lcp_ident:
            # rfc1661 5.3: a new request with the values given, the MRU
            # never over rfc2516's 1492.
            given = dict(options(data))
            new = []
            for t, v in self.lcp_options:
                v = given.get(t, v)
                if t == OPT_MRU and len(v) == 2 and struct.unpack('!H', v)[0] > MRU:
                    v = struct.pack('!H', MRU)
                new.append((t, v))
            self.lcp_options = new
            out.append(self._lcp_request())
        elif code == CONF_REJ and ident == self.lcp_ident:
            # rfc1661 5.4: a new request without the rejected options.
            refused = [t for t, _ in options(data)]
            self.lcp_options = [o for o in self.lcp_options if o[0] not in refused]
            if OPT_MAGIC in refused:
                self.magic = 0
            out.append(self._lcp_request())
        elif code == TERM_REQ:
            # rfc1661 5.5: a Terminate-Request MUST be answered with a
            # Terminate-Ack (LPP-7).
            out.append(self._ppp(LCP, TERM_ACK, ident, b''))
            self.failed = self.failed or 'terminated by the box'
        elif code == ECHO_REQ and was:
            # rfc1661 5.8: in Opened an Echo-Reply MUST be sent, with
            # the request's identifier and our own Magic-Number
            # (LPP-6).
            out.append(self._ppp(LCP, ECHO_REP, ident, struct.pack('!I', self.magic) + data[4:]))
        if self._opened() and not was:
            out += self._after_lcp()
        return out

    def _pap(self, code, ident, data):
        if ident != self.pap_ident or self.authenticated:
            return []
        if code == 2:                                         # rfc1334 2.2.2, Authenticate-Ack
            self.authenticated = True
            return [self._ipcp_request()]
        if code == 3:                                         # Authenticate-Nak
            self.failed = 'authentication refused'
        return []

    def _chap(self, code, ident, data):
        if code == 1 and data:
            # rfc1994 4.1: the Response Value is the hash over the
            # Identifier, the secret and the Challenge Value; the
            # Response carries the challenge's Identifier, and one is
            # sent for each Challenge (LPP-8).
            challenge = data[1:1 + data[0]]
            value = hashlib.md5(bytes([ident]) + self.password + challenge).digest()
            return [self._ppp(CHAP, 2, ident, bytes([len(value)]) + value + self.user)]
        if code == 3 and not self.authenticated:              # rfc1994 4.2, Success
            self.authenticated = True
            return [self._ipcp_request()]
        if code == 4:                                         # Failure
            self.failed = 'authentication refused'
        return []

    def _ipcp(self, code, ident, data):
        if not self.authenticated:
            return []
        if code == CONF_REQ:
            opts = options(data)
            unknown = [o for o in opts if o[0] != OPT_ADDRESS]
            if unknown:
                return [self._ppp(IPCP, CONF_REJ, ident, packed(unknown))]
            self.ipcp_agreed = True
            return [self._ppp(IPCP, CONF_ACK, ident, data)]
        if ident != self.ipcp_ident:
            return []
        if code == CONF_ACK and data == packed([(OPT_ADDRESS, self.address)]) and self.address != b'\0\0\0\0':
            self.ipcp_acked = True
        elif code == CONF_NAK:
            # rfc1332 3.3: the peer provides the address by NAKing the
            # option with a valid one, which is then asked for (LPP-9).
            given = dict(options(data)).get(OPT_ADDRESS)
            if given and len(given) == 4:
                self.address = given
                return [self._ipcp_request()]
        elif code == CONF_REJ:
            self.failed = 'the box rejected the IP-Address option'
        return []

    def _receive(self, pkt):
        f = Frame.parse(pkt)
        if not f or mac_text(f.src) != self.server_mac:
            return []
        if f.etype == DISCOVERY:
            # rfc2516 5.5: after a PADT no further PPP traffic is sent.
            if f.code == PADT and f.session == self.session:
                self.failed = self.failed or 'PADT from the box'
            return []
        if f.code != 0 or f.session != self.session or len(f.payload) < 6:
            return []
        proto, code, ident, length = struct.unpack_from('!HBBH', f.payload)
        data = f.payload[6:2 + length]
        if proto == LCP:
            return self._lcp(code, ident, data)
        if not self._opened():
            return []
        if proto == PAP:
            return self._pap(code, ident, data)
        if proto == CHAP:
            return self._chap(code, ident, data)
        if proto == IPCP:
            return self._ipcp(code, ident, data)
        # rfc1661 5.7: a packet of an unknown protocol in LCP Opened
        # MUST be answered with a Protocol-Reject, the identifier
        # changed for each, the rejected packet truncated to the peer's
        # MRU. IPv6CP is the one the box offers (the IPv6 lab's).
        info = f.payload[2:][:MRU - 6]
        return [self._ppp(LCP, PROTO_REJ, self._next(), struct.pack('!H', proto) + info)]

    def _negotiate(self, pipe):
        out = [self._lcp_request()]
        end = pipe.env.now + 40
        resend = pipe.env.now + RESTART
        settle = None
        while pipe.env.now < end and not self.failed:
            for frame in out:
                yield pipe.async_tx_pkt(frame)
            out = []
            if self.ipcp_acked and self.ipcp_agreed:
                # Up. A moment more for what the box sent beside its
                # last answer (its IPv6CP request, to be rejected).
                if settle is None:
                    settle = pipe.env.now + 0.5
                elif pipe.env.now >= settle:
                    break
            wait = (settle if settle is not None else resend) - pipe.env.now
            pkts = yield pipe.async_wait_for_pkt(max(0.01, wait))
            for p in pkts or []:
                out += self._receive(p['pkt'])
            if settle is None and pipe.env.now >= resend:
                out += self._outstanding()
                resend = pipe.env.now + RESTART
        if self.failed:
            return
        if not (self.ipcp_acked and self.ipcp_agreed):
            self.failed = 'lcp' if not self._opened() else 'authentication' if not self.authenticated else 'ipcp'
            return
        self.ip = '.'.join(str(b) for b in self.address)


class Hangup(Subscriber):
    """The end of a subscriber's session from its own side (LPP-7)."""

    def __init__(self, up, verbose_level=Service.ERROR):
        super(Hangup, self).__init__(up.mac, up.vlans, verbose_level)
        self.up = up
        self.server_mac, self.session = up.server_mac, up.session

    def run(self, pipe):
        # rfc1661 5.5: Terminate-Requests until a Terminate-Ack, or the
        # Restart counter runs out. rfc2516 5.5: PPP itself SHOULD end
        # the session, and the PADT, unicast with the SESSION_ID, comes
        # after it: nothing of PPP may follow a PADT.
        ident = random.getrandbits(8)
        for _ in range(2):
            yield pipe.async_tx_pkt(self._ppp(LCP, TERM_REQ, ident, b''))
            end, acked = pipe.env.now + RESTART, False
            while pipe.env.now < end and not acked:
                pkts = yield pipe.async_wait_for_pkt(end - pipe.env.now)
                for p in pkts or []:
                    f = Frame.parse(p['pkt'])
                    if f and f.etype == SESSION and f.session == self.session and len(f.payload) >= 4:
                        proto, code, got = struct.unpack_from('!HBB', f.payload)
                        acked = acked or (proto == LCP and code == TERM_ACK and got == ident)
            if acked:
                break
        yield pipe.async_tx_pkt(self._frame(self.server_mac, DISCOVERY, PADT, self.session, b''))
        self.up.ip = None
