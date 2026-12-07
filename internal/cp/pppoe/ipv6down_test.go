// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pppoe

import (
	"net"
	"testing"

	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
)

// The two ways IPv6CP goes down on a dual-stack link (rfc1661 4.4 tld,
// 3.7's note): closed on its own by the peer, the SLAAC arm goes and the
// session narrows to IPv4 (ADR 0040 point 2's Reinstall, v0 defect 32);
// taken down with the link (the peer's LCP Terminate-Request), nothing
// narrows: the session keeps its addressing to the ending, so the
// accounting Stop carries the SLAAC prefix beside the address (rfc6911
// 2.1; found by tests/06's Stop record on the rig), and the ending
// releases every arm.
func TestIpv6cpAloneNarrowsAndTheLinksEndingDoesNot(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-v6", 1)
	ipcpReq, ipv6cpReq := openDual(t, c)
	c.ppp(protoIPV6CP, packet{code: codeConfAck, id: ipv6cpReq.pkt.id, data: ipv6cpReq.pkt.data})
	c.ppp(protoIPV6CP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: ipv6cpInterfaceID, data: peerID(1)}})})
	if _, final := c.ipcp(ipcpReq); len(final) != 1 || final[0].pkt.code != codeConfAck || len(l.store.entities) != 2 {
		t.Fatalf("dual open: %s, %d entities", describe(final), len(l.store.entities))
	}

	// The peer closes IPv6CP alone: Terminate-Ack, the narrow commit
	// without the prefix, the arm released, IPv4 still forwarding.
	rs := c.ppp(protoIPV6CP, packet{code: codeTermReq, id: 0x21})
	if len(rs) != 1 || rs[0].ppp != protoIPV6CP || rs[0].pkt.code != codeTermAck || rs[0].pkt.id != 0x21 {
		t.Fatalf("ipv6cp terminate-ack: %s", describe(rs))
	}
	s := l.session(c.key)
	if s == nil || s.v6Installed || !s.v4Installed || len(l.store.entities) != 3 || len(l.store.deletions) != 0 {
		t.Fatalf("after ipv6cp closed: session %+v, %d entities, %d deletions", s, len(l.store.entities), len(l.store.deletions))
	}
	if e := l.store.last(t); e.GetAddressing().GetSlaacPrefix() != "" || e.GetAddressing().GetIpv4Address() != "10.1.1.10" || e.GetIpv6Ra() != nil {
		t.Fatalf("narrowed entity %+v ra %v", e.GetAddressing(), e.GetIpv6Ra())
	}
	if bind, held := l.alloc.Lookup(c.key); !held || bind.SLAAC != nil {
		t.Fatalf("slaac arm after ipv6cp closed: held %v %+v", held, bind.SLAAC)
	}

	// A second dual-stack link, taken down whole by the peer's LCP
	// Terminate-Request: no narrow commit before the ending, the entity
	// withdrawn once, every arm released by the routine.
	d := newClient(t, l, "ac-v6", 2)
	ipcpReq, ipv6cpReq = openDual(t, d)
	d.ppp(protoIPV6CP, packet{code: codeConfAck, id: ipv6cpReq.pkt.id, data: ipv6cpReq.pkt.data})
	d.ppp(protoIPV6CP, packet{code: codeConfReq, id: d.ident(), data: encodeOptions([]option{{typ: ipv6cpInterfaceID, data: peerID(2)}})})
	if _, final := d.ipcp(ipcpReq); len(final) != 1 || final[0].pkt.code != codeConfAck || len(l.store.entities) != 5 {
		t.Fatalf("second dual open: %s, %d entities", describe(final), len(l.store.entities))
	}
	rs = d.ppp(protoLCP, packet{code: codeTermReq, id: 0x42})
	if len(rs) != 1 || rs[0].ppp != protoLCP || rs[0].pkt.code != codeTermAck {
		t.Fatalf("lcp terminate-ack: %s", describe(rs))
	}
	if l.session(d.key) != nil || len(l.store.entities) != 5 || len(l.store.deletions) != 1 {
		t.Fatalf("after the link ended: %d entities (a narrow commit before the ending), %d deletions", len(l.store.entities), len(l.store.deletions))
	}
	if a := l.store.entities[4].GetPppoeSession().GetAddressing(); a.GetSlaacPrefix() == "" || a.GetIpv4Address() == "" {
		t.Fatalf("the last entity before the ending lost a family: %+v", a)
	}
	if _, held := l.alloc.Lookup(d.key); held {
		t.Fatal("arms held after the ending")
	}
}

// admission() answers from the session's own Admission and, when that
// is gone (a rebuild that found the record after the session), from
// the core's record of the installed session, inside the frame that
// needs it: an in-band Solicit on such a session is still served.
func TestAdmissionFallsBackToTheCoresRecord(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-v6", 1)
	ipcpReq, ipv6cpReq := openDual(t, c)
	c.ppp(protoIPV6CP, packet{code: codeConfAck, id: ipv6cpReq.pkt.id, data: ipv6cpReq.pkt.data})
	c.ppp(protoIPV6CP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: ipv6cpInterfaceID, data: peerID(1)}})})
	if _, final := c.ipcp(ipcpReq); len(final) != 1 || final[0].pkt.code != codeConfAck {
		t.Fatalf("ipcp: %s", describe(final))
	}
	s := l.session(c.key)
	own := s.adm
	s.adm = nil
	duid := []byte{0, 3, 0, 1, 2, 0, 0, 0, 0, 1}
	solicit := dhcpv6.Datagram(net.ParseIP("fe80::200:ff:fe00:1"), dhcpv6.AllRelayAgentsAndServers, dhcpv6.ClientPort, dhcpv6.ServerPort,
		append(append(append([]byte{dhcpv6.TypeSolicit, 1, 2, 3}, dhcpv6.Option(dhcpv6.OptClientID, duid)...), dhcpv6.Option(dhcpv6.OptRapidCommit, nil)...), dhcpv6.IAOption(dhcpv6.OptIAPD, 7, 0, 0)...))
	rs := c.pppRaw(protoIP6, solicit)
	if len(rs) != 1 || rs[0].ppp != protoIP6 || s.adm == nil || s.adm.AccountingSessionID != own.AccountingSessionID {
		t.Fatalf("solicit on a session without its admission: %s, adm %+v", describe(rs), s.adm)
	}
	if l.fe.counted()["dhcpv6 dropped: session has no admission"] != 0 {
		t.Fatal("the core's record was not used")
	}
}
