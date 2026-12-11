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
