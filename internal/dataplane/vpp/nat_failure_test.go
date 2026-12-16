// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"fmt"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// Every cgnat call VPP refuses is named by the entity it was for, the
// mirror is left as it was, and the next re-assert retries it.
func TestNatCallsRefusedByVppAreNamed(t *testing.T) {
	d, api := withNat(t)
	api.failNext = "nat pool upsert"
	mustFail(t, d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())), "nat_pool pool-1")
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())); err != nil {
		t.Fatal(err)
	}
	// The feature enable refused after the upsert: the mapping is held,
	// the enable is retried on the re-assert.
	api.failNext = "cgnat if="
	mustFail(t, d.ApplyEntity("nat_mapping", "map-1", mappingEntity(cgnatMapping())), "attachment_circuit ac-1")
	api.calls = nil
	if err := d.ApplyEntity("nat_mapping", "map-1", mappingEntity(cgnatMapping())); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"cgnat if=101 enable=true"})
	api.failNext = "nat mapping upsert"
	grown := cgnatMapping()
	grown.Blocks = append(grown.Blocks, &upv1.NatBlock{OutsideIp: "203.0.113.9", PortStart: 2048, PortEnd: 2559})
	mustFail(t, d.ApplyEntity("nat_mapping", "map-1", mappingEntity(grown)), "nat_mapping map-1")
	moved := cgnatMapping()
	moved.InsideIp = "100.64.0.11"
	api.failNext = "nat mapping del"
	mustFail(t, d.ApplyEntity("nat_mapping", "map-1", mappingEntity(moved)), "nat_mapping map-1")
	api.failNext = "nat mapping del"
	mustFail(t, d.DeleteEntity("nat_mapping", "map-1"), "nat_mapping map-1")
	if err := d.DeleteEntity("nat_mapping", "map-1"); err != nil {
		t.Fatal(err)
	}
	api.failNext = "nat pool del"
	mustFail(t, d.DeleteEntity("nat_pool", "pool-1"), "nat_pool pool-1")
	if err := d.DeleteEntity("nat_pool", "pool-1"); err != nil {
		t.Fatal(err)
	}
}

// Without the API connection every cgnat apply and delete says so, and
// the status and counter readers answer nothing rather than zeros.
func TestNatWithoutTheApi(t *testing.T) {
	d, _ := withNat(t)
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyEntity("nat_mapping", "map-1", mappingEntity(cgnatMapping())); err != nil {
		t.Fatal(err)
	}
	client := d.client
	d.client = nil
	mustFail(t, d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())), "not connected")
	mustFail(t, d.ApplyEntity("nat_mapping", "map-1", mappingEntity(cgnatMapping())), "not connected")
	mustFail(t, d.DeleteEntity("nat_mapping", "map-1"), "not connected")
	if st := d.NatPoolStatuses(); st != nil {
		t.Fatalf("statuses without the api: %v", st)
	}
	if c := d.SessionCounters([][2]string{{"ipoe_session", "sess-1"}}); len(c) != 0 {
		t.Fatalf("counters without the api: %v", c)
	}
	d.client = client
	if err := d.DeleteEntity("nat_mapping", "map-1"); err != nil {
		t.Fatal(err)
	}
	d.client = nil
	mustFail(t, d.DeleteEntity("nat_pool", "pool-1"), "not connected")
}

// A pool the plugin cannot hold is refused by name and nothing is sent:
// a filtering mode the capabilities lack, an inside instance that is not
// programmed, more instances or prefixes than the plugin's arrays, no
// outside prefix at all.
func TestNatPoolShapesThePluginCannotHold(t *testing.T) {
	d, api := withNat(t)
	for i := 2; i <= 17; i++ {
		id := fmt.Sprintf("vrf-%d", i)
		if err := d.ApplyEntity("vrf", id, &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: id}}}); err != nil {
			t.Fatal(err)
		}
	}
	// Address-dependent filtering the plugin advertises is taken.
	adf := cgnatPool()
	adf.Filtering = upv1.NatPool_FILTERING_ADDRESS_DEPENDENT
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(adf)); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteEntity("nat_pool", "pool-1"); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	for name, mutate := range map[string]func(p *upv1.NatPool){
		`network instance "vrf-99" not programmed`: func(p *upv1.NatPool) {
			p.InsidePrefixesV2 = append(p.InsidePrefixesV2, &upv1.NatPool_InsidePrefix{Prefix: "10.9.0.0/16", NetworkInstance: "vrf-99"})
		},
		"17 inside network instances": func(p *upv1.NatPool) {
			p.InsidePrefixesV2 = nil
			for i := 1; i <= 17; i++ {
				p.InsidePrefixesV2 = append(p.InsidePrefixesV2, &upv1.NatPool_InsidePrefix{Prefix: fmt.Sprintf("10.%d.0.0/16", i), NetworkInstance: fmt.Sprintf("vrf-%d", i)})
			}
		},
		"no outside prefix": func(p *upv1.NatPool) { p.OutsidePrefixes = nil },
		"17 outside prefixes": func(p *upv1.NatPool) {
			p.OutsidePrefixes = nil
			for i := 0; i < 17; i++ {
				p.OutsidePrefixes = append(p.OutsidePrefixes, fmt.Sprintf("203.0.%d.0/24", i))
			}
		},
	} {
		p := cgnatPool()
		mutate(p)
		if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(p)); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
	}
	assertCalls(t, api.calls, nil)
	d.mu.Lock()
	d.caps.Nat.FilteringEif, d.caps.Nat.FilteringAdf = false, false
	d.mu.Unlock()
	mustFail(t, d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())), "endpoint-independent filtering is not implemented")
	mustFail(t, d.ApplyEntity("nat_pool", "pool-1", poolEntity(adf)), "address-dependent filtering is not implemented")
	assertCalls(t, api.calls, nil)
}

// A re-assert that keeps the mapping's shape and renames what the mirror
// holds for it (the session id the counters resolve through) rewrites
// the mirror and sends nothing; the circuit's feature follows the
// mappings on it across the circuit leaving and coming back; the pool
// statuses come sorted by entity name.
func TestNatMirrorFollowsTheEntityAndTheCircuit(t *testing.T) {
	d, api := withNat(t)
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())); err != nil {
		t.Fatal(err)
	}
	second := cgnatPool()
	second.Id, second.NatInstanceId, second.OutsidePrefixes = "pool-2", 8, []string{"198.51.100.0/24"}
	if err := d.ApplyEntity("nat_pool", "pool-2", poolEntity(second)); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyEntity("nat_mapping", "map-1", mappingEntity(cgnatMapping())); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	renamed := cgnatMapping()
	renamed.SessionId = "sess-9"
	if err := d.ApplyEntity("nat_mapping", "map-1", mappingEntity(renamed)); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)
	if m, ok := d.circuits.natMappingBySession("sess-9"); !ok || m.ID != "map-1" {
		t.Fatalf("mirror after the rename: %+v %v", m, ok)
	}
	// The circuit leaves with the feature disabled on it, and comes back
	// with the feature on because the mapping still names it; a refused
	// disable or enable is the circuit's error.
	api.failNext = "cgnat if="
	mustFail(t, d.DeleteEntity("attachment_circuit", "ac-1"), "attachment_circuit ac-1")
	api.calls = nil
	if err := d.DeleteEntity("attachment_circuit", "ac-1"); err != nil {
		t.Fatal(err)
	}
	if !anyCallContains(api.calls, "cgnat if=101 enable=false") {
		t.Fatalf("the circuit left with the feature on: %v", api.calls)
	}
	api.failNext = "cgnat if="
	mustFail(t, d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)), "attachment_circuit ac-1")
	api.calls = nil
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)); err != nil {
		t.Fatal(err)
	}
	if !anyCallContains(api.calls, "enable=true") {
		t.Fatalf("the circuit came back without the feature: %v", api.calls)
	}
	// A mapping withdrawn after its circuit left syncs no feature.
	if err := d.DeleteEntity("attachment_circuit", "ac-1"); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	if err := d.DeleteEntity("nat_mapping", "map-1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"nat mapping del table=1 inside=100.64.0.10"})
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyEntity("nat_mapping", "map-1", mappingEntity(cgnatMapping())); err != nil {
		t.Fatal(err)
	}
	api.natPools = []natPoolDetail{
		{natPoolArgs: natPoolArgs{PoolID: 8}, Sessions: 2},
		{natPoolArgs: natPoolArgs{PoolID: 7}, Sessions: 1},
	}
	st := d.NatPoolStatuses()
	if len(st) != 2 || st[0].GetPoolId() != "pool-1" || st[1].GetPoolId() != "pool-2" {
		t.Fatalf("statuses %v", st)
	}
}

func anyCallContains(calls []string, want string) bool {
	for _, c := range calls {
		if strings.Contains(c, want) {
			return true
		}
	}
	return false
}

// The destination set's refusals are named by the entity they were for
// and the mirror is left for the re-assert: a set larger than the
// plugin holds, VPP refusing the set as the pool lands (the pool is not
// recorded, so the next apply sends both again) and on the bypass's own
// apply, the api gone for the apply and the delete, and a delete of a
// bypass whose pool already left, which sends nothing.
func TestNatBypassRefusalsAreNamed(t *testing.T) {
	d, api := withNat(t)
	bypass := func(n int) *upv1.Entity {
		b := &upv1.NatBypass{Id: "pool-1", PoolId: "pool-1"}
		for i := 0; i < n; i++ {
			b.Destinations = append(b.Destinations, &upv1.NatBypass_Destination{Prefix: fmt.Sprintf("10.9.%d.0/24", i)})
		}
		return &upv1.Entity{Kind: &upv1.Entity_NatBypass{NatBypass: b}}
	}
	mustFail(t, d.ApplyEntity("nat_bypass", "pool-1", bypass(33)), "33 destinations, the plugin holds 32")
	if err := d.ApplyEntity("nat_bypass", "pool-1", bypass(1)); err != nil {
		t.Fatal(err)
	}
	api.failNext = "nat destinations"
	mustFail(t, d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())), "nat_bypass pool-1")
	if _, ok := d.circuits.natPool("pool-1"); ok {
		t.Fatal("a pool whose set was refused is recorded")
	}
	api.calls = nil
	if err := d.ApplyEntity("nat_pool", "pool-1", poolEntity(cgnatPool())); err != nil {
		t.Fatal(err)
	}
	if n := len(api.calls); n < 2 || !strings.Contains(api.calls[0], "nat pool upsert") || api.calls[n-1] != "nat destinations pool=7 set=10.9.0.0/24:0-0" {
		t.Fatalf("the retry: %v", api.calls)
	}
	api.failNext = "nat destinations"
	mustFail(t, d.ApplyEntity("nat_bypass", "pool-1", bypass(2)), "nat_bypass pool-1")
	client := d.client
	d.client = nil
	mustFail(t, d.ApplyEntity("nat_bypass", "pool-1", bypass(2)), "not connected")
	mustFail(t, d.DeleteEntity("nat_bypass", "pool-1"), "not connected")
	d.client = client
	// A clear the plugin refused keeps the bypass held; the retry clears.
	api.failNext = "nat destinations"
	mustFail(t, d.DeleteEntity("nat_bypass", "pool-1"), "nat_bypass pool-1")
	if _, held := d.circuits.natBypass("pool-1"); !held {
		t.Fatal("a refused clear forgot the bypass")
	}
	api.calls = nil
	if err := d.DeleteEntity("nat_bypass", "pool-1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"nat destinations pool=7 set="})
	// The pool gone first: the delete has nothing to clear.
	if err := d.ApplyEntity("nat_bypass", "pool-1", bypass(1)); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteEntity("nat_pool", "pool-1"); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	if err := d.DeleteEntity("nat_bypass", "pool-1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)
	if _, held := d.circuits.natBypass("pool-1"); held {
		t.Fatal("bypass still held")
	}
}
