// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"net"
	"testing"

	"google.golang.org/protobuf/proto"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// IPv6 inside an LNS session (ADR 0087 points 22 and 23; design/l2tp.md
// "IPv6 inside an LNS session", the V6 rows): the peer of lns_test.go
// speaks DHCPv6 inside its session as a member punts it, a PPP frame of
// protocol 0x0057 whose datagram is UDP to port 547, and reads the
// answer off the entity-addressed inject.

// pppIPv6 is the PPP protocol of an IPv6 datagram (rfc5072 sec 2).
const pppIPv6 = 0x0057

// The link-locals of the session of lns_test.go: ours is the EUI-64 of
// srg-1's virtual MAC, the peer's the identifier ipv6cpUp negotiates.
var (
	lnsLinkLocal  = net.ParseIP("fe80::5eff:fe00:101")
	peerLinkLocal = net.ParseIP("fe80::200:0:0:9")
)

// lnsPools gives the subscriber profile an IA_NA source and an IA_PD
// source beside its SLAAC pool.
const lnsPools = `{"subscriber-management": {
  "ipv6-pools": {"ipv6-pool": [{"config": {"name": "na", "prefix": "2001:db8:1::/120"}}]},
  "pd-pools": {"pd-pool": [{"config": {"name": "pd", "prefix": "2001:db8:100::/48", "delegated-length": 56}}]},
  "subscriber-profiles": {"subscriber-profile": [{"config": {"name": "homes", "ipv6-pool": ["na"], "pd-pool": ["pd"]}}]}}}`

// dhcpv6 is one client message inside the session: from a source to
// All_DHCP_Relay_Agents_and_Servers, 546 to 547 (rfc9915 7.1, 7.2).
func (p *pppPeer) dhcpv6(src net.IP, typ, xid byte, options ...[]byte) {
	msg := []byte{typ, 0, 0, xid}
	for _, o := range options {
		msg = append(msg, o...)
	}
	datagram := dhcpv6.Datagram(src, dhcpv6.AllRelayAgentsAndServers, dhcpv6.ClientPort, dhcpv6.ServerPort, msg)
	p.punt("up1", "tg-1", append([]byte{pppIPv6 >> 8, pppIPv6 & 0xff}, datagram...))
}

// answer is the next datagram the link sent the peer: the server's
// message with the IPv6 addresses and the UDP ports it came with.
func (p *pppPeer) answer(what string) *dhcpv6.Message {
	p.t.Helper()
	raw := p.next(what, pppIPv6).info
	if len(raw) < 48 || raw[0]>>4 != 6 || raw[6] != 17 {
		p.t.Fatalf("%s: not an IPv6 UDP datagram: %x", what, raw)
	}
	m, err := dhcpv6.ParseMessage(raw[48:])
	if err != nil {
		p.t.Fatalf("%s: %v", what, err)
	}
	m.SrcIP, m.DstIP = net.IP(raw[8:24]), net.IP(raw[24:40])
	m.SrcPort, m.DstPort = binary.BigEndian.Uint16(raw[40:42]), binary.BigEndian.Uint16(raw[42:44])
	return m
}

// v6Session is a session of a tunnel from lacA with both NCPs Opened.
func v6Session(st *station, session uint16) (*lacPeer, *pppPeer) {
	st.t.Helper()
	a := st.lac(lacA, 0x5001)
	a.open()
	p := st.up(a, session)
	p.ipv6cpUp()
	return a, p
}

// binding is what the Address stage holds for a session's key.
func (st *station) binding(key string) pipeline.Binding {
	b, _ := st.faults.Lookup(key)
	return b
}

// ia is an IA_NA or IA_PD option of a client with what it holds.
func ia(code uint16, iaid uint32, sub ...[]byte) []byte {
	return dhcpv6.IAOption(code, iaid, 0, 0, sub...)
}

// L2TP-V6-9 (rfc4861 6.2.3, 6.2.1; ADR 0087 point 23): the M and O
// flags of an LNS session's RA are the link's configured flags and say
// what its DHCPv6 serves, the pppoe rule. O is always set. M is set
// exactly when the session has an IA_NA source: the subscriber
// profile's ipv6-pool, or an address or a pool from AAA. The SLAAC
// prefix is carried only when there is one.
func TestTheLinksRaSetsMWithAnAddressSourceAndOAlways(t *testing.T) {
	leaves := &ipv6Leaves{Enabled: true}
	leaves.RaInterval, leaves.ValidLifetime, leaves.PreferredLifetime = 6, 3600, 1800
	for name, c := range map[string]struct {
		pool    bool
		aaa     *journalv1.AaaAddressing
		slaac   string
		managed bool
	}{
		"slaac alone":             {slaac: "2001:db8:3::/64"},
		"the profile's ipv6-pool": {pool: true, slaac: "2001:db8:3::/64", managed: true},
		"an address from aaa":     {aaa: &journalv1.AaaAddressing{Ipv6Address: "2001:db8:1::5"}, managed: true},
		"a pool from aaa":         {aaa: &journalv1.AaaAddressing{Ipv6Pool: "na"}, managed: true},
		"a delegated prefix only": {aaa: &journalv1.AaaAddressing{DelegatedPrefix: "2001:db8:100::/56"}},
	} {
		ra := linkRA(leaves, c.pool, c.aaa, c.slaac)
		if ra.GetManaged() != c.managed || !ra.GetOther() {
			t.Errorf("%s: M %v, O %v", name, ra.GetManaged(), ra.GetOther())
		}
		if prefixes := ra.GetPrefixes(); c.slaac == "" && len(prefixes) != 0 || c.slaac != "" && (len(prefixes) != 1 || prefixes[0].GetPrefix() != c.slaac ||
			!prefixes[0].GetAutonomous() || prefixes[0].GetOnLink() || prefixes[0].GetValidLifetimeSeconds() != 3600 || prefixes[0].GetPreferredLifetimeSeconds() != 1800) {
			t.Errorf("%s: the prefixes %+v", name, prefixes)
		}
	}

	// On the entity: a session under a subscriber profile with an
	// ipv6-pool is told M and O with its SLAAC prefix.
	st := newLnsStation(t, lnsWorld(), lnsPools)
	_, p := v6Session(st, 0x7001)
	e := st.plane.l2tpSession(p.entity)
	if ra := e.GetIpv6Ra(); !ra.GetManaged() || !ra.GetOther() || len(ra.GetPrefixes()) != 1 || ra.GetPrefixes()[0].GetPrefix() != e.GetAddressing().GetSlaacPrefix() {
		t.Fatalf("the link's RA %+v", e.GetIpv6Ra())
	}
}

// L2TP-V6-10, L2TP-V6-13 (rfc9915 13.1, 18.3.10; rfc5072 Appendix A;
// ADR 0087 point 22): DHCPv6 inside an LNS session is served as inside
// a PPPoE session. The session is the link the message arrived on, so
// the binding is the session's key's. The Advertise and the Reply are
// injected at the session's entity as protocol 0x0057, from the
// group's link-local to the client's source, 547 to 546. The Reply's
// arms go on the record with the DHCPv6 evidence and on the entity,
// the delegated prefix behind the peer's IPv6CP link-local, and a
// Reply the install refuses is not sent. A Release and a Decline are
// answered and narrow the session, which stays up on what it still
// holds.
func TestInBandDhcpv6IsServedOnTheSessionsBinding(t *testing.T) {
	st := newLnsStation(t, lnsWorld(), lnsPools)
	_, p := v6Session(st, 0x7001)
	duid := []byte{0, 3, 0, 1, 2, 0, 0, 0, 0, 9}
	client := dhcpv6.Option(dhcpv6.OptClientID, duid)

	p.dhcpv6(peerLinkLocal, dhcpv6.TypeSolicit, 1, client, ia(dhcpv6.OptIANA, 5), ia(dhcpv6.OptIAPD, 7))
	adv := p.answer("the Advertise")
	if adv.Type != dhcpv6.TypeAdvertise || !adv.SrcIP.Equal(lnsLinkLocal) || !adv.DstIP.Equal(peerLinkLocal) || adv.SrcPort != dhcpv6.ServerPort || adv.DstPort != dhcpv6.ClientPort ||
		!bytes.Equal(adv.ServerID, dhcpv6.DUID(dhcpv6.VeesixEnterprise, "osvbng-lns")) || len(adv.IANA) != 1 || len(adv.IANA[0].Addresses) != 1 || len(adv.IAPD) != 1 || len(adv.IAPD[0].Prefixes) != 1 {
		t.Fatalf("the Advertise %+v", adv)
	}
	if st.counter("dhcpv6-advertises") != 1 || st.record(p.key).GetDhcpv6() != nil {
		t.Fatalf("advertises %d, evidence %v", st.counter("dhcpv6-advertises"), st.record(p.key).GetDhcpv6())
	}
	addr, pfx := adv.IANA[0].Addresses[0].Address, adv.IAPD[0].Prefixes[0].Prefix
	server := dhcpv6.Option(dhcpv6.OptServerID, adv.ServerID)
	request := [][]byte{client, server, ia(dhcpv6.OptIANA, 5, dhcpv6.IAAddrOption(addr, 0, 0)), ia(dhcpv6.OptIAPD, 7, dhcpv6.IAPrefixOption(pfx, 0, 0))}

	// An entity the user plane refuses: no Reply, and the client's
	// retransmission is answered.
	failures := st.counter("install-failures")
	st.plane.mu.Lock()
	st.plane.refuse = "l2tp_session"
	st.plane.mu.Unlock()
	p.dhcpv6(peerLinkLocal, dhcpv6.TypeRequest, 2, request...)
	st.plane.mu.Lock()
	st.plane.refuse = ""
	st.plane.mu.Unlock()
	if !p.silent(pppIPv6) || st.counter("install-failures") != failures+1 || st.counter("dhcpv6-replies") != 0 {
		t.Fatalf("a Reply whose install was refused: install-failures %d, replies %d", st.counter("install-failures"), st.counter("dhcpv6-replies"))
	}
	p.dhcpv6(peerLinkLocal, dhcpv6.TypeRequest, 2, request...)
	rep := p.answer("the Reply")
	if rep.Type != dhcpv6.TypeReply || !rep.SrcIP.Equal(lnsLinkLocal) || !rep.DstIP.Equal(peerLinkLocal) || rep.SrcPort != dhcpv6.ServerPort || rep.DstPort != dhcpv6.ClientPort ||
		len(rep.IANA) != 1 || !rep.IANA[0].Addresses[0].Address.Equal(addr) || len(rep.IAPD) != 1 || rep.IAPD[0].Prefixes[0].Prefix.String() != pfx.String() || st.counter("dhcpv6-replies") != 1 {
		t.Fatalf("the Reply %+v; replies %d", rep, st.counter("dhcpv6-replies"))
	}

	sc := st.record(p.key)
	if ev := sc.GetDhcpv6(); ev.GetProfile() != "lns" || ev.GetDuid() != hex.EncodeToString(duid) || ev.GetIaidNa() != 5 || ev.GetIaidPd() != 7 || ev.GetLinkLocal() != peerLinkLocal.String() {
		t.Fatalf("the dhcpv6 evidence %+v", sc.GetDhcpv6())
	}
	if b := st.binding(p.key); b.NA == nil || !b.NA.Bound || !b.NA.Address.Equal(addr) || b.PD == nil || !b.PD.Bound || b.PD.Prefix.String() != pfx.String() || b.SLAAC == nil || b.Address == nil {
		t.Fatalf("the binding of the session's key %+v", b)
	}
	e := st.plane.l2tpSession(p.entity)
	if ad := e.GetAddressing(); ad.GetIpv6Address() != addr.String() || ad.GetDelegatedPrefix() != pfx.String() || ad.GetIpv6NextHop() != peerLinkLocal.String() ||
		ad.GetSlaacPrefix() == "" || ad.GetIpv4Address() == "" || !e.GetIpv6Ra().GetManaged() || !e.GetIpv6Ra().GetOther() {
		t.Fatalf("the entity with its arms %+v", e)
	}

	// A Reply that binds nothing.
	p.dhcpv6(peerLinkLocal, dhcpv6.TypeInfoRequest, 3, client)
	if info := p.answer("the Information-request's Reply"); info.Type != dhcpv6.TypeReply || len(info.IANA) != 0 || st.counter("dhcpv6-replies") != 2 {
		t.Fatalf("the Information-request's Reply %+v", info)
	}

	// A Release of the prefix: answered, and the entity is narrowed to
	// what the session still holds.
	p.dhcpv6(peerLinkLocal, dhcpv6.TypeRelease, 4, client, server, ia(dhcpv6.OptIAPD, 7, dhcpv6.IAPrefixOption(pfx, 0, 0)))
	if rel := p.answer("the Release's Reply"); rel.Type != dhcpv6.TypeReply || st.counter("dhcpv6-releases") != 1 || st.counter("dhcpv6-replies") != 3 {
		t.Fatalf("the Release's Reply %+v; releases %d", rel, st.counter("dhcpv6-releases"))
	}
	if ad := st.plane.l2tpSession(p.entity).GetAddressing(); ad.GetDelegatedPrefix() != "" || ad.GetIpv6Address() != addr.String() || ad.GetSlaacPrefix() == "" {
		t.Fatalf("after the Release %+v", ad)
	}
	// A Decline of the address whose narrowing the user plane refuses:
	// answered and counted all the same, and the session stays.
	st.refuseApplies(errors.New("the user plane refuses"))
	p.dhcpv6(peerLinkLocal, dhcpv6.TypeDecline, 5, client, server, ia(dhcpv6.OptIANA, 5, dhcpv6.IAAddrOption(addr, 0, 0)))
	st.refuseApplies(nil)
	if dec := p.answer("the Decline's Reply"); dec.Type != dhcpv6.TypeReply || st.counter("dhcpv6-declines") != 1 || st.counter("dhcpv6-replies") != 4 {
		t.Fatalf("the Decline's Reply %+v; declines %d", dec, st.counter("dhcpv6-declines"))
	}
	if b := st.binding(p.key); b.NA != nil || b.PD != nil || b.SLAAC == nil || st.record(p.key) == nil || st.lnsFe.held(p.entity) == nil {
		t.Fatalf("after the Decline: binding %+v", b)
	}
	p.echo(9)
	p.want("the Echo-Reply of a session that outlived its DHCPv6 arms", lcp, echoRep)
}

// L2TP-V6-10 (rfc9915 13.1; rfc5072 sec 5): the peer of a session
// speaks from the link-local its IPv6CP identifier forms. A DHCPv6
// message inside the session from any other source, another
// link-local or a global address, is not this link's peer's: it is
// dropped and counted, nothing is reserved and nothing is sent.
func TestADhcpv6SourceThatIsNotThePeersLinkLocalIsDropped(t *testing.T) {
	st := newLnsStation(t, lnsWorld(), lnsPools)
	_, p := v6Session(st, 0x7001)
	client := dhcpv6.Option(dhcpv6.OptClientID, []byte{0, 3, 0, 1, 2, 0, 0, 0, 0, 9})
	reason := "dhcpv6 dropped: source is not the peer's link-local"
	for i, src := range []string{"fe80::200:0:0:a", "2001:db8:3::9", "fe80::5eff:fe00:101"} {
		p.dhcpv6(net.ParseIP(src), dhcpv6.TypeSolicit, byte(i), client, dhcpv6.Option(dhcpv6.OptRapidCommit, nil), ia(dhcpv6.OptIANA, 5))
		if st.dropped(reason) != uint64(i+1) || !p.silent(pppIPv6) {
			t.Fatalf("a Solicit from %s: dropped %d", src, st.dropped(reason))
		}
	}
	if b := st.binding(p.key); b.NA != nil || st.counter("dhcpv6-advertises") != 0 || st.counter("dhcpv6-replies") != 0 || st.record(p.key).GetDhcpv6() != nil {
		t.Fatalf("a message from another source was acted on: %+v", b)
	}
	// The receipt checks of rfc9915 16 are the engine's, by its reasons.
	p.dhcpv6(peerLinkLocal, dhcpv6.TypeRequest, 9, client, ia(dhcpv6.OptIANA, 5))
	if st.dropped("dhcpv6 dropped: no server identifier") != 1 || !p.silent(pppIPv6) {
		t.Fatalf("a Request with no Server Identifier: %d", st.dropped("dhcpv6 dropped: no server identifier"))
	}
	// The same Solicit from the peer's link-local is answered.
	p.dhcpv6(peerLinkLocal, dhcpv6.TypeSolicit, 10, client, dhcpv6.Option(dhcpv6.OptRapidCommit, nil), ia(dhcpv6.OptIANA, 5))
	if rep := p.answer("the Reply to the peer"); rep.Type != dhcpv6.TypeReply || !rep.DstIP.Equal(peerLinkLocal) {
		t.Fatalf("the Reply to the peer %+v", rep)
	}
}

// L2TP-V6-11, L2TP-V6-12 (rfc9915 11, 4.2; rfc6939 sec 6): a DUID is
// opaque and only compared for equality, so a client whose DUID holds
// no link-layer address, a DUID-EN (11.3) or a DUID-UUID (11.5), is
// served as any other. The session has no MAC and none is made up for
// it: the record names none, and the evidence is the DUID and the
// IAID.
func TestAClientWithADuidThatHoldsNoLinkLayerAddressIsServed(t *testing.T) {
	st := newLnsStation(t, lnsWorld(), lnsPools)
	a := st.lac(lacA, 0x5001)
	a.open()
	given := map[string]bool{}
	for i, duid := range [][]byte{
		append([]byte{0, 2, 0, 0, 0x7a, 0x69}, "cpe-1"...),
		append([]byte{0, 4}, bytes.Repeat([]byte{0xa5}, 16)...),
	} {
		p := st.up(a, 0x7001+uint16(i))
		p.ipv6cpUp()
		p.dhcpv6(peerLinkLocal, dhcpv6.TypeSolicit, 1, dhcpv6.Option(dhcpv6.OptClientID, duid), dhcpv6.Option(dhcpv6.OptRapidCommit, nil), ia(dhcpv6.OptIANA, 5), ia(dhcpv6.OptIAPD, 7))
		rep := p.answer("the Reply")
		if rep.Type != dhcpv6.TypeReply || !bytes.Equal(rep.ClientID, duid) || len(rep.IANA) != 1 || len(rep.IANA[0].Addresses) != 1 || len(rep.IAPD) != 1 || len(rep.IAPD[0].Prefixes) != 1 {
			t.Fatalf("DUID %x: the Reply %+v", duid, rep)
		}
		addr := rep.IANA[0].Addresses[0].Address
		sc := st.record(p.key)
		if ev := sc.GetDhcpv6(); sc.GetMacAddress() != "" || ev.GetDuid() != hex.EncodeToString(duid) || ev.GetIaidNa() != 5 || ev.GetIaidPd() != 7 {
			t.Fatalf("DUID %x: mac %q, evidence %+v", duid, sc.GetMacAddress(), sc.GetDhcpv6())
		}
		if b := st.binding(p.key); !bytes.Equal(b.NA.DUID, duid) || !b.NA.Bound || !b.PD.Bound || given[addr.String()] ||
			st.plane.l2tpSession(p.entity).GetAddressing().GetIpv6Address() != addr.String() {
			t.Fatalf("DUID %x: the binding %+v", duid, b)
		}
		given[addr.String()] = true
	}
}

// L2TP-V6-11 (rfc9915 11, 12; DH6-14): the binding is the session's,
// found by its key, and the DUID and the IAID are what the client
// names it by. A client that comes with a new DUID on the same session
// (a replaced or reset CPE) takes the binding over: it is served, the
// record's evidence is the new DUID and IAID, and the session holds
// one address, not one per DUID it ever saw.
func TestANewDuidOnTheSessionTakesTheBindingOver(t *testing.T) {
	st := newLnsStation(t, lnsWorld(), lnsPools)
	_, p := v6Session(st, 0x7001)
	first, second := []byte{0, 3, 0, 1, 2, 0, 0, 0, 0, 9}, append([]byte{0, 2, 0, 0, 0x7a, 0x69}, "cpe-2"...)

	p.dhcpv6(peerLinkLocal, dhcpv6.TypeSolicit, 1, dhcpv6.Option(dhcpv6.OptClientID, first), dhcpv6.Option(dhcpv6.OptRapidCommit, nil), ia(dhcpv6.OptIANA, 5))
	rep := p.answer("the first client's Reply")
	if rep.Type != dhcpv6.TypeReply || len(rep.IANA) != 1 || len(rep.IANA[0].Addresses) != 1 || st.record(p.key).GetDhcpv6().GetDuid() != hex.EncodeToString(first) {
		t.Fatalf("the first client's Reply %+v", rep)
	}

	p.dhcpv6(peerLinkLocal, dhcpv6.TypeSolicit, 2, dhcpv6.Option(dhcpv6.OptClientID, second), dhcpv6.Option(dhcpv6.OptRapidCommit, nil), ia(dhcpv6.OptIANA, 6))
	rep = p.answer("the second client's Reply")
	if rep.Type != dhcpv6.TypeReply || !bytes.Equal(rep.ClientID, second) || len(rep.IANA) != 1 || rep.IANA[0].IAID != 6 || len(rep.IANA[0].Addresses) != 1 {
		t.Fatalf("the second client's Reply %+v", rep)
	}
	addr := rep.IANA[0].Addresses[0].Address
	if ev := st.record(p.key).GetDhcpv6(); ev.GetDuid() != hex.EncodeToString(second) || ev.GetIaidNa() != 6 {
		t.Fatalf("the evidence after the new DUID %+v", ev)
	}
	if b := st.binding(p.key); !bytes.Equal(b.NA.DUID, second) || b.NA.IAID != 6 || !b.NA.Bound || !b.NA.Address.Equal(addr) ||
		st.plane.l2tpSession(p.entity).GetAddressing().GetIpv6Address() != addr.String() {
		t.Fatalf("the binding after the new DUID %+v", b)
	}
}

// ADR 0087 point 22, design "After a CP restart" (rule 10; RS-7): the
// DHCPv6 arm is on the session's record, so a session rebuilt after a
// restart or a takeover holds it with nothing renegotiated, and the
// client's Renew is served from the journaled binding: the same
// address and prefix, and the evidence still on the record at the
// Commit that follows.
func TestARenewAfterATakeoverIsServedFromTheJournaledBinding(t *testing.T) {
	st := newLnsStation(t, lnsWorld(), lnsPools)
	a, p := v6Session(st, 0x7001)
	st.advance(zlbDelay)
	st.settled()
	client := dhcpv6.Option(dhcpv6.OptClientID, []byte{0, 3, 0, 1, 2, 0, 0, 0, 0, 9})
	p.dhcpv6(peerLinkLocal, dhcpv6.TypeSolicit, 1, client, dhcpv6.Option(dhcpv6.OptRapidCommit, nil), ia(dhcpv6.OptIANA, 5), ia(dhcpv6.OptIAPD, 7))
	rep := p.answer("the Reply")
	addr, pfx := rep.IANA[0].Addresses[0].Address, rep.IAPD[0].Prefixes[0].Prefix
	before := st.record(p.key).GetDhcpv6()
	entity := st.plane.l2tpSession(p.entity)

	st.takeover()
	a.next(msgHello)
	a.ack()
	if st.lnsFe.held(p.entity) != nil || st.record(p.key).GetDhcpv6() == nil {
		t.Fatal("the session was rebuilt before a frame of it, or its record lost the arm")
	}
	p.dhcpv6(peerLinkLocal, dhcpv6.TypeRenew, 2, client, dhcpv6.Option(dhcpv6.OptServerID, rep.ServerID),
		ia(dhcpv6.OptIANA, 5, dhcpv6.IAAddrOption(addr, 0, 0)), ia(dhcpv6.OptIAPD, 7, dhcpv6.IAPrefixOption(pfx, 0, 0)))
	renewed := p.answer("the Renew's Reply")
	if renewed.Type != dhcpv6.TypeReply || !renewed.SrcIP.Equal(lnsLinkLocal) || !renewed.DstIP.Equal(peerLinkLocal) ||
		len(renewed.IANA) != 1 || len(renewed.IANA[0].Addresses) != 1 || !renewed.IANA[0].Addresses[0].Address.Equal(addr) || renewed.IANA[0].Addresses[0].Valid == 0 ||
		len(renewed.IAPD) != 1 || len(renewed.IAPD[0].Prefixes) != 1 || renewed.IAPD[0].Prefixes[0].Prefix.String() != pfx.String() || renewed.IAPD[0].Prefixes[0].Valid == 0 {
		t.Fatalf("the Renew's Reply %+v", renewed)
	}
	s := st.lnsFe.held(p.entity)
	// ADR 0128: the renewal is what the session keeps of the client's
	// request now; the rest of the evidence is the Solicit's.
	after := proto.Clone(st.record(p.key).GetDhcpv6()).(*journalv1.Dhcpv6Evidence)
	if req := after.GetRequest(); len(req) == 0 || req[0] != dhcpv6.TypeRenew {
		t.Fatalf("kept request %x", req)
	}
	after.Request = before.GetRequest()
	if st.counter("sessions-rebuilt") != 1 || !proto.Equal(after, before) || !s.v6Installed || !p.quiet() {
		t.Fatalf("rebuilt %d, evidence %+v, want %+v", st.counter("sessions-rebuilt"), after, before)
	}
	if e := st.plane.l2tpSession(p.entity); !proto.Equal(e.GetAddressing(), entity.GetAddressing()) || !proto.Equal(e.GetIpv6Ra(), entity.GetIpv6Ra()) {
		t.Fatalf("the entity changed across the takeover:\n%+v\n%+v", e, entity)
	}
}

// rfc1661 5.7, as ipv6Eligible refuses a link whose profile serves no
// IPv6: a session rebuilt under a profile that lost the family since
// it came up runs no IPv6CP. The peer's IPv6CP draws a
// Protocol-Reject and its DHCPv6 is not read, where the container's
// leaves would have been.
func TestARebuiltSessionWhoseProfileLostIpv6RunsNoIpv6cp(t *testing.T) {
	st := newLnsStation(t, lnsWorld(), lnsPools)
	a, p := v6Session(st, 0x7001)
	bindBoth(t, p, 1)
	st.advance(zlbDelay)
	st.settled()
	if err := commit(t, st.ds, `{"subscriber-management": {"l2tp": {"profiles": {"profile": [{"config": {"name": "lns"}, "ipv6": {"config": {"enabled": false}}}]}}}}`); err != nil {
		t.Fatal(err)
	}
	st.takeover()
	a.next(msgHello)
	a.ack()

	p.dhcpv6(peerLinkLocal, dhcpv6.TypeSolicit, 9, dhcpv6.Option(dhcpv6.OptClientID, []byte{0, 3, 0, 1, 2, 0, 0, 0, 0, 9}), ia(dhcpv6.OptIANA, 5))
	if s := st.lnsFe.held(p.entity); s == nil || s.v6Installed || s.link.IPv6Opened() || !s.v4Installed || st.dropped("dropped: ipv6 before ipv6cp opened") != 1 || !p.silent(pppIPv6) {
		t.Fatalf("the rebuilt session %+v; dropped %d", s, st.dropped("dropped: ipv6 before ipv6cp opened"))
	}
	// The record's IPv6 half has no IPv6CP under it: its arms went at
	// the rebuild, with the evidence (vbng #601).
	e, sc := st.plane.l2tpSession(p.entity), st.record(p.key)
	if b := st.binding(p.key); b.NA != nil || b.PD != nil || b.SLAAC != nil || b.Address == nil ||
		e.GetAddressing().GetIpv6Address() != "" || e.GetAddressing().GetDelegatedPrefix() != "" || e.GetAddressing().GetSlaacPrefix() != "" || e.GetIpv6Ra() != nil ||
		sc.GetDhcpv6() != nil || sc.GetPpp().GetIpv6CpOpened() {
		t.Fatalf("the IPv6 arms of the rebuilt session: binding %+v, entity %+v, record %+v", b, e, sc)
	}
	p.send(pppIPV6CP, confReq, 3, []byte{optInterfaceID, 10, 2, 0, 0, 0, 0, 0, 0, 9})
	if rej := p.want("the Protocol-Reject of IPv6CP", lcp, protoRej); binary.BigEndian.Uint16(rej.data) != pppIPV6CP {
		t.Fatalf("the Protocol-Reject names %#x", rej.data[:2])
	}
}
