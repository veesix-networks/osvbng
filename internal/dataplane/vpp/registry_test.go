// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"net"
	"slices"
	"testing"

	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/interface_types"
)

// The announce (ADR 0037 point 2) is each gateway once per distinct
// encapsulation the group's sessions use, never the subscribers'
// addresses: three sessions on one dot1ad circuit are one entry per
// gateway with the circuit's own TPID, in a stable order; a session
// whose circuit is gone or sits on a port outside the group is
// skipped, and a circuit with no session announces nothing.
func TestAnnounceEntriesAreGatewaysPerEncapsulation(t *testing.T) {
	r := newCircuitRegistry()
	r.addParent(1, "access0", nil)
	r.addParent(2, "access1", nil)
	r.put(&circuit{ACID: "ac-q", PortName: "access0", SwIfIndex: 101, OwnsSubif: true,
		SubID: 100<<12 | 200, SubifFlags: uint32(interface_types.SUB_IF_API_FLAG_DOT1AD)})
	r.put(&circuit{ACID: "ac-idle", PortName: "access0", SwIfIndex: 103, OwnsSubif: true})
	r.put(&circuit{ACID: "ac-other", PortName: "access1", SwIfIndex: 102, OwnsSubif: true})
	r.putSession(&ipoeSess{ID: "s1", ACID: "ac-q", IPv4: "10.1.1.10", Outer: 100, Inner: 200, TPID: tpidDot1ad, Srg: "srg-1"})
	r.putSession(&ipoeSess{ID: "s2", ACID: "ac-gone", IPv4: "10.1.1.11", Srg: "srg-1"})
	r.putSession(&ipoeSess{ID: "s3", ACID: "ac-other", IPv4: "10.1.1.12", Srg: "srg-2"})
	r.putSession(&ipoeSess{ID: "s4", ACID: "ac-q", IPv4: "10.1.1.13", Outer: 100, Inner: 200, TPID: tpidDot1ad, Srg: "srg-1"})
	r.putSession(&ipoeSess{ID: "s5", ACID: "ac-q", IPv4: "10.1.1.14", Outer: 100, Inner: 200, TPID: tpidDot1ad, Srg: "srg-1"})
	// The same circuit's session in another group (ADR 0065 point 4):
	// in that group's announce, not this one's.
	r.putSession(&ipoeSess{ID: "s6", ACID: "ac-q", IPv4: "10.1.1.15", Outer: 100, Inner: 200, TPID: tpidDot1ad, Srg: "srg-2"})

	vmac := net.HardwareAddr{0x02, 0x00, 0x5e, 0x00, 0x01, 0x01}
	entries := r.announceEntries("srg-1", []string{"10.1.2.1", "10.1.1.1"}, vmac)
	want := []srgAnnounceEntry{
		{swIfIndex: 101, outer: 100, inner: 200, outerTPID: tpidDot1ad, address: "10.1.1.1"},
		{swIfIndex: 101, outer: 100, inner: 200, outerTPID: tpidDot1ad, address: "10.1.2.1"},
	}
	if !slices.Equal(entries, want) {
		t.Fatalf("entries %+v, want %+v", entries, want)
	}
	if entries := r.announceEntries("srg-1", nil, vmac); len(entries) != 0 {
		t.Fatalf("a group without gateways announced %+v", entries)
	}
	entries = r.announceEntries("srg-2", []string{"10.1.3.1"}, vmac)
	want = []srgAnnounceEntry{
		{swIfIndex: 101, outer: 100, inner: 200, outerTPID: tpidDot1ad, address: "10.1.3.1"},
		{swIfIndex: 102, address: "10.1.3.1"},
	}
	if !slices.Equal(entries, want) {
		t.Fatalf("second group's entries %+v, want %+v", entries, want)
	}
}

// TestAnnounceEntriesCarryTheIPv6GatewaysAndLinkLocal: a group with an
// IPv6 gateway announces, per encapsulation, every gateway of both
// families and the group's link-local, the virtual MAC's modified
// EUI-64 (ADR 0041 point 6; rfc4291 2.5.1, rfc2464 4: the OUI's
// universal bit inverted, ff:fe in the middle).
func TestAnnounceEntriesCarryTheIPv6GatewaysAndLinkLocal(t *testing.T) {
	r := newCircuitRegistry()
	r.addParent(1, "access0", nil)
	r.put(&circuit{ACID: "ac-q", PortName: "access0", SwIfIndex: 101, OwnsSubif: true})
	r.putSession(&ipoeSess{ID: "s4", ACID: "ac-q", IPv4: "10.1.1.13", Outer: 100, Inner: 200, TPID: tpidDot1ad, Srg: "srg-1"})
	vmac := net.HardwareAddr{0x02, 0x00, 0x5e, 0x00, 0x01, 0x01}
	entries := r.announceEntries("srg-1", []string{"10.1.1.1", "2001:db8:1::1"}, vmac)
	want := []srgAnnounceEntry{
		{swIfIndex: 101, outer: 100, inner: 200, outerTPID: tpidDot1ad, address: "10.1.1.1"},
		{swIfIndex: 101, outer: 100, inner: 200, outerTPID: tpidDot1ad, address: "2001:db8:1::1"},
		{swIfIndex: 101, outer: 100, inner: 200, outerTPID: tpidDot1ad, address: "fe80::5eff:fe00:101"},
	}
	if !slices.Equal(entries, want) {
		t.Fatalf("entries %+v, want %+v", entries, want)
	}
	// rfc2464 4's worked example: 34-56-78-9A-BC-DE becomes
	// 36-56-78-FF-FE-9A-BC-DE.
	if got := linkLocalOf(net.HardwareAddr{0x34, 0x56, 0x78, 0x9a, 0xbc, 0xde}).String(); got != "fe80::3656:78ff:fe9a:bcde" {
		t.Fatalf("link-local %s, want fe80::3656:78ff:fe9a:bcde", got)
	}
}

func TestRegistryLookupsMiss(t *testing.T) {
	r := newCircuitRegistry()
	if _, ok := r.coreIfByIndex(7); ok {
		t.Fatal("unknown index resolved to a core interface")
	}
	// Tables seen in the dataplane are reserved even above the next
	// allocation, so a later VRF never takes one.
	r.reserveTables(5)
	if table, _ := r.allocVrf("vrf-1"); table != 6 {
		t.Fatalf("allocated table %d, want 6", table)
	}
}
