// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"go.fd.io/govpp/api"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/cgnat"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/ip_types"
)

// staticMapping is a static mapping in vrf-1 (ADR 0062 point 13): no
// session, no circuit.
func staticMapping() *upv1.NatMapping {
	return &upv1.NatMapping{Id: "static:vrf-1/100.64.0.20", PoolId: "pool-1", InsideIp: "100.64.0.20", NetworkInstance: "vrf-1",
		Blocks: []*upv1.NatBlock{{OutsideIp: "203.0.113.6", PortStart: 1024, PortEnd: 1535}}}
}

func uplink(id, port string, vlan uint32, vrf string) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_CoreInterface{CoreInterface: &upv1.CoreInterface{
		Id: id, Name: id, Kind: &upv1.CoreInterface_Uplink{Uplink: &upv1.CoreUplink{Port: port, Vlan: vlan}},
		VrfId: vrf, Ipv4Addresses: []string{"10.20.0.1/30"}, Enabled: true}}}
}

// ADR 0062 point 13, design/cgnat.md's fourth section ("The static
// mappings", reading 1): a NatMapping without a circuit is a static
// mapping: refused by name until its instance has a routed interface;
// then one upsert with the first routed interface's index for the
// owner's NUMA set and cgnat-in2out enabled on every routed interface of
// the instance (a loopback never); an interface joining the instance is
// enabled too; a re-assert sends nothing; the deletion disables them;
// a routed interface torn down while enabled disables first.
func TestStaticMappingRunsOnTheInstancesRoutedInterfaces(t *testing.T) {
	d, api := withNat(t)
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyEntity("nat_mapping", "static:vrf-1/100.64.0.20", mappingEntity(staticMapping())); err == nil || !strings.Contains(err.Error(), `no routed interface in network instance "vrf-1"`) {
		t.Fatalf("before an interface: %v", err)
	}
	if err := d.ApplyEntity("core_interface", "ci-lo1", loopbackCI("vrf-1", "10.9.0.1/32")); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyEntity("nat_mapping", "static:vrf-1/100.64.0.20", mappingEntity(staticMapping())); err == nil || !strings.Contains(err.Error(), "no routed interface") {
		t.Fatalf("a loopback alone: %v", err)
	}
	if err := d.ApplyEntity("core_interface", "ci-in", uplink("ci-in", "access0", 60, "vrf-1")); err != nil {
		t.Fatal(err)
	}
	in, _ := d.circuits.coreIfByID("ci-in")
	api.calls = nil
	if err := d.ApplyEntity("nat_mapping", "static:vrf-1/100.64.0.20", mappingEntity(staticMapping())); err != nil {
		t.Fatal(err)
	}
	upsert := fmt.Sprintf("nat mapping upsert pool=7 table=1 inside=100.64.0.20 if=%d blocks=203.0.113.6:1024-1535 rest=false", in.SwIfIndex)
	assertCalls(t, api.calls, []string{upsert, fmt.Sprintf("cgnat if=%d enable=true drop-unmapped", in.SwIfIndex)})
	lo, _ := d.circuits.coreIfByID("ci-lo1")
	if lo.NatEnabled || !in.NatEnabled {
		t.Fatalf("enabled: loopback %v, uplink %v", lo.NatEnabled, in.NatEnabled)
	}
	// A re-assert sends nothing; the mapping is known by key with no
	// session.
	if err := d.ApplyEntity("nat_mapping", "static:vrf-1/100.64.0.20", mappingEntity(staticMapping())); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{upsert, fmt.Sprintf("cgnat if=%d enable=true drop-unmapped", in.SwIfIndex)})
	if m, ok := d.circuits.natMappingByKey(natKey{1, "100.64.0.20"}); !ok || m.SessionID != "" || m.ACID != "" {
		t.Fatalf("mirror %+v %v", m, ok)
	}
	// A second routed interface joining the instance runs the feature
	// from its first packet; one in another table does not. VPP refusing
	// the enable is the interface's error and the retry enables.
	api.failNext = "cgnat if="
	if err := d.ApplyEntity("core_interface", "ci-in2", uplink("ci-in2", "access0", 61, "vrf-1")); err == nil || !strings.Contains(err.Error(), "core_interface ci-in2") {
		t.Fatalf("a refused enable: %v", err)
	}
	api.calls = nil
	if err := d.ApplyEntity("core_interface", "ci-in2", uplink("ci-in2", "access0", 61, "vrf-1")); err != nil {
		t.Fatal(err)
	}
	in2, _ := d.circuits.coreIfByID("ci-in2")
	if !contains(api.calls, fmt.Sprintf("cgnat if=%d enable=true drop-unmapped", in2.SwIfIndex)) {
		t.Fatalf("a joining interface was not enabled: %q", api.calls)
	}
	api.calls = nil
	if err := d.ApplyEntity("core_interface", "ci-other", uplink("ci-other", "access0", 62, "")); err != nil {
		t.Fatal(err)
	}
	for _, c := range api.calls {
		if strings.HasPrefix(c, "cgnat if=") {
			t.Fatalf("an interface of another table was touched: %q", api.calls)
		}
	}
	// The exhaustion event of a static mapping names no session: dropped
	// and counted (there is nothing to extend).
	d.onNatEvent(natEvent{PoolID: 7, Table: 1, InsideIP: "100.64.0.20"})
	if d.Stats().NatEventsUnknown != 1 {
		t.Fatalf("stats %+v", d.Stats())
	}
	// Tearing down an enabled interface disables the feature first; VPP
	// refusing that is the deletion's error, and the retry tears down.
	api.failNext = "cgnat if="
	if err := d.DeleteEntity("core_interface", "ci-in2"); err == nil {
		t.Fatal("a refused disable deleted the interface")
	}
	api.calls = nil
	if err := d.DeleteEntity("core_interface", "ci-in2"); err != nil {
		t.Fatal(err)
	}
	if api.calls[0] != fmt.Sprintf("cgnat if=%d enable=false", in2.SwIfIndex) {
		t.Fatalf("teardown calls %q", api.calls)
	}
	// The deletion: the mapping and the feature go.
	api.calls = nil
	if err := d.DeleteEntity("nat_mapping", "static:vrf-1/100.64.0.20"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"nat mapping del table=1 inside=100.64.0.20", fmt.Sprintf("cgnat if=%d enable=false", in.SwIfIndex)})
	if in.NatEnabled {
		t.Fatal("the uplink stayed enabled")
	}
}

// cgnat.api 1.3, contract v0.13 (ADR 0062 point 12): the event's reason
// picks the session event, the session limit the quota's and the
// exhaustion the next block's, and the refused flow's protocol rides
// along.
func TestNatEventReasonPicksTheSessionEvent(t *testing.T) {
	d, _ := withNat(t)
	var got []*upv1.SessionEvent
	d.cfg.OnSessionEvent = func(e *upv1.SessionEvent) { got = append(got, e) }
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyEntity("nat_mapping", "map-1", mappingEntity(cgnatMapping())); err != nil {
		t.Fatal(err)
	}
	d.onNatEvent(natEvent{PoolID: 7, Table: 1, InsideIP: "100.64.0.10", Reason: 0, Protocol: 17})
	d.onNatEvent(natEvent{PoolID: 7, Table: 1, InsideIP: "100.64.0.10", Reason: natEventReasonSessionLimit, Protocol: 6})
	if len(got) != 2 || got[0].GetType() != upv1.SessionEvent_TYPE_NAT_PORTS_EXHAUSTED || got[0].GetProtocol() != 17 ||
		got[1].GetType() != upv1.SessionEvent_TYPE_NAT_SESSION_LIMIT || got[1].GetProtocol() != 6 || got[1].GetDetail() != "pool-1" {
		t.Fatalf("events %v", got)
	}
	// The plugin's event decodes both fields (client_nat.go).
	w := &fakeWatcher{events: make(chan api.Message, 1)}
	conn := &fakeConn{watcher: w}
	out, err := newGovppClient(conn).WatchNatEvents(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	w.events <- &cgnat.CgnatPortsExhaustedEvent{PoolID: 7, VrfID: 1, InsideAddress: ip_types.IP4Address{100, 64, 0, 10},
		Reason: cgnat.CGNAT_EVENT_REASON_API_SESSION_LIMIT, Protocol: 6}
	close(w.events)
	ev := <-out
	if ev.Reason != 1 || ev.Protocol != 6 || ev.InsideIP != "100.64.0.10" {
		t.Fatalf("decoded %+v", ev)
	}
}
