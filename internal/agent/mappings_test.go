// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// mappingDataplane is the mock as a dataplane with NAT sees a batch:
// one mapping per inside address, a second entity at a held address
// refused, a gate that holds every mapping apply until the number
// given are in its hands at once, and what it was asked, in order.
type mappingDataplane struct {
	*Mock
	mu       sync.Mutex
	holder   map[string]string
	insides  map[string][]string
	applied  int
	deleted  []string
	together int
	waiting  int
	open     chan struct{}
	// early is the sessions applied before every mapping of the batch.
	early   []string
	expects int
}

func newMappingDataplane(together, expects int) *mappingDataplane {
	return &mappingDataplane{Mock: NewMock(), holder: map[string]string{}, insides: map[string][]string{},
		together: together, expects: expects, open: make(chan struct{})}
}

func (d *mappingDataplane) ApplyEntity(typeName, id string, e *upv1.Entity) error {
	switch typeName {
	case "ipoe_session":
		d.mu.Lock()
		if d.applied < d.expects {
			d.early = append(d.early, id)
		}
		d.mu.Unlock()
	case natMapping:
		d.mu.Lock()
		if d.together > 0 {
			d.waiting++
			if d.waiting == d.together {
				close(d.open)
			}
		}
		d.mu.Unlock()
		if d.together > 0 {
			select {
			case <-d.open:
			case <-time.After(5 * time.Second):
				return errors.New("the mapping applies were not in the dataplane's hands together")
			}
		}
		inside := e.GetNatMapping().GetInsideIp()
		d.mu.Lock()
		d.applied++
		d.insides[id] = append(d.insides[id], inside)
		other, held := d.holder[inside]
		if !held {
			d.holder[inside] = id
		}
		d.mu.Unlock()
		if held && other != id {
			return errors.New("already mapped by " + other)
		}
	}
	return d.Mock.ApplyEntity(typeName, id, e)
}

func (d *mappingDataplane) DeleteEntity(typeName, id string) error {
	d.mu.Lock()
	d.deleted = append(d.deleted, typeName+"/"+id)
	d.mu.Unlock()
	return d.Mock.DeleteEntity(typeName, id)
}

func mappingEntity(id, inside string) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_NatMapping{NatMapping: &upv1.NatMapping{Id: id, SessionId: id,
		NetworkInstance: "default", InsideIp: inside}}}
}

// The mappings of one batch are in the dataplane's hands together, and
// every one of them is applied before the first session: a session
// ahead of its mapping forwards untranslated (applyRank). The gate lets
// no mapping return until all four wait, so mappings applied one at a
// time fail here; one at a time they were what held a ramp of NAT
// subscribers to a third of the rate of a ramp without
// (research/cgnat-at-scale.md).
func TestBatchAppliesItsMappingsTogetherBeforeItsSessions(t *testing.T) {
	dp := newMappingDataplane(4, 4)
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	st := &scriptedStream{ctx: context.Background()}
	r := a.applyBatch(st, &upv1.Apply{Generation: gen(2), Upserts: []*upv1.Entity{
		ipoeEntity("s-1", ""), mappingEntity("s-1", "100.64.0.1"), ipoeEntity("s-2", ""), mappingEntity("s-2", "100.64.0.2"),
		vrfEntity("vrf-1"), mappingEntity("s-3", "100.64.0.3"), ipoeEntity("s-3", ""), mappingEntity("s-4", "100.64.0.4"), ipoeEntity("s-4", ""),
	}}, false, nil)
	if r.applied != 9 || r.failed != 0 {
		t.Fatalf("applied %d, failed %d, want 9 and 0: %v", r.applied, r.failed, r.statuses)
	}
	if len(dp.early) != 0 {
		t.Fatalf("sessions %v were applied before every mapping of the batch", dp.early)
	}
}

// Two entities that name one inside address are applied in the order
// sent, so the second is the one refused, as it is one at a time; and
// a mapping sent twice with two addresses leaves the dataplane with the
// later one.
func TestBatchAppliesTheMappingsOfOneAddressInOrder(t *testing.T) {
	dp := newMappingDataplane(0, 0)
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	st := &scriptedStream{ctx: context.Background()}
	var ups []*upv1.Entity
	for range 50 {
		ups = append(ups, mappingEntity("m-1", "100.64.0.1"), mappingEntity("m-2", "100.64.0.1"), mappingEntity("m-3", "100.64.0.3"))
	}
	r := a.applyBatch(st, &upv1.Apply{Generation: gen(2), Upserts: ups}, false, nil)
	if r.applied != 100 || r.failed != 50 {
		t.Fatalf("applied %d, failed %d, want 100 and 50", r.applied, r.failed)
	}
	for i, s := range r.statuses {
		want := upv1.ApplyResult_APPLY_RESULT_OK
		if s.GetEntityId() == "m-2" {
			want = upv1.ApplyResult_APPLY_RESULT_ERROR
		}
		if s.GetEntityId() != ups[i].GetNatMapping().GetId() || s.GetResult() != want {
			t.Fatalf("status %d is %s %v, want %s %v", i, s.GetEntityId(), s.GetResult(), ups[i].GetNatMapping().GetId(), want)
		}
	}

	moved := newMappingDataplane(0, 0)
	a = New(slog.Default(), "node-1", "up-lab-1", moved, testMirror(t))
	ups = nil
	for i := range 40 {
		ups = append(ups, mappingEntity("m-1", "100.64.1."+string(rune('0'+i%2))), mappingEntity("m-2", "100.64.2.1"))
	}
	if r := a.applyBatch(st, &upv1.Apply{Generation: gen(2), Upserts: ups}, false, nil); r.failed != 0 {
		t.Fatalf("%d failed: %v", r.failed, r.statuses)
	}
	for i, inside := range moved.insides["m-1"] {
		if want := "100.64.1." + string(rune('0'+i%2)); inside != want {
			t.Fatalf("m-1's apply %d carried %s, out of the order sent (%s)", i, inside, want)
		}
	}
}

// A batch's deletions end the sessions, then their mappings together,
// then what the mappings name.
func TestBatchDeletesItsMappingsAfterItsSessions(t *testing.T) {
	dp := newMappingDataplane(0, 0)
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	st := &scriptedStream{ctx: context.Background()}
	a.applyBatch(st, &upv1.Apply{Generation: gen(2), Upserts: []*upv1.Entity{
		vrfEntity("vrf-1"), mappingEntity("s-1", "100.64.0.1"), mappingEntity("s-2", "100.64.0.2"),
		ipoeEntity("s-1", ""), ipoeEntity("s-2", "")}}, false, nil)
	r := a.applyBatch(st, &upv1.Apply{Generation: gen(3), Deletions: []*upv1.Deletion{
		{EntityType: "vrf", EntityId: "vrf-1"}, {EntityType: natMapping, EntityId: "s-1"},
		{EntityType: "ipoe_session", EntityId: "s-1"}, {EntityType: natMapping, EntityId: "s-2"},
		{EntityType: "ipoe_session", EntityId: "s-2"},
	}}, false, nil)
	if r.failed != 0 {
		t.Fatalf("%d deletions failed", r.failed)
	}
	if len(dp.deleted) != 5 || dp.deleted[4] != "vrf/vrf-1" {
		t.Fatalf("deleted %v, want the sessions, the mappings and then the vrf", dp.deleted)
	}
	sessions, mappings := slices.Sorted(slices.Values(dp.deleted[:2])), slices.Sorted(slices.Values(dp.deleted[2:4]))
	if !slices.Equal(sessions, []string{"ipoe_session/s-1", "ipoe_session/s-2"}) || !slices.Equal(mappings, []string{"nat_mapping/s-1", "nat_mapping/s-2"}) {
		t.Fatalf("deleted %v", dp.deleted)
	}
	for _, id := range []string{"s-1", "s-2"} {
		if dp.Has(natMapping, id) || dp.Has("ipoe_session", id) {
			t.Fatalf("%s is still held", id)
		}
	}
}

// A tunnel and its sessions in one batch: the tunnel is in the
// dataplane before any session that names it is offered. Applied in
// one group with them it was a race the session lost some of the time,
// refused as "l2tp_tunnel not programmed" and left to the retry.
func TestBatchAppliesATunnelBeforeItsSessions(t *testing.T) {
	for range 50 {
		dp := NewMock()
		a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
		st := &scriptedStream{ctx: context.Background()}
		ups := []*upv1.Entity{}
		for _, id := range []string{"s-1", "s-2", "s-3", "s-4"} {
			ups = append(ups, &upv1.Entity{Kind: &upv1.Entity_L2TpSession{L2TpSession: &upv1.L2TpSession{Id: id, TunnelId: "t-1", AcId: "ac-1"}}})
		}
		ups = append(ups, &upv1.Entity{Kind: &upv1.Entity_L2TpTunnel{L2TpTunnel: &upv1.L2TpTunnel{Id: "t-1"}}})
		if r := a.applyBatch(st, &upv1.Apply{Generation: gen(2), Upserts: ups}, false, nil); r.applied != 5 || r.failed != 0 {
			t.Fatalf("applied %d, failed %d, want 5 and 0: %v", r.applied, r.failed, r.statuses)
		}
	}
}
