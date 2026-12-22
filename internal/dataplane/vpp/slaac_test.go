// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// withSlaac is an IPv6 entity driver whose bng_srg takes an Ethernet
// link (api 1.9), on a circuit that advertises labRA.
func withSlaac(t *testing.T) (*Driver, *fakeAPI) {
	t.Helper()
	d, api := withIPv6(t)
	d.mu.Lock()
	d.caps.Srg.APIVersion = 1<<16 | 9
	d.caps.Srg.RaEtherLink = true
	d.mu.Unlock()
	if err := d.ApplyEntity("attachment_circuit", "ac-1", raCircuit(labRA())); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	return d, api
}

func slaacSession(prefix string, valid, preferred uint32) *upv1.Entity {
	s := &upv1.IpoeSession{Id: "sess-1", AcId: "ac-1", ClientMac: "02:00:00:00:00:07",
		Addressing: &upv1.SubscriberAddressing{Ipv4Address: "10.1.1.10", SlaacPrefix: prefix}}
	if prefix != "" {
		s.Slaac = &upv1.Ipv6RaPrefix{Prefix: prefix, Autonomous: true, ValidLifetimeSeconds: valid, PreferredLifetimeSeconds: preferred}
	}
	return &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: s}}
}

const (
	slaacAdd  = "ipoe add client=02:00:00:00:00:07 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=10.1.1.10 table=0 framed=2001:db8:7::/64"
	slaacLnk  = "srg ra 101 ether mac=02:00:00:00:00:07 tags=100/200/8100"
	slaacBody = " interval=600 lifetime=1800 hop=64 mtu=0 m=true o=true dns=[2001:db8::53] dnssl=036c6162076578616d706c6500 prefixes="
)

// SLA-3, SLA-6, SLA-7 (ADR 0104; rfc8273 section 4, rule 12): an IPoE session
// with a SLAAC prefix is one add whose routes carry the prefix, then
// one RA link to the subscriber alone with the circuit's parameters
// around that prefix (A set, L clear); the same entity again calls
// nothing; new lifetimes are one call on the link and none on the
// session; the prefix leaving is one add without it and the link's
// delete; the teardown deletes the link before the session.
func TestIpoeSlaacPrefixIsARouteAndALinkToTheOneSubscriber(t *testing.T) {
	d, api := withSlaac(t)
	if c := d.Capabilities(); !c.GetIpoeSlaac() {
		t.Fatal("ipoe_slaac not advertised with the ethernet link, ipv6 and framed routes")
	}
	mustApply(t, d, "ipoe_session", "sess-1", slaacSession("2001:db8:7::/64", 7200, 3600))
	assertCalls(t, api.calls, []string{
		slaacAdd,
		slaacLnk + slaacBody + "[{Prefix:2001:db8:7::/64 OnLink:false Autonomous:true Valid:7200 Preferred:3600}]",
	})
	api.calls = nil
	mustApply(t, d, "ipoe_session", "sess-1", slaacSession("2001:db8:7::/64", 7200, 3600))
	assertCalls(t, api.calls, nil)

	mustApply(t, d, "ipoe_session", "sess-1", slaacSession("2001:db8:7::/64", 3600, 1800))
	assertCalls(t, api.calls, []string{
		slaacLnk + slaacBody + "[{Prefix:2001:db8:7::/64 OnLink:false Autonomous:true Valid:3600 Preferred:1800}]",
	})

	// SLA-5 (rfc8273 section 5): a preferred lifetime the circuit's
	// interval would not keep alive has the link advertise at a third
	// of it; back to lifetimes the interval serves, the circuit's own.
	api.calls = nil
	mustApply(t, d, "ipoe_session", "sess-1", slaacSession("2001:db8:7::/64", 600, 300))
	assertCalls(t, api.calls, []string{
		slaacLnk + strings.Replace(slaacBody, "interval=600", "interval=100", 1) + "[{Prefix:2001:db8:7::/64 OnLink:false Autonomous:true Valid:600 Preferred:300}]",
	})
	api.calls = nil
	mustApply(t, d, "ipoe_session", "sess-1", slaacSession("2001:db8:7::/64", 3600, 1800))
	assertCalls(t, api.calls, []string{
		slaacLnk + slaacBody + "[{Prefix:2001:db8:7::/64 OnLink:false Autonomous:true Valid:3600 Preferred:1800}]",
	})

	// The circuit's own parameters change under the link: the circuit's
	// RA, then the link's, each once.
	api.calls = nil
	ra := labRA()
	ra.HopLimit = 32
	if err := d.ApplyEntity("attachment_circuit", "ac-1", raCircuit(ra)); err != nil {
		t.Fatal(err)
	}
	if n := len(api.calls); n != 2 || !strings.HasPrefix(api.calls[1], slaacLnk+" interval=600 lifetime=1800 hop=32 ") {
		t.Fatalf("the circuit's change: %q", api.calls)
	}

	// The prefix leaves: the add without the route, the link deleted.
	api.calls = nil
	mustApply(t, d, "ipoe_session", "sess-1", slaacSession("", 0, 0))
	assertCalls(t, api.calls, []string{
		"ipoe add client=02:00:00:00:00:07 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=10.1.1.10 table=0",
		slaacLnk + " del",
	})

	// Back, then the teardown: the link before the session.
	mustApply(t, d, "ipoe_session", "sess-1", slaacSession("2001:db8:7::/64", 7200, 3600))
	api.calls = nil
	if err := d.DeleteEntity("ipoe_session", "sess-1"); err != nil {
		t.Fatal(err)
	}
	if n := len(api.calls); n != 2 || api.calls[0] != slaacLnk+" del" || !strings.HasPrefix(api.calls[1], "ipoe del ") {
		t.Fatalf("teardown: %q", api.calls)
	}
	if _, held := d.circuits.slaacLinkOf("sess-1"); held {
		t.Fatal("the link outlived its session")
	}
}

// SLA-9: the prefix is refused by name where it cannot be advertised
// to one subscriber or is not what an RA may carry, and is routed
// without a link on a circuit that advertises nothing.
func TestIpoeSlaacRefusalsAndACircuitThatAdvertisesNothing(t *testing.T) {
	d, api := withSlaac(t)
	mustFail(t, d.ApplyEntity("ipoe_session", "sess-1", slaacSession("2001:db8:7::/56", 7200, 3600)), "not a /64")
	mustFail(t, d.ApplyEntity("ipoe_session", "sess-1", slaacSession("10.0.0.0/24", 7200, 3600)), "not an IPv6 prefix")
	mustFail(t, d.ApplyEntity("ipoe_session", "sess-1", slaacSession("2001:db8:7::/64", 1800, 3600)), "exceeds valid")
	d.mu.Lock()
	d.caps.Srg.RaEtherLink = false
	d.mu.Unlock()
	if d.Capabilities().GetIpoeSlaac() {
		t.Fatal("ipoe_slaac advertised without the ethernet link")
	}
	mustFail(t, d.ApplyEntity("ipoe_session", "sess-1", slaacSession("2001:db8:7::/64", 7200, 3600)), "ra_ether_link")
	d.mu.Lock()
	d.caps.Srg.RaEtherLink = true
	d.mu.Unlock()

	// The circuit loses its RA parameters: the session's prefix stays
	// routed and no link is asked for.
	if err := d.ApplyEntity("attachment_circuit", "ac-1", raCircuit(nil)); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteEntity("ipoe_session", "sess-1"); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	mustApply(t, d, "ipoe_session", "sess-1", slaacSession("2001:db8:7::/64", 7200, 3600))
	assertCalls(t, api.calls, []string{slaacAdd})
}

// SLA-7 (rule 12, ADR 0036 point 5): a session adopted after an agent
// restart has its routes in the plugin's dump and its RA link nowhere.
// The entity that claims it without a prefix leaves no link behind:
// the link's delete is tried, then the one add without the route. The
// entity that claims it with the prefix asks for the link again and
// deletes nothing.
func TestAnAdoptedSessionsSlaacLinkLeavesWithItsPrefix(t *testing.T) {
	d, api := withSlaac(t)
	mustApply(t, d, "ipoe_session", "sess-1", slaacSession("2001:db8:7::/64", 7200, 3600))
	held, _ := d.circuits.sessionByID("sess-1")
	adopted := *held
	adopted.ID, adopted.ACID, adopted.Srg, adopted.SchedulerProfile = "", "", "", ""

	restart := func() {
		d.circuits.deleteSession("sess-1")
		d.circuits.deleteSlaacLink("sess-1")
		o := adopted
		d.circuits.putOrphan(&o)
		api.calls = nil
	}

	restart()
	mustApply(t, d, "ipoe_session", "sess-1", slaacSession("2001:db8:7::/64", 7200, 3600))
	assertCalls(t, api.calls, []string{
		slaacLnk + slaacBody + "[{Prefix:2001:db8:7::/64 OnLink:false Autonomous:true Valid:7200 Preferred:3600}]",
	})

	restart()
	mustApply(t, d, "ipoe_session", "sess-1", slaacSession("", 0, 0))
	assertCalls(t, api.calls, []string{
		slaacLnk + " del",
		strings.TrimSuffix(slaacAdd, " framed=2001:db8:7::/64"),
	})
}

// rsSession is the entity of a session a Router Solicitation started
// (contract v0.22): no lease, the SLAAC prefix, the subscriber's
// link-local as the next hop and the neighbour probe.
func rsSession(interval, missed uint32) *upv1.Entity {
	s := &upv1.IpoeSession{Id: "sess-1", AcId: "ac-1", ClientMac: "02:00:00:00:00:07",
		Addressing: &upv1.SubscriberAddressing{SlaacPrefix: "2001:db8:7::/64", Ipv6NextHop: "fe80::ff:fe00:7"},
		Slaac:      &upv1.Ipv6RaPrefix{Prefix: "2001:db8:7::/64", Autonomous: true, ValidLifetimeSeconds: 7200, PreferredLifetimeSeconds: 3600}}
	if interval != 0 {
		s.NeighborProbe = &upv1.NeighborProbe{IntervalSeconds: interval, MaxMissed: missed}
	}
	return &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: s}}
}

// RST-5, RST-6 (ADR 0105; rule 12): a session with no lease is its
// prefix's route and a link that carries the probe of its subscriber's
// link-local; the same entity again calls nothing; a new interval is
// one call on the link; the plugin's report of that subscriber is the
// session's keepalive timeout, and one for a link this driver does not
// hold is counted and dropped.
func TestIpoeRsSessionIsProbedAndItsSilenceReported(t *testing.T) {
	d, api := withSlaac(t)
	d.mu.Lock()
	d.caps.Srg.NdProbe, d.caps.Srg.RsPunt = true, true
	d.caps.SupportedProtocols |= 1 << protoNDRS
	d.mu.Unlock()
	if c := d.Capabilities(); !c.GetIpoeRsTrigger() {
		t.Fatal("ipoe_rs_trigger not advertised with the rs punt, the probe and ipoe_slaac")
	}
	var got []*upv1.SessionEvent
	d.cfg.OnSessionEvent = func(e *upv1.SessionEvent) { got = append(got, e) }

	mustApply(t, d, "ipoe_session", "sess-1", rsSession(30, 3))
	// bng_ipoe names a session by an address or its delegated prefix:
	// with no lease the /64 is programmed as the prefix delegated to
	// the subscriber, by its link-local.
	if n := len(api.calls); n != 3 || !strings.HasPrefix(api.calls[0], "ipoe add client=02:00:00:00:00:07 ") ||
		!strings.HasSuffix(api.calls[0], " pd=2001:db8:7::/64 ll=fe80::ff:fe00:7") ||
		!strings.HasPrefix(api.calls[1], "srg ra-listener 101 mac=02:00:00:00:00:07 ") ||
		!strings.HasPrefix(api.calls[2], slaacLnk+" ") || !strings.HasSuffix(api.calls[2], " probe=fe80::ff:fe00:7/30s/3") {
		t.Fatalf("the install: %q", api.calls)
	}
	api.calls = nil
	mustApply(t, d, "ipoe_session", "sess-1", rsSession(30, 3))
	assertCalls(t, api.calls, nil)
	mustApply(t, d, "ipoe_session", "sess-1", rsSession(10, 3))
	if n := len(api.calls); n != 1 || !strings.HasSuffix(api.calls[0], " probe=fe80::ff:fe00:7/10s/3") {
		t.Fatalf("a new interval: %q", api.calls)
	}

	d.onUnreachable(srgUnreachable{SwIfIndex: 101, ClientMAC: "02:00:00:00:00:07", InnerVlan: 200, Missed: 3})
	d.onUnreachable(srgUnreachable{SwIfIndex: 101, ClientMAC: "02:00:00:00:00:99", InnerVlan: 200, Missed: 3})
	// The same MAC on another line is another subscriber (ADR 0129).
	d.onUnreachable(srgUnreachable{SwIfIndex: 101, ClientMAC: "02:00:00:00:00:07", InnerVlan: 201, Missed: 3})
	if len(got) != 1 || got[0].GetSessionId() != "sess-1" || got[0].GetType() != upv1.SessionEvent_TYPE_KEEPALIVE_TIMEOUT {
		t.Fatalf("events %v", got)
	}
	if d.eventsUnknown.Load() != 2 {
		t.Fatalf("%d events for unknown links", d.eventsUnknown.Load())
	}

	// A probe needs a prefix's link and a plugin that probes.
	bad := rsSession(30, 3)
	bad.GetIpoeSession().Slaac = nil
	bad.GetIpoeSession().Addressing.SlaacPrefix = ""
	bad.GetIpoeSession().Addressing.Ipv4Address = "10.1.1.10"
	mustFail(t, d.ApplyEntity("ipoe_session", "sess-2", bad), "neighbor_probe without a slaac prefix")
	d.mu.Lock()
	d.caps.Srg.NdProbe = false
	d.mu.Unlock()
	mustFail(t, d.ApplyEntity("ipoe_session", "sess-1", rsSession(5, 3)), "nd_probe")
}

// osvbng #659 (rule 12): a circuit deleted under a session that has an
// RA link takes the link out first, while its sw_if_index still names
// an interface, and the session's own delete afterwards is the
// session alone. Left to the session, the link's delete named a
// deleted interface, bng_srg refused it and the sweep failed for good.
func TestACircuitDeletedUnderASessionTakesItsSlaacLinkFirst(t *testing.T) {
	d, api := withSlaac(t)
	mustApply(t, d, "ipoe_session", "sess-1", slaacSession("2001:db8:7::/64", 7200, 3600))
	api.calls = nil
	if err := d.DeleteEntity("attachment_circuit", "ac-1"); err != nil {
		t.Fatal(err)
	}
	link, subif := -1, -1
	for i, c := range api.calls {
		if strings.HasPrefix(c, slaacLnk) {
			link = i
		}
		if strings.HasPrefix(c, "delete_subif ") {
			subif = i
		}
	}
	if link < 0 || subif < 0 || link > subif {
		t.Fatalf("the link's delete at %d, the sub-interface's at %d: %q", link, subif, api.calls)
	}
	api.calls = nil
	if err := d.DeleteEntity("ipoe_session", "sess-1"); err != nil {
		t.Fatal(err)
	}
	for _, c := range api.calls {
		if strings.HasPrefix(c, slaacLnk) {
			t.Fatalf("the session's delete named the link again: %q", api.calls)
		}
	}
}
