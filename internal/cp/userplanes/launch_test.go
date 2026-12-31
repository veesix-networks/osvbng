// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package userplanes

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// fakePlacer is cp.Server's placement as the reconciler sees it.
type fakePlacer struct {
	mu   sync.Mutex
	byUP map[string]map[string]*upv1.Entity
	fail bool
}

func (f *fakePlacer) PlacedEntities(up string) []*upv1.Entity {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*upv1.Entity
	for _, e := range f.byUP[up] {
		out = append(out, e)
	}
	return out
}

func (f *fakePlacer) PlacedUPs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for up := range f.byUP {
		out = append(out, up)
	}
	return out
}

func (f *fakePlacer) ApplyTo(up string, upserts []*upv1.Entity, dels []*upv1.Deletion) (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return 0, errors.New("journal refused")
	}
	if f.byUP[up] == nil {
		f.byUP[up] = map[string]*upv1.Entity{}
	}
	for _, e := range upserts {
		typeName, id, _ := contract.EntityKey(e)
		f.byUP[up][typeName+"/"+id] = e
	}
	for _, d := range dels {
		delete(f.byUP[up], d.GetEntityType()+"/"+d.GetEntityId())
	}
	if len(f.byUP[up]) == 0 {
		delete(f.byUP, up)
	}
	return 1, nil
}

func (f *fakePlacer) launch(up string) *upv1.DataplaneLaunch {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.byUP[up]["dataplane_launch/"+up].GetDataplaneLaunch()
}

// A user plane's entry, or a port's, that comes or goes whole is classed
// by what it holds when the user plane is running, and asks for nothing
// before it exists (osvbng #799).
func TestAnEntryIsClassedByWhatItHolds(t *testing.T) {
	const launch = `"dataplane": {"config": {"workers": 2}}`
	const device = `"ports": {"port": [{"config": {"name": "access0", "device": ["0000:01:00.0"]}}]}`
	const plain = `"ports": {"port": [{"config": {"name": "access0", "mtu": 1600}}]}`
	entry := func(up, holds string) string {
		return `{"user-planes": {"user-plane": [{"config": {"name": "` + up + `"}, ` + holds + `}]}}`
	}
	for _, tc := range []struct {
		name, before, after string
		want                string
	}{
		{"launch settings on a running user plane", "", entry("up1", launch), "user-plane up1"},
		{"a port's device on a running user plane", "", entry("up1", device), "user-plane up1 port access0"},
		{"a port added with its device", entry("up1", plain), entry("up1", `"ports": {"port": [{"config": {"name": "core0", "device": ["0000:01:00.1"]}}]}`), "user-plane up1 port core0"},
		{"nothing a restart takes", "", entry("up1", plain), ""},
		{"a user plane that does not run yet", "", entry("up2", launch), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			comp, err := config.New(slog.Default(), nil, config.ComponentOptions{}, Registration(&fakeSource{}))
			if err != nil {
				t.Fatal(err)
			}
			ds := comp.Datastore()
			put := func(doc string, ack ...config.Impact) error {
				_, err := ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test", Acknowledge: ack}, func(tree *config.Tree) error {
					return tree.MergeJSON(config.Path{}, mustJSON(t, doc), false)
				})
				return err
			}
			if tc.before != "" {
				if err := put(tc.before); err != nil {
					t.Fatal(err)
				}
			}
			err = put(tc.after)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "(dataplane-restart: "+tc.want+")") {
				t.Fatalf("unacknowledged: %v", err)
			}
			if err := put(tc.after, config.DataplaneRestart); err != nil {
				t.Fatalf("acknowledged: %v", err)
			}
			remove := func(ack ...config.Impact) error {
				_, err := ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test", Acknowledge: ack}, func(tree *config.Tree) error {
					return tree.Delete(config.MustParsePath("/user-planes/user-plane[name=up1]"))
				})
				return err
			}
			if err := remove(); err == nil || !strings.Contains(err.Error(), "dataplane-restart") {
				t.Fatalf("its removal, unacknowledged: %v", err)
			}
			if err := remove(config.DataplaneRestart); err != nil {
				t.Fatalf("its removal, acknowledged: %v", err)
			}
		})
	}
}

// placingSource is the server as main hands it over: the source of
// the UPs' state and the placer of their entities.
type placingSource struct {
	*fakeSource
	*fakePlacer
}

func startPlaced(t *testing.T, p *fakePlacer) *config.Component {
	t.Helper()
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(10)}, Registration(placingSource{&fakeSource{}, p}))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := comp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	<-comp.Ready()
	return comp
}

func commit(t *testing.T, comp *config.Component, doc string, ack ...config.Impact) (*config.Generation, error) {
	t.Helper()
	d := comp.Datastore()
	cand, err := d.Enter("op")
	if err != nil {
		t.Fatal(err)
	}
	if err := cand.Tree().MergeJSON(root, mustJSON(t, doc), false); err != nil {
		t.Fatal(err)
	}
	g, err := d.Commit(config.CommitRequest{Principal: "op", Frontend: "test", Acknowledge: ack})
	if err != nil {
		d.Discard("op")
	}
	return g, err
}

// ULS-1, ULS-2: a launch setting is dataplane-restart naming its UP,
// refused without the acknowledgement and staged with it; any other
// change of a UP is hitless.
func TestLaunchSettingsClassifiedDataplaneRestart(t *testing.T) {
	comp := startPlaced(t, &fakePlacer{byUP: map[string]map[string]*upv1.Entity{}})
	if _, err := commit(t, comp, twoUPs); err != nil {
		t.Fatalf("ports and descriptions are hitless: %v", err)
	}
	doc := `{"user-plane":[{"config":{"name":"up1"},"dataplane":{"config":{"workers":2}}}]}`
	var imp *config.ErrImpact
	if _, err := commit(t, comp, doc); !errors.As(err, &imp) || !strings.Contains(err.Error(), "dataplane-restart") ||
		imp.Unacknowledged[0].Entity != "user-plane up1" {
		t.Fatalf("unacknowledged: %v", err)
	}
	g, err := commit(t, comp, doc, config.DataplaneRestart)
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Staged) != 1 || g.Staged[0].Entity != "user-plane up1" {
		t.Fatalf("staged %+v", g.Staged)
	}
}

// ULS-4: one DataplaneLaunch per UP with a setting, placed on that UP
// with the zeros of unset leaves; a change re-places it, removing the
// settings deletes it, and a UP with none gets none.
func TestLaunchEntityPlacedPerUP(t *testing.T) {
	p := &fakePlacer{byUP: map[string]map[string]*upv1.Entity{}}
	comp := startPlaced(t, p)
	if _, err := commit(t, comp, `{"user-plane":[{"config":{"name":"up1"},"dataplane":{"config":{"workers":2,"heap-size":1024,"stats-size":512}}},{"config":{"name":"up2"}}]}`, config.DataplaneRestart); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "placed", func() bool { return p.launch("up1") != nil })
	if l := p.launch("up1"); l.GetWorkers() != 2 || l.GetHeapSizeMb() != 1024 || l.GetStatsSizeMb() != 512 || l.GetPacketBuffers() != 0 || l.GetProfile() != upv1.DataplaneLaunch_PROFILE_BNG {
		t.Fatalf("up1 %v", l)
	}
	if p.launch("up2") != nil {
		t.Fatal("up2 has no settings and got an entity")
	}
	// The profile alone is a setting (ADR 0062 point 13): placed as
	// PROFILE_CGNAT with the other leaves at their defaults.
	if _, err := commit(t, comp, `{"user-plane":[{"config":{"name":"up2"},"dataplane":{"config":{"profile":"CGNAT"}}}]}`, config.DataplaneRestart); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "up2's profile placed", func() bool { return p.launch("up2").GetProfile() == upv1.DataplaneLaunch_PROFILE_CGNAT })
	if _, err := commit(t, comp, `{"user-plane":[{"config":{"name":"up1"},"dataplane":{"config":{"packet-buffers":32768}}}]}`, config.DataplaneRestart); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "re-placed", func() bool { return p.launch("up1").GetPacketBuffers() == 32768 })
	// AUTO is the user plane's to count (ADR 0136).
	if _, err := commit(t, comp, `{"user-plane":[{"config":{"name":"up1"},"dataplane":{"config":{"workers":"AUTO"}}}]}`, config.DataplaneRestart); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "auto placed", func() bool { return p.launch("up1").GetWorkersAuto() && p.launch("up1").GetWorkers() == 0 })
	// A zero the operator wrote is told from none written (ADR 0137).
	if _, err := commit(t, comp, `{"user-plane":[{"config":{"name":"up1"},"dataplane":{"config":{"workers":0}}}]}`, config.DataplaneRestart); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "zero placed", func() bool {
		return p.launch("up1").GetWorkersGiven() && !p.launch("up1").GetWorkersAuto() && !p.launch("up2").GetWorkersGiven()
	})

	d := comp.Datastore()
	cand, _ := d.Enter("op")
	if err := cand.Tree().Delete(config.MustParsePath("/user-planes/user-plane[name=up1]/dataplane")); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Commit(config.CommitRequest{Principal: "op", Frontend: "test", Acknowledge: []config.Impact{config.DataplaneRestart}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "deleted", func() bool { return p.launch("up1") == nil })

	// A placement the journal refuses fails the run, for the driver's
	// retry.
	p.fail = true
	r := &reconciler{placer: p}
	if r.Name() != "sci-render" || r.Priority() != 0 {
		t.Fatalf("reconciler %s %d", r.Name(), r.Priority())
	}
	running, _ := d.Running()
	if err := running.MergeJSON(root, mustJSON(t, `{"user-plane":[{"config":{"name":"up1"},"dataplane":{"config":{"workers":1}}}]}`), false); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(context.Background(), running); err == nil || !strings.Contains(err.Error(), "journal refused") {
		t.Fatalf("got %v", err)
	}
}

// SSR-3 (ADR 0114 point 3): the leaf given is the operator's word; not
// given, a user plane with a port over one buffer is sent jumbo frames
// and one without is sent nothing for it, so a configuration from
// before the setting keeps its jumbo ports.
func TestLaunchFollowsThePortsWhenJumboIsNotGiven(t *testing.T) {
	p := &fakePlacer{byUP: map[string]map[string]*upv1.Entity{}}
	comp := startPlaced(t, p)
	doc := `{"user-plane":[
	 {"config":{"name":"up1"},"ports":{"port":[{"config":{"name":"access0"}},{"config":{"name":"core0","mtu":9000}}]}},
	 {"config":{"name":"up2"},"ports":{"port":[{"config":{"name":"access0","mtu":2000}}]}},
	 {"config":{"name":"up3"},"dataplane":{"config":{"jumbo-frames":false}},"ports":{"port":[{"config":{"name":"core0","mtu":9000}}]}},
	 {"config":{"name":"up4"},"dataplane":{"config":{"jumbo-frames":true}}}]}`
	if _, err := commit(t, comp, doc, config.DataplaneRestart); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "placed", func() bool { return p.launch("up1") != nil && p.launch("up4") != nil })
	if !p.launch("up1").GetJumboFrames() {
		t.Fatalf("up1 has a port at 9000 and no leaf: %v", p.launch("up1"))
	}
	if p.launch("up2") != nil {
		t.Fatalf("up2's ports fit one buffer and it set nothing: %v", p.launch("up2"))
	}
	if l := p.launch("up3"); l != nil && l.GetJumboFrames() {
		t.Fatalf("up3 said false: %v", l)
	}
	if !p.launch("up4").GetJumboFrames() {
		t.Fatalf("up4 said true: %v", p.launch("up4"))
	}
}

// ADR 0148: the user plane's ring sizes and each port's own ride its
// DataplaneLaunch, the ports by role, and a port's alone is enough to
// place one. They are the dataplane's start's, so a change of either
// asks for the acknowledgement, naming what it restarts.
func TestRingSizesRideTheLaunchAndRestartTheDataplane(t *testing.T) {
	p := &fakePlacer{byUP: map[string]map[string]*upv1.Entity{}}
	comp := startPlaced(t, p)
	doc := `{"user-plane":[
	 {"config":{"name":"up1"},"dataplane":{"config":{"rx-descriptors":2048,"tx-descriptors":4096}},
	  "ports":{"port":[{"config":{"name":"access0","device":["0000:01:00.0"],"rx-descriptors":8192}},{"config":{"name":"core0"}}]}},
	 {"config":{"name":"up2"},"ports":{"port":[{"config":{"name":"access0","tx-descriptors":512}}]}}]}`
	var imp *config.ErrImpact
	if _, err := commit(t, comp, doc); !errors.As(err, &imp) || !strings.Contains(err.Error(), "dataplane-restart") {
		t.Fatalf("unacknowledged: %v", err)
	}
	if _, err := commit(t, comp, doc, config.DataplaneRestart); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "placed", func() bool { return p.launch("up1") != nil && p.launch("up2") != nil })
	l := p.launch("up1")
	if l.GetRxDescriptors() != 2048 || l.GetTxDescriptors() != 4096 || len(l.GetPortDescriptors()) != 1 ||
		l.GetPortDescriptors()[0].GetPort() != "access0" || l.GetPortDescriptors()[0].GetRxDescriptors() != 8192 || l.GetPortDescriptors()[0].GetTxDescriptors() != 0 {
		t.Fatalf("up1 %v", l)
	}
	if l := p.launch("up2"); l.GetRxDescriptors() != 0 || len(l.GetPortDescriptors()) != 1 || l.GetPortDescriptors()[0].GetTxDescriptors() != 512 {
		t.Fatalf("up2 %v", l)
	}
	// One port's ring alone names the port.
	one := `{"user-plane":[{"config":{"name":"up1"},"ports":{"port":[{"config":{"name":"core0","rx-descriptors":4096}}]}}]}`
	if _, err := commit(t, comp, one); !errors.As(err, &imp) || imp.Unacknowledged[0].Entity != "user-plane up1 port core0" {
		t.Fatalf("a port's ring unacknowledged: %v", err)
	}
}

// ADR 0148 point 4: a ring that is not a power of two is refused at
// commit with the leaf, and a port's own size where its device is a
// kernel interface, which has no ring of the dataplane's.
func TestRingSizesThatCannotBeTakenAreRefusedAtCommit(t *testing.T) {
	for name, tc := range map[string]struct{ doc, want string }{
		"the user plane's receive":  {`{"user-plane":[{"config":{"name":"up1"},"dataplane":{"config":{"rx-descriptors":3000}}}]}`, "user-plane up1: rx-descriptors 3000 is not a power of two"},
		"the user plane's transmit": {`{"user-plane":[{"config":{"name":"up1"},"dataplane":{"config":{"tx-descriptors":1000}}}]}`, "user-plane up1: tx-descriptors 1000 is not a power of two"},
		"a port's":                  {`{"user-plane":[{"config":{"name":"up1"},"ports":{"port":[{"config":{"name":"core0","tx-descriptors":100}}]}}]}`, "user-plane up1 port core0: tx-descriptors 100 is not a power of two"},
		"a kernel interface":        {`{"user-plane":[{"config":{"name":"up1"},"ports":{"port":[{"config":{"name":"core0","device":["ens4"],"rx-descriptors":2048}}]}}]}`, "user-plane up1 port core0: its device ens4 is a kernel interface"},
	} {
		comp := startPlaced(t, &fakePlacer{byUP: map[string]map[string]*upv1.Entity{}})
		if _, err := commit(t, comp, tc.doc, config.DataplaneRestart); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// The user plane's size beside a kernel interface passes it by.
	comp := startPlaced(t, &fakePlacer{byUP: map[string]map[string]*upv1.Entity{}})
	if _, err := commit(t, comp, `{"user-plane":[{"config":{"name":"up1"},"dataplane":{"config":{"rx-descriptors":2048}},"ports":{"port":[{"config":{"name":"core0","device":["ens4"]}}]}}]}`, config.DataplaneRestart); err != nil {
		t.Errorf("the user plane's size beside a kernel interface: %v", err)
	}
}
