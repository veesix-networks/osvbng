// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"errors"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// SLA-9: the prefix the link advertises is the entity's own option,
// held to what an RA may carry whatever the session's addressing says
// of the same prefix; and a probe is refused by name when its target
// is not the subscriber's link-local or its numbers are outside what
// the plugin's fields hold.
func TestASlaacLinkIsRefusedByWhatItsOptionAndProbeSay(t *testing.T) {
	d, _ := withSlaac(t)
	d.mu.Lock()
	d.caps.Srg.NdProbe = true
	d.mu.Unlock()
	option := func(prefix string) *upv1.Entity {
		e := slaacSession("2001:db8:7::/64", 7200, 3600)
		e.GetIpoeSession().Slaac.Prefix = prefix
		return e
	}
	mustFail(t, d.ApplyEntity("ipoe_session", "sess-1", option("2001:db8:7::/56")), "slaac: prefix \"2001:db8:7::/56\" is not a /64")
	mustFail(t, d.ApplyEntity("ipoe_session", "sess-1", option("10.0.0.0/24")), "slaac: prefix \"10.0.0.0/24\" is not an IPv6 prefix")

	global := rsSession(30, 3)
	global.GetIpoeSession().Addressing.Ipv6NextHop = "2001:db8::7"
	mustFail(t, d.ApplyEntity("ipoe_session", "sess-1", global), "neighbor_probe needs the subscriber's link-local")
	mustFail(t, d.ApplyEntity("ipoe_session", "sess-1", rsSession(70000, 3)), "interval 70000 s and max missed 3 are outside")
	mustFail(t, d.ApplyEntity("ipoe_session", "sess-1", rsSession(30, 300)), "interval 30 s and max missed 300 are outside")
}

// AIV-4 (ADR 0129 point 4): a session on a circuit that matches any
// inner tag has its link only from a bng_srg that tells two lines of
// one MAC apart, refused by the capability's name otherwise.
func TestALinesLinkNeedsAPluginThatTellsLinesApart(t *testing.T) {
	d, _ := withLines(t, labRA())
	d.mu.Lock()
	d.caps.Srg.RaLinkInnerVlan = false
	d.mu.Unlock()
	mustFail(t, d.ApplyEntity("ipoe_session", "sess-1", lineSession("sess-1", "10.1.1.10", "2001:db8:1::10", 200)), "no ra_link_inner_vlan capability")
}

// Rule 12 with ADR 0036 point 5: a link the plugin refuses is the
// entity's error, at the link's add, at its delete when the prefix
// leaves, and at each step of a circuit's change under its sessions;
// the registry keeps what the plugin still holds, so the next apply
// asks again.
func TestASlaacLinkThePluginRefusesIsTheEntitysError(t *testing.T) {
	d, api := withSlaac(t)
	api.failNext = "srg ra 101 ether"
	mustFail(t, d.ApplyEntity("ipoe_session", "sess-1", slaacSession("2001:db8:7::/64", 7200, 3600)), "ipoe_session sess-1: slaac link")
	if _, held := d.circuits.slaacLinkOf("sess-1"); held {
		t.Fatal("a refused link is held")
	}
	mustApply(t, d, "ipoe_session", "sess-1", slaacSession("2001:db8:7::/64", 7200, 3600))

	api.failNext = "srg ra 101 ether"
	mustFail(t, d.ApplyEntity("ipoe_session", "sess-1", slaacSession("", 0, 0)), "ipoe_session sess-1: slaac link")
	if _, held := d.circuits.slaacLinkOf("sess-1"); !held {
		t.Fatal("a link whose delete was refused is forgotten")
	}
	mustApply(t, d, "ipoe_session", "sess-1", slaacSession("2001:db8:7::/64", 7200, 3600))

	// The circuit's parameters change and the link's re-apply is
	// refused; then the circuit stops advertising and the last RA is.
	ra := labRA()
	ra.HopLimit = 32
	api.failNext = "srg ra 101 ether"
	mustFail(t, d.ApplyEntity("attachment_circuit", "ac-1", raCircuit(ra)), "slaac link")
	api.failNext = "srg ra 101 ether"
	mustFail(t, d.ApplyEntity("attachment_circuit", "ac-1", raCircuit(nil)), "ipoe_session sess-1: slaac link")
}

// A session with no prefix and no IPv6 route has no link to look for
// in the plugin, and one a link is held for is not looked for either:
// neither costs a call.
func TestNoLinkIsLookedForWhereNoneCanBe(t *testing.T) {
	d, api := withSlaac(t)
	plain := slaacSession("", 0, 0)
	mustApply(t, d, "ipoe_session", "sess-1", plain)
	assertCalls(t, api.calls, []string{"ipoe add client=02:00:00:00:00:07 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=10.1.1.10 table=0"})

	mustApply(t, d, "ipoe_session", "sess-1", slaacSession("2001:db8:7::/64", 7200, 3600))
	s, _ := d.circuits.sessionByID("sess-1")
	api.calls = nil
	d.dropUnheldSlaacLink(context.Background(), api, s)
	assertCalls(t, api.calls, nil)

	// An adopted session whose link the plugin never had: the delete is
	// refused, which is the answer looked for, and the entity applies.
	adopted := *s
	adopted.ID, adopted.ACID, adopted.Srg, adopted.SchedulerProfile = "", "", "", ""
	d.circuits.deleteSession("sess-1")
	d.circuits.deleteSlaacLink("sess-1")
	d.circuits.putOrphan(&adopted)
	api.failNext = "srg ra 101 ether"
	mustApply(t, d, "ipoe_session", "sess-1", plain)

	// An adopted session with no IPv6 route never had a link: none is
	// looked for.
	routeless := adopted
	routeless.FramedRoutes = ""
	d.circuits.deleteSession("sess-1")
	d.circuits.putOrphan(&routeless)
	api.calls = nil
	mustApply(t, d, "ipoe_session", "sess-1", plain)
	for _, c := range api.calls {
		if strings.HasPrefix(c, "srg ra ") {
			t.Fatalf("a link was looked for: %q", api.calls)
		}
	}
}

// AIV-4 and RST-5 under a circuit's change: the sessions of a circuit
// of many lines gain their links when it starts to advertise, a
// refusal there is the circuit's error, and a session a Router
// Solicitation started keeps its probe on the link the change rewrote.
func TestACircuitsChangeReachesItsSessionsLinks(t *testing.T) {
	d, api := withLines(t, nil)
	mustApply(t, d, "ipoe_session", "sess-1", lineSession("sess-1", "10.1.1.10", "2001:db8:1::10", 200))
	api.failNext = "srg ra 101 ether"
	mustFail(t, d.ApplyEntity("attachment_circuit", "ac-1", lineCircuit(labRA())), "slaac link")
	mustApply(t, d, "attachment_circuit", "ac-1", lineCircuit(labRA()))
	if _, held := d.circuits.slaacLinkOf("sess-1"); !held {
		t.Fatal("the line's session has no link on a circuit that advertises")
	}

	d, api = withSlaac(t)
	d.mu.Lock()
	d.caps.Srg.NdProbe, d.caps.Srg.RsPunt = true, true
	d.mu.Unlock()
	mustApply(t, d, "ipoe_session", "sess-1", rsSession(30, 3))
	ra := labRA()
	ra.HopLimit = 32
	api.calls = nil
	mustApply(t, d, "attachment_circuit", "ac-1", raCircuit(ra))
	if link := one(t, api.calls, slaacLnk); !strings.Contains(link, " hop=32 ") || !strings.HasSuffix(link, " probe=fe80::ff:fe00:7/30s/3") {
		t.Fatalf("the link after the circuit's change: %q", link)
	}
}

// RST-6: the plugin's reports reach the CP through the watch; with no
// watch the driver says so and runs, and with nobody to tell, a report
// is counted and goes no further.
func TestTheUnreachableWatchHandsItsReportsOver(t *testing.T) {
	d, api := withSlaac(t)
	mustApply(t, d, "ipoe_session", "sess-1", slaacSession("2001:db8:7::/64", 7200, 3600))
	got := make(chan *upv1.SessionEvent, 1)
	d.cfg.OnSessionEvent = func(e *upv1.SessionEvent) { got <- e }
	api.unreachable = make(chan srgUnreachable, 1)
	d.watchUnreachable(context.Background(), api)
	api.unreachable <- srgUnreachable{SwIfIndex: 101, ClientMAC: "02:00:00:00:00:07", InnerVlan: 200, Missed: 3}
	if e := <-got; e.GetSessionId() != "sess-1" || e.GetType() != upv1.SessionEvent_TYPE_KEEPALIVE_TIMEOUT {
		t.Fatalf("the event: %v", e)
	}
	close(api.unreachable)

	d.cfg.OnSessionEvent = nil
	before := d.eventsForwarded.Load()
	d.onUnreachable(srgUnreachable{SwIfIndex: 101, ClientMAC: "02:00:00:00:00:07", InnerVlan: 200, Missed: 3})
	if d.eventsForwarded.Load() != before+1 {
		t.Fatal("a report with nobody to tell was not counted")
	}
	api.watchErr = errors.New("no events here")
	d.watchUnreachable(context.Background(), api)
}

// osvbng #659 with rule 12: the links of a circuit's sessions leave
// before its sub-interface does, and a link's last RA or delete the
// plugin refuses is the circuit's error, with the session named; a
// session's own delete says the same of its link.
func TestALinkThatWillNotLeaveStopsWhatLeavesWithIt(t *testing.T) {
	d, api := withSlaac(t)
	mustApply(t, d, "ipoe_session", "sess-1", slaacSession("2001:db8:7::/64", 7200, 3600))
	api.failNext = slaacLnk + " del"
	mustFail(t, d.DeleteEntity("ipoe_session", "sess-1"), "ipoe_session sess-1: slaac link")
	api.failNext = slaacLnk + " interval="
	mustFail(t, d.DeleteEntity("attachment_circuit", "ac-1"), "attachment_circuit ac-1: slaac link of sess-1")
	api.failNext = slaacLnk + " del"
	mustFail(t, d.DeleteEntity("attachment_circuit", "ac-1"), "attachment_circuit ac-1: slaac link of sess-1")
	if _, held := d.circuits.slaacLinkOf("sess-1"); !held {
		t.Fatal("a link that did not leave is forgotten")
	}
	if err := d.DeleteEntity("attachment_circuit", "ac-1"); err != nil {
		t.Fatal(err)
	}
}

// RST-5 and SLA-9: a session a Router Solicitation started is named by
// its /64, which must be one, and a prefix is refused on a bng_ipoe
// that forwards no IPv6.
func TestASlaacPrefixNeedsAPluginAndAShapeThatCarryIt(t *testing.T) {
	d, _ := withSlaac(t)
	wide := rsSession(0, 0)
	wide.GetIpoeSession().Addressing.SlaacPrefix = "2001:db8:7::/56"
	mustFail(t, d.ApplyEntity("ipoe_session", "sess-1", wide), `ipoe_session sess-1: slaac prefix "2001:db8:7::/56" is not a /64`)
	d.mu.Lock()
	d.caps.Ipoe.IPv6 = false
	d.mu.Unlock()
	mustFail(t, d.ApplyEntity("ipoe_session", "sess-1", slaacSession("2001:db8:7::/64", 7200, 3600)), "a bng_ipoe that does not forward IPv6")
}
