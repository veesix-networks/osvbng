// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"fmt"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// sessionCounters is the driver's read of one session.
func sessionCounters(d *Driver, typeName, id string) (*upv1.SessionCounters, bool) {
	c, ok := d.SessionCounters([][2]string{{typeName, id}})[[2]string{typeName, id}]
	return c, ok
}

// ADR 0097: the sessions of one read cost one call to each plugin that
// holds any of them, countersChunk sessions to a call, whatever their
// number; a session the driver does not hold costs none, and a chunk
// that fails ends the read with what the chunks before it answered.
func TestSessionCountersOfManySessionsAreOneCallPerPlugin(t *testing.T) {
	d, api := withIpoe(t)
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)); err != nil {
		t.Fatal(err)
	}
	const n = countersChunk + 3
	var keys [][2]string
	for i := 0; i < n; i++ {
		id, ip := fmt.Sprintf("sess-%d", i), fmt.Sprintf("10.1.%d.%d", 1+i/200, 10+i%200)
		mac := fmt.Sprintf("02:00:00:00:%02x:%02x", i/256, i%256)
		if err := d.ApplyEntity("ipoe_session", id, &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
			Id: id, AcId: "ac-1", ClientMac: mac, Addressing: &upv1.SubscriberAddressing{Ipv4Address: ip}}}}); err != nil {
			t.Fatal(err)
		}
		api.ipoeCounters = append(api.ipoeCounters, ipoeCounters{ipoeKey: ipoeKey{SwIfIndex: 101, IPv4: ip}, RxPackets: uint64(i + 1)})
		keys = append(keys, [2]string{"ipoe_session", id})
	}
	keys = append(keys, [2]string{"ipoe_session", "not-held"}, [2]string{"pppoe_session", "not-held"},
		[2]string{"l2tp_session", "not-held"}, [2]string{"l2gw_circuit", "not-held"})
	got := d.SessionCounters(keys)
	if len(got) != n || api.counterReads != 2 {
		t.Fatalf("%d sessions answered in %d calls, want %d in 2", len(got), api.counterReads, n)
	}
	for i := 0; i < n; i++ {
		if c := got[[2]string{"ipoe_session", fmt.Sprintf("sess-%d", i)}]; c.GetIpv4RxPackets() != uint64(i+1) {
			t.Fatalf("session %d read %v", i, c)
		}
	}
	// Sessions the driver holds none of cost no call, and no API.
	api.counterReads = 0
	if got := d.SessionCounters(keys[n:]); len(got) != 0 || api.counterReads != 0 {
		t.Fatalf("sessions not held: %v in %d calls", got, api.counterReads)
	}
	if got := d.SessionCounters(nil); len(got) != 0 {
		t.Fatalf("no sessions: %v", got)
	}
	// The second chunk fails: the first chunk's sessions are answered.
	api.failDumpAfter("ipoe_counters", 1)
	if got := d.SessionCounters(keys); len(got) != countersChunk {
		t.Fatalf("%d sessions answered around a failed chunk, want the first chunk's %d", len(got), countersChunk)
	}
}

// TR-459 4.5.46 at the driver: an IPoE session's counters are read
// from bng_ipoe by the index its add returned, one read per session
// and each the plugin's count at that moment (ADR 0097); a session the
// plugin does not hold, a failed read and a kind no plugin counts
// report nothing.
func TestIpoeSessionCountersAreReadBySession(t *testing.T) {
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
	c, ok := sessionCounters(d, "ipoe_session", "sess-1")
	if !ok || c.GetIpv4RxPackets() != 10 || c.GetIpv4RxBytes() != 1000 || c.GetIpv4TxPackets() != 20 || c.GetIpv4TxBytes() != 2000 ||
		c.GetIpv6RxPackets() != 3 || c.GetIpv6RxBytes() != 300 || c.GetIpv6TxPackets() != 4 || c.GetIpv6TxBytes() != 400 {
		t.Fatalf("%+v %v", c, ok)
	}
	// No cache stands between a read and the plugin: a final report
	// carries the count at the read, not one up to a second old.
	api.ipoeCounters[0].RxBytes = 5000
	if c, _ := sessionCounters(d, "ipoe_session", "sess-1"); c.GetIpv4RxBytes() != 5000 {
		t.Fatalf("a second read answered an older count: %+v", c)
	}
	if api.counterReads != 2 {
		t.Fatalf("%d reads of the plugin for two reads of one session", api.counterReads)
	}
	api.ipoeCounters = nil
	if _, ok := sessionCounters(d, "ipoe_session", "sess-1"); ok {
		t.Fatal("a session the plugin does not hold reported counters")
	}
	api.failDump = "ipoe_counters"
	if _, ok := sessionCounters(d, "ipoe_session", "sess-1"); ok {
		t.Fatal("a failed read reported counters")
	}
	if _, ok := sessionCounters(d, "nat_pool", "sess-1"); ok {
		t.Fatal("a kind no plugin counts reported counters")
	}
	disconnect(d)
	if _, ok := sessionCounters(d, "ipoe_session", "sess-1"); ok {
		t.Fatal("counters without an api")
	}
}

// A change of the session's addresses keeps its index, so its counters
// are read through the change: found by tests/29, where the final
// report at a deletion that shared its batch with the IPv4 family's
// release found nothing and the Stop went out on the bound. A change
// that tears the old session down (no address in common) is another
// session with another count.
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
	first, _ := d.circuits.sessionByID("sess-1")
	api.ipoeCounters = []ipoeCounters{{ipoeKey: ipoeKey{SwIfIndex: 101, IPv4: "10.1.1.10", IPv6: "2001:db8:2::10"}, RxPackets: 10}}
	if c, ok := sessionCounters(d, "ipoe_session", "sess-1"); !ok || c.GetIpv4RxPackets() != 10 {
		t.Fatalf("%+v %v", c, ok)
	}
	// The IPv4 family leaves: the plugin holds the session under its
	// IPv6 address alone, at the same index.
	v6 := &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: "sess-1", AcId: "ac-1", ClientMac: "02:00:00:00:00:07",
		Addressing: &upv1.SubscriberAddressing{Ipv6Address: "2001:db8:2::10"},
	}}}
	if err := d.ApplyEntity("ipoe_session", "sess-1", v6); err != nil {
		t.Fatal(err)
	}
	api.ipoeCounters = []ipoeCounters{{ipoeKey: ipoeKey{SwIfIndex: 101, IPv6: "2001:db8:2::10"}, RxPackets: 12}}
	after, _ := d.circuits.sessionByID("sess-1")
	if c, ok := sessionCounters(d, "ipoe_session", "sess-1"); !ok || c.GetIpv4RxPackets() != 12 || after.Index != first.Index {
		t.Fatalf("the session's counters after its family change: %+v %v, index %d then %d", c, ok, first.Index, after.Index)
	}
	// An unchanged re-assert keeps the index it holds and calls nothing.
	api.calls = nil
	if err := d.ApplyEntity("ipoe_session", "sess-1", v6); err != nil {
		t.Fatal(err)
	}
	if again, _ := d.circuits.sessionByID("sess-1"); len(api.calls) != 0 || again.Index != first.Index {
		t.Fatalf("a re-assert called %v, index %d", api.calls, again.Index)
	}
	// A change with no address in common tears the old session down;
	// the plugin's count under the old addresses is not the new one's.
	moved := &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: "sess-1", AcId: "ac-1", ClientMac: "02:00:00:00:00:07",
		Addressing: &upv1.SubscriberAddressing{Ipv4Address: "10.1.1.11"},
	}}}
	if err := d.ApplyEntity("ipoe_session", "sess-1", moved); err != nil {
		t.Fatal(err)
	}
	if _, ok := sessionCounters(d, "ipoe_session", "sess-1"); ok {
		t.Fatal("a torn-down session's counters were read as the new session's")
	}
}

// A session adoption found in the plugin is read by the index the dump
// gave it: the entity that claims it programs nothing and its counters
// are the adopted session's.
func TestAdoptedIpoeSessionIsReadByItsDumpedIndex(t *testing.T) {
	d, api := withIpoe(t)
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)); err != nil {
		t.Fatal(err)
	}
	held := ipoeDetail{ClientMAC: "02:00:00:00:00:07", LocalMAC: "02:fe:00:00:00:01", EncapSwIfIndex: 101,
		Outer: 100, Inner: 200, TPID: 0x8100, IPv4: "10.1.1.10"}
	d.circuits.putOrphan(&ipoeSess{ACID: "ac-1", Index: api.ipoeIndex(&held), SwIfIndex: 101, IPv4: "10.1.1.10",
		MAC: held.ClientMAC, LocalMAC: held.LocalMAC, Outer: 100, Inner: 200, TPID: 0x8100})
	api.calls = nil
	sess := &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: "sess-1", AcId: "ac-1", ClientMac: "02:00:00:00:00:07",
		Addressing: &upv1.SubscriberAddressing{Ipv4Address: "10.1.1.10"},
	}}}
	if err := d.ApplyEntity("ipoe_session", "sess-1", sess); err != nil {
		t.Fatal(err)
	}
	for _, call := range api.calls {
		if len(call) >= 8 && call[:8] == "ipoe add" {
			t.Fatalf("the claim of an identical session programmed it again: %v", api.calls)
		}
	}
	api.ipoeCounters = []ipoeCounters{{ipoeKey: ipoeKey{SwIfIndex: 101, IPv4: "10.1.1.10"}, TxPackets: 9}}
	if c, ok := sessionCounters(d, "ipoe_session", "sess-1"); !ok || c.GetIpv4TxPackets() != 9 {
		t.Fatalf("the adopted session's counters: %+v %v", c, ok)
	}
}

// TR-459 4.5.46 at the driver: a PPPoE session's counters are read
// from bng_pppoe by the session's index; an IPoE session the driver
// does not hold, a PPPoE session it does not hold, one the plugin does
// not hold and a read that fails report nothing (never zeros for a
// missing count).
func TestPppoeSessionCountersAreReadBySession(t *testing.T) {
	d, api := withPppoe(t)
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION)); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1")); err != nil {
		t.Fatal(err)
	}
	api.pppoeCounters = []pppoeCounters{{SessionID: 42, ClientMAC: "02:00:00:00:00:07", RxPackets: 10, RxBytes: 1000, TxPackets: 20, TxBytes: 2000}}
	c, ok := sessionCounters(d, "pppoe_session", "sess-1")
	if !ok || c.GetIpv4RxPackets() != 10 || c.GetIpv4RxBytes() != 1000 || c.GetIpv4TxPackets() != 20 || c.GetIpv4TxBytes() != 2000 || c.GetIpv6RxBytes() != 0 {
		t.Fatalf("%+v %v", c, ok)
	}
	api.pppoeCounters[0].RxBytes = 5000
	if c, _ := sessionCounters(d, "pppoe_session", "sess-1"); c.GetIpv4RxBytes() != 5000 {
		t.Fatalf("a second read answered an older count: %+v", c)
	}
	for _, c := range []struct{ typeName, id string }{{"ipoe_session", "sess-1"}, {"pppoe_session", "sess-9"}} {
		if _, ok := sessionCounters(d, c.typeName, c.id); ok {
			t.Fatalf("%s %s reported counters", c.typeName, c.id)
		}
	}
	api.pppoeCounters = nil
	if _, ok := sessionCounters(d, "pppoe_session", "sess-1"); ok {
		t.Fatal("a session the plugin does not hold reported counters")
	}
	api.failDump = "pppoe_counters"
	if _, ok := sessionCounters(d, "pppoe_session", "sess-1"); ok {
		t.Fatal("a failed read reported counters")
	}
	disconnect(d)
	if _, ok := sessionCounters(d, "pppoe_session", "sess-1"); ok {
		t.Fatal("counters without an api")
	}
}
