// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_pppoe"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/ip_types"
)

func mustPrefix(t *testing.T, s string) ip_types.Prefix {
	t.Helper()
	p, err := ip_types.ParsePrefix(s)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// FR-7 at the driver (ADR 0038 point 4; rfc2865 5.22, rfc3162 2.5): the
// entity's framed routes ride the one add in canonical form (masked,
// sorted, so the Accept's order is no change), a re-assert programs
// nothing, a changed list is the one add in place, the delete is the
// session's.
func TestIpoeSessionCarriesFramedRoutes(t *testing.T) {
	d, api := withIpoe(t)
	mustApply(t, d, "attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4))
	api.calls = nil
	sess := &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: "sess-1", AcId: "ac-1", ClientMac: "02:00:00:00:00:07",
		Addressing: &upv1.SubscriberAddressing{Ipv4Address: "10.1.1.10",
			FramedRoutes: []string{"192.0.2.0/24", "10.1.3.5/26", "2001:db8:3::/48"}},
	}}}
	mustApply(t, d, "ipoe_session", "sess-1", sess)
	const add = "ipoe add client=02:00:00:00:00:07 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=10.1.1.10 table=0 framed=10.1.3.0/26,192.0.2.0/24,2001:db8:3::/48"
	assertCalls(t, api.calls, []string{add})

	api.calls = nil
	sess.GetIpoeSession().GetAddressing().FramedRoutes = []string{"2001:db8:3::/48", "192.0.2.0/24", "10.1.3.0/26"}
	mustApply(t, d, "ipoe_session", "sess-1", sess)
	assertCalls(t, api.calls, nil)

	sess.GetIpoeSession().GetAddressing().FramedRoutes = []string{"192.0.2.0/24"}
	mustApply(t, d, "ipoe_session", "sess-1", sess)
	assertCalls(t, api.calls, []string{
		"ipoe add client=02:00:00:00:00:07 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=10.1.1.10 table=0 framed=192.0.2.0/24"})

	api.calls = nil
	if err := d.DeleteEntity("ipoe_session", "sess-1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"ipoe del if=101 ip=10.1.1.10"})
}

func TestPppoeSessionCarriesFramedRoutes(t *testing.T) {
	d, api := withPppoe(t)
	mustApply(t, d, "attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION))
	api.calls = nil
	routed := func(s *upv1.PppoeSession) { s.Addressing.FramedRoutes = []string{"10.1.3.64/26", "10.1.3.0/26"} }
	mustApply(t, d, "pppoe_session", "sess-1", pppoeEntity("sess-1", routed))
	assertCalls(t, api.calls, []string{pppoeAdd + " framed=10.1.3.0/26,10.1.3.64/26"})

	api.calls = nil
	mustApply(t, d, "pppoe_session", "sess-1", pppoeEntity("sess-1", routed))
	assertCalls(t, api.calls, nil)

	// The routes leave with the one add that carries none.
	mustApply(t, d, "pppoe_session", "sess-1", pppoeEntity("sess-1"))
	assertCalls(t, api.calls, []string{pppoeAdd})
}

// A plugin without the capability refuses an entity carrying framed
// routes by name (the MSS clamp pattern: the CP has no gate, the
// EntityStatus shows it); one carrying none is unaffected, as is a
// route the CP mangled.
func TestFramedRoutesNeedTheCapability(t *testing.T) {
	d, api := withIpoe(t)
	d.mu.Lock()
	d.caps.Ipoe.FramedRoutes = false
	d.caps.Pppoe = &PppoeCapabilities{APIVersion: 1<<16 | 4, LcpEchoOffload: true, IPv4: true, Replace: true}
	d.mu.Unlock()
	mustApply(t, d, "attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4, upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION))
	api.calls = nil
	ipoe := func(routes ...string) *upv1.Entity {
		return &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
			Id: "sess-1", AcId: "ac-1", ClientMac: "02:00:00:00:00:07",
			Addressing: &upv1.SubscriberAddressing{Ipv4Address: "10.1.1.10", FramedRoutes: routes},
		}}}
	}
	err := d.ApplyEntity("ipoe_session", "sess-1", ipoe("192.0.2.0/24"))
	if err == nil || !strings.Contains(err.Error(), "no framed_routes capability") {
		t.Fatalf("framed routes accepted without the capability: %v", err)
	}
	err = d.ApplyEntity("pppoe_session", "sess-2", pppoeEntity("sess-2", func(s *upv1.PppoeSession) { s.Addressing.FramedRoutes = []string{"192.0.2.0/24"} }))
	if err == nil || !strings.Contains(err.Error(), "no framed_routes capability") {
		t.Fatalf("framed routes accepted without the capability: %v", err)
	}
	assertCalls(t, api.calls, nil)
	mustApply(t, d, "ipoe_session", "sess-1", ipoe())

	d.mu.Lock()
	d.caps.Ipoe.FramedRoutes = true
	d.mu.Unlock()
	err = d.ApplyEntity("ipoe_session", "sess-3", ipoe("not-a-prefix"))
	if err == nil || !strings.Contains(err.Error(), `framed route "not-a-prefix"`) {
		t.Fatalf("a mangled route was accepted: %v", err)
	}
}

// The dump reads the routes back in the record's form, so an adopted
// session compares equal to the entity that names it and the re-assert
// after a restart programs nothing.
func TestFramedRoutesAreAdoptedFromTheDump(t *testing.T) {
	det := pppoeDetailOf(&bng_pppoe.BngPppoeSessionDetails{FramedRoutes: []ip_types.Prefix{
		mustPrefix(t, "192.0.2.0/24"), mustPrefix(t, "10.1.3.0/26")}})
	if det.FramedRoutes != "10.1.3.0/26 192.0.2.0/24" {
		t.Fatalf("dump read %q", det.FramedRoutes)
	}

	d := New(slog.Default(), Config{HostPorts: map[string]string{"eth1": "access0"}}, nil)
	api := stagedDataplane(t)
	api.ipoeSessions = []ipoeDetail{{ClientMAC: "02:00:00:00:00:08", LocalMAC: "02:fe:00:00:00:01",
		EncapSwIfIndex: 5, Outer: 100, Inner: 200, TPID: 0x8100, IPv4: "10.1.1.11", FramedRoutes: "10.1.3.0/26 192.0.2.0/24"}}
	d.mu.Lock()
	d.client = api
	d.caps.Ipoe = ipoeCaps()
	d.mu.Unlock()
	if _, err := d.adopt(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	mustApply(t, d, "ipoe_session", "ipoe-1", &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: "ipoe-1", AcId: "ac-1", ClientMac: "02:00:00:00:00:08",
		Addressing: &upv1.SubscriberAddressing{Ipv4Address: "10.1.1.11", FramedRoutes: []string{"192.0.2.0/24", "10.1.3.0/26"}},
	}}})
	assertCalls(t, api.calls, nil)
}
