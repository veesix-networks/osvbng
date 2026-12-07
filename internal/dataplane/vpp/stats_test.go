// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"testing"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// TR-459 4.5.46 at the driver: an IPoE session's counters come from
// bng_ipoe's dump by its circuit and address (ADR 0036 point 5), one
// dump per second; a session the plugin does not list reports nothing.
func TestIpoeSessionCountersComeFromBngIpoesDump(t *testing.T) {
	d, api := withIpoe(t)
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)); err != nil {
		t.Fatal(err)
	}
	sess := &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: "sess-1", AcId: "ac-1", ClientMac: "02:00:00:00:00:07",
		Addressing: &upv1.SubscriberAddressing{Ipv4Address: "10.1.1.10"},
	}}}
	if err := d.ApplyEntity("ipoe_session", "sess-1", sess); err != nil {
		t.Fatal(err)
	}
	api.ipoeCounters = []ipoeCounters{{ipoeKey: ipoeKey{SwIfIndex: 101, IPv4: "10.1.1.10"}, RxPackets: 10, RxBytes: 1000, TxPackets: 20, TxBytes: 2000,
		Rx6Packets: 3, Rx6Bytes: 300, Tx6Packets: 4, Tx6Bytes: 400}}
	c, ok := d.SessionCounters("ipoe_session", "sess-1")
	if !ok || c.GetIpv4RxPackets() != 10 || c.GetIpv4RxBytes() != 1000 || c.GetIpv4TxPackets() != 20 || c.GetIpv4TxBytes() != 2000 ||
		c.GetIpv6RxPackets() != 3 || c.GetIpv6RxBytes() != 300 || c.GetIpv6TxPackets() != 4 || c.GetIpv6TxBytes() != 400 {
		t.Fatalf("%+v %v", c, ok)
	}
	api.ipoeCounters[0].RxBytes = 5000
	if c, _ := d.SessionCounters("ipoe_session", "sess-1"); c.GetIpv4RxBytes() != 1000 {
		t.Fatal("dump repeated within the cache window")
	}
	d.statsMu.Lock()
	d.ipoeStats.at = time.Now().Add(-2 * statsCache)
	d.statsMu.Unlock()
	if c, _ := d.SessionCounters("ipoe_session", "sess-1"); c.GetIpv4RxBytes() != 5000 {
		t.Fatal("stale counters past the cache window")
	}
	d.statsMu.Lock()
	d.ipoeStats = nil
	d.statsMu.Unlock()
	api.ipoeCounters = nil
	if _, ok := d.SessionCounters("ipoe_session", "sess-1"); ok {
		t.Fatal("a session the plugin does not list reported counters")
	}
	d.statsMu.Lock()
	d.ipoeStats = nil
	d.statsMu.Unlock()
	api.failDump = "ipoe_counters"
	if _, ok := d.SessionCounters("ipoe_session", "sess-1"); ok {
		t.Fatal("a failed dump reported counters")
	}
	if _, ok := d.SessionCounters("nat_pool", "sess-1"); ok {
		t.Fatal("a kind no plugin counts reported counters")
	}
}

// A change of the session's addresses re-keys its counters: the entry
// of the dump cached before the change moves to the new key, so a
// lookup inside the cache window finds the session (found by
// tests/29: the final report at a deletion that shared its batch with
// the IPv4 family's release found nothing and the Stop went out on the
// bound), and the next dump is read under the new key.
func TestIpoeSessionCountersFollowAFamilyChange(t *testing.T) {
	d, api := withIpoe(t)
	d.mu.Lock()
	d.caps.Ipoe.IPv6 = true
	d.mu.Unlock()
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)); err != nil {
		t.Fatal(err)
	}
	dual := &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: "sess-1", AcId: "ac-1", ClientMac: "02:00:00:00:00:07",
		Addressing: &upv1.SubscriberAddressing{Ipv4Address: "10.1.1.10", Ipv6Address: "2001:db8:2::10"},
	}}}
	if err := d.ApplyEntity("ipoe_session", "sess-1", dual); err != nil {
		t.Fatal(err)
	}
	// A change before any dump has no entry to move.
	withPD := &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: "sess-1", AcId: "ac-1", ClientMac: "02:00:00:00:00:07",
		Addressing: &upv1.SubscriberAddressing{Ipv4Address: "10.1.1.10", Ipv6Address: "2001:db8:2::10", DelegatedPrefix: "2001:db8:100::/56"},
	}}}
	if err := d.ApplyEntity("ipoe_session", "sess-1", withPD); err != nil {
		t.Fatal(err)
	}
	api.ipoeCounters = []ipoeCounters{{ipoeKey: ipoeKey{SwIfIndex: 101, IPv4: "10.1.1.10", IPv6: "2001:db8:2::10", DelegatedPrefix: "2001:db8:100::/56"}, RxPackets: 10}}
	if c, ok := d.SessionCounters("ipoe_session", "sess-1"); !ok || c.GetIpv4RxPackets() != 10 {
		t.Fatalf("%+v %v", c, ok)
	}
	// The IPv4 family leaves: the plugin now lists the session under
	// its IPv6 address alone.
	v6 := &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: "sess-1", AcId: "ac-1", ClientMac: "02:00:00:00:00:07",
		Addressing: &upv1.SubscriberAddressing{Ipv6Address: "2001:db8:2::10"},
	}}}
	if err := d.ApplyEntity("ipoe_session", "sess-1", v6); err != nil {
		t.Fatal(err)
	}
	api.ipoeCounters = []ipoeCounters{{ipoeKey: ipoeKey{SwIfIndex: 101, IPv6: "2001:db8:2::10"}, RxPackets: 12}}
	if c, ok := d.SessionCounters("ipoe_session", "sess-1"); !ok || c.GetIpv4RxPackets() != 10 {
		t.Fatalf("the session's counters inside the window after its family change: %+v %v", c, ok)
	}
	d.statsMu.Lock()
	d.ipoeStats.at = time.Now().Add(-2 * statsCache)
	d.statsMu.Unlock()
	if c, ok := d.SessionCounters("ipoe_session", "sess-1"); !ok || c.GetIpv4RxPackets() != 12 {
		t.Fatalf("the session's counters from the next dump: %+v %v", c, ok)
	}
	// A change that tears the old session down (no address in common)
	// has no entry to move; the next dump lists the new one.
	moved := &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: "sess-1", AcId: "ac-1", ClientMac: "02:00:00:00:00:07",
		Addressing: &upv1.SubscriberAddressing{Ipv4Address: "10.1.1.11"},
	}}}
	if err := d.ApplyEntity("ipoe_session", "sess-1", moved); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.SessionCounters("ipoe_session", "sess-1"); ok {
		t.Fatal("a torn-down session's counters survived under the new key")
	}
}

// TR-459 4.5.46 at the driver: a PPPoE session's counters come from
// bng_pppoe's dump by the session's wire identity, one dump per
// second whatever the number of sessions; an IPoE session the driver
// does not hold, a PPPoE session it does not hold, one the plugin does
// not list and a dump that fails report nothing (never zeros for a
// missing count).
func TestSessionCountersComeFromThePluginsDumpOncePerSecond(t *testing.T) {
	d, api := withPppoe(t)
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION)); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1")); err != nil {
		t.Fatal(err)
	}
	api.pppoeCounters = []pppoeCounters{{SessionID: 42, ClientMAC: "02:00:00:00:00:07", RxPackets: 10, RxBytes: 1000, TxPackets: 20, TxBytes: 2000}}
	api.calls = nil
	c, ok := d.SessionCounters("pppoe_session", "sess-1")
	if !ok || c.GetIpv4RxPackets() != 10 || c.GetIpv4RxBytes() != 1000 || c.GetIpv4TxPackets() != 20 || c.GetIpv4TxBytes() != 2000 || c.GetIpv6RxBytes() != 0 {
		t.Fatalf("%+v %v", c, ok)
	}
	// Within the cache window the dump is not repeated and a change in
	// the plugin is not yet seen; past it, it is.
	api.pppoeCounters[0].RxBytes = 5000
	if c, _ := d.SessionCounters("pppoe_session", "sess-1"); c.GetIpv4RxBytes() != 1000 {
		t.Fatal("dump repeated within the cache window")
	}
	d.statsMu.Lock()
	d.stats.at = time.Now().Add(-2 * statsCache)
	d.statsMu.Unlock()
	if c, _ := d.SessionCounters("pppoe_session", "sess-1"); c.GetIpv4RxBytes() != 5000 {
		t.Fatal("stale counters past the cache window")
	}
	for _, c := range []struct{ typeName, id string }{{"ipoe_session", "sess-1"}, {"pppoe_session", "sess-9"}} {
		if _, ok := d.SessionCounters(c.typeName, c.id); ok {
			t.Fatalf("%s %s reported counters", c.typeName, c.id)
		}
	}
	d.statsMu.Lock()
	d.stats = nil
	d.statsMu.Unlock()
	api.pppoeCounters = nil
	if _, ok := d.SessionCounters("pppoe_session", "sess-1"); ok {
		t.Fatal("a session the plugin does not list reported counters")
	}
	d.statsMu.Lock()
	d.stats = nil
	d.statsMu.Unlock()
	api.failDump = "pppoe_counters"
	if _, ok := d.SessionCounters("pppoe_session", "sess-1"); ok {
		t.Fatal("a failed dump reported counters")
	}
	d.mu.Lock()
	d.client = nil
	d.mu.Unlock()
	if _, ok := d.SessionCounters("pppoe_session", "sess-1"); ok {
		t.Fatal("counters without an api")
	}
}
