// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"testing"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
)

// The lifecycle of the in-band DHCPv6 arms on an LNS session's link
// (vbng #601; ADR 0040's amendment of 2026-12-06), as the pppoe
// frontend's dhcpv6_lifecycle_test.go proves it for a PPPoE link.

var lifecycleClient = dhcpv6.Option(dhcpv6.OptClientID, []byte{0, 3, 0, 1, 2, 0, 0, 0, 0, 9})

// bindBoth binds an IA_NA and an IA_PD on the session by Solicit and
// Request and returns the Reply.
func bindBoth(t *testing.T, p *pppPeer, xid byte) *dhcpv6.Message {
	t.Helper()
	p.dhcpv6(peerLinkLocal, dhcpv6.TypeSolicit, xid, lifecycleClient, ia(dhcpv6.OptIANA, 5), ia(dhcpv6.OptIAPD, 7))
	adv := p.answer("the Advertise")
	if adv.Type != dhcpv6.TypeAdvertise || len(adv.IANA) != 1 || len(adv.IANA[0].Addresses) != 1 || len(adv.IAPD) != 1 || len(adv.IAPD[0].Prefixes) != 1 {
		t.Fatalf("the Advertise %+v", adv)
	}
	p.dhcpv6(peerLinkLocal, dhcpv6.TypeRequest, xid+1, lifecycleClient, dhcpv6.Option(dhcpv6.OptServerID, adv.ServerID),
		ia(dhcpv6.OptIANA, 5, dhcpv6.IAAddrOption(adv.IANA[0].Addresses[0].Address, 0, 0)), ia(dhcpv6.OptIAPD, 7, dhcpv6.IAPrefixOption(adv.IAPD[0].Prefixes[0].Prefix, 0, 0)))
	rep := p.answer("the Reply")
	if rep.Type != dhcpv6.TypeReply || len(rep.IANA) != 1 || len(rep.IAPD) != 1 {
		t.Fatalf("the Reply %+v", rep)
	}
	return rep
}

// IPv6CP going down on its own releases every IPv6 arm in one step:
// the SLAAC prefix, the IA_NA address and the delegated prefix leave
// the binding, the entity and the record together, with the DHCPv6
// evidence, and IPv4 carries the link on. Before vbng #601 the address
// and the delegated prefix stayed bound and installed with no next
// hop.
func TestIpv6cpDownReleasesTheDhcpv6ArmsOfAnLnsSession(t *testing.T) {
	st := newLnsStation(t, lnsWorld(), lnsPools)
	_, p := v6Session(st, 0x7001)
	bindBoth(t, p, 1)
	if b := st.binding(p.key); b.NA == nil || b.PD == nil || b.SLAAC == nil || b.Address == nil {
		t.Fatalf("the binding before IPv6CP closed %+v", b)
	}

	p.send(pppIPV6CP, termReq, 3, nil)
	p.want("the IPv6CP Terminate-Ack", pppIPV6CP, termAck)
	if b := st.binding(p.key); b.NA != nil || b.PD != nil || b.SLAAC != nil || b.Address == nil || !b.Bound {
		t.Fatalf("the binding after IPv6CP closed %+v", b)
	}
	e := st.plane.l2tpSession(p.entity)
	if ad := e.GetAddressing(); ad.GetIpv6Address() != "" || ad.GetDelegatedPrefix() != "" || ad.GetSlaacPrefix() != "" || ad.GetIpv6NextHop() != "" || ad.GetIpv4Address() == "" || e.GetIpv6Ra() != nil {
		t.Fatalf("the entity after IPv6CP closed %+v", e)
	}
	sc := st.record(p.key)
	if sc.GetDhcpv6() != nil || sc.GetIpv6Address() != "" || sc.GetDelegatedPrefix() != "" || sc.GetSlaacPrefix() != "" || sc.GetPpp().GetIpv6CpOpened() || sc.GetIpv4Address() == "" {
		t.Fatalf("the record after IPv6CP closed %+v", sc)
	}
	if st.lnsFe.held(p.entity) == nil {
		t.Fatal("the session ended with IPv4 still bound")
	}
	p.echo(9)
	p.want("the Echo-Reply of the link that lost its IPv6", lcp, echoRep)
}

// A Release of the last bound arms leaves the link up (rfc1661 3.7;
// ADR 0040's amendment of 2026-12-06): a session addressed by DHCPv6
// alone (ADR 0087 point 23), whose client restarts and releases, is
// re-asserted with no address and its evidence cleared, and the
// client's next Solicit is served on the same session. The expiry of
// the last lease is the same. Before vbng #601 both ended the session
// with a CDN.
func TestTheLastDhcpv6ArmsReleasedOrExpiredLeaveTheLnsSessionUp(t *testing.T) {
	st := newLnsStation(t, lnsWorld(), lnsPools)
	st.remove("/subscriber-management/subscriber-profiles/subscriber-profile[name=homes]/config/slaac-pool")
	a := st.lac(lacA, 0x5001)
	a.open()
	p := st.dial(a, 0x7001)
	p.lcpUp()
	p.chap("alice", "pw")
	p.want("our IPCP Configure-Request", pppIPCP, confReq)
	p.send(lcp, protoRej, 1, []byte{0x80, 0x21, confReq, 1, 0, 4})
	p.ipv6cpUp()
	rep := bindBoth(t, p, 1)
	if b := st.binding(p.key); b.NA == nil || !b.NA.Bound || b.PD == nil || !b.PD.Bound || b.SLAAC != nil || (b.Address != nil && b.Bound) {
		t.Fatalf("the DHCPv6 arms are not the session's only bound arms: %+v", b)
	}
	addr, pfx := rep.IANA[0].Addresses[0].Address, rep.IAPD[0].Prefixes[0].Prefix
	server := dhcpv6.Option(dhcpv6.OptServerID, rep.ServerID)

	p.dhcpv6(peerLinkLocal, dhcpv6.TypeRelease, 4, lifecycleClient, server, ia(dhcpv6.OptIANA, 5, dhcpv6.IAAddrOption(addr, 0, 0)), ia(dhcpv6.OptIAPD, 7, dhcpv6.IAPrefixOption(pfx, 0, 0)))
	if rel := p.answer("the Release's Reply"); rel.Type != dhcpv6.TypeReply || st.counter("dhcpv6-releases") != 1 {
		t.Fatalf("the Release's Reply %+v; releases %d", rel, st.counter("dhcpv6-releases"))
	}
	e := st.plane.l2tpSession(p.entity)
	if s := st.lnsFe.held(p.entity); s == nil || !s.v6Installed || e == nil || e.GetAddressing().GetIpv6Address() != "" || e.GetAddressing().GetDelegatedPrefix() != "" || e.GetIpv6Ra() == nil {
		t.Fatalf("after the Release of the last arms: session %+v, entity %+v", s, e)
	}
	if sc := st.record(p.key); sc == nil || sc.GetDhcpv6() != nil || sc.GetIpv6Address() != "" || sc.GetDelegatedPrefix() != "" || !sc.GetPpp().GetIpv6CpOpened() {
		t.Fatalf("the record after the Release %+v", sc)
	}
	p.echo(9)
	p.want("the Echo-Reply of a link with no address", lcp, echoRep)

	// The client solicits again on the same session.
	rep = bindBoth(t, p, 6)
	e = st.plane.l2tpSession(p.entity)
	if sc := st.record(p.key); e.GetAddressing().GetIpv6Address() == "" || e.GetAddressing().GetDelegatedPrefix() == "" || sc.GetDhcpv6().GetIaidNa() != 5 || sc.GetDhcpv6().GetIaidPd() != 7 {
		t.Fatalf("after the second exchange: entity %+v, record %+v", e, sc)
	}

	// The leases run out with no Renew: the arms go by the core's timer
	// and the link stays as well.
	st.advance(time.Duration(rep.IANA[0].Addresses[0].Valid+1) * time.Second)
	if ended := st.pipe.Tick(st.now()); ended != 0 {
		t.Fatalf("%d sessions ended at the expiry of the link's last leases", ended)
	}
	e = st.plane.l2tpSession(p.entity)
	if st.lnsFe.held(p.entity) == nil || e == nil || e.GetAddressing().GetIpv6Address() != "" || e.GetAddressing().GetDelegatedPrefix() != "" {
		t.Fatalf("after the expiry: held %v, entity %+v", st.lnsFe.held(p.entity) != nil, e)
	}
	if sc := st.record(p.key); sc == nil || sc.GetDhcpv6() != nil {
		t.Fatalf("the record after the expiry %+v", sc)
	}
}
