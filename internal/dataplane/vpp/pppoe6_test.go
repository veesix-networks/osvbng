// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"go.fd.io/govpp/api"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_pppoe"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_srg"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/ethernet_types"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/ip_types"
)

// withPppoe6 is an entity driver whose bng_pppoe forwards IPv6 and
// whose bng_srg has the ND half (ADR 0041 amendment point 1).
func withPppoe6(t *testing.T) (*Driver, *fakeAPI) {
	t.Helper()
	d, api := withPppoe(t)
	d.mu.Lock()
	d.caps.Pppoe.IPv6 = true
	d.caps.Srg = &SrgCapabilities{APIVersion: 1<<16 | 2, ArpResponder: true, NaResponder: true, RaSender: true, MaxGroups: 4096}
	d.mu.Unlock()
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION)); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	return d, api
}

// linkRA is the RA a dual-stack PPP link carries (design/
// pppoe-and-radius.md "IPv6 over PPP"): the SLAAC /64 with A set and
// L clear, M clear (no IA_NA source), O set.
func linkRA() *upv1.Ipv6Ra {
	return &upv1.Ipv6Ra{MaxIntervalSeconds: 6, RouterLifetimeSeconds: 18, HopLimit: 64, Other: true,
		DnsServers: []string{"2001:db8::53"}, DnsSearch: []string{"lab.example"},
		Prefixes: []*upv1.Ipv6RaPrefix{{Prefix: "2001:db8:3:1::/64", Autonomous: true, ValidLifetimeSeconds: 120, PreferredLifetimeSeconds: 60}}}
}

func dualStack(s *upv1.PppoeSession) {
	s.Addressing.SlaacPrefix = "2001:db8:3:1::/64"
	s.Addressing.DelegatedPrefix = "2001:db8:300:100::/56"
	s.Addressing.Ipv6NextHop = "fe80::1"
	s.Ipv6Ra = linkRA()
}

const (
	pppoe6Add = "pppoe add id=42 client=02:00:00:00:00:07 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=10.1.1.10 slaac=2001:db8:3:1::/64 pd=2001:db8:300:100::/56 ip6= ll=fe80::1 table=0 mtu=1492 echo={Enabled:true Interval:30 MaxMissed:3 TxMagic:7 RxMagic:9}"
	linkRAAdd = "srg ra 101 sess=42 mac=02:00:00:00:00:07 tags=100/200/8100 interval=6 lifetime=18 hop=64 mtu=0 m=false o=true dns=[2001:db8::53] dnssl=036c6162076578616d706c6500 prefixes=[{Prefix:2001:db8:3:1::/64 OnLink:false Autonomous:true Valid:120 Preferred:60}]"
	linkRADel = "srg ra 101 sess=42 mac=02:00:00:00:00:07 tags=100/200/8100 del"
)

// PP-98, PP-100 and the ADR 0041 amendment at the driver: a dual-stack
// session is one plugin line with the SLAAC /64, the delegated prefix
// and the peer's link-local, then the link's RA framed in the session
// with the prefix option; a re-assert programs nothing; a change of
// the RA alone applies in place; a change of a member is a delete and
// an add with the RA removed first and set again after; the delete
// removes the RA before the session; a v6-only session is accepted
// with no IPv4; the counters carry both families.
func TestPppoeSessionProgramsTheIpv6MembersAndTheLinkRa(t *testing.T) {
	d, api := withPppoe6(t)
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1", dualStack)); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{pppoe6Add, linkRAAdd})
	s, ok := d.circuits.pppoeByID("sess-1")
	if !ok || s.RA == nil || len(s.RA.Prefixes) != 1 || s.SLAAC != "2001:db8:3:1::/64" {
		t.Fatalf("session record %+v", s)
	}

	api.calls = nil
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1", dualStack)); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)

	// The profile's interval changed: the RA alone, in place.
	api.calls = nil
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1", dualStack, func(s *upv1.PppoeSession) {
		s.Ipv6Ra.MaxIntervalSeconds, s.Ipv6Ra.RouterLifetimeSeconds = 10, 30
	})); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{strings.Replace(linkRAAdd, "interval=6 lifetime=18", "interval=10 lifetime=30", 1)})

	// The DHCPv6 Reply bound a delegated prefix of another length: the
	// session line changes in the one add and the link's RA, which
	// does not carry the delegated prefix, is untouched (ADR 0047; it
	// was the RA's delete, the session's delete and add, and the RA's
	// add, which restarted the burst).
	api.calls = nil
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1", dualStack, func(s *upv1.PppoeSession) {
		s.Ipv6Ra.MaxIntervalSeconds, s.Ipv6Ra.RouterLifetimeSeconds = 10, 30
		s.Addressing.DelegatedPrefix = "2001:db8:300::/48"
	})); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{strings.Replace(pppoe6Add, "pd=2001:db8:300:100::/56", "pd=2001:db8:300::/48", 1)})

	// The IPv6 half went (IPv6CP closed): the session narrows to IPv4
	// in the one add, then the RA is removed with the members.
	api.calls = nil
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{pppoeAdd, linkRADel})
	if s, _ := d.circuits.pppoeByID("sess-1"); s.RA != nil {
		t.Fatal("an IPv4-only session kept an RA")
	}

	api.calls = nil
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1", dualStack)); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	if err := d.DeleteEntity("pppoe_session", "sess-1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{linkRADel, "pppoe del id=42 client=02:00:00:00:00:07"})

	// IPv6-only: an IPv4-only peer's mirror image (rfc5072 with no
	// IPCP), programmed with no IPv4 address.
	api.calls = nil
	if err := d.ApplyEntity("pppoe_session", "sess-6", pppoeEntity("sess-6", dualStack, func(s *upv1.PppoeSession) {
		s.Addressing.Ipv4Address = ""
	})); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{strings.Replace(pppoe6Add, "ip=10.1.1.10 ", "ip= ", 1), linkRAAdd})

	api.pppoeCounters = []pppoeCounters{{SessionID: 42, ClientMAC: "02:00:00:00:00:07", RxPackets: 10, RxBytes: 1000,
		TxPackets: 20, TxBytes: 2000, Rx6Packets: 30, Rx6Bytes: 3000, Tx6Packets: 40, Tx6Bytes: 4000}}
	c, ok := sessionCounters(d, "pppoe_session", "sess-6")
	if !ok || c.GetIpv4RxPackets() != 10 || c.GetIpv6RxPackets() != 30 || c.GetIpv6RxBytes() != 3000 ||
		c.GetIpv6TxPackets() != 40 || c.GetIpv6TxBytes() != 4000 {
		t.Fatalf("counters %+v %v", c, ok)
	}
}

// renderRA for a link checks each prefix as rfc4861 4.6.2 and rfc4862
// 5.5.3 bound it; the circuit's refusal of any prefix stands (ADR 0041
// point 3, TestRaPrefixesAreRefusedUntilSlaac).
func TestLinkRaPrefixesAreChecked(t *testing.T) {
	d, _ := withPppoe6(t)
	for name, c := range map[string]struct {
		edit func(*upv1.Ipv6RaPrefix)
		want string
	}{
		"not ipv6":        {func(p *upv1.Ipv6RaPrefix) { p.Prefix = "10.0.0.0/8" }, "not an IPv6 prefix"},
		"garbage":         {func(p *upv1.Ipv6RaPrefix) { p.Prefix = "nope" }, "not an IPv6 prefix"},
		"autonomous /56":  {func(p *upv1.Ipv6RaPrefix) { p.Prefix = "2001:db8:3::/56" }, "not a /64"},
		"preferred>valid": {func(p *upv1.Ipv6RaPrefix) { p.PreferredLifetimeSeconds = 121 }, "exceeds valid"},
	} {
		err := d.ApplyEntity("pppoe_session", "s", pppoeEntity("s", dualStack, func(s *upv1.PppoeSession) {
			c.edit(s.Ipv6Ra.Prefixes[0])
		}))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
	mustFail(t, d.ApplyEntity("pppoe_session", "s", pppoeEntity("s", dualStack, func(s *upv1.PppoeSession) {
		s.Ipv6Ra.Prefixes = make([]*upv1.Ipv6RaPrefix, 5)
	})), "at most 4")
	// A non-autonomous prefix of another length is the option's own
	// business (L only): accepted.
	if err := d.ApplyEntity("pppoe_session", "s", pppoeEntity("s", dualStack, func(s *upv1.PppoeSession) {
		s.Ipv6Ra.Prefixes = append(s.Ipv6Ra.Prefixes, &upv1.Ipv6RaPrefix{Prefix: "2001:db8:300:100::/56", OnLink: true, ValidLifetimeSeconds: 120})
	})); err != nil {
		t.Fatal(err)
	}
}

// A link RA the plugin refuses is the entity's error; the session line
// stays and the record carries no RA, so the next re-assert retries
// the RA alone (never believed, never rewritten).
func TestLinkRaFailureIsRetriedByTheReassert(t *testing.T) {
	d, api := withPppoe6(t)
	api.failNext = "srg ra 101 sess=42"
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1", dualStack)); err == nil || !strings.Contains(err.Error(), "pppoe_session sess-1: link ra") {
		t.Fatalf("ra refusal: %v", err)
	}
	s, ok := d.circuits.pppoeByID("sess-1")
	if !ok || s.RA != nil {
		t.Fatalf("session after the refused ra: %+v %v", s, ok)
	}
	api.calls = nil
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1", dualStack)); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{linkRAAdd})
	// The RA's removal failing keeps the session (nothing half torn).
	api.failNext = "srg ra 101 sess=42"
	if err := d.DeleteEntity("pppoe_session", "sess-1"); err == nil || !strings.Contains(err.Error(), "link ra") {
		t.Fatalf("ra removal refused: %v", err)
	}
	if _, ok := d.circuits.pppoeByID("sess-1"); !ok {
		t.Fatal("session forgotten with its line still programmed")
	}
}

// An adopted session with its IPv6 members is claimed by the entity
// that names it without a rewrite (UPS-12); the link's RA is not in
// the plugin's dump, so it is asserted on the claim.
func TestPppoeAdoptionClaimsTheIpv6MembersAndAssertsTheRa(t *testing.T) {
	d := New(slog.Default(), Config{HostPorts: map[string]string{"eth1": "access0"}}, nil)
	api := stagedDataplane(t)
	api.pppoeSessions = []pppoeDetail{{SessionID: 42, ClientMAC: "02:00:00:00:00:07", LocalMAC: "02:fe:00:00:00:01",
		EncapSwIfIndex: 5, Outer: 100, Inner: 200, TPID: 0x8100, IPv4: "10.1.1.10", SLAAC: "2001:db8:3:1::/64",
		DelegatedPrefix: "2001:db8:300:100::/56", LinkLocal: "fe80::1", MTU: 1492,
		Echo: pppoeEcho{Enabled: true, Interval: 30, MaxMissed: 3, TxMagic: 7, RxMagic: 9}}}
	d.mu.Lock()
	d.client = api
	d.caps.Pppoe = &PppoeCapabilities{APIVersion: 1<<16 | 1, LcpEchoOffload: true, IPv4: true, IPv6: true}
	d.caps.Srg = &SrgCapabilities{APIVersion: 1<<16 | 2, NaResponder: true, RaSender: true}
	d.mu.Unlock()
	if _, err := d.adopt(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1", dualStack)); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{strings.Replace(linkRAAdd, "srg ra 101", "srg ra 5", 1)})
}

// The contract's one ipv6 bit is the conjunction of the loaded session
// plugins' answers (ADR 0042 point 5 and its amendment): a box whose
// bng_pppoe does not forward IPv6 advertises none even when bng_ipoe
// does, and a PPPoE-only box advertises bng_pppoe's answer.
func TestIpv6IsAdvertisedWhenEverySessionPluginForwardsIt(t *testing.T) {
	d, _ := newEntityDriver(t)
	if d.Capabilities().GetIpv6() {
		t.Fatal("ipv6 advertised with no session plugin")
	}
	d.mu.Lock()
	d.caps.Pppoe = &PppoeCapabilities{APIVersion: 1<<16 | 1, IPv4: true, IPv6: true}
	d.mu.Unlock()
	if !d.Capabilities().GetIpv6() {
		t.Fatal("ipv6 not advertised by a pppoe-only box whose plugin forwards it")
	}
	d.mu.Lock()
	d.caps.Ipoe = ipoeCaps()
	d.mu.Unlock()
	if d.Capabilities().GetIpv6() {
		t.Fatal("ipv6 advertised with bng_ipoe answering false")
	}
	d.mu.Lock()
	d.caps.Ipoe.IPv6, d.caps.Pppoe.IPv6 = true, false
	d.mu.Unlock()
	if d.Capabilities().GetIpv6() {
		t.Fatal("ipv6 advertised with bng_pppoe answering false")
	}
	d.mu.Lock()
	d.caps.Pppoe.IPv6 = true
	d.mu.Unlock()
	if !d.Capabilities().GetIpv6() {
		t.Fatal("ipv6 not advertised with both plugins answering true")
	}
}

// The dump's IPv6 members read back as the add gave them (the plugin's
// zero values as ""), so an adopted dual-stack session compares equal
// to its entity; the link's RA encodes the Prefix Information option
// with the L and A bits (rfc4861 4.6.2) at their positions; two
// parameter sets differing only in a prefix are not equal.
func TestPppoeDumpAndLinkRaEncodeTheIpv6Members(t *testing.T) {
	ctx := context.Background()
	slaac, _ := ip_types.ParseIP6Prefix("2001:db8:3:1::/64")
	pd, _ := ip_types.ParseIP6Prefix("2001:db8:300:100::/56")
	addr, _ := ip_types.ParseIP6Address("2001:db8:2::10")
	ll, _ := ip_types.ParseIP6Address("fe80::1")
	mac := ethernet_types.MacAddress{2, 0, 0, 0, 0, 7}
	msgs := []api.Message{&bng_pppoe.BngPppoeSessionDetails{
		SessionID: 42, ClientMac: mac, LocalMac: ethernet_types.MacAddress{2, 0xfe, 0, 0, 0, 1}, EncapSwIfIndex: 5,
		OuterVlan: 100, InnerVlan: 200, OuterTpid: 0x8100, SlaacPrefix: slaac, DelegatedPrefix: pd, ClientIP6: addr, ClientLl: ll,
		PppMtu: 1492, Rx6Packets: 3, Tx6Bytes: 400,
	}}
	sessions, err := newGovppClient(&fakeConn{stream: fakeStream{msgs: msgs}}).PppoeSessionDump(ctx)
	if err != nil || len(sessions) != 1 || sessions[0].IPv4 != "" || sessions[0].SLAAC != "2001:db8:3:1::/64" ||
		sessions[0].DelegatedPrefix != "2001:db8:300:100::/56" || sessions[0].IPv6 != "2001:db8:2::10" || sessions[0].LinkLocal != "fe80::1" {
		t.Fatalf("dump %+v %v", sessions, err)
	}
	counters, err := newGovppClient(&fakeConn{stream: fakeStream{msgs: msgs}}).PppoeSessionCounters(ctx, []uint32{0})
	if err != nil || len(counters) != 1 || counters[0].Rx6Packets != 3 || counters[0].Tx6Bytes != 400 {
		t.Fatalf("counters %+v %v", counters, err)
	}

	var sent *bng_srg.BngSrgRaConfig
	conn := &fakeConn{reply: func(req, _ api.Message) {
		if m, ok := req.(*bng_srg.BngSrgRaConfig); ok {
			sent = m
		}
	}}
	if err := newGovppClient(conn).SrgRaConfig(ctx, raTarget{swIfIndex: 5, sessionID: 42, clientMAC: "02:00:00:00:00:07"},
		&raParams{MaxInterval: 6, Prefixes: []raPrefix{{Prefix: "2001:db8:3:1::/64", OnLink: true, Autonomous: true, Valid: 120, Preferred: 60},
			{Prefix: "2001:db8:300:100::/56", OnLink: true, Valid: 120}}}, true); err != nil {
		t.Fatal(err)
	}
	if sent == nil || sent.NPrefixes != 2 || sent.PrefixFlags[0] != 0xc0 || sent.PrefixFlags[1] != 0x80 ||
		sent.PrefixValid[0] != 120 || sent.PrefixPreferred[0] != 60 || sent.Prefix[1].Len != 56 || sent.PppoeSessionID != 42 {
		t.Fatalf("ra config sent %+v", sent)
	}

	a := &raParams{MaxInterval: 6, Prefixes: []raPrefix{{Prefix: "2001:db8:3:1::/64", Autonomous: true}}}
	b := &raParams{MaxInterval: 6, Prefixes: []raPrefix{{Prefix: "2001:db8:3:2::/64", Autonomous: true}}}
	if raEqual(a, b) || !raEqual(a, a) {
		t.Fatal("prefix lists compared wrongly")
	}
}
