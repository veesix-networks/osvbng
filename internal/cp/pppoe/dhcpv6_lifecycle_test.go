// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pppoe

import (
	"net"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
)

// The lifecycle of the in-band DHCPv6 arms on a PPP link (vbng #601;
// ADR 0040's amendment of 2026-12-06).

var (
	lifecycleDUID = []byte{0, 3, 0, 1, 2, 0, 0, 0, 0, 1}
	lifecyclePeer = net.ParseIP("fe80::200:ff:fe00:1")
)

// openIPv6CP brings IPv6CP to Opened on a link whose LCP open drew our
// IPv6CP Configure-Request.
func openIPv6CP(t *testing.T, c *client, ours *reply) {
	t.Helper()
	c.ppp(protoIPV6CP, packet{code: codeConfAck, id: ours.pkt.id, data: ours.pkt.data})
	rs := c.ppp(protoIPV6CP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: ipv6cpInterfaceID, data: peerID(1)}})})
	if !hasControl(rs, protoIPV6CP, codeConfAck) || !c.l.session(c.key).link.IPv6Opened() {
		t.Fatalf("ipv6cp open: %s", describe(rs))
	}
}

// solicitPD binds an IA_PD by a Solicit with Rapid Commit and returns
// the Reply.
func solicitPD(t *testing.T, c *client, xid byte) *dhcpv6.Message {
	t.Helper()
	solicit := dhcpv6.Datagram(lifecyclePeer, dhcpv6.AllRelayAgentsAndServers, dhcpv6.ClientPort, dhcpv6.ServerPort,
		append(append(append([]byte{dhcpv6.TypeSolicit, 1, 2, xid}, dhcpv6.Option(dhcpv6.OptClientID, lifecycleDUID)...), dhcpv6.Option(dhcpv6.OptRapidCommit, nil)...), dhcpv6.IAOption(dhcpv6.OptIAPD, 7, 0, 0)...))
	rs := c.pppRaw(protoIP6, solicit)
	if len(rs) != 1 || rs[0].ppp != protoIP6 {
		t.Fatalf("solicit answered with %s", describe(rs))
	}
	m := serverDatagram(t, rs[0].raw)
	if m.Type != dhcpv6.TypeReply || len(m.IAPD) != 1 || len(m.IAPD[0].Prefixes) != 1 {
		t.Fatalf("reply %+v", m)
	}
	return m
}

// IPv6CP going down on its own releases every IPv6 arm in one step:
// the SLAAC prefix and the delegated prefix the in-band DHCPv6 bound
// leave the binding, the entity and the record together, with the
// DHCPv6 evidence, and IPv4 carries the link on. Before vbng #601 the
// delegated prefix stayed bound and installed with no next hop.
func TestIpv6cpDownReleasesTheDhcpv6ArmsWithTheSlaacPrefix(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-v6", 1)
	ipcpReq, ipv6cpReq := openDual(t, c)
	openIPv6CP(t, c, ipv6cpReq)
	c.ipcp(ipcpReq)
	solicitPD(t, c, 3)
	if e := l.store.last(t); e.GetAddressing().GetDelegatedPrefix() == "" || e.GetAddressing().GetSlaacPrefix() == "" || e.GetAddressing().GetIpv4Address() == "" {
		t.Fatalf("entity before ipv6cp closed %+v", e.GetAddressing())
	}
	applied := len(l.store.entities)

	rs := c.ppp(protoIPV6CP, packet{code: codeTermReq, id: 0x21})
	if !hasControl(rs, protoIPV6CP, codeTermAck) {
		t.Fatalf("ipv6cp terminate-ack: %s", describe(rs))
	}
	// One Commit: the entity loses both prefixes, the next hop and the
	// RA in the same apply.
	e := l.store.last(t)
	if len(l.store.entities) != applied+1 || len(l.store.deletions) != 0 ||
		e.GetAddressing().GetDelegatedPrefix() != "" || e.GetAddressing().GetSlaacPrefix() != "" || e.GetAddressing().GetIpv6NextHop() != "" || e.GetIpv6Ra() != nil ||
		e.GetAddressing().GetIpv4Address() != "10.1.1.10" {
		t.Fatalf("after ipv6cp closed: %d applies since, %d deletions, entity %+v ra %v", len(l.store.entities)-applied, len(l.store.deletions), e.GetAddressing(), e.GetIpv6Ra())
	}
	if bind, held := l.alloc.Lookup(c.key); !held || bind.PD != nil || bind.NA != nil || bind.SLAAC != nil || bind.Address == nil {
		t.Fatalf("binding after ipv6cp closed: held %v %+v", held, bind)
	}
	sc, _ := l.context(t, c.key)
	if sc.GetDhcpv6() != nil || sc.GetDelegatedPrefix() != "" || sc.GetSlaacPrefix() != "" || sc.GetPppoe().GetIpv6CpOpened() || sc.GetIpv4Address() == "" {
		t.Fatalf("record after ipv6cp closed %+v", sc)
	}
	// A later Commit of the link (IPv6CP opened again, once the
	// Stopping one has finished: rfc1661 4.1, Stopped and a
	// Configure-Request) writes no evidence back: the session keeps no
	// copy of it.
	l.now = l.now.Add(4 * time.Second)
	l.fe.Tick(l.now)
	rs = c.ppp(protoIPV6CP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: ipv6cpInterfaceID, data: peerID(1)}})})
	if !hasControl(rs, protoIPV6CP, codeConfAck) {
		t.Fatalf("ipv6cp opened again: %s", describe(rs))
	}
	if sc, _ = l.context(t, c.key); sc.GetDhcpv6() != nil || sc.GetSlaacPrefix() == "" || sc.GetDelegatedPrefix() != "" {
		t.Fatalf("record after ipv6cp opened again %+v", sc)
	}
}

// A Release of the last bound arm leaves the PPP link up (rfc1661 3.7;
// ADR 0040's amendment of 2026-12-06): a link addressed by DHCPv6 alone
// whose client restarts and releases is re-asserted with no address,
// its evidence cleared, and the client's next Solicit is served on the
// same session. The expiry of the last arm's lease is the same: the
// link is not its leases. Before vbng #601 both ended the session.
func TestTheLastDhcpv6ArmReleasedOrExpiredLeavesTheLinkUp(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-v6noslaac", 1)
	_, ipv6cpReq := openDual(t, c)
	openIPv6CP(t, c, ipv6cpReq)
	m := solicitPD(t, c, 3)
	prefix := m.IAPD[0].Prefixes[0].Prefix
	bind, _ := l.alloc.Lookup(c.key)
	if bind.PD == nil || !bind.PD.Bound || bind.SLAAC != nil || (bind.Address != nil && bind.Bound) {
		t.Fatalf("the delegated prefix is not the link's one bound arm: %+v", bind)
	}
	sc, _ := l.context(t, c.key)
	if sc.GetDhcpv6().GetIaidPd() != 7 || sc.GetDelegatedPrefix() == "" {
		t.Fatalf("record after the reply %+v", sc)
	}

	release := dhcpv6.Datagram(lifecyclePeer, dhcpv6.AllRelayAgentsAndServers, dhcpv6.ClientPort, dhcpv6.ServerPort,
		append(append(append([]byte{dhcpv6.TypeRelease, 1, 2, 4}, dhcpv6.Option(dhcpv6.OptClientID, lifecycleDUID)...), dhcpv6.Option(dhcpv6.OptServerID, m.ServerID)...),
			dhcpv6.IAOption(dhcpv6.OptIAPD, 7, 0, 0, dhcpv6.IAPrefixOption(prefix, 0, 0))...))
	rs := c.pppRaw(protoIP6, release)
	s := l.session(c.key)
	if len(rs) != 1 || rs[0].ppp != protoIP6 || s == nil || !s.v6Installed || len(l.store.deletions) != 0 {
		t.Fatalf("after the release of the last arm: %s, session %+v, %d deletions", describe(rs), s, len(l.store.deletions))
	}
	// The entity keeps the link's IPv6 (the next hop, the RA whose flag
	// starts the peer's DHCPv6 again) and holds no address.
	e := l.store.last(t)
	if e.GetAddressing().GetDelegatedPrefix() != "" || e.GetIpv6Ra() == nil {
		t.Fatalf("entity after the release %+v ra %v", e.GetAddressing(), e.GetIpv6Ra())
	}
	if sc, _ = l.context(t, c.key); sc == nil || sc.GetDhcpv6() != nil || sc.GetDelegatedPrefix() != "" || !sc.GetPppoe().GetIpv6CpOpened() {
		t.Fatalf("record after the release %+v", sc)
	}
	// LCP is still Opened (rfc1661 5.8: an Echo-Reply in Opened only).
	if rs = c.ppp(protoLCP, packet{code: codeEchoReq, id: 10, data: be32(c.magic)}); len(rs) != 1 || rs[0].pkt.code != codeEchoRep {
		t.Fatalf("echo after the release: %s", describe(rs))
	}

	// The client solicits again on the same link.
	m = solicitPD(t, c, 5)
	e = l.store.last(t)
	if sc, _ = l.context(t, c.key); e.GetAddressing().GetDelegatedPrefix() == "" || sc.GetDhcpv6().GetIaidPd() != 7 || sc.GetDelegatedPrefix() == "" {
		t.Fatalf("after the second solicit: entity %+v record %+v", e.GetAddressing(), sc)
	}

	// The lease runs out with no Renew: the arm goes by the core's
	// timer, which no frontend runs, and the link stays as well.
	l.now = l.now.Add(time.Duration(m.IAPD[0].Prefixes[0].Valid+1) * time.Second)
	if ended := l.p.Tick(l.now); ended != 0 {
		t.Fatalf("%d sessions ended at the expiry of the link's last lease", ended)
	}
	e = l.store.last(t)
	if l.session(c.key) == nil || len(l.store.deletions) != 0 || e.GetAddressing().GetDelegatedPrefix() != "" {
		t.Fatalf("after the expiry: session %v, %d deletions, entity %+v", l.session(c.key) != nil, len(l.store.deletions), e.GetAddressing())
	}
	if sc, _ = l.context(t, c.key); sc == nil || sc.GetDhcpv6() != nil || sc.GetDelegatedPrefix() != "" {
		t.Fatalf("record after the expiry %+v", sc)
	}
}

// A session rebuilt under a profile whose ipv6 was disabled while the
// CP was away runs no IPv6CP, so its IPv6 arms go at the rebuild as
// at an IPv6CP that went down: no later event of the link would take
// them, and before vbng #601 the delegated prefix stayed installed
// until its lease ran out.
func TestARebuiltSessionWhoseProfileLostIpv6ReleasesItsIpv6Arms(t *testing.T) {
	first := rig(t)
	c := newClient(t, first, "ac-v6", 1)
	ipcpReq, ipv6cpReq := openDual(t, c)
	openIPv6CP(t, c, ipv6cpReq)
	c.ipcp(ipcpReq)
	solicitPD(t, c, 3)
	if err := commit(t, first.ds, `{"subscriber-management": {"pppoe": {"profiles": {"profile": [{"config": {"name": "v6"}, "ipv6": {"config": {"enabled": false}}}]}}}}`); err != nil {
		t.Fatal(err)
	}

	second := rigOver(t, first.ds, first.j, first.redisSrv.Addr(), first.store)
	c.l = second
	// Any frame of the session rebuilds it: an LCP Echo-Request.
	if rs := c.ppp(protoLCP, packet{code: codeEchoReq, id: 10, data: be32(c.magic)}); len(rs) != 1 || rs[0].pkt.code != codeEchoRep {
		t.Fatalf("echo after the restart: %s", describe(rs))
	}
	s := second.session(c.key)
	if s == nil || s.v6Installed || !s.v4Installed {
		t.Fatalf("rebuilt session %+v", s)
	}
	if bind, held := second.alloc.Lookup(c.key); !held || bind.PD != nil || bind.SLAAC != nil || bind.Address == nil {
		t.Fatalf("binding after the rebuild: held %v %+v", held, bind)
	}
	e := second.store.last(t)
	if e.GetAddressing().GetDelegatedPrefix() != "" || e.GetAddressing().GetSlaacPrefix() != "" || e.GetIpv6Ra() != nil || e.GetAddressing().GetIpv4Address() == "" || len(second.store.deletions) != 0 {
		t.Fatalf("entity after the rebuild %+v ra %v", e.GetAddressing(), e.GetIpv6Ra())
	}
	if sc, _ := second.context(t, c.key); sc.GetDhcpv6() != nil || sc.GetDelegatedPrefix() != "" || sc.GetPppoe().GetIpv6CpOpened() {
		t.Fatalf("record after the rebuild %+v", sc)
	}
}

// A Commit that fails at a Reply leaves no evidence behind (vbng #601):
// the journal refuses the record, nothing is answered (RS-2) and the
// record is as it was, on the journal and in the core's memory, so the
// client's retransmission is written before it is answered. Once the
// client released what it was given, the link's next Commit of its own
// (IPCP opening) writes no DHCPv6 evidence, which before named the DUID
// and the IAID of the frontend's stale copy.
func TestAFailedDhcpv6CommitLeavesNoEvidenceForTheNextCommit(t *testing.T) {
	l, fj := rigFlaky(t)
	c := newClient(t, l, "ac-v6", 1)
	ipcpReq, ipv6cpReq := openDual(t, c)
	openIPv6CP(t, c, ipv6cpReq)
	before, _ := l.context(t, c.key)

	fj.failKind = journalv1.Kind_KIND_SESSION_CONTEXT
	failures := l.fe.counted()["install-failures"]
	rs := c.pppRaw(protoIP6, dhcpv6Over(lifecyclePeer, dhcpv6.TypeSolicit, 3, dhcpv6.Option(dhcpv6.OptClientID, lifecycleDUID), dhcpv6.Option(dhcpv6.OptRapidCommit, nil), dhcpv6.IAOption(dhcpv6.OptIAPD, 7, 0, 0)))
	if len(rs) != 0 || l.fe.counted()["install-failures"] != failures+1 {
		t.Fatalf("a reply left with the record refused: %s %v", describe(rs), l.fe.counted())
	}
	fj.failKind = journalv1.Kind_KIND_UNSPECIFIED
	if sc, _ := l.context(t, c.key); !proto.Equal(sc, before) {
		t.Fatalf("the record changed at a Commit that failed: %+v, was %+v", sc, before)
	}
	// The client's retransmission is written before it is answered:
	// the core's memory was not left holding the refused rewrite, so
	// this Commit is a change and the journal takes it (RS-2).
	rs = c.pppRaw(protoIP6, dhcpv6Over(lifecyclePeer, dhcpv6.TypeSolicit, 3, dhcpv6.Option(dhcpv6.OptClientID, lifecycleDUID), dhcpv6.Option(dhcpv6.OptRapidCommit, nil), dhcpv6.IAOption(dhcpv6.OptIAPD, 7, 0, 0)))
	if len(rs) != 1 {
		t.Fatalf("the retransmission was not answered: %s", describe(rs))
	}
	if sc, _ := l.context(t, c.key); sc.GetDhcpv6().GetIaidPd() != 7 || sc.GetDelegatedPrefix() == "" {
		t.Fatalf("the retransmission was answered on a record the journal does not hold: %+v", sc)
	}
	// The client releases what it was given; IPCP's Commit is then one
	// with no DHCPv6 arm.
	m := serverDatagram(t, rs[0].raw)
	c.pppRaw(protoIP6, dhcpv6Over(lifecyclePeer, dhcpv6.TypeRelease, 4, dhcpv6.Option(dhcpv6.OptClientID, lifecycleDUID), dhcpv6.Option(dhcpv6.OptServerID, m.ServerID),
		dhcpv6.IAOption(dhcpv6.OptIAPD, 7, 0, 0, dhcpv6.IAPrefixOption(m.IAPD[0].Prefixes[0].Prefix, 0, 0))))
	if bind, _ := l.alloc.Lookup(c.key); bind.PD != nil || l.session(c.key) == nil {
		t.Fatalf("after the release: binding %+v, session %v", bind, l.session(c.key) != nil)
	}
	if _, final := c.ipcp(ipcpReq); len(final) != 1 || final[0].pkt.code != codeConfAck {
		t.Fatalf("ipcp after the failed reply: %s", describe(final))
	}
	if sc, _ := l.context(t, c.key); sc.GetDhcpv6() != nil || sc.GetDelegatedPrefix() != "" || sc.GetIpv4Address() == "" {
		t.Fatalf("record after the link's next Commit %+v", sc)
	}
}

// rfc1661 4.3, a good Configure-Request in Opened: This-Layer-Down, a
// new Configure-Request and the ack. The layer's arms go at tld (the
// delegated prefix with them, so the peer's DHCPv6 starts over), and
// the link is programmed again before our ack leaves: a SLAAC prefix,
// the next hop and the RA, with the session installed throughout.
// Before vbng #601 the install ran ahead of the tld, found the layer
// installed and did nothing, and the tld then took the prefix: the ack
// left on a link with no IPv6 programmed.
func TestAnIpv6cpRenegotiationProgramsTheLinkAgainBeforeTheAck(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-v6", 1)
	ipcpReq, ipv6cpReq := openDual(t, c)
	openIPv6CP(t, c, ipv6cpReq)
	c.ipcp(ipcpReq)
	solicitPD(t, c, 3)

	rs := c.ppp(protoIPV6CP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: ipv6cpInterfaceID, data: peerID(1)}})})
	if !hasControl(rs, protoIPV6CP, codeConfAck) || !hasControl(rs, protoIPV6CP, codeConfReq) {
		t.Fatalf("renegotiation answered with %s", describe(rs))
	}
	s := l.session(c.key)
	e := l.store.last(t)
	if s == nil || !s.v6Installed || e.GetAddressing().GetSlaacPrefix() == "" || e.GetIpv6Ra() == nil || e.GetAddressing().GetDelegatedPrefix() != "" ||
		e.GetAddressing().GetIpv4Address() == "" || len(l.store.deletions) != 0 {
		t.Fatalf("after the renegotiation: session %+v, entity %+v ra %v", s, e.GetAddressing(), e.GetIpv6Ra())
	}
	for _, r := range rs {
		if r.ppp == protoIPV6CP && r.pkt.code == codeConfReq {
			c.ppp(protoIPV6CP, packet{code: codeConfAck, id: r.pkt.id, data: r.pkt.data})
		}
	}
	if !l.session(c.key).link.IPv6Opened() {
		t.Fatal("ipv6cp not opened again")
	}
	if sc, _ := l.context(t, c.key); !sc.GetPppoe().GetIpv6CpOpened() || sc.GetSlaacPrefix() == "" || sc.GetDhcpv6() != nil {
		t.Fatalf("record after the renegotiation %+v", sc)
	}
	// The peer's DHCPv6 starts over on the renegotiated link.
	solicitPD(t, c, 5)
	if e := l.store.last(t); e.GetAddressing().GetDelegatedPrefix() == "" || e.GetAddressing().GetIpv6NextHop() == "" {
		t.Fatalf("entity after the second solicit %+v", e.GetAddressing())
	}
}

// rfc1661 4.3 and 4.4 across an LCP renegotiation: the NCPs go Down
// with LCP and the session keeps its addressing while the link is out
// of the Network phase (the ending would need it for the Stop). The
// peer then reopens IPCP and Protocol-Rejects our IPv6CP (rfc1661
// 5.7, RXJ- in Req-Sent: tlf): IPv6CP finishes, the link stays on
// IPv4, and the IPv6 arms the renegotiation left, the SLAAC prefix and
// the delegated prefix, are released there (vbng #601), where before
// they stayed bound and installed with IPv6CP closed. The same finish
// on the Restart timer's Max-Configure is vbng #621.
func TestAnIpv6cpThatNeverReopensAfterAnLcpRenegotiationReleasesItsArms(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-v6", 1)
	ipcpReq, ipv6cpReq := openDual(t, c)
	openIPv6CP(t, c, ipv6cpReq)
	c.ipcp(ipcpReq)
	solicitPD(t, c, 3)

	// The peer renegotiates LCP (4.3 RCR+ in Opened): our request and
	// ack, then the peer acks ours and LCP is Opened again.
	rs := c.ppp(protoLCP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: optMRU, data: be16(pppoeMRU)}, {typ: optMagic, data: be32(c.magic)}})})
	var ours *reply
	for _, r := range rs {
		if r.ppp == protoLCP && r.pkt.code == codeConfReq {
			ours = r
		}
	}
	if ours == nil || !hasControl(rs, protoLCP, codeConfAck) {
		t.Fatalf("lcp renegotiation answered with %s", describe(rs))
	}
	if bind, _ := l.alloc.Lookup(c.key); bind.SLAAC == nil || bind.PD == nil {
		t.Fatalf("the renegotiation released the arms before the link left the network phase for good: %+v", bind)
	}
	rs = c.ppp(protoLCP, packet{code: codeConfAck, id: ours.pkt.id, data: ours.pkt.data})
	var ipcp2 *reply
	for _, r := range rs {
		if r.ppp == protoIPCP && r.pkt.code == codeConfReq {
			ipcp2 = r
		}
	}
	if ipcp2 == nil || !hasControl(rs, protoIPV6CP, codeConfReq) {
		t.Fatalf("the network phase again: %s", describe(rs))
	}
	c.ipcp(ipcp2)

	c.ppp(protoLCP, packet{code: codeProtoRej, id: c.ident(), data: append(be16(protoIPV6CP), 1, 1, 0, 4)})
	s := l.session(c.key)
	if s == nil || s.v6Installed || !s.v4Installed || len(l.store.deletions) != 0 {
		t.Fatalf("after ipv6cp finished: session %+v, %d deletions", s, len(l.store.deletions))
	}
	if bind, _ := l.alloc.Lookup(c.key); bind.SLAAC != nil || bind.PD != nil || bind.NA != nil || bind.Address == nil {
		t.Fatalf("binding after ipv6cp finished %+v", bind)
	}
	e := l.store.last(t)
	if e.GetAddressing().GetSlaacPrefix() != "" || e.GetAddressing().GetDelegatedPrefix() != "" || e.GetIpv6Ra() != nil || e.GetAddressing().GetIpv4Address() == "" {
		t.Fatalf("entity after ipv6cp finished %+v ra %v", e.GetAddressing(), e.GetIpv6Ra())
	}
	if sc, _ := l.context(t, c.key); sc.GetPppoe().GetIpv6CpOpened() || sc.GetDhcpv6() != nil {
		t.Fatalf("record after ipv6cp finished %+v", sc)
	}
}
