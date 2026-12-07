// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package qos_test

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/cp/access"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/qos"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

// fakePlacer holds what the reconciler placed per UP and what each UP
// advertised, the network-instances tests' shape.
type fakePlacer struct {
	mu     sync.Mutex
	placed map[string]map[string]*upv1.Entity
	caps   map[string]*upv1.Capabilities
	calls  int
}

func (f *fakePlacer) Capabilities(up string) (*upv1.Capabilities, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.caps[up]
	return c, ok
}

func (f *fakePlacer) PlacedEntities(up string) []*upv1.Entity {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*upv1.Entity
	for _, e := range f.placed[up] {
		out = append(out, e)
	}
	return out
}

func (f *fakePlacer) ApplyTo(up string, upserts []*upv1.Entity, dels []*upv1.Deletion) (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.placed[up] == nil {
		f.placed[up] = map[string]*upv1.Entity{}
	}
	for _, e := range upserts {
		_, id, _ := contract.EntityKey(e)
		f.placed[up][id] = e
	}
	for _, d := range dels {
		delete(f.placed[up], d.GetEntityId())
	}
	return 1, nil
}

func (f *fakePlacer) profile(up, id string) *upv1.SchedulerProfile {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.placed[up][id].GetSchedulerProfile()
}

// startWith runs the datastore with the qos component on a placer of
// its own: the tests drive a reconciler on p by hand and count what it
// places, and the started component's reconciler would otherwise race
// them to the same placer (it won on the hosted runner, once).
func startWith(t *testing.T) *config.Datastore {
	t.Helper()
	own := &fakePlacer{placed: map[string]map[string]*upv1.Entity{}, caps: map[string]*upv1.Capabilities{}}
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)},
		userplanes.Registration(nil), netinst.Registration(noPlacer{}), access.Registration(noPlacer{}), pipeline.Registration(), qos.Registration(own))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := comp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { comp.Stop(context.Background()) })
	return comp.Datastore()
}

func commitJSON(t *testing.T, ds *config.Datastore, js string) {
	t.Helper()
	v, err := config.DecodeJSON([]byte(js))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.MergeJSON(config.Path{}, v, false)
	}); err != nil {
		t.Fatal(err)
	}
}

const twoProfiles = `{"qos": {"scheduler-profiles": {"scheduler-profile": [
  {"config": {"name": "shaped", "burst": 16000, "queue-limit": 64000}},
  {"config": {"name": "dsl", "class-mode": "DIFFSERV3", "burst": 1500, "queue-limit": 32000, "overhead": 40, "mpu": 64, "atm": true, "codel-target": 8000, "codel-interval": 150000}}]}}}`

func userPlanes(names ...string) string {
	var ups []string
	for _, n := range names {
		ups = append(ups, `{"config": {"name": "`+n+`"}}`)
	}
	return `{"user-planes": {"user-plane": [` + strings.Join(ups, ",") + `]}}`
}

// QOS-4, QOS-6, QOS-7, QOS-41 (ADR 0060 point 8): every scheduler
// profile of the tree reaches every user plane the tree names as a
// SchedulerProfile entity, placed or not yet, the shape as the tree
// holds it with the defaults filled in; an unchanged tree places
// nothing again, a changed profile is one upsert, a profile gone from
// the tree is one deletion, and a UP named later gets the set on the
// next reconcile.
func TestSchedulerProfilesAreProjectedPerUP(t *testing.T) {
	p := &fakePlacer{placed: map[string]map[string]*upv1.Entity{}, caps: map[string]*upv1.Capabilities{
		"up1": {QosScheduler: true}}}
	ds := startWith(t)
	r := qos.Registration(p).Reconcilers[0]
	if r.Name() != "scheduler-profiles" || r.Priority() != 0 {
		t.Fatal("reconciler identity")
	}
	commitJSON(t, ds, userPlanes("up1", "up2"))
	commitJSON(t, ds, twoProfiles)
	tree, _ := ds.Running()
	n, err := r.Reconcile(context.Background(), tree)
	if err != nil || n != 4 {
		t.Fatalf("placed %d, %v", n, err)
	}
	want := &upv1.SchedulerProfile{Id: "shaped", ClassMode: upv1.SchedulerProfile_CLASS_MODE_DIFFSERV4, BurstBytes: 16000, QueueLimitBytes: 64000,
		CodelTargetUs: 5000, CodelIntervalUs: 100000}
	dsl := &upv1.SchedulerProfile{Id: "dsl", ClassMode: upv1.SchedulerProfile_CLASS_MODE_DIFFSERV3, BurstBytes: 1500, QueueLimitBytes: 32000,
		OverheadBytes: 40, MpuBytes: 64, Atm: true, CodelTargetUs: 8000, CodelIntervalUs: 150000}
	for _, up := range []string{"up1", "up2"} {
		if !proto.Equal(p.profile(up, "shaped"), want) || !proto.Equal(p.profile(up, "dsl"), dsl) {
			t.Fatalf("%s holds %v %v", up, p.profile(up, "shaped"), p.profile(up, "dsl"))
		}
	}
	// Unchanged: nothing placed, no call.
	calls := p.calls
	if n, err := r.Reconcile(context.Background(), tree); err != nil || n != 0 || p.calls != calls {
		t.Fatalf("re-placed %d, %v", n, err)
	}
	// A changed limit is one upsert per UP; a profile removed is one
	// deletion per UP.
	commitJSON(t, ds, `{"qos": {"scheduler-profiles": {"scheduler-profile": [{"config": {"name": "shaped", "queue-limit": 128000}}]}}}`)
	tree, _ = ds.Running()
	if n, err := r.Reconcile(context.Background(), tree); err != nil || n != 2 || p.profile("up2", "shaped").GetQueueLimitBytes() != 128000 {
		t.Fatalf("after the change: %d %v %v", n, err, p.profile("up2", "shaped"))
	}
	if _, err := ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.Delete(config.MustParsePath("/qos/scheduler-profiles/scheduler-profile[name=dsl]"))
	}); err != nil {
		t.Fatal(err)
	}
	tree, _ = ds.Running()
	if n, err := r.Reconcile(context.Background(), tree); err != nil || n != 2 || p.profile("up1", "dsl") != nil || p.profile("up1", "shaped") == nil {
		t.Fatalf("after the deletion: %d %v", n, err)
	}
	// A third UP named later gets the set.
	commitJSON(t, ds, userPlanes("up3"))
	tree, _ = ds.Running()
	if n, err := r.Reconcile(context.Background(), tree); err != nil || n != 1 || p.profile("up3", "shaped") == nil {
		t.Fatalf("the late UP: %d %v", n, err)
	}
}

// ADR 0060 point 8 (ADR 0057 point 7's shape): a UP that associated
// without qos_scheduler receives no profile and the component stays
// unconverged naming it; the other UPs are placed; a UP that has not
// associated is placed; a tree without profiles converges on a UP
// without the bit.
func TestSchedulerProfilesSkipAUPWithoutTheBit(t *testing.T) {
	p := &fakePlacer{placed: map[string]map[string]*upv1.Entity{}, caps: map[string]*upv1.Capabilities{
		"up1": {QosScheduler: true}, "up2": {QosPolicer: true}}}
	ds := startWith(t)
	r := qos.Registration(p).Reconcilers[0]
	commitJSON(t, ds, userPlanes("up1", "up2", "up3"))
	tree, _ := ds.Running()
	if n, err := r.Reconcile(context.Background(), tree); err != nil || n != 0 {
		t.Fatalf("an empty tree: %d %v", n, err)
	}
	commitJSON(t, ds, twoProfiles)
	tree, _ = ds.Running()
	n, err := r.Reconcile(context.Background(), tree)
	if err == nil || !strings.Contains(err.Error(), "user-plane up2 does not advertise qos_scheduler") || n != 4 {
		t.Fatalf("placed %d, %v", n, err)
	}
	if p.profile("up1", "shaped") == nil || p.profile("up3", "shaped") == nil || p.profile("up2", "shaped") != nil {
		t.Fatalf("placed on the wrong UPs: %v", p.placed)
	}
}

// refusingPlacer accepts nothing: the CP's placement store is down.
type refusingPlacer struct{ *fakePlacer }

func (refusingPlacer) ApplyTo(string, []*upv1.Entity, []*upv1.Deletion) (uint64, error) {
	return 0, errors.New("journal down")
}

// A placement the store refuses is the reconciler's error, named by
// the UP, and the component stays unconverged.
func TestSchedulerProfilesReportAPlacementThatCannotBeStored(t *testing.T) {
	p := &fakePlacer{placed: map[string]map[string]*upv1.Entity{}, caps: map[string]*upv1.Capabilities{}}
	ds := startWith(t)
	commitJSON(t, ds, userPlanes("up1"))
	commitJSON(t, ds, twoProfiles)
	tree, _ := ds.Running()
	r := qos.Registration(refusingPlacer{p}).Reconcilers[0]
	if n, err := r.Reconcile(context.Background(), tree); err == nil || !strings.Contains(err.Error(), `place on "up1": journal down`) || n != 0 {
		t.Fatalf("applied %d, err %v", n, err)
	}
}
