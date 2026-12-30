// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pppoe

import (
	"net"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The group's virtual MAC 02:00:5e:00:01:01 as an interface identifier
// (rfc5072 4.1 case 1: ff:fe inserted, the u bit inverted).
var groupIID = []byte{0x00, 0x00, 0x5e, 0xff, 0xfe, 0x00, 0x01, 0x01}

// openDual runs discovery and LCP on an IPv6 circuit under NONE: the
// AC's IPCP and IPv6CP Configure-Requests follow the LCP Configure-Ack.
func openDual(t *testing.T, c *client) (ipcpReq, ipv6cpReq *reply) {
	t.Helper()
	rs := c.open()
	if len(rs) != 3 || rs[0].pkt.code != codeConfAck || rs[1].ppp != protoIPCP || rs[2].ppp != protoIPV6CP || rs[2].pkt.code != codeConfReq {
		t.Fatalf("lcp open answered with %s", describe(rs))
	}
	return rs[1], rs[2]
}

func peerID(last byte) []byte { return []byte{0x02, 0x00, 0x00, 0xff, 0xfe, 0, 0, last} }

// serverDatagram reads a reply the frontend framed in the session: the
// IPv6 header's addresses and the message past UDP (547 to 546).
func serverDatagram(t *testing.T, raw []byte) *dhcpv6.Message {
	t.Helper()
	if len(raw) < 48 || raw[0]>>4 != 6 || raw[6] != 17 {
		t.Fatalf("not an ipv6 udp datagram: %x", raw)
	}
	m, err := dhcpv6.ParseMessage(raw[48:])
	if err != nil {
		t.Fatal(err)
	}
	m.SrcIP, m.DstIP = net.IP(raw[8:24]), net.IP(raw[24:40])
	return m
}

// rfc5072 4.1 (PP-92 to PP-96): our Configure-Request carries exactly
// one Interface-Identifier, the group's virtual MAC EUI-64; the peer's
// zero or colliding identifier is Nak'd with a reproducible suggestion
// (the peer's MAC EUI-64 with the u bit zero), an unknown option is
// Rejected, a request without the option is Nak'd once with it
// appended and refused on the next omission, a distinct non-zero
// identifier is Acked; a Nak of ours is repeated, a Reject of ours
// refuses the family. The accepted identifier's link-local is the
// entity's next hop (PP-97).
func TestIpv6cpInterfaceIdentifierRules(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-v6", 1)
	_, ours := openDual(t, c)
	if id, ok := ours.option(ipv6cpInterfaceID); !ok || string(id) != string(groupIID) || len(ours.opts) != 1 {
		t.Fatalf("our identifier %+v", ours.opts)
	}
	suggestion := []byte{0x00, 0x00, 0x00, 0xff, 0xfe, 0x00, 0x00, 0x01}
	for _, data := range [][]byte{make([]byte, 8), groupIID, {1, 2, 3}} {
		rs := c.ppp(protoIPV6CP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: ipv6cpInterfaceID, data: data}})})
		if id, _ := rs[0].option(ipv6cpInterfaceID); len(rs) != 1 || rs[0].pkt.code != codeConfNak || string(id) != string(suggestion) {
			t.Fatalf("identifier %x: %s %x", data, describe(rs), id)
		}
	}
	rs := c.ppp(protoIPV6CP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: 7, data: []byte{1}}, {typ: ipv6cpInterfaceID, data: peerID(1)}})})
	if len(rs) != 1 || rs[0].pkt.code != codeConfRej || len(rs[0].opts) != 1 || rs[0].opts[0].typ != 7 {
		t.Fatalf("unknown option %s", describe(rs))
	}
	if len(l.store.entities) != 0 {
		t.Fatal("installed before an identifier was agreed")
	}
	rs = c.ppp(protoIPV6CP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: ipv6cpInterfaceID, data: peerID(1)}})})
	if len(rs) != 1 || rs[0].pkt.code != codeConfAck {
		t.Fatalf("ack %s", describe(rs))
	}
	e := l.store.last(t)
	if e.GetAddressing().GetIpv6NextHop() != "fe80::200:ff:fe00:1" || e.GetAddressing().GetSlaacPrefix() != "2001:db8:3::/64" || e.GetAddressing().GetIpv4Address() != "" {
		t.Fatalf("entity addressing %+v", e.GetAddressing())
	}
	ra := e.GetIpv6Ra()
	if ra == nil || ra.GetManaged() || !ra.GetOther() || ra.GetMaxIntervalSeconds() != 6 || ra.GetRouterLifetimeSeconds() != 18 || len(ra.GetPrefixes()) != 1 ||
		ra.GetPrefixes()[0].GetPrefix() != "2001:db8:3::/64" || !ra.GetPrefixes()[0].GetAutonomous() || ra.GetPrefixes()[0].GetOnLink() ||
		ra.GetPrefixes()[0].GetValidLifetimeSeconds() != 7200 || ra.GetPrefixes()[0].GetPreferredLifetimeSeconds() != 3600 || len(ra.GetDnsServers()) != 1 {
		t.Fatalf("link ra %+v", ra)
	}
	// Our side: a Nak repeats the group's identifier; a Reject refuses
	// the family with a Terminate-Request of IPv6CP.
	rs = c.ppp(protoIPV6CP, packet{code: codeConfNak, id: ours.pkt.id, data: encodeOptions([]option{{typ: ipv6cpInterfaceID, data: peerID(9)}})})
	if id, _ := rs[0].option(ipv6cpInterfaceID); len(rs) != 1 || rs[0].pkt.code != codeConfReq || string(id) != string(groupIID) {
		t.Fatalf("after the nak %s", describe(rs))
	}
	rs = c.ppp(protoIPV6CP, packet{code: codeConfRej, id: rs[0].pkt.id, data: rs[0].pkt.data})
	if len(rs) != 1 || rs[0].ppp != protoIPV6CP || rs[0].pkt.code != codeTermReq || l.fe.counted()["refused ipv6: identifier rejected by the peer"] != 1 {
		t.Fatalf("after the reject %s %v", describe(rs), l.fe.counted())
	}
	// A peer that omits the option: appended once, refused the second
	// time (4.1: the peer's implementation does not support it).
	d := newClient(t, l, "ac-v6", 2)
	openDual(t, d)
	rs = d.ppp(protoIPV6CP, packet{code: codeConfReq, id: d.ident()})
	if id, _ := rs[0].option(ipv6cpInterfaceID); len(rs) != 1 || rs[0].pkt.code != codeConfNak || string(id) != string([]byte{0, 0, 0, 0xff, 0xfe, 0, 0, 2}) {
		t.Fatalf("appended %s", describe(rs))
	}
	rs = d.ppp(protoIPV6CP, packet{code: codeConfReq, id: d.ident()})
	if len(rs) != 1 || rs[0].pkt.code != codeTermReq || l.fe.counted()["refused ipv6: peer has no interface identifier"] != 1 {
		t.Fatalf("second omission %s", describe(rs))
	}
}

// rfc5072 sec 3 (PP-91): IPv6CP is LCP's mechanism with codes 1 to 7;
// an Echo-Request under 0x8057 draws a Code-Reject, and before the
// Network-Layer phase the packet is discarded.
func TestIpv6cpIsLcpWithCodesOneToSeven(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-v6", 1)
	openDual(t, c)
	rs := c.ppp(protoIPV6CP, packet{code: codeEchoReq, id: 7, data: be32(1)})
	if len(rs) != 1 || rs[0].ppp != protoIPV6CP || rs[0].pkt.code != codeCodeRej || rs[0].pkt.data[0] != codeEchoReq {
		t.Fatalf("code 9 under ipv6cp %s", describe(rs))
	}
	d := newClient(t, l, "ac-chap", 2)
	d.open()
	d.ppp(protoIPV6CP, packet{code: codeConfReq, id: d.ident()})
	l.inj.none(t)
	if l.fe.counted()["dropped: ipv6cp before the network phase"] != 1 {
		t.Fatalf("counters %v", l.fe.counted())
	}
}

// ADR 0040 point 11 as amended 2026-11-10: the IPv6 half asks the
// associated members only, so a member away does not Protocol-Reject
// the peer's IPv6CP; the session comes up dual stack and the member
// gets both halves from its full sync at its return.
func TestIpv6cpOpensWithAMemberNotAssociated(t *testing.T) {
	l := rig(t)
	l.store.away = map[string]bool{"up2": true}
	c := newClient(t, l, "ac-v6", 1)
	openDual(t, c)
	rs := c.ppp(protoIPV6CP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: ipv6cpInterfaceID, data: peerID(1)}})})
	if len(rs) != 1 || rs[0].pkt.code != codeConfAck {
		t.Fatalf("ipv6cp with a member away: %s", describe(rs))
	}
	if l.store.last(t).GetAddressing().GetSlaacPrefix() != "2001:db8:3::/64" {
		t.Fatal("the ipv6 half was not installed")
	}
	if cs := l.fe.counted(); cs["admitted: member absent"] != 1 || cs["refused ipv6: ipv6 or nd offload not advertised by a member"] != 0 {
		t.Fatalf("counters %v", cs)
	}
}

// ADR 0041 amendment point 4 and the capability gate (PP-92, PP-97):
// a profile serving IPv6 on an ungrouped port, or on a group with a
// member that lacks ipv6 or nd_offload, Protocol-Rejects the peer's
// IPv6CP with the reason counted and the session comes up IPv4-only;
// a profile without ipv6 does the same.
func TestIpv6cpUsesTheGroupsEui64AndRefusesAnUngroupedPort(t *testing.T) {
	l := rig(t)
	for _, c := range []struct {
		ac, reason string
		noIPv6     bool
	}{
		{"ac-v6ug", "refused ipv6: port is in no resilience group", false},
		{"ac-v6", "refused ipv6: ipv6 or nd offload not advertised by a member", true},
		{"ac-none", "refused ipv6: profile serves no ipv6", false},
	} {
		l.store.noIPv6 = map[string]bool{}
		if c.noIPv6 {
			l.store.noIPv6["up2"] = true
		}
		cl := newClient(t, l, c.ac, 1)
		rs := cl.open()
		if len(rs) != 2 || rs[1].ppp != protoIPCP {
			t.Fatalf("%s: lcp open answered with %s", c.ac, describe(rs))
		}
		rs = cl.ppp(protoIPV6CP, packet{code: codeConfReq, id: cl.ident(), data: encodeOptions([]option{{typ: ipv6cpInterfaceID, data: peerID(1)}})})
		if len(rs) != 1 || rs[0].ppp != protoLCP || rs[0].pkt.code != codeProtoRej || u16(rs[0].pkt.data) != protoIPV6CP {
			t.Fatalf("%s: %s", c.ac, describe(rs))
		}
		if l.fe.counted()[c.reason] == 0 {
			t.Fatalf("%s: counters %v", c.ac, l.fe.counted())
		}
		cl.padt()
	}
}

// rfc5072 sec 2, rfc8200 sec 5 (PP-90): a peer whose MRU is below the
// IPv6 minimum link MTU gets no IPv6CP from us and a Protocol-Reject
// of its own.
func TestPeerMruBelow1280RefusesTheIpv6Half(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-v6", 1)
	rs := c.padi()
	c.cookie, _ = rs[0].fr.Tag(tagACCookie)
	c.id = c.padr()[0].fr.SessionID
	rs = c.ppp(protoLCP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: optMRU, data: be16(1200)}, {typ: optMagic, data: be32(c.magic)}})})
	if len(rs) != 2 || rs[0].pkt.code != codeConfReq || rs[1].pkt.code != codeConfAck {
		t.Fatalf("%s", describe(rs))
	}
	rs = append(rs[1:], c.ppp(protoLCP, packet{code: codeConfAck, id: rs[0].pkt.id, data: rs[0].pkt.data})...)
	if len(rs) != 2 || rs[0].pkt.code != codeConfAck || rs[1].ppp != protoIPCP || l.fe.counted()["refused ipv6: peer mru below 1280"] != 1 {
		t.Fatalf("%s %v", describe(rs), l.fe.counted())
	}
}

// PP-106: the entity is committed at whichever NCP's Configure-Ack
// comes first (IPv6CP here, with no IPv4) and re-asserted when the
// second opens and at the in-band Reply that binds an IA_PD (PP-105);
// a Release narrows the session to the PPP link and its SLAAC arm; a
// peer that Protocol-Rejects IPCP keeps its IPv6; an IPv6 datagram
// before IPv6CP is Opened is discarded (PP-89).
func TestInstallAtTheFirstNcpAndReassertAtTheSecondAndTheReply(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-v6", 1)
	ipcpReq, ipv6cpReq := openDual(t, c)
	c.pppRaw(protoIP6, []byte{0x60, 0, 0, 0})
	if l.fe.counted()["dropped: ipv6 before ipv6cp opened"] != 1 {
		t.Fatalf("counters %v", l.fe.counted())
	}
	c.ppp(protoIPV6CP, packet{code: codeConfAck, id: ipv6cpReq.pkt.id, data: ipv6cpReq.pkt.data})
	rs := c.ppp(protoIPV6CP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: ipv6cpInterfaceID, data: peerID(1)}})})
	if len(rs) != 1 || rs[0].pkt.code != codeConfAck || len(l.store.entities) != 1 {
		t.Fatalf("ipv6cp ack %s entities %d", describe(rs), len(l.store.entities))
	}
	s := l.session(c.key)
	if !s.installed || !s.v6Installed || s.v4Installed || !s.link.IPv6Opened() {
		t.Fatalf("session %+v", s)
	}
	if _, final := c.ipcp(ipcpReq); len(final) != 1 || final[0].pkt.code != codeConfAck || len(l.store.entities) != 2 {
		t.Fatalf("ipcp %s entities %d", describe(final), len(l.store.entities))
	}
	e := l.store.last(t)
	if e.GetAddressing().GetIpv4Address() != "10.1.1.10" || e.GetAddressing().GetSlaacPrefix() != "2001:db8:3::/64" || e.GetIpv6Ra() == nil {
		t.Fatalf("dual entity %+v", e.GetAddressing())
	}
	sc, _ := l.context(t, c.key)
	if !sc.GetPppoe().GetIpv6CpOpened() || !sc.GetPppoe().GetIpcpOpened() || sc.GetSlaacPrefix() != "2001:db8:3::/64" || sc.GetPppoe().GetPeerInterfaceId() != "020000fffe000001" || sc.GetPppoe().GetLocalInterfaceId() != "00005efffe000101" {
		t.Fatalf("record %+v", sc.GetPppoe())
	}

	// The in-band Solicit with Rapid Commit and an IA_PD: the Reply
	// leaves as a session frame from our link-local to the peer's, the
	// entity carries the delegated prefix.
	duid := []byte{0, 3, 0, 1, 2, 0, 0, 0, 0, 1}
	solicit := dhcpv6.Datagram(net.ParseIP("fe80::200:ff:fe00:1"), dhcpv6.AllRelayAgentsAndServers, dhcpv6.ClientPort, dhcpv6.ServerPort,
		append(append(append([]byte{dhcpv6.TypeSolicit, 1, 2, 3}, dhcpv6.Option(dhcpv6.OptClientID, duid)...), dhcpv6.Option(dhcpv6.OptRapidCommit, nil)...), dhcpv6.IAOption(dhcpv6.OptIAPD, 7, 0, 0)...))
	rs = c.pppRaw(protoIP6, solicit)
	if len(rs) != 1 || rs[0].ppp != protoIP6 {
		t.Fatalf("solicit answered with %s", describe(rs))
	}
	m := serverDatagram(t, rs[0].raw)
	if m.Type != dhcpv6.TypeReply || !m.SrcIP.Equal(net.ParseIP("fe80::5eff:fe00:101")) || !m.DstIP.Equal(net.ParseIP("fe80::200:ff:fe00:1")) || len(m.IAPD) != 1 || len(m.IAPD[0].Prefixes) != 1 {
		t.Fatalf("reply %+v", m)
	}
	e = l.store.last(t)
	if e.GetAddressing().GetDelegatedPrefix() != "2001:db8:100::/56" || e.GetAddressing().GetSlaacPrefix() != "2001:db8:3::/64" {
		t.Fatalf("entity after the reply %+v", e.GetAddressing())
	}
	sc, _ = l.context(t, c.key)
	if sc.GetDhcpv6().GetIaidPd() != 7 || sc.GetDelegatedPrefix() != "2001:db8:100::/56" {
		t.Fatalf("record after the reply %+v", sc)
	}
	// A Release of the IA_PD narrows: the link and its SLAAC arm stay.
	release := dhcpv6.Datagram(net.ParseIP("fe80::200:ff:fe00:1"), dhcpv6.AllRelayAgentsAndServers, dhcpv6.ClientPort, dhcpv6.ServerPort,
		append(append(append([]byte{dhcpv6.TypeRelease, 1, 2, 4}, dhcpv6.Option(dhcpv6.OptClientID, duid)...), dhcpv6.Option(dhcpv6.OptServerID, m.ServerID)...),
			dhcpv6.IAOption(dhcpv6.OptIAPD, 7, 0, 0, dhcpv6.IAPrefixOption(m.IAPD[0].Prefixes[0].Prefix, 0, 0))...))
	rs = c.pppRaw(protoIP6, release)
	e = l.store.last(t)
	if len(rs) != 1 || e.GetAddressing().GetDelegatedPrefix() != "" || e.GetAddressing().GetSlaacPrefix() != "2001:db8:3::/64" || len(l.store.deletions) != 0 {
		t.Fatalf("after the release %s %+v", describe(rs), e.GetAddressing())
	}
	// A datagram from another source is not the peer's.
	c.pppRaw(protoIP6, dhcpv6.Datagram(net.ParseIP("fe80::9"), dhcpv6.AllRelayAgentsAndServers, dhcpv6.ClientPort, dhcpv6.ServerPort, []byte{1, 1, 2, 5}))
	l.inj.none(t)
	if l.fe.counted()["dhcpv6 dropped: source is not the peer's link-local"] != 1 {
		t.Fatalf("counters %v", l.fe.counted())
	}
	// The peer rejects IPCP: IPv6 carries the session on.
	// LCP still Opened is the Echo-Reply (rfc1661 5.8: Opened only).
	c.ppp(protoLCP, packet{code: codeProtoRej, id: 9, data: append(be16(protoIPCP), 1, 1, 0, 4)})
	rs = c.ppp(protoLCP, packet{code: codeEchoReq, id: 10, data: be32(c.magic)})
	if s := l.session(c.key); s == nil || len(rs) != 1 || rs[0].pkt.code != codeEchoRep || len(l.store.deletions) != 0 {
		t.Fatalf("after ipcp protocol-reject %+v %s", s, describe(rs))
	}
}

// An IPv4-only peer (bngblaster with ip6cp off) Protocol-Rejects our
// IPv6CP: that NCP alone finishes (PP-41, v0 defect 21) and the session
// is IPv4-only; a profile with no SLAAC source commits the link without
// a prefix so the RA with O starts the peer's DHCPv6; a session whose
// IPv4 pool is absent comes up IPv6-only.
func TestIpv4OnlyPeerAndPrefixlessAndIpv6OnlyLinks(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-v6", 1)
	ipcpReq, _ := openDual(t, c)
	rs := c.ppp(protoLCP, packet{code: codeProtoRej, id: 9, data: append(be16(protoIPV6CP), 1, 1, 0, 4)})
	if len(rs) != 0 || l.session(c.key).link.IPv6Opened() || l.fe.counted()["ipv6cp-rejected-by-peer"] != 1 {
		t.Fatalf("after ipv6cp protocol-reject %s %v", describe(rs), l.fe.counted())
	}
	if _, final := c.ipcp(ipcpReq); len(final) != 1 || final[0].pkt.code != codeConfAck || l.store.last(t).GetIpv6Ra() != nil {
		t.Fatalf("ipv4-only %s", describe(final))
	}

	d := newClient(t, l, "ac-v6noslaac", 2)
	openDual(t, d)
	rs = d.ppp(protoIPV6CP, packet{code: codeConfReq, id: d.ident(), data: encodeOptions([]option{{typ: ipv6cpInterfaceID, data: peerID(2)}})})
	e := l.store.last(t)
	if len(rs) != 1 || rs[0].pkt.code != codeConfAck || e.GetAddressing().GetSlaacPrefix() != "" || e.GetIpv6Ra() == nil || len(e.GetIpv6Ra().GetPrefixes()) != 0 || l.fe.counted()["slaac: no source"] != 1 {
		t.Fatalf("prefixless %s %+v", describe(rs), e)
	}

	f := newClient(t, l, "ac-v6only", 3)
	rs = f.open()
	if len(rs) != 2 || rs[1].ppp != protoIPV6CP || l.fe.counted()["ipv4 refused: address"] != 1 {
		t.Fatalf("ipv6-only open %s", describe(rs))
	}
	rs = f.ppp(protoIPV6CP, packet{code: codeConfReq, id: f.ident(), data: encodeOptions([]option{{typ: ipv6cpInterfaceID, data: peerID(3)}})})
	e = l.store.last(t)
	if len(rs) != 1 || rs[0].pkt.code != codeConfAck || e.GetAddressing().GetIpv4Address() != "" || e.GetAddressing().GetSlaacPrefix() == "" {
		t.Fatalf("ipv6-only %s %+v", describe(rs), e.GetAddressing())
	}
}

// PP-97, PP-106 across a CP restart: the record's identifiers rebuild
// IPv6CP Opened and the entity with the next hop and the link's RA
// without renegotiating; an in-band Renew after the restart is
// answered from the record.
// A profile whose ipv6 was disabled while the CP was away: the rebuilt
// session runs no IPv6CP and serves no in-band DHCPv6, as a session
// opened under that profile would not.
func TestARebuiltSessionWhoseProfileLostIpv6RunsNoIpv6cp(t *testing.T) {
	first := rig(t)
	c := newClient(t, first, "ac-v6", 1)
	ipcpReq, _ := openDual(t, c)
	c.ppp(protoIPV6CP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: ipv6cpInterfaceID, data: peerID(1)}})})
	c.ipcp(ipcpReq)
	if err := commit(t, first.ds, `{"subscriber-management": {"pppoe": {"profiles": {"profile": [{"config": {"name": "v6"}, "ipv6": {"config": {"enabled": false}}}]}}}}`); err != nil {
		t.Fatal(err)
	}

	second := rigOver(t, first.ds, first.j, first.redisSrv.Addr(), first.store)
	c.l = second
	solicit := dhcpv6.Datagram(net.ParseIP("fe80::200:ff:fe00:1"), dhcpv6.AllRelayAgentsAndServers, dhcpv6.ClientPort, dhcpv6.ServerPort,
		append(append([]byte{dhcpv6.TypeSolicit, 1, 2, 3}, dhcpv6.Option(dhcpv6.OptClientID, []byte{0, 3, 0, 1, 2, 0, 0, 0, 0, 1})...), dhcpv6.IAOption(dhcpv6.OptIAPD, 7, 0, 0)...))
	if rs := c.pppRaw(protoIP6, solicit); len(rs) != 0 {
		t.Fatalf("dhcpv6 answered on a profile with ipv6 disabled: %s", describe(rs))
	}
	if s := second.session(c.key); s == nil || s.v6Installed || s.link.IPv6Opened() || !s.v4Installed {
		t.Fatalf("rebuilt session %+v", s)
	}
}

func TestRestoredContextRebuildsIpv6cpFromTheRecord(t *testing.T) {
	first := rig(t)
	c := newClient(t, first, "ac-v6", 1)
	ipcpReq, _ := openDual(t, c)
	c.ppp(protoIPV6CP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: ipv6cpInterfaceID, data: peerID(1)}})})
	c.ipcp(ipcpReq)
	installed := first.store.last(t)
	sc, _ := first.context(t, c.key)

	second := rigOver(t, first.ds, first.j, first.redisSrv.Addr(), first.store)
	rebuilt := second.fe.Entity(sc, pipeline.EntityCommon{ID: installed.GetId(), Circuit: "ac-v6", ClientMAC: c.mac.String(), Addressing: proto.Clone(installed.GetAddressing()).(*upv1.SubscriberAddressing), Services: installed.GetServices(), SrgID: installed.GetSrgId()})
	if !proto.Equal(rebuilt.GetPppoeSession(), installed) {
		t.Fatalf("rebuilt %+v, installed %+v", rebuilt, installed)
	}
	c.l = second
	duid := []byte{0, 3, 0, 1, 2, 0, 0, 0, 0, 1}
	solicit := dhcpv6.Datagram(net.ParseIP("fe80::200:ff:fe00:1"), dhcpv6.AllRelayAgentsAndServers, dhcpv6.ClientPort, dhcpv6.ServerPort,
		append(append(append([]byte{dhcpv6.TypeSolicit, 1, 2, 3}, dhcpv6.Option(dhcpv6.OptClientID, duid)...), dhcpv6.Option(dhcpv6.OptRapidCommit, nil)...), dhcpv6.IAOption(dhcpv6.OptIAPD, 7, 0, 0)...))
	rs := c.pppRaw(protoIP6, solicit)
	if len(rs) != 1 || rs[0].ppp != protoIP6 {
		t.Fatalf("solicit after the restart %s", describe(rs))
	}
	s := second.session(c.key)
	if s == nil || !s.v6Installed || !s.link.IPv6Opened() || s.link.PeerLinkLocal().String() != "fe80::200:ff:fe00:1" {
		t.Fatalf("rebuilt session %+v", s)
	}
	second.fe.Tick(t0.Add(time.Second))
	second.inj.none(t)
}
