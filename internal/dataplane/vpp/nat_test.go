// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/hostprep"
)

// natCaps is cgnat's capability answer as a test stages it: CP-centric
// with bng_qos behind it, both filtering behaviours, the event.
func natCaps() *NatCapabilities {
	return &NatCapabilities{APIVersion: 1<<16 | 2, CpCentric: true, MaxPools: 64, MaxMappings: 1 << 20,
		FilteringEif: true, FilteringAdf: true, Replace: true, ExhaustedEvent: true, BlockRanges: true, DestinationBypass: true}
}

// withNat is an IPoE driver whose VPP answered the cgnat capability
// query, with vrf-1 programmed (table 1) and the QinQ circuit ac-1 on
// access0 (sub-interface 101); the setup's calls are dropped.
func withNat(t *testing.T) (*Driver, *fakeAPI) {
	t.Helper()
	d, api := withIpoe(t)
	d.mu.Lock()
	d.caps.Nat = natCaps()
	d.mu.Unlock()
	if err := d.ApplyEntity("vrf", "vrf-1", &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "vrf-1"}}}); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	return d, api
}

func poolEntity(p *upv1.NatPool) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_NatPool{NatPool: p}}
}

func mappingEntity(m *upv1.NatMapping) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_NatMapping{NatMapping: m}}
}

// cgnatPool is a PBA pool in the contract's vocabulary: inside vrf-1,
// outside the default instance, one /24 of outside addresses.
func cgnatPool() *upv1.NatPool {
	return &upv1.NatPool{Id: "pool-1", Mode: upv1.NatPool_MODE_PBA, Filtering: upv1.NatPool_FILTERING_ENDPOINT_INDEPENDENT,
		BlockSize: 512, MaxBlocksPerSubscriber: 4, MaxSessionsPerSubscriber: 2000,
		PortRangeStart: 1024, PortRangeEnd: 65535, PortReuseTimeoutSeconds: 120,
		Timeouts:        &upv1.NatPool_Timeouts{UdpSeconds: 300, TcpEstablishedSeconds: 7440, TcpTransitorySeconds: 240, IcmpSeconds: 60},
		OutsidePrefixes: []string{"203.0.113.0/24"},
		InsidePrefixesV2: []*upv1.NatPool_InsidePrefix{{Prefix: "100.64.0.0/10", NetworkInstance: "vrf-1"},
			{Prefix: "100.100.0.0/16", NetworkInstance: "vrf-1"}},
		NatInstanceId: 7, MaxSessions: 1000000, SessionRateLimit: 100, PortKey: 0xfeed}
}

const poolUpsert = "nat pool upsert id=7 filter=1 out=0 in=[1] prefixes=[203.0.113.0/24] ports=1024-65535 block=512 blocks/sub=4 sess/sub=2000 rate=100 max=1000000 reuse=120 timeouts=300/7440/240/60 key=feed"

// cgnatMapping is sess-1's mapping in vrf-1 on ac-1 with one block.
func cgnatMapping() *upv1.NatMapping {
	return &upv1.NatMapping{Id: "map-1", PoolId: "pool-1", InsideIp: "100.64.0.10", SessionId: "sess-1", AcId: "ac-1",
		NetworkInstance: "vrf-1", Blocks: []*upv1.NatBlock{{OutsideIp: "203.0.113.5", PortStart: 1024, PortEnd: 1535}}}
}

const mappingUpsert = "nat mapping upsert pool=7 table=1 inside=100.64.0.10 if=1 blocks=203.0.113.5:1024-1535 rest=false"

// CGN-99 (ADR 0062, rule 12): a NatPool is one cgnat_pool_upsert with
// the instances resolved to this node's tables; the same pool again
// sends nothing; a changed timeout is one more upsert; the deletion is
// one del and a second deletion nothing. A pool alone enables the
// feature on no circuit (Brandon 2026-11-21: cgnat-in2out follows the
// mappings, not the pools), so a circuit created or torn down while
// the pool is held makes no cgnat call.
func TestApplyNatPoolIsOneUpsert(t *testing.T) {
	d, api := withNat(t)
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{poolUpsert})
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{poolUpsert})
	changed := cgnatPool()
	changed.Timeouts.UdpSeconds = 120
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(changed)); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{poolUpsert, strings.Replace(poolUpsert, "timeouts=300/", "timeouts=120/", 1)})

	api.calls = nil
	ac2 := qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)
	ac2.GetAttachmentCircuit().Id = "ac-2"
	ac2.GetAttachmentCircuit().GetVlan().InnerVlan = 201
	if err := d.ApplyEntity("attachment_circuit", "ac-2", ac2); err != nil {
		t.Fatal(err)
	}
	if contains(api.calls, "cgnat if=102 enable=true") {
		t.Fatalf("a circuit with no mapping enabled the feature: %q", api.calls)
	}
	api.calls = nil
	if err := d.DeleteEntity("attachment_circuit", "ac-2"); err != nil {
		t.Fatal(err)
	}
	if contains(api.calls, "cgnat if=102 enable=false") {
		t.Fatalf("teardown of a circuit without the feature called it: %q", api.calls)
	}

	api.calls = nil
	if err := d.DeleteEntity("nat_pool", "pool-1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"nat pool del id=7"})
	if err := d.DeleteEntity("nat_pool", "pool-1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"nat pool del id=7"})
}

func contains(calls []string, want string) bool {
	for _, c := range calls {
		if c == want {
			return true
		}
	}
	return false
}

// The gate (design/cgnat.md "The capability gate and the driver"): a
// pool on a dataplane whose cgnat did not answer is refused by name
// and nothing is sent; so is one on a cgnat without bng_qos (cp_centric
// false), a filtering the plugin lacks, an instance not yet programmed
// (retried by the agent), a deterministic pool (vbng #458) and a shape
// the message cannot hold.
func TestNatPoolRefusedWithoutCgnat(t *testing.T) {
	d, api := withIpoe(t)
	err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool()))
	if err == nil || !strings.Contains(err.Error(), "a nat pool on a dataplane without cgnat") {
		t.Fatalf("without cgnat: %v", err)
	}
	if err := d.ApplyEntity("nat_mapping", "map-1", mappingEntity(cgnatMapping())); err == nil || !strings.Contains(err.Error(), "a nat mapping on a dataplane without cgnat") {
		t.Fatalf("mapping without cgnat: %v", err)
	}
	if err := d.ApplyEntity("nat_bypass", "pool-1", &upv1.Entity{Kind: &upv1.Entity_NatBypass{NatBypass: &upv1.NatBypass{Id: "pool-1", PoolId: "pool-1"}}}); err == nil || !strings.Contains(err.Error(), "a nat bypass on a dataplane without cgnat") {
		t.Fatalf("bypass without cgnat: %v", err)
	}
	assertCalls(t, api.calls, nil)

	d, api = withNat(t)
	d.mu.Lock()
	d.caps.Nat.CpCentric = false
	d.mu.Unlock()
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())); err == nil || !strings.Contains(err.Error(), "does not run cp-centric") {
		t.Fatalf("without bng_qos: %v", err)
	}
	d.mu.Lock()
	d.caps.Nat.CpCentric, d.caps.Nat.FilteringAdf = true, false
	d.mu.Unlock()
	for name, mutate := range map[string]func(p *upv1.NatPool){
		"address-dependent filtering":        func(p *upv1.NatPool) { p.Filtering = upv1.NatPool_FILTERING_ADDRESS_DEPENDENT },
		"no filtering behaviour":             func(p *upv1.NatPool) { p.Filtering = upv1.NatPool_FILTERING_UNSPECIFIED },
		`network instance "vrf-9" not progr`: func(p *upv1.NatPool) { p.OutsideNetworkInstance = "vrf-9" },
		"no outside prefix":                  func(p *upv1.NatPool) { p.OutsidePrefixes = nil },
		"not an IPv4 prefix":                 func(p *upv1.NatPool) { p.OutsidePrefixes = []string{"2001:db8::/64"} },
		"port range 70000-65535":             func(p *upv1.NatPool) { p.PortRangeStart = 70000 },
		"block size 0":                       func(p *upv1.NatPool) { p.BlockSize = 0 },
		"max blocks per subscriber 17":       func(p *upv1.NatPool) { p.MaxBlocksPerSubscriber = 17 },
		"no inside prefix":                   func(p *upv1.NatPool) { p.InsidePrefixesV2 = nil },
		`the entity names itself "pool-2"`:   func(p *upv1.NatPool) { p.Id = "pool-2" },
	} {
		p := cgnatPool()
		mutate(p)
		if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(p)); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := d.ApplyEntity("nat_pool", "pool-1", &upv1.Entity{}); err == nil || !strings.Contains(err.Error(), "empty entity") {
		t.Fatalf("empty: %v", err)
	}
	assertCalls(t, api.calls, nil)

	// A pool whose plugin id changed is not reshaped in place: the plugin
	// keys it by that id, so the upsert would make a second pool.
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())); err != nil {
		t.Fatal(err)
	}
	renumbered := cgnatPool()
	renumbered.NatInstanceId = 8
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(renumbered)); err == nil || !strings.Contains(err.Error(), "nat_instance_id changed from 7 to 8") {
		t.Fatalf("renumbered: %v", err)
	}
	// A mapping on it holds the pool: the CP deletes mappings first.
	if err := d.ApplyEntity("nat_mapping", "map-1", mappingEntity(cgnatMapping())); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	if err := d.DeleteEntity("nat_pool", "pool-1"); err == nil || !strings.Contains(err.Error(), "1 mappings still draw from it") {
		t.Fatalf("pool with mappings: %v", err)
	}
	assertCalls(t, api.calls, nil)
}

// CGN-99 (ADR 0062 point 5, rule 12): a NatMapping is one
// cgnat_mapping_upsert keyed by (table, inside address) with the pool's
// plugin id and the circuit's port; the same mapping again sends
// nothing; a second block is one more upsert, never a delete and an
// add; the deletion is one del and a second deletion nothing. A
// mapping on a pool not yet programmed is refused by name.
// ADR 0062 point 14 (rfc6888 REQ-8): a mapping re-asserted into a new
// dataplane life that the plugin does not hold rests its ports; a
// mapping programmed for the first time, and an orphan adoption found
// and the entity claimed, do not.
func TestNatMappingRestsPortsAfterARestart(t *testing.T) {
	d, api := withNat(t)
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	if err := d.ApplyEntity("nat_mapping", "map-1", mappingEntity(cgnatMapping())); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{mappingUpsert, "cgnat if=101 enable=true"})
	// The dataplane's new life: the registry's NAT state goes, what the
	// driver ever programmed stays (the circuit keeps its feature flag
	// here; a real new life re-adopts the circuits and enables again).
	d.circuits.resetNat()
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	if err := d.ApplyEntity("nat_mapping", "map-1", mappingEntity(cgnatMapping())); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{strings.Replace(mappingUpsert, "rest=false", "rest=true", 1)})
	// A re-assert in the same life keeps the rest it was installed with
	// and sends nothing.
	if err := d.ApplyEntity("nat_mapping", "map-1", mappingEntity(cgnatMapping())); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{strings.Replace(mappingUpsert, "rest=false", "rest=true", 1)})
}

// ADR 0062 point 14, vbng #610: a session that ended and returned is a
// deallocation and a fresh allocation, so its mapping's ports do not
// rest, in the life it was deleted in or in the next.
func TestNatMappingDoesNotRestAfterItsDeletion(t *testing.T) {
	d, api := withNat(t)
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyEntity("nat_mapping", "map-1", mappingEntity(cgnatMapping())); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteEntity("nat_mapping", "map-1"); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	if err := d.ApplyEntity("nat_mapping", "map-1", mappingEntity(cgnatMapping())); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{mappingUpsert, "cgnat if=101 enable=true"})
	if err := d.DeleteEntity("nat_mapping", "map-1"); err != nil {
		t.Fatal(err)
	}
	d.circuits.resetNat()
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	if err := d.ApplyEntity("nat_mapping", "map-1", mappingEntity(cgnatMapping())); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{mappingUpsert, "cgnat if=101 enable=true"})
}

func TestApplyNatMappingIsOneUpsert(t *testing.T) {
	d, api := withNat(t)
	if err := d.ApplyEntity("nat_mapping", "map-1", mappingEntity(cgnatMapping())); err == nil || !strings.Contains(err.Error(), `nat_pool "pool-1" not programmed`) {
		t.Fatalf("mapping before its pool: %v", err)
	}
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	if err := d.ApplyEntity("nat_mapping", "map-1", mappingEntity(cgnatMapping())); err != nil {
		t.Fatal(err)
	}
	// The first mapping on the circuit runs cgnat-in2out on it.
	assertCalls(t, api.calls, []string{mappingUpsert, "cgnat if=101 enable=true"})
	if err := d.ApplyEntity("nat_mapping", "map-1", mappingEntity(cgnatMapping())); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{mappingUpsert, "cgnat if=101 enable=true"})
	grown := cgnatMapping()
	grown.Blocks = append(grown.Blocks, &upv1.NatBlock{OutsideIp: "203.0.113.9", PortStart: 2048, PortEnd: 2559})
	if err := d.ApplyEntity("nat_mapping", "map-1", mappingEntity(grown)); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{mappingUpsert, "cgnat if=101 enable=true",
		"nat mapping upsert pool=7 table=1 inside=100.64.0.10 if=1 blocks=203.0.113.5:1024-1535,203.0.113.9:2048-2559 rest=false"})
	if m, ok := d.circuits.natMappingBySession("sess-1"); !ok || m.ID != "map-1" || len(m.Blocks) != 2 {
		t.Fatalf("mirror %+v %v", m, ok)
	}

	// A second entity at the same address is refused: the plugin holds
	// one mapping per key and two entities would reshape each other's.
	other := cgnatMapping()
	other.Id, other.SessionId = "map-2", "sess-2"
	if err := d.ApplyEntity("nat_mapping", "map-2", mappingEntity(other)); err == nil || !strings.Contains(err.Error(), "already mapped by nat_mapping map-1") {
		t.Fatalf("duplicate key: %v", err)
	}
	// A changed key is a different mapping to the plugin: the old one
	// leaves first, the one change with a gap.
	moved := cgnatMapping()
	moved.InsideIp = "100.64.0.11"
	api.calls = nil
	if err := d.ApplyEntity("nat_mapping", "map-1", mappingEntity(moved)); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"nat mapping del table=1 inside=100.64.0.10",
		strings.Replace(mappingUpsert, "inside=100.64.0.10", "inside=100.64.0.11", 1)})
	if _, ok := d.circuits.natMappingByKey(natKey{1, "100.64.0.10"}); ok {
		t.Fatal("old key still indexed")
	}
	// A CoA that moves the session to another pool is one entity upsert
	// from the CP; the plugin refuses a pool change in place (a
	// mapping's blocks and sessions belong to one pool), so the driver
	// deletes and adds, the new pool's block free at once.
	second := cgnatPool()
	second.Id, second.NatInstanceId, second.OutsidePrefixes = "pool-2", 8, []string{"198.51.100.0/24"}
	if err := d.ApplyEntity("nat_pool", "pool-2", poolEntity(second)); err != nil {
		t.Fatal(err)
	}
	repooled := cgnatMapping()
	repooled.InsideIp, repooled.PoolId = "100.64.0.11", "pool-2"
	repooled.Blocks = []*upv1.NatBlock{{OutsideIp: "198.51.100.5", PortStart: 1024, PortEnd: 1535}}
	api.calls = nil
	if err := d.ApplyEntity("nat_mapping", "map-1", mappingEntity(repooled)); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"nat mapping del table=1 inside=100.64.0.11",
		"nat mapping upsert pool=8 table=1 inside=100.64.0.11 if=1 blocks=198.51.100.5:1024-1535 rest=false"})
	if m, ok := d.circuits.natMappingByID("map-1"); !ok || m.PoolID != 8 || m.PoolEntity != "pool-2" {
		t.Fatalf("mirror after the pool move: %+v %v", m, ok)
	}

	api.calls = nil
	if err := d.DeleteEntity("nat_mapping", "map-1"); err != nil {
		t.Fatal(err)
	}
	// The last mapping on the circuit takes the feature with it.
	assertCalls(t, api.calls, []string{"nat mapping del table=1 inside=100.64.0.11", "cgnat if=101 enable=false"})
	if err := d.DeleteEntity("nat_mapping", "map-1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"nat mapping del table=1 inside=100.64.0.11", "cgnat if=101 enable=false"})
	if _, ok := d.circuits.natMappingBySession("sess-1"); ok {
		t.Fatal("deleted mapping still indexed by session")
	}

	// What the plugin cannot take is refused by name, nothing sent.
	api.calls = nil
	for name, mutate := range map[string]func(m *upv1.NatMapping){
		`inside_ip "2001:db8::1" is not an IPv4`:  func(m *upv1.NatMapping) { m.InsideIp = "2001:db8::1" },
		"0 blocks":                                func(m *upv1.NatMapping) { m.Blocks = nil },
		`block outside_ip "x" is not an IPv4`:     func(m *upv1.NatMapping) { m.Blocks[0].OutsideIp = "x" },
		"block ports 1600-1535":                   func(m *upv1.NatMapping) { m.Blocks[0].PortStart = 1600 },
		`network instance "vrf-9" not programmed`: func(m *upv1.NatMapping) { m.NetworkInstance = "vrf-9" },
		// A mapping without a circuit is a static one (vbng #458): it
		// needs a routed interface in its instance, which vrf-1 lacks.
		"no routed interface in network instance": func(m *upv1.NatMapping) { m.AcId = "" },
		`the entity names itself "map-9"`:         func(m *upv1.NatMapping) { m.Id = "map-9" },
	} {
		m := cgnatMapping()
		mutate(m)
		if err := d.ApplyEntity("nat_mapping", "map-1", mappingEntity(m)); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := d.ApplyEntity("nat_mapping", "map-1", &upv1.Entity{}); err == nil || !strings.Contains(err.Error(), "empty entity") {
		t.Fatalf("empty: %v", err)
	}
	assertCalls(t, api.calls, nil)
}

// CGN-100 (rule 5): the entity carries the circuit's id and the
// instance's name, never a handle; the driver resolves the circuit to
// its port's index for the owner's NUMA set and the instance to its
// table at its edge. A circuit not yet programmed is refused by name
// and nothing is sent; the agent's retry converges it.
func TestApplyNatMappingResolvesTheCircuit(t *testing.T) {
	d, api := withNat(t)
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	unplaced := cgnatMapping()
	unplaced.AcId = "ac-9"
	if err := d.ApplyEntity("nat_mapping", "map-1", mappingEntity(unplaced)); err == nil || !strings.Contains(err.Error(), `attachment_circuit "ac-9" not programmed`) {
		t.Fatalf("unprogrammed circuit: %v", err)
	}
	assertCalls(t, api.calls, nil)
	if err := d.ApplyEntity("nat_mapping", "map-1", mappingEntity(cgnatMapping())); err != nil {
		t.Fatal(err)
	}
	// if=1 is access0's own index, the port behind the circuit's
	// sub-interface 101, which the mapping's arrival enables.
	assertCalls(t, api.calls, []string{mappingUpsert, "cgnat if=101 enable=true"})
	m, ok := d.circuits.natMappingByID("map-1")
	if !ok || m.SwIfIndex != 1 || m.Table != 1 || m.PoolID != 7 {
		t.Fatalf("mirror %+v", m)
	}
}

// rfc6888 REQ-6 (ADR 0062 point 9; CGN-33): a NatBypass is the pool's
// destination set in one cgnat_destinations_set, sent when the pool is
// programmed (before it, held and sent with the pool), once per change
// and never for an unchanged re-assert (rule 12); its deletion clears
// the set on the plugin; a plugin without the capability refuses a
// non-empty set by name; the misnamed and the empty entity are refused.
func TestNatBypassProgramsTheDestinationSet(t *testing.T) {
	d, api := withNat(t)
	bypass := func(dests ...*upv1.NatBypass_Destination) *upv1.Entity {
		return &upv1.Entity{Kind: &upv1.Entity_NatBypass{NatBypass: &upv1.NatBypass{Id: "pool-1", PoolId: "pool-1", Destinations: dests}}}
	}
	// Ahead of the pool: held, nothing sent.
	if err := d.ApplyEntity("nat_bypass", "pool-1", bypass(&upv1.NatBypass_Destination{Prefix: "10.9.0.0/16"}, &upv1.NatBypass_Destination{Prefix: "10.9.9.9/32", PortStart: 53, PortEnd: 53})); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)
	// The pool lands: the upsert, the reassembly bound, then the set.
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())); err != nil {
		t.Fatal(err)
	}
	if n := len(api.calls); n != 2 || api.calls[1] != "nat destinations pool=7 set=10.9.0.0/16:0-0,10.9.9.9/32:53-53" {
		t.Fatalf("calls after the pool: %v", api.calls)
	}
	api.calls = nil
	// An unchanged re-assert sends nothing; a changed set is one call.
	if err := d.ApplyEntity("nat_bypass", "pool-1", bypass(&upv1.NatBypass_Destination{Prefix: "10.9.0.0/16"}, &upv1.NatBypass_Destination{Prefix: "10.9.9.9/32", PortStart: 53, PortEnd: 53})); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)
	if err := d.ApplyEntity("nat_bypass", "pool-1", bypass(&upv1.NatBypass_Destination{Prefix: "10.9.0.0/16"})); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"nat destinations pool=7 set=10.9.0.0/16:0-0"})
	api.calls = nil
	for _, c := range []struct {
		e    *upv1.Entity
		want string
	}{
		{&upv1.Entity{Kind: &upv1.Entity_NatBypass{NatBypass: &upv1.NatBypass{Id: "x"}}}, `names itself "x"`},
		{&upv1.Entity{}, "empty entity"},
		{bypass(&upv1.NatBypass_Destination{Prefix: "nope"}), "is not an IPv4 prefix"},
		{bypass(&upv1.NatBypass_Destination{Prefix: "10.9.0.0/16", PortStart: 90, PortEnd: 80}), "not a range within 0 to 65535 in order"},
	} {
		if err := d.ApplyEntity("nat_bypass", "pool-1", c.e); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%v: %v, want %q", c.e, err, c.want)
		}
	}
	assertCalls(t, api.calls, nil)
	// Deleting the entity clears the set on the plugin; a second delete
	// sends nothing.
	if err := d.DeleteEntity("nat_bypass", "pool-1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"nat destinations pool=7 set="})
	api.calls = nil
	if err := d.DeleteEntity("nat_bypass", "pool-1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)
	if _, ok := d.circuits.natBypasses["pool-1"]; ok {
		t.Fatal("bypass still held")
	}
	// The pool leaving forgets what was sent: a re-created pool with a
	// held set is programmed again.
	if err := d.ApplyEntity("nat_bypass", "pool-1", bypass(&upv1.NatBypass_Destination{Prefix: "10.9.0.0/16"})); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	if err := d.DeleteEntity("nat_pool", "pool-1"); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())); err != nil {
		t.Fatal(err)
	}
	if n := len(api.calls); n < 2 || api.calls[n-1] != "nat destinations pool=7 set=10.9.0.0/16:0-0" {
		t.Fatalf("calls across the pool's re-creation: %v", api.calls)
	}
	// Without the capability a non-empty set is refused, an empty one
	// held in silence.
	d.mu.Lock()
	d.caps.Nat.DestinationBypass = false
	d.mu.Unlock()
	if err := d.ApplyEntity("nat_bypass", "pool-1", bypass(&upv1.NatBypass_Destination{Prefix: "10.9.0.0/16"})); err == nil || !strings.Contains(err.Error(), "does not implement the destination bypass") {
		t.Fatalf("without the capability: %v", err)
	}
	if err := d.ApplyEntity("nat_bypass", "pool-1", bypass()); err != nil {
		t.Fatal(err)
	}
}

// cgnat.api 1.2: a block of several block sizes (a deterministic pool's
// range) is sent as the one block it is; a plugin without block_ranges
// refuses it by name while a single-block mapping still programs.
func TestNatMappingBlockRangeIsGated(t *testing.T) {
	d, api := withNat(t)
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	rng := &upv1.NatMapping{Id: "map-1", PoolId: "pool-1", SessionId: "s-1", AcId: "ac-1", NetworkInstance: "vrf-1", InsideIp: "100.64.0.10",
		Blocks: []*upv1.NatBlock{{OutsideIp: "203.0.113.5", PortStart: 1024, PortEnd: 9215}}}
	if err := d.ApplyEntity("nat_mapping", "map-1", mappingEntity(rng)); err != nil {
		t.Fatal(err)
	}
	if len(api.calls) < 1 || !strings.Contains(api.calls[0], "blocks=203.0.113.5:1024-9215") {
		t.Fatalf("the range was not sent whole: %v", api.calls)
	}
	d.mu.Lock()
	d.caps.Nat.BlockRanges = false
	d.mu.Unlock()
	rng.Id, rng.InsideIp, rng.SessionId = "map-2", "100.64.0.11", "s-2"
	if err := d.ApplyEntity("nat_mapping", "map-2", mappingEntity(rng)); err == nil || !strings.Contains(err.Error(), "does not implement block ranges") {
		t.Fatalf("without the capability: %v", err)
	}
	rng.Blocks[0].PortEnd = 1535
	if err := d.ApplyEntity("nat_mapping", "map-2", mappingEntity(rng)); err != nil {
		t.Fatalf("a single block without the capability: %v", err)
	}
}

// TR-459.2 5.3.3, rfc6888 REQ-11 at the UP's edge: the plugin's
// ports-exhausted event names a mapping by (table, inside address); the
// driver hands the agent a SessionEvent with the mapping's session id
// and the pool's entity id, never a handle. One for a mapping the driver
// does not hold, or holds for no session, is counted and dropped.
func TestNatPortsExhaustedEventNamesTheSession(t *testing.T) {
	d, api := withNat(t)
	var got []*upv1.SessionEvent
	d.cfg.OnSessionEvent = func(e *upv1.SessionEvent) { got = append(got, e) }
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyEntity("nat_mapping", "map-1", mappingEntity(cgnatMapping())); err != nil {
		t.Fatal(err)
	}
	static := cgnatMapping()
	static.Id, static.SessionId, static.InsideIp = "map-static", "", "100.64.0.20"
	if err := d.ApplyEntity("nat_mapping", "map-static", mappingEntity(static)); err != nil {
		t.Fatal(err)
	}

	api.natEvents = make(chan natEvent, 4)
	d.watchNatEvents(context.Background(), api)
	api.natEvents <- natEvent{PoolID: 7, Table: 1, InsideIP: "100.64.0.10"}
	api.natEvents <- natEvent{PoolID: 7, Table: 1, InsideIP: "100.64.0.20"}
	api.natEvents <- natEvent{PoolID: 7, Table: 1, InsideIP: "100.64.0.99"}
	close(api.natEvents)
	waitFor(t, "the events", func() bool { return d.Stats().NatEventsUnknown == 2 && d.Stats().NatEventsForwarded == 1 })
	if len(got) != 1 || got[0].GetSessionId() != "sess-1" || got[0].GetType() != upv1.SessionEvent_TYPE_NAT_PORTS_EXHAUSTED ||
		got[0].GetDetail() != "pool-1" || got[0].GetUpLocalTimeNs() == 0 {
		t.Fatalf("events %v", got)
	}

	// No agent hook: counted, nothing else; a watch the plugin refuses
	// is logged and the epoch goes on without events.
	d.cfg.OnSessionEvent = nil
	d.onNatEvent(natEvent{PoolID: 7, Table: 1, InsideIP: "100.64.0.10"})
	if d.Stats().NatEventsForwarded != 2 {
		t.Fatalf("stats %+v", d.Stats())
	}
	api.watchErr = errors.New("no events here")
	d.watchNatEvents(context.Background(), api)
}

// The stats report (design/cgnat.md "The counters and the operational
// state"): a session with a mapping carries cgnat_mapping_counters by
// the mapping's key under SessionCounters.nat; one without a mapping,
// and one whose counters the plugin does not answer, carries none
// (never zeros standing in).
func TestSessionCountersCarryNat(t *testing.T) {
	d, api := withNat(t)
	sess := &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: "sess-1", AcId: "ac-1", ClientMac: "02:00:00:00:00:07",
		Addressing: &upv1.SubscriberAddressing{VrfId: "vrf-1", Ipv4Address: "100.64.0.10"},
	}}}
	if err := d.ApplyEntity("ipoe_session", "sess-1", sess); err != nil {
		t.Fatal(err)
	}
	api.ipoeCounters = []ipoeCounters{{ipoeKey: ipoeKey{SwIfIndex: 101, IPv4: "100.64.0.10"}, RxPackets: 10}}
	api.natCounters = map[natKey]natMappingCounters{{1, "100.64.0.10"}: {ActiveSessions: 3, PortsInUse: 5,
		In2outPackets: 100, Out2inPackets: 90, PortExhaustionDrops: 2, SessionLimitDrops: 1}}
	c, ok := sessionCounters(d, "ipoe_session", "sess-1")
	if !ok || c.GetIpv4RxPackets() != 10 || c.GetNat() != nil {
		t.Fatalf("without a mapping: %+v %v", c, ok)
	}
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyEntity("nat_mapping", "map-1", mappingEntity(cgnatMapping())); err != nil {
		t.Fatal(err)
	}
	c, ok = sessionCounters(d, "ipoe_session", "sess-1")
	n := c.GetNat()
	if !ok || n.GetActiveSessions() != 3 || n.GetPortsInUse() != 5 || n.GetIn2OutPackets() != 100 || n.GetOut2InPackets() != 90 ||
		n.GetPortExhaustionDrops() != 2 || n.GetSessionLimitDrops() != 1 {
		t.Fatalf("with a mapping: %+v %v", c, ok)
	}
	api.failDump = "nat_counters"
	if c, ok := sessionCounters(d, "ipoe_session", "sess-1"); !ok || c.GetNat() != nil {
		t.Fatalf("plugin not answering: %+v %v", c, ok)
	}
}

// CAS-8 (research/cgnat-at-scale.md, the counter read with accounting
// on): the NAT counters of the sessions of one read are read in one
// call per countersChunk mappings, whatever the number of sessions,
// each session carrying its own mapping's; a session without a mapping
// names no key, and one whose mapping the plugin does not hold carries
// none.
func TestNatCountersOfManySessionsAreOneCallPerChunk(t *testing.T) {
	d, api := withNat(t)
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())); err != nil {
		t.Fatal(err)
	}
	const n = 2*countersChunk + 5
	api.natCounters = map[natKey]natMappingCounters{}
	var keys [][2]string
	for i := 0; i < n; i++ {
		id, ip := fmt.Sprintf("sess-%d", i), fmt.Sprintf("100.64.%d.%d", 1+i/200, 10+i%200)
		mac := fmt.Sprintf("02:00:00:00:%02x:%02x", i/256, i%256)
		if err := d.ApplyEntity("ipoe_session", id, &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
			Id: id, AcId: "ac-1", ClientMac: mac, Addressing: &upv1.SubscriberAddressing{VrfId: "vrf-1", Ipv4Address: ip}}}}); err != nil {
			t.Fatal(err)
		}
		api.ipoeCounters = append(api.ipoeCounters, ipoeCounters{ipoeKey: ipoeKey{SwIfIndex: 101, IPv4: ip}, RxPackets: 1})
		keys = append(keys, [2]string{"ipoe_session", id})
		// The last session has no mapping; the one before it has a
		// mapping the plugin does not answer for.
		if i == n-1 {
			continue
		}
		m := &upv1.NatMapping{Id: "map-" + id, PoolId: "pool-1", InsideIp: ip, SessionId: id, AcId: "ac-1", NetworkInstance: "vrf-1",
			Blocks: []*upv1.NatBlock{{OutsideIp: "203.0.113.5", PortStart: uint32(1024 + 16*i), PortEnd: uint32(1024 + 16*i + 15)}}}
		if err := d.ApplyEntity("nat_mapping", m.Id, mappingEntity(m)); err != nil {
			t.Fatal(err)
		}
		if i != n-2 {
			api.natCounters[natKey{1, ip}] = natMappingCounters{In2outPackets: uint64(i + 1)}
		}
	}
	got := d.SessionCounters(keys)
	if len(got) != n {
		t.Fatalf("%d sessions answered, want %d", len(got), n)
	}
	// n-1 mappings in chunks: two full and the four that remain.
	if want := []int{countersChunk, countersChunk, 4}; !slices.Equal(api.natCounterReads, want) {
		t.Fatalf("nat counter reads named %v mappings, want %v", api.natCounterReads, want)
	}
	for i := 0; i < n; i++ {
		c := got[[2]string{"ipoe_session", fmt.Sprintf("sess-%d", i)}]
		switch {
		case i >= n-2:
			if c.GetNat() != nil {
				t.Fatalf("session %d, with no mapping the plugin answers for, carries %v", i, c.GetNat())
			}
		case c.GetNat().GetIn2OutPackets() != uint64(i+1):
			t.Fatalf("session %d carries %v", i, c.GetNat())
		}
	}
}

// The status report: cgnat_pool_dump's counters under the pool's
// entity id, the plugin's pool id resolved through the mirror; a pool
// the dump lists that no entity names has no name to report under and
// is left out; nothing without the plugin or when the dump fails.
func TestNatPoolStatusesFromTheDump(t *testing.T) {
	d, api := withNat(t)
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())); err != nil {
		t.Fatal(err)
	}
	pool, _ := d.circuits.natPool("pool-1")
	api.natPools = []natPoolDetail{
		{natPoolArgs: pool, SessionCapacity: 1000000, Sessions: 42, Mappings: 3, In2outPackets: 1000, Out2inPackets: 900, SessionsCreated: 50, SessionsExpired: 8,
			PortExhaustionDrops: 1, SessionLimitDrops: 2, RateLimitDrops: 3, Handoffs: 4, HandoffCongestionDrops: 5, NoMappingDrops: 6},
		{natPoolArgs: natPoolArgs{PoolID: 99}, Sessions: 7},
	}
	got := d.NatPoolStatuses()
	if len(got) != 1 {
		t.Fatalf("statuses %v", got)
	}
	s := got[0]
	if s.GetPoolId() != "pool-1" || s.GetSessions() != 42 || s.GetMaxSessions() != 1000000 || s.GetMappings() != 3 ||
		s.GetTranslationsIn2Out() != 1000 || s.GetTranslationsOut2In() != 900 || s.GetSessionsCreated() != 50 || s.GetSessionsExpired() != 8 ||
		s.GetPortExhaustionDrops() != 1 || s.GetSessionLimitDrops() != 2 || s.GetRateLimitDrops() != 3 || s.GetHandoffs() != 4 ||
		s.GetHandoffCongestionDrops() != 5 || s.GetNoMappingDrops() != 6 {
		t.Fatalf("status %+v", s)
	}
	api.failDump = "nat_pools"
	if got := d.NatPoolStatuses(); got != nil {
		t.Fatalf("failed dump reported %v", got)
	}
	d.mu.Lock()
	d.caps.Nat = nil
	d.mu.Unlock()
	if got := d.NatPoolStatuses(); got != nil {
		t.Fatalf("without cgnat reported %v", got)
	}
}

// ADR 0139: a pool the plugin made for fewer sessions than its max-sessions
// works, its status has the number, and the host findings and the log say so
// once; one the plugin sized itself is never short.
func TestAPoolMadeForFewerSessionsIsSaid(t *testing.T) {
	d, api := withNat(t)
	var logged bytes.Buffer
	d.log = slog.New(slog.NewJSONHandler(&logged, nil))
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())); err != nil {
		t.Fatal(err)
	}
	pool, _ := d.circuits.natPool("pool-1")
	for _, c := range []struct {
		asked, capacity uint32
		said            bool
	}{{1_000_000, 400_000, true}, {1_000_000, 400_000, true}, {1_000_000, 1_000_000, false}, {0, 3_900_000, false}} {
		pool.MaxSessions = c.asked
		api.natPools = []natPoolDetail{{natPoolArgs: pool, SessionCapacity: c.capacity}}
		if s := d.NatPoolStatuses(); len(s) != 1 || s[0].GetMaxSessions() != uint64(c.capacity) {
			t.Fatalf("%+v: status %v", c, s)
		}
		if got := slices.Contains(d.HostFindings(), hostprep.FewerNATSessions); got != c.said {
			t.Errorf("%+v: findings %v", c, d.HostFindings())
		}
	}
	if n := strings.Count(logged.String(), `"finding":"fewer-nat-sessions-than-configured"`); n != 1 {
		t.Errorf("%d warnings: %s", n, logged.String())
	}
}

// CGN-102 (ADR 0022 applied to the NAT entities): the pool and mapping
// dumps rebuild the mirror on reattach, so the re-apply of an entity
// that matches what the plugin holds sends nothing (the pool claimed by
// its plugin id, the mapping by its key with the entity supplying the
// id, the session and the port), one that differs is the one upsert,
// and the Hello advertises what cgnat answered.
func TestAdoptionClaimsNatPoolsAndMappings(t *testing.T) {
	d := adoptingDriver(map[string]string{"eth1": "access0"})
	d.caps.Nat = natCaps()
	api := stagedDataplane(t)
	// vrf-1 is table 7 in the staged dataplane; the pool and a mapping
	// as the plugin holds them.
	want := cgnatPool()
	pool := natPoolArgs{PoolID: 7, Filtering: 1, OutsideTable: 0, InsideTables: []uint32{7}, OutsidePrefixes: []string{"203.0.113.0/24"},
		PortRangeStart: 1024, PortRangeEnd: 65535, BlockSize: 512, MaxBlocksPerSubscriber: 4, MaxSessionsPerSubscriber: 2000,
		SessionRateLimit: 100, MaxSessions: 1000000, PortReuseTimeout: 120, UDPTimeout: 300, TCPEstablishedTimeout: 7440,
		TCPTransitoryTimeout: 240, ICMPTimeout: 60, PortKey: 0xfeed}
	api.natPools = []natPoolDetail{{natPoolArgs: pool}}
	api.natMappings = []natMappingArgs{
		{PoolID: 7, Table: 7, InsideIP: "100.64.0.10", Blocks: []natBlock{{"203.0.113.5", 1024, 1535}}},
		{PoolID: 7, Table: 7, InsideIP: "100.64.0.11", Blocks: []natBlock{{"203.0.113.5", 1536, 2047}}},
	}
	d.mu.Lock()
	d.client = api
	d.mu.Unlock()
	rep, err := d.adopt(context.Background(), api)
	if err != nil {
		t.Fatal(err)
	}
	if rep.NatPools != 1 || rep.NatMappings != 2 {
		t.Fatalf("report %+v", rep)
	}
	if caps := d.Capabilities(); len(caps.GetNatModes()) != 1 || caps.GetNatModes()[0] != upv1.NatMode_NAT_MODE_CP_CENTRIC ||
		caps.GetMaxNatMappings() != 1<<20 || caps.GetPluginVersions()["cgnat"] != "1.2" {
		t.Fatalf("capabilities %v", caps)
	}

	for key, e := range stagedEntities() {
		if err := d.ApplyEntity(key[0], key[1], e); err != nil {
			t.Fatalf("%s %s: %v", key[0], key[1], err)
		}
	}
	// Nothing was sent for the circuits: no mapping names them until
	// the entities arrive.
	assertCalls(t, api.calls, nil)
	api.calls = nil
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(want)); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)
	if err := d.ApplyEntity("nat_mapping", "map-1", mappingEntity(cgnatMapping())); err != nil {
		t.Fatal(err)
	}
	// The claimed mapping sends no upsert; its circuit's feature is
	// enabled once (the plugin's enable is idempotent and there is no
	// per-interface adoption).
	assertCalls(t, api.calls, []string{"cgnat if=5 enable=true"})
	if m, ok := d.circuits.natMappingBySession("sess-1"); !ok || m.SwIfIndex != 1 || m.Table != 7 {
		t.Fatalf("claimed mapping %+v %v", m, ok)
	}
	// The second adopted mapping's entity carries a different block: one
	// upsert, the plugin's new shape in place.
	second := cgnatMapping()
	second.Id, second.SessionId, second.InsideIp = "map-2", "sess-2", "100.64.0.11"
	second.Blocks[0].PortStart, second.Blocks[0].PortEnd = 2048, 2559
	if err := d.ApplyEntity("nat_mapping", "map-2", mappingEntity(second)); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"cgnat if=5 enable=true",
		"nat mapping upsert pool=7 table=7 inside=100.64.0.11 if=1 blocks=203.0.113.5:2048-2559 rest=false"})
	// The status report names the adopted pool once an entity claims it.
	if got := d.NatPoolStatuses(); len(got) != 1 || got[0].GetPoolId() != "pool-1" {
		t.Fatalf("statuses %v", got)
	}

	// The dumps failing fail the adoption, like every other dump.
	for _, dump := range []string{"nat_pools", "nat_mappings"} {
		d2 := adoptingDriver(map[string]string{"eth1": "access0"})
		d2.caps.Nat = natCaps()
		api.failDump = dump
		if _, err := d2.adopt(context.Background(), api); err == nil || !strings.Contains(err.Error(), "adopt: injected failure at "+dump) {
			t.Fatalf("%s failure: %v", dump, err)
		}
	}
}

// The first pool of a dataplane epoch states the shallow reassembly's
// bound when the plugin has the fragment path (design/cgnat.md
// "Fragments", rfc4787 REQ-14 a), once: a re-assert and a change of the
// pool leave it alone, and a refusal is named by the pool and retried
// with it.
func TestFirstNatPoolStatesTheReassemblyBound(t *testing.T) {
	d, api := withNat(t)
	d.caps.Nat.Fragments = true
	reass := fmt.Sprintf("ip4 sv reass max=%d timeout=%d", ip4ReassMaxPerWorker, ip4ReassTimeoutMs)
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{poolUpsert, reass})
	changed := cgnatPool()
	changed.Timeouts.UdpSeconds = 120
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(changed)); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{poolUpsert, reass, strings.Replace(poolUpsert, "timeouts=300/", "timeouts=120/", 1)})

	d2, api2 := withNat(t)
	d2.caps.Nat.Fragments = true
	api2.failNext = "ip4 sv reass"
	mustFail(t, d2.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())), "nat_pool pool-1")
	api2.calls = nil
	if err := d2.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api2.calls, []string{poolUpsert, reass})
}

// The feature runs on a circuit while it has a mapping, and the driver
// asks at every mapping's install and delete. The answer is a count the
// registry keeps, not a walk of every mapping: the walk was 94 percent
// of the agent's CPU in a release of 50,000 NAT subscribers
// (research/cgnat-at-scale.md). The count follows a mapping through its
// install, a reshape, a re-assert and its delete.
func TestNatMappingsOnACircuitAreCounted(t *testing.T) {
	d, api := withNat(t)
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())); err != nil {
		t.Fatal(err)
	}
	ac := cgnatMapping().GetAcId()
	second := cgnatMapping()
	second.Id, second.SessionId, second.InsideIp = "map-2", "sess-2", "100.64.0.11"
	second.Blocks = []*upv1.NatBlock{{OutsideIp: "203.0.113.5", PortStart: 1536, PortEnd: 2047}}
	for i, m := range []*upv1.NatMapping{cgnatMapping(), second, cgnatMapping(), second} {
		if err := d.ApplyEntity("nat_mapping", m.GetId(), mappingEntity(m)); err != nil {
			t.Fatal(err)
		}
		if got, want := d.circuits.natMappingsOnCircuit(ac), min(i+1, 2); got != want {
			t.Fatalf("after apply %d the circuit counts %d mappings, want %d", i, got, want)
		}
	}
	grown := cgnatMapping()
	grown.Blocks = append(grown.Blocks, &upv1.NatBlock{OutsideIp: "203.0.113.9", PortStart: 2048, PortEnd: 2559})
	if err := d.ApplyEntity("nat_mapping", "map-1", mappingEntity(grown)); err != nil {
		t.Fatal(err)
	}
	if got := d.circuits.natMappingsOnCircuit(ac); got != 2 {
		t.Fatalf("a reshape left the circuit counting %d mappings, want 2", got)
	}
	api.calls = nil
	if err := d.DeleteEntity("nat_mapping", "map-1"); err != nil {
		t.Fatal(err)
	}
	// One mapping still rides the circuit: the feature stays.
	assertCalls(t, api.calls, []string{"nat mapping del table=1 inside=100.64.0.10"})
	if err := d.DeleteEntity("nat_mapping", "map-2"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"nat mapping del table=1 inside=100.64.0.10",
		"nat mapping del table=1 inside=100.64.0.11", "cgnat if=101 enable=false"})
	if got := len(d.circuits.natOnCircuit); got != 0 {
		t.Fatalf("the registry still counts %d circuits with a mapping", got)
	}
}
