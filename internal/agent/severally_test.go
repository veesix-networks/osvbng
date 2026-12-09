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

// sessionDataplane is the mock with what it was asked for each session
// kept in order, a refusal by id, and a gate that holds every session
// apply until the number given are in its hands at once.
type sessionDataplane struct {
	*Mock
	mu      sync.Mutex
	shapes  map[string][]string
	deleted []string
	refuse  map[string]bool
	// together is how many session applies must be waiting before any
	// returns; 0 gates nothing.
	together int
	waiting  int
	open     chan struct{}
}

func newSessionDataplane(together int) *sessionDataplane {
	return &sessionDataplane{Mock: NewMock(), shapes: map[string][]string{}, refuse: map[string]bool{},
		together: together, open: make(chan struct{})}
}

func (d *sessionDataplane) ApplyEntity(typeName, id string, e *upv1.Entity) error {
	if typeName != "ipoe_session" {
		return d.Mock.ApplyEntity(typeName, id, e)
	}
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
			return errors.New("the session applies were not in the dataplane's hands together")
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.refuse[id] {
		return errors.New("refused")
	}
	d.shapes[id] = append(d.shapes[id], e.GetIpoeSession().GetAddressing().GetIpv6Address())
	return d.Mock.ApplyEntity(typeName, id, e)
}

func (d *sessionDataplane) DeleteEntity(typeName, id string) error {
	d.mu.Lock()
	d.deleted = append(d.deleted, typeName+"/"+id)
	d.mu.Unlock()
	return d.Mock.DeleteEntity(typeName, id)
}

func ipoeEntity(id, ipv6 string) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{Id: id,
		Addressing: &upv1.SubscriberAddressing{Ipv4Address: "100.64.0.1", Ipv6Address: ipv6}}}}
}

// The sessions of one batch are in the dataplane's hands together: one
// call at a time was what held the UP to about 1,150 sessions a second
// (research/up-apply-rate.md). The gate lets none return until all
// four wait, so a batch applied one at a time fails here.
func TestBatchAppliesItsSessionsTogether(t *testing.T) {
	dp := newSessionDataplane(4)
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	st := &scriptedStream{ctx: context.Background()}
	r := a.applyBatch(st, &upv1.Apply{Generation: gen(2), Upserts: []*upv1.Entity{
		ipoeEntity("s-1", ""), ipoeEntity("s-2", ""), vrfEntity("vrf-1"), ipoeEntity("s-3", ""), ipoeEntity("s-4", ""),
	}}, false, nil)
	if r.applied != 5 || r.failed != 0 {
		t.Fatalf("applied %d, failed %d, want 5 and 0: %v", r.applied, r.failed, r.statuses)
	}
}

// A merged batch can carry one session twice, its install and then a
// family joining (the CP's applyQueue.next appends Applies): the two
// are applied in the order sent, so the dataplane is left with the
// later shape, and each status is its own entity's.
func TestBatchAppliesOneSessionsUpsertsInOrder(t *testing.T) {
	dp := newSessionDataplane(0)
	dp.refuse["s-2"] = true
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	st := &scriptedStream{ctx: context.Background()}
	var ups []*upv1.Entity
	for range 50 {
		ups = append(ups, ipoeEntity("s-1", ""), ipoeEntity("s-2", ""), ipoeEntity("s-3", ""),
			ipoeEntity("s-1", "2001:db8::1"), ipoeEntity("s-3", "2001:db8::3"))
	}
	r := a.applyBatch(st, &upv1.Apply{Generation: gen(2), Upserts: ups}, false, nil)
	if r.applied != 200 || r.failed != 50 {
		t.Fatalf("applied %d, failed %d, want 200 and 50", r.applied, r.failed)
	}
	for i, s := range r.statuses {
		want := upv1.ApplyResult_APPLY_RESULT_OK
		if s.GetEntityId() == "s-2" {
			want = upv1.ApplyResult_APPLY_RESULT_ERROR
		}
		if s.GetEntityId() != ups[i].GetIpoeSession().GetId() || s.GetResult() != want {
			t.Fatalf("status %d is %s %v, want %s %v", i, s.GetEntityId(), s.GetResult(), ups[i].GetIpoeSession().GetId(), want)
		}
	}
	for _, id := range []string{"s-1", "s-3"} {
		got := dp.shapes[id]
		if len(got) != 100 {
			t.Fatalf("%s applied %d times, want 100", id, len(got))
		}
		for i, v6 := range got {
			if (v6 == "") != (i%2 == 0) {
				t.Fatalf("%s: apply %d carried ipv6 %q, out of the order sent", id, i, v6)
			}
		}
	}
}

// A batch's session deletions run together and before what the
// sessions name, and each failure is its own entity's.
func TestBatchDeletesItsSessionsBeforeWhatTheyName(t *testing.T) {
	dp := newSessionDataplane(0)
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	st := &scriptedStream{ctx: context.Background()}
	a.applyBatch(st, &upv1.Apply{Generation: gen(2), Upserts: []*upv1.Entity{
		vrfEntity("vrf-1"), ipoeEntity("s-1", ""), ipoeEntity("s-2", ""), ipoeEntity("s-3", "")}}, false, nil)
	r := a.applyBatch(st, &upv1.Apply{Generation: gen(3), Deletions: []*upv1.Deletion{
		{EntityType: "vrf", EntityId: "vrf-1"}, {EntityType: "ipoe_session", EntityId: "s-1"},
		{EntityType: "ipoe_session", EntityId: "s-2"}, {EntityType: "ipoe_session", EntityId: "s-3"},
	}}, false, nil)
	if r.failed != 0 {
		t.Fatalf("%d deletions failed", r.failed)
	}
	if len(dp.deleted) != 4 || dp.deleted[3] != "vrf/vrf-1" {
		t.Fatalf("deleted %v, want the three sessions and then the vrf", dp.deleted)
	}
	sessions := slices.Sorted(slices.Values(dp.deleted[:3]))
	if !slices.Equal(sessions, []string{"ipoe_session/s-1", "ipoe_session/s-2", "ipoe_session/s-3"}) {
		t.Fatalf("deleted %v", dp.deleted)
	}
	for _, id := range []string{"s-1", "s-2", "s-3"} {
		if dp.Has("ipoe_session", id) {
			t.Fatalf("%s is still held", id)
		}
	}
}
