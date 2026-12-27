// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pppoe

import (
	"net"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/journal"
)

// flakyJournal refuses the appends of one record kind: the allocator's
// lease records or the core's session-context records fail while the
// rest of the journal works, which is how a disk that fills between
// two writes reads from the frontend.
type flakyJournal struct {
	*journal.Journal
	failKind journalv1.Kind
	// pass is how many records of failKind are taken before one is
	// refused: the second of two writes of one kind.
	pass int
}

func (f *flakyJournal) Append(rec *journalv1.Record) (uint64, error) {
	if f.failKind != journalv1.Kind_KIND_UNSPECIFIED && rec.GetKind() == f.failKind {
		if f.pass == 0 {
			return 0, errInject
		}
		f.pass--
	}
	return f.Journal.Append(rec)
}

// rigFlaky is rig with the core and the allocator writing through a
// flakyJournal.
func rigFlaky(t *testing.T) (*lab, *flakyJournal) {
	t.Helper()
	ds := start(t)
	if err := commit(t, ds, labDocument); err != nil {
		t.Fatal(err)
	}
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	srv := miniredis.RunT(t)
	fj := &flakyJournal{Journal: j}
	l := rigOverJournal(t, ds, j, fj, srv.Addr(), &fakeStore{})
	l.redisSrv = srv
	return l, fj
}

var peerLL = net.ParseIP("fe80::200:ff:fe00:1")

// dhcpv6Over frames a client message in the in-band shape (rfc9915 7.1,
// 18.3 as PP-105 reads them): from the peer's link-local to
// All_DHCP_Relay_Agents_and_Servers, 546 to 547.
func dhcpv6Over(src net.IP, typ byte, xid byte, options ...[]byte) []byte {
	msg := []byte{typ, 1, 2, xid}
	for _, o := range options {
		msg = append(msg, o...)
	}
	return dhcpv6.Datagram(src, dhcpv6.AllRelayAgentsAndServers, dhcpv6.ClientPort, dhcpv6.ServerPort, msg)
}

// hasControl reports whether one of the replies is the control packet
// of a protocol with the code (the goodbye's PADT may precede it).
func hasControl(rs []*reply, protocol uint16, code uint8) bool {
	for _, r := range rs {
		if r.ppp == protocol && r.pkt.code == code {
			return true
		}
	}
	return false
}

// rfc1661 4.6 and 5.3 to 5.6 under IPv6CP (PP-91): a Configure-Request
// with malformed options, a Configure-Ack or Configure-Nak that does not
// match our request's Identifier, and a Configure-Reject that is not a
// subset of it are silently discarded; a Terminate-Ack in Req-Sent and
// a Code-Reject of an unknown code change nothing; an empty
// Configure-Reject of our request draws the request again; a
// Code-Reject of Configure-Request finishes IPv6CP alone (RXJ-) while
// IPCP keeps the link.
func TestIpv6cpDiscardsMismatchedControlAndFinishesOnACodeReject(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-v6", 1)
	_, ours := openDual(t, c)
	for name, p := range map[string]packet{
		"malformed request":   {code: codeConfReq, id: c.ident(), data: []byte{1}},
		"ack of another id":   {code: codeConfAck, id: ours.pkt.id + 1, data: ours.pkt.data},
		"nak of another id":   {code: codeConfNak, id: ours.pkt.id + 1, data: ours.pkt.data},
		"reject not a subset": {code: codeConfRej, id: ours.pkt.id, data: encodeOptions([]option{{typ: 7, data: []byte{1}}})},
		"terminate-ack":       {code: codeTermAck, id: 5},
		"code-reject of 9":    {code: codeCodeRej, id: 6, data: []byte{9, 1, 0, 4}},
	} {
		if rs := c.ppp(protoIPV6CP, p); len(rs) != 0 {
			t.Fatalf("%s answered with %s", name, describe(rs))
		}
	}
	rs := c.ppp(protoIPV6CP, packet{code: codeConfRej, id: ours.pkt.id})
	if id, ok := rs[0].option(ipv6cpInterfaceID); len(rs) != 1 || rs[0].pkt.code != codeConfReq || !ok || string(id) != string(groupIID) {
		t.Fatalf("after an empty reject %s", describe(rs))
	}
	rs = c.ppp(protoIPV6CP, packet{code: codeCodeRej, id: 7, data: []byte{codeConfReq, 1, 0, 4}})
	s := l.session(c.key)
	if len(rs) != 0 || s == nil || s.link.IPv6Opened() || l.fe.counted()["ncp-finished"] != 1 {
		t.Fatalf("after the code-reject: %s, session %v, counters %v", describe(rs), s != nil, l.fe.counted())
	}
}

// rfc1661 4.6 and rfc5072 4.1 (PP-93, PP-95): after Max-Failure
// Configure-Naks of a zero identifier the next one is a Configure-Reject
// carrying the option, and a request without the option once the Naks
// are spent refuses the family (nothing to route to).
func TestIpv6cpNaksSpentBecomeRejectsAndTheOmissionIsRefused(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-v6fast", 1)
	openDual(t, c)
	zero := make([]byte, 8)
	for i := 0; i < 2; i++ {
		rs := c.ppp(protoIPV6CP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: ipv6cpInterfaceID, data: zero}})})
		if len(rs) != 1 || rs[0].pkt.code != codeConfNak {
			t.Fatalf("nak %d: %s", i, describe(rs))
		}
	}
	rs := c.ppp(protoIPV6CP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: ipv6cpInterfaceID, data: zero}})})
	if _, ok := rs[0].option(ipv6cpInterfaceID); len(rs) != 1 || rs[0].pkt.code != codeConfRej || !ok {
		t.Fatalf("third zero identifier: %s", describe(rs))
	}
	rs = c.ppp(protoIPV6CP, packet{code: codeConfReq, id: c.ident()})
	if len(rs) != 1 || rs[0].pkt.code != codeTermReq || l.fe.counted()["refused ipv6: peer has no interface identifier"] != 1 {
		t.Fatalf("omission after the naks: %s %v", describe(rs), l.fe.counted())
	}
}

// PP-106 and RS-2 at the IPv6CP install: a Commit the journal or the
// store refuses answers the peer nothing and the retransmit tries the
// install again.
func TestIpv6cpInstallRefusedAnswersNothingUntilTheRetry(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-v6", 1)
	openDual(t, c)
	l.store.err = errInject
	req := packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: ipv6cpInterfaceID, data: peerID(1)}})}
	if rs := c.ppp(protoIPV6CP, req); len(rs) != 0 || l.session(c.key).v6Installed || l.fe.counted()["install-failures"] != 1 {
		t.Fatalf("refused install answered with %s, counters %v", describe(rs), l.fe.counted())
	}
	l.store.err = nil
	if rs := c.ppp(protoIPV6CP, req); len(rs) != 1 || rs[0].pkt.code != codeConfAck || !l.session(c.key).v6Installed {
		t.Fatalf("retry %s", describe(rs))
	}
}

// PP-99 at the allocator's edge: a slaac-pool with no free /64 refuses
// the IPv6 half at the open (the peer's IPv6CP then draws a
// Protocol-Reject) and, when the pool is named after the open, at the
// install (no Configure-Ack, the retransmit tries again).
func TestSlaacPoolExhaustionRefusesAtTheOpenAndAtTheInstall(t *testing.T) {
	l := rig(t)
	// The tiny pool holds two /64s: two links take them at their open.
	openDual(t, newClient(t, l, "ac-v6tiny", 1))
	openDual(t, newClient(t, l, "ac-v6tiny", 4))
	b := newClient(t, l, "ac-v6tiny", 2)
	rs := b.open()
	if len(rs) != 2 || rs[1].ppp != protoIPCP || l.fe.counted()["refused ipv6: slaac"] != 1 {
		t.Fatalf("third link on the two-prefix pool: %s %v", describe(rs), l.fe.counted())
	}
	rs = b.ppp(protoIPV6CP, packet{code: codeConfReq, id: b.ident(), data: encodeOptions([]option{{typ: ipv6cpInterfaceID, data: peerID(2)}})})
	if len(rs) != 1 || rs[0].ppp != protoLCP || rs[0].pkt.code != codeProtoRej {
		t.Fatalf("ipv6cp on the refused link: %s", describe(rs))
	}
	c := newClient(t, l, "ac-v6noslaac", 3)
	openDual(t, c)
	if err := commit(t, l.ds, `{"subscriber-management": {"subscriber-profiles": {"subscriber-profile": [{"config": {"name": "v6noslaac", "slaac-pool": ["tiny"]}}]}}}`); err != nil {
		t.Fatal(err)
	}
	rs = c.ppp(protoIPV6CP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: ipv6cpInterfaceID, data: peerID(3)}})})
	if len(rs) != 0 || l.fe.counted()["install-failures"] != 1 || l.session(c.key).v6Installed {
		t.Fatalf("install from the exhausted pool: %s %v", describe(rs), l.fe.counted())
	}
}

// RS-2 across the journal: a lease record the journal refuses stops the
// IPCP install (Bind) and the IPv6CP install (BindSLAAC) with no ack; a
// session-context record refused stops the narrow after a Release and
// a Decline and the ending of an IPv6-only link whose IPv6CP the peer
// closes, each logged and counted, none believed.
func TestJournalRefusalsAtTheInstallsAndTheNarrows(t *testing.T) {
	l, fj := rigFlaky(t)
	a := newClient(t, l, "ac-none", 1)
	rs := a.open()
	a.ppp(protoIPCP, packet{code: codeConfAck, id: rs[1].pkt.id, data: rs[1].pkt.data})
	zero := []byte{0, 0, 0, 0}
	rs = a.ppp(protoIPCP, packet{code: codeConfReq, id: a.ident(), data: encodeOptions([]option{{typ: ipcpAddress, data: zero}})})
	if len(rs) != 1 || rs[0].pkt.code != codeConfNak {
		t.Fatalf("ipcp nak %s", describe(rs))
	}
	fj.failKind = journalv1.Kind_KIND_LEASE
	if rs = a.ppp(protoIPCP, packet{code: codeConfReq, id: a.ident(), data: rs[0].pkt.data}); len(rs) != 0 || l.fe.counted()["install-failures"] != 1 {
		t.Fatalf("ipcp install with the lease refused: %s %v", describe(rs), l.fe.counted())
	}
	fj.failKind = journalv1.Kind_KIND_UNSPECIFIED

	b := newClient(t, l, "ac-v6na", 2)
	_, ours := openDual(t, b)
	b.ppp(protoIPV6CP, packet{code: codeConfAck, id: ours.pkt.id, data: ours.pkt.data})
	fj.failKind = journalv1.Kind_KIND_LEASE
	if rs = b.ppp(protoIPV6CP, packet{code: codeConfReq, id: b.ident(), data: encodeOptions([]option{{typ: ipv6cpInterfaceID, data: peerID(2)}})}); len(rs) != 0 || l.fe.counted()["install-failures"] != 2 {
		t.Fatalf("ipv6cp install with the lease refused: %s %v", describe(rs), l.fe.counted())
	}
	fj.failKind = journalv1.Kind_KIND_UNSPECIFIED
	if rs = b.ppp(protoIPV6CP, packet{code: codeConfReq, id: b.ident(), data: encodeOptions([]option{{typ: ipv6cpInterfaceID, data: peerID(2)}})}); len(rs) != 1 || rs[0].pkt.code != codeConfAck {
		t.Fatalf("ipv6cp retry %s", describe(rs))
	}
	// The in-band IA_PD bound, then a Release and a Decline whose narrow
	// the journal refuses: the Reply still leaves (the arms are freed),
	// the entity is not re-asserted.
	duid := []byte{0, 3, 0, 1, 2, 0, 0, 0, 0, 2}
	bLL := net.ParseIP("fe80::200:ff:fe00:2")
	rs = b.pppRaw(protoIP6, dhcpv6Over(bLL, dhcpv6.TypeSolicit, 3, dhcpv6.Option(dhcpv6.OptClientID, duid), dhcpv6.Option(dhcpv6.OptRapidCommit, nil),
		dhcpv6.IAOption(dhcpv6.OptIANA, 5, 0, 0), dhcpv6.IAOption(dhcpv6.OptIAPD, 7, 0, 0)))
	if len(rs) != 1 {
		t.Fatalf("solicit %s", describe(rs))
	}
	m := serverDatagram(t, rs[0].raw)
	if len(m.IANA) != 1 || len(m.IANA[0].Addresses) != 1 || len(m.IAPD) != 1 {
		t.Fatalf("reply %+v", m)
	}
	entities := len(l.store.entities)
	fj.failKind = journalv1.Kind_KIND_SESSION_CONTEXT
	rs = b.pppRaw(protoIP6, dhcpv6Over(bLL, dhcpv6.TypeRelease, 4, dhcpv6.Option(dhcpv6.OptClientID, duid), dhcpv6.Option(dhcpv6.OptServerID, m.ServerID),
		dhcpv6.IAOption(dhcpv6.OptIAPD, 7, 0, 0, dhcpv6.IAPrefixOption(m.IAPD[0].Prefixes[0].Prefix, 0, 0))))
	if len(rs) != 1 || len(l.store.entities) != entities || l.fe.counted()["dhcpv6-releases"] != 1 {
		t.Fatalf("release with the record refused: %s, %d entities", describe(rs), len(l.store.entities))
	}
	rs = b.pppRaw(protoIP6, dhcpv6Over(bLL, dhcpv6.TypeDecline, 5, dhcpv6.Option(dhcpv6.OptClientID, duid), dhcpv6.Option(dhcpv6.OptServerID, m.ServerID),
		dhcpv6.IAOption(dhcpv6.OptIANA, 5, 0, 0, dhcpv6.IAAddrOption(m.IANA[0].Addresses[0].Address, 0, 0))))
	if len(rs) != 1 || len(l.store.entities) != entities || l.fe.counted()["dhcpv6-declines"] != 1 {
		t.Fatalf("decline with the record refused: %s, %d entities", describe(rs), len(l.store.entities))
	}
	fj.failKind = journalv1.Kind_KIND_UNSPECIFIED

	// An IPv6-only link whose IPv6CP the peer closes is re-asserted with
	// nothing bound (rfc1661 3.7); with the apply refused by the store
	// the failure is logged and the link stays.
	c := newClient(t, l, "ac-v6only", 3)
	rs = c.open()
	c.ppp(protoIPV6CP, packet{code: codeConfAck, id: rs[1].pkt.id, data: rs[1].pkt.data})
	if rs = c.ppp(protoIPV6CP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: ipv6cpInterfaceID, data: peerID(3)}})}); len(rs) != 1 || rs[0].pkt.code != codeConfAck {
		t.Fatalf("ipv6-only install %s", describe(rs))
	}
	l.store.err = errInject
	rs = c.ppp(protoIPV6CP, packet{code: codeTermReq, id: 0x31})
	if !hasControl(rs, protoIPV6CP, codeTermAck) || len(l.store.deletions) != 0 {
		t.Fatalf("ipv6cp closed on an ipv6-only link with the withdrawal refused: %s, %d deletions", describe(rs), len(l.store.deletions))
	}
	l.store.err = nil
}

// rfc1661 3.7 on an IPv6-only link: "the fact that one NCP has Closed
// is not sufficient reason to cause the termination of the PPP link,
// even if that NCP was the only NCP currently in the Opened state".
// The peer closing IPv6CP leaves nothing bound and the link stays (ADR
// 0040's amendment of 2026-12-06): the entity is re-asserted with no
// address and no RA and nothing is withdrawn for want of an address.
// What ends the link is the PPP engine and LCP: IPv6CP finishes one
// Restart time later with no other NCP open or opening, the link is
// closed with Terminate-Requests (Link.ncpFinished) and the session
// ends with Lost Carrier when LCP is done.
func TestIpv6cpClosedOnAnIpv6OnlyLinkEndsByLcpAndNotForWantOfAnAddress(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-v6only", 1)
	rs := c.open()
	c.ppp(protoIPV6CP, packet{code: codeConfAck, id: rs[1].pkt.id, data: rs[1].pkt.data})
	if rs = c.ppp(protoIPV6CP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: ipv6cpInterfaceID, data: peerID(1)}})}); len(rs) != 1 || rs[0].pkt.code != codeConfAck {
		t.Fatalf("ipv6-only install %s", describe(rs))
	}
	if e := l.store.last(t); e.GetAddressing().GetSlaacPrefix() == "" || e.GetIpv6Ra() == nil {
		t.Fatalf("ipv6-only entity %+v ra %v", e.GetAddressing(), e.GetIpv6Ra())
	}
	rs = c.ppp(protoIPV6CP, packet{code: codeTermReq, id: 0x21})
	s := l.session(c.key)
	if !hasControl(rs, protoIPV6CP, codeTermAck) || hasControl(rs, protoLCP, codeTermReq) || len(l.store.deletions) != 0 || s == nil || s.v6Installed {
		t.Fatalf("after the peer closed ipv6cp: %s, %d deletions, session %+v", describe(rs), len(l.store.deletions), s)
	}
	if e := l.store.last(t); e.GetAddressing().GetSlaacPrefix() != "" || e.GetIpv6Ra() != nil {
		t.Fatalf("entity of a link with no ncp open %+v ra %v", e.GetAddressing(), e.GetIpv6Ra())
	}
	if bind, held := l.alloc.Lookup(c.key); held && bind.AnyBound() {
		t.Fatalf("arms bound with ipv6cp closed: %+v", bind)
	}
	if sc, _ := l.context(t, c.key); sc == nil || sc.GetPppoe().GetIpv6CpOpened() || sc.GetSlaacPrefix() != "" {
		t.Fatalf("record of a link with no ncp open %+v", sc)
	}
	// LCP is still Opened until IPv6CP finishes (rfc1661 5.8).
	if rs = c.ppp(protoLCP, packet{code: codeEchoReq, id: 10, data: be32(c.magic)}); len(rs) != 1 || rs[0].pkt.code != codeEchoRep {
		t.Fatalf("echo with no ncp open: %s", describe(rs))
	}
	// The Restart timer of the Stopping IPv6CP, then LCP's own
	// Terminate-Requests to their end (the profile's defaults).
	for i := 0; i < 10 && l.session(c.key) != nil; i++ {
		l.now = l.now.Add(3 * time.Second)
		l.fe.Tick(l.now)
	}
	if l.session(c.key) != nil || len(l.store.deletions) != 1 {
		t.Fatalf("the link with no ncp left did not end by lcp: session %v, %d deletions", l.session(c.key) != nil, len(l.store.deletions))
	}
	if _, held := l.alloc.Lookup(c.key); held {
		t.Fatal("arms held after the ending")
	}
}

// rfc5072 App A and rfc9915 as PP-105 reads them, the in-band edges: an
// unparseable datagram, one from another source, a Request without a
// Server Identifier (Validate), a Solicit with no IA (the engine's
// drop), a Solicit without Rapid Commit answered with an Advertise and
// its Request with a Reply binding the IA_NA (the profile's ipv6-pool)
// and the IA_PD, an Information-request answered without binding, a
// Decline withholding the address, and a Reply whose Commit the store
// refuses answering nothing. The link's RA carries the profile's
// router-lifetime and M for the IA_NA source.
func TestInBandDhcpv6EdgesOverPpp(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-v6na", 1)
	_, ours := openDual(t, c)
	c.ppp(protoIPV6CP, packet{code: codeConfAck, id: ours.pkt.id, data: ours.pkt.data})
	if rs := c.ppp(protoIPV6CP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: ipv6cpInterfaceID, data: peerID(1)}})}); len(rs) != 1 || rs[0].pkt.code != codeConfAck {
		t.Fatalf("install %s", describe(rs))
	}
	if ra := l.store.last(t).GetIpv6Ra(); ra.GetRouterLifetimeSeconds() != 1800 || !ra.GetManaged() {
		t.Fatalf("link ra %+v", ra)
	}
	duid := []byte{0, 3, 0, 1, 2, 0, 0, 0, 0, 1}
	client := dhcpv6.Option(dhcpv6.OptClientID, duid)
	for name, tc := range map[string]struct {
		raw     []byte
		counter string
	}{
		"unparseable":    {[]byte{0x60, 0, 0, 0}, "dhcpv6 unparseable"},
		"another source": {dhcpv6Over(net.ParseIP("fe80::9"), dhcpv6.TypeSolicit, 2, client, dhcpv6.IAOption(dhcpv6.OptIAPD, 7, 0, 0)), "dhcpv6 dropped: source is not the peer's link-local"},
		"no server id":   {dhcpv6Over(peerLL, dhcpv6.TypeRequest, 3, client, dhcpv6.IAOption(dhcpv6.OptIAPD, 7, 0, 0)), "dhcpv6 dropped: no server identifier"},
		"no ia":          {dhcpv6Over(peerLL, dhcpv6.TypeSolicit, 4, client), "dhcpv6 dropped"},
	} {
		if rs := c.pppRaw(protoIP6, tc.raw); len(rs) != 0 || l.fe.counted()[tc.counter] != 1 {
			t.Fatalf("%s: %s %v", name, describe(rs), l.fe.counted())
		}
	}
	rs := c.pppRaw(protoIP6, dhcpv6Over(peerLL, dhcpv6.TypeSolicit, 5, client, dhcpv6.IAOption(dhcpv6.OptIANA, 5, 0, 0), dhcpv6.IAOption(dhcpv6.OptIAPD, 7, 0, 0)))
	if len(rs) != 1 {
		t.Fatalf("solicit %s", describe(rs))
	}
	adv := serverDatagram(t, rs[0].raw)
	if adv.Type != dhcpv6.TypeAdvertise || len(adv.IANA) != 1 || len(adv.IANA[0].Addresses) != 1 || len(adv.IAPD) != 1 || l.fe.counted()["dhcpv6-advertises"] != 1 {
		t.Fatalf("advertise %+v", adv)
	}
	addr, pfx := adv.IANA[0].Addresses[0].Address, adv.IAPD[0].Prefixes[0].Prefix
	rs = c.pppRaw(protoIP6, dhcpv6Over(peerLL, dhcpv6.TypeRequest, 6, client, dhcpv6.Option(dhcpv6.OptServerID, adv.ServerID),
		dhcpv6.IAOption(dhcpv6.OptIANA, 5, 0, 0, dhcpv6.IAAddrOption(addr, 0, 0)), dhcpv6.IAOption(dhcpv6.OptIAPD, 7, 0, 0, dhcpv6.IAPrefixOption(pfx, 0, 0))))
	if len(rs) != 1 {
		t.Fatalf("request %s", describe(rs))
	}
	if m := serverDatagram(t, rs[0].raw); m.Type != dhcpv6.TypeReply || len(m.IANA) != 1 {
		t.Fatalf("reply %+v", m)
	}
	e := l.store.last(t).GetAddressing()
	sc, _ := l.context(t, c.key)
	if e.GetIpv6Address() != addr.String() || e.GetDelegatedPrefix() != pfx.String() || sc.GetDhcpv6().GetIaidNa() != 5 || sc.GetDhcpv6().GetIaidPd() != 7 {
		t.Fatalf("entity %+v record %+v", e, sc.GetDhcpv6())
	}
	rs = c.pppRaw(protoIP6, dhcpv6Over(peerLL, dhcpv6.TypeInfoRequest, 7, client))
	if len(rs) != 1 || l.fe.counted()["dhcpv6-replies"] != 2 {
		t.Fatalf("information-request %s %v", describe(rs), l.fe.counted())
	}
	if m := serverDatagram(t, rs[0].raw); m.Type != dhcpv6.TypeReply || len(m.IANA) != 0 {
		t.Fatalf("information reply %+v", m)
	}
	rs = c.pppRaw(protoIP6, dhcpv6Over(peerLL, dhcpv6.TypeDecline, 8, client, dhcpv6.Option(dhcpv6.OptServerID, adv.ServerID),
		dhcpv6.IAOption(dhcpv6.OptIANA, 5, 0, 0, dhcpv6.IAAddrOption(addr, 0, 0))))
	e = l.store.last(t).GetAddressing()
	if len(rs) != 1 || l.fe.counted()["dhcpv6-declines"] != 1 || e.GetIpv6Address() != "" || e.GetDelegatedPrefix() != pfx.String() {
		t.Fatalf("decline %s %v entity %+v", describe(rs), l.fe.counted(), e)
	}

	// A Reply whose Commit the store refuses: nothing leaves, nothing is
	// believed, the client's retransmit tries again.
	d := newClient(t, l, "ac-v6na", 2)
	_, ours = openDual(t, d)
	d.ppp(protoIPV6CP, packet{code: codeConfAck, id: ours.pkt.id, data: ours.pkt.data})
	d.ppp(protoIPV6CP, packet{code: codeConfReq, id: d.ident(), data: encodeOptions([]option{{typ: ipv6cpInterfaceID, data: peerID(2)}})})
	l.store.err = errInject
	duid2 := []byte{0, 3, 0, 1, 2, 0, 0, 0, 0, 2}
	rs = d.pppRaw(protoIP6, dhcpv6Over(net.ParseIP("fe80::200:ff:fe00:2"), dhcpv6.TypeSolicit, 9, dhcpv6.Option(dhcpv6.OptClientID, duid2), dhcpv6.Option(dhcpv6.OptRapidCommit, nil), dhcpv6.IAOption(dhcpv6.OptIAPD, 7, 0, 0)))
	if len(rs) != 0 || l.fe.counted()["install-failures"] != 1 {
		t.Fatalf("reply with the commit refused: %s %v", describe(rs), l.fe.counted())
	}
	l.store.err = nil
}

// rfc1661 5.7 (PP-41 at the edges): a session frame of a protocol the
// link does not speak draws a Protocol-Reject, and a Protocol-Reject
// the peer sends for a protocol we never offered is RXJ+ and changes
// nothing.
func TestUnknownProtocolIsRejectedAndAStrayProtocolRejectIsIgnored(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-v6", 1)
	openDual(t, c)
	rs := c.pppRaw(0x80fd, []byte{1, 1, 0, 4})
	if len(rs) != 1 || rs[0].ppp != protoLCP || rs[0].pkt.code != codeProtoRej || u16(rs[0].pkt.data) != 0x80fd || l.fe.counted()["protocol-rejects"] != 1 {
		t.Fatalf("unknown protocol: %s %v", describe(rs), l.fe.counted())
	}
	// Nothing is answered and LCP stays Opened, which the Echo-Reply
	// shows (rfc1661 5.8: Opened only).
	rs = c.ppp(protoLCP, packet{code: codeProtoRej, id: 9, data: append(be16(0x80fd), 1, 1, 0, 4)})
	echo := c.ppp(protoLCP, packet{code: codeEchoReq, id: 10, data: be32(c.magic)})
	if s := l.session(c.key); len(rs) != 0 || s == nil || len(echo) != 1 || echo[0].pkt.code != codeEchoRep {
		t.Fatalf("stray protocol-reject: %s, session %+v", describe(rs), s)
	}
}

// The pppoe-ipv6 verifier (ADR 0040 point 4, rfc9915 21.4 and 21.6,
// rfc4861 6.2.1): ipv6 enabled without a server-duid, lifetimes out of
// order and a router-lifetime below the interval are refused at commit
// by name; a profile with the leaves in order commits.
func TestIpv6ProfileVerifier(t *testing.T) {
	ds := start(t)
	ipv6Profile := func(config string) string {
		return `{"subscriber-management": {` + backing + `, "pppoe": {"profiles": {"profile": [{"config": {"name": "ppp-std", "ac-name": "vbng-lab"}, "ipv6": {"config": ` + config + `}}]}}}}`
	}
	for name, c := range map[string]struct{ config, want string }{
		"no duid":   {`{"enabled": true}`, "without a server-duid"},
		"lifetimes": {`{"enabled": true, "server-duid": "lab", "preferred-lifetime": 120, "valid-lifetime": 60}`, "exceeds valid-lifetime"},
		"ra":        {`{"enabled": true, "server-duid": "lab", "ra-interval": 600, "router-lifetime": 10}`, "neither zero nor at least ra-interval"},
	} {
		err := commit(t, ds, ipv6Profile(c.config))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
	if err := commit(t, ds, ipv6Profile(`{"enabled": true, "server-duid": "lab", "ra-interval": 600, "router-lifetime": 1800}`)); err != nil {
		t.Fatal(err)
	}
}

// design/subscriber-management.md precedence over PPP (rfc6911 3.2's
// local form): the local user's ipv6-dns-server list rides the in-band
// Reply ahead of the profile's dns-server.
func TestLocalUsersIpv6DnsRidesTheInBandReply(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-v6pap", 1)
	c.open()
	rs := c.papRequest("alice", "secret")
	if len(rs) != 3 || rs[0].pkt.code != papAck || rs[1].ppp != protoIPCP || rs[2].ppp != protoIPV6CP {
		t.Fatalf("pap ack %s", describe(rs))
	}
	c.ppp(protoIPV6CP, packet{code: codeConfAck, id: rs[2].pkt.id, data: rs[2].pkt.data})
	if rs = c.ppp(protoIPV6CP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: ipv6cpInterfaceID, data: peerID(1)}})}); len(rs) != 1 || rs[0].pkt.code != codeConfAck {
		t.Fatalf("install %s", describe(rs))
	}
	rs = c.pppRaw(protoIP6, dhcpv6Over(peerLL, dhcpv6.TypeInfoRequest, 2, dhcpv6.Option(dhcpv6.OptClientID, []byte{0, 3, 0, 1, 2, 0, 0, 0, 0, 1}), dhcpv6.Option(dhcpv6.OptORO, []byte{0, dhcpv6.OptDNSServers})))
	if len(rs) != 1 {
		t.Fatalf("information-request %s", describe(rs))
	}
	m := serverDatagram(t, rs[0].raw)
	if m.Type != dhcpv6.TypeReply || len(m.DNS) != 1 || !m.DNS[0].Equal(net.ParseIP("2001:db8::99")) {
		t.Fatalf("reply dns %v", m.DNS)
	}
}
