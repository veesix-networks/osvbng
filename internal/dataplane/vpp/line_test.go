// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// withLines is a driver whose plugins hold a session to its line, on a
// circuit that matches any inner tag of S-VLAN 100 and advertises ra.
func withLines(t *testing.T, ra *upv1.Ipv6Ra) (*Driver, *fakeAPI) {
	t.Helper()
	d, api := withIPv6(t)
	d.mu.Lock()
	d.caps.Srg.RaEtherLink, d.caps.Srg.RaLinkInnerVlan = true, true
	d.caps.Ipoe.AnyInnerVlan = true
	d.mu.Unlock()
	mustApply(t, d, "attachment_circuit", "ac-1", lineCircuit(ra))
	api.calls = nil
	return d, api
}

func lineCircuit(ra *upv1.Ipv6Ra) *upv1.Entity {
	e := raCircuit(ra)
	e.GetAttachmentCircuit().GetVlan().InnerVlan = 0
	e.GetAttachmentCircuit().GetVlan().InnerVlanAny = true
	return e
}

func lineSession(id, ip4, ip6 string, cvlan uint32) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{Id: id, AcId: "ac-1", ClientMac: "02:00:00:00:00:07", InnerVlan: cvlan,
		Addressing: &upv1.SubscriberAddressing{Ipv4Address: ip4, Ipv6Address: ip6, Ipv6NextHop: "fe80::ff:fe00:7"}}}}
}

// one asserts exactly one call has the prefix and returns it.
func one(t *testing.T, calls []string, prefix string) string {
	t.Helper()
	var out []string
	for _, c := range calls {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	if len(out) != 1 {
		t.Fatalf("%d calls %q in %q", len(out), prefix, calls)
	}
	return out[0]
}

// AIV-2, AIV-4 (ADR 0129 points 2 and 4): two sessions of one MAC on two
// lines of one circuit are two adds, each with its own inner tag, and
// each has an RA link with the circuit's parameters on its tags instead
// of being a listener of a multicast that has none to leave with. A
// re-assert calls nothing, and a session's end takes its own link.
func TestSessionsOfACircuitOfManyLinesHaveTheirOwnTagsAndRA(t *testing.T) {
	d, api := withLines(t, labRA())
	if !d.Capabilities().GetAnyInnerVlan() {
		t.Fatal("any_inner_vlan not advertised")
	}
	a, b := lineSession("sess-a", "10.1.1.10", "2001:db8:2::10", 10), lineSession("sess-b", "10.1.1.11", "2001:db8:2::11", 11)
	for _, e := range []*upv1.Entity{a, b} {
		mustApply(t, d, "ipoe_session", e.GetIpoeSession().GetId(), e)
	}
	for _, tags := range []string{"tags=100/10/", "tags=100/11/"} {
		add, link := 0, 0
		for _, c := range api.calls {
			if strings.HasPrefix(c, "ipoe add ") && strings.Contains(c, tags) {
				add++
			}
			if strings.HasPrefix(c, "srg ra 101 ether mac=02:00:00:00:00:07 "+tags) && strings.Contains(c, " lifetime=1800 ") {
				link++
			}
		}
		if add != 1 || link != 1 {
			t.Fatalf("%s: %d adds and %d links in %q", tags, add, link, api.calls)
		}
	}
	if len(api.calls) != 4 {
		t.Fatalf("calls %q", api.calls)
	}
	api.calls = nil
	mustApply(t, d, "ipoe_session", "sess-a", a)
	assertCalls(t, api.calls, nil)
	if err := d.DeleteEntity("ipoe_session", "sess-a"); err != nil {
		t.Fatal(err)
	}
	if c := one(t, api.calls, "srg ra 101 ether "); !strings.Contains(c, "tags=100/10/") || !strings.HasSuffix(c, " del") {
		t.Fatalf("the link of the session that ended: %q", c)
	}
	if _, held := d.circuits.slaacLinkOf("sess-b"); !held {
		t.Fatal("the other line's link went with it")
	}
}

// AIV-4, AIV-6 (rfc4861 6.2.5): the links follow the circuit's RA
// parameters. A circuit that stops advertising tells each line with a
// Router Lifetime of zero before the link goes; one that starts gives
// its sessions their links.
func TestTheLinesOfACircuitFollowItsRA(t *testing.T) {
	d, api := withLines(t, labRA())
	mustApply(t, d, "ipoe_session", "sess-a", lineSession("sess-a", "", "2001:db8:2::10", 10))
	ra := labRA()
	ra.RouterLifetimeSeconds = 9000
	api.calls = nil
	mustApply(t, d, "attachment_circuit", "ac-1", lineCircuit(ra))
	if c := one(t, api.calls, "srg ra 101 ether "); !strings.Contains(c, " lifetime=9000 ") {
		t.Fatalf("a change of the circuit's: %q", c)
	}
	api.calls = nil
	mustApply(t, d, "attachment_circuit", "ac-1", lineCircuit(nil))
	var links []string
	for _, c := range api.calls {
		if strings.HasPrefix(c, "srg ra 101 ether ") {
			links = append(links, c)
		}
	}
	if len(links) != 2 || !strings.Contains(links[0], " lifetime=0 ") || !strings.HasSuffix(links[1], " del") {
		t.Fatalf("a circuit that stops: %q", links)
	}
	api.calls = nil
	mustApply(t, d, "attachment_circuit", "ac-1", lineCircuit(labRA()))
	if c := one(t, api.calls, "srg ra 101 ether "); !strings.Contains(c, "tags=100/10/") || !strings.Contains(c, " lifetime=1800 ") {
		t.Fatalf("a circuit that starts again: %q", c)
	}
}

// Rule 12: a session adopted after an agent restart keeps its link. The
// plugin holds it already, so the one call sets what is there and none
// deletes it; another session at the same addresses, on another line,
// takes the old line's link out.
func TestAnAdoptedLineKeepsItsLink(t *testing.T) {
	d, api := withLines(t, labRA())
	mustApply(t, d, "ipoe_session", "sess-a", lineSession("sess-a", "10.1.1.10", "2001:db8:2::10", 10))
	held, _ := d.circuits.sessionByID("sess-a")
	adopted := *held
	adopted.ID, adopted.ACID, adopted.Srg, adopted.SchedulerProfile = "", "", "", ""
	d.circuits.deleteSession("sess-a")
	d.circuits.deleteSlaacLink("sess-a")
	d.circuits.putOrphan(&adopted)
	api.calls = nil
	mustApply(t, d, "ipoe_session", "sess-a", lineSession("sess-a", "10.1.1.10", "2001:db8:2::10", 10))
	if len(api.calls) != 1 || strings.HasSuffix(one(t, api.calls, "srg ra 101 ether "), " del") {
		t.Fatalf("the claim: %q", api.calls)
	}
}

// AIV-8 at the driver, the last line behind the CP's gate: a session on
// such a circuit that names no line, or on a plugin that would hold it
// to none, is refused by name, for both access protocols; and the
// capability is said only when every plugin has its part.
func TestASessionWithoutItsLineIsRefused(t *testing.T) {
	d, _ := withLines(t, nil)
	mustFail(t, d.ApplyEntity("ipoe_session", "s", lineSession("s", "10.1.1.10", "", 0)), "matches any inner tag and the session's inner_vlan is 0")
	d.mu.Lock()
	d.caps.Pppoe = &PppoeCapabilities{APIVersion: 2<<16 | 3, IPv4: true, Replace: true}
	d.mu.Unlock()
	if d.Capabilities().GetAnyInnerVlan() {
		t.Fatal("any_inner_vlan advertised with a bng_pppoe that lacks it")
	}
	ppp := pppoeEntity("p", func(s *upv1.PppoeSession) { s.InnerVlan = 10 })
	mustFail(t, d.ApplyEntity("pppoe_session", "p", ppp), "matches any inner tag on a bng_pppoe that holds no session to one")
	d.mu.Lock()
	d.caps.Pppoe.AnyInnerVlan = true
	d.mu.Unlock()
	if !d.Capabilities().GetAnyInnerVlan() {
		t.Fatal("any_inner_vlan not advertised with both plugins")
	}
	mustApply(t, d, "pppoe_session", "p", ppp)
	d.mu.Lock()
	d.caps.Srg.RaLinkInnerVlan = false
	d.mu.Unlock()
	if d.Capabilities().GetAnyInnerVlan() {
		t.Fatal("any_inner_vlan advertised with a bng_srg that tells no two lines apart")
	}
}
