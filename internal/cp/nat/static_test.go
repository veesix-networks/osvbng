// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package nat_test

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"strings"
	"testing"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/nat"
)

// The static mappings' tree (design/cgnat.md, the fourth section): the
// pool "a" over 100.64.0.0/24 in the default instance with two
// addresses of two blocks each (allocPools), and "det" deterministic
// over blue.
func statics(entries ...string) string {
	return `{"nat": {"static-mappings": {"static-mapping": [` + strings.Join(entries, ",") + `]}}}`
}

func static(instance, inside, pool, rest string) string {
	return `{"config": {"network-instance": "` + instance + `", "inside-address": "` + inside + `", "pool": "` + pool + `"` + rest + `}}`
}

// redInside is where pool "a"'s static mappings live: a VRF both user
// planes hold an interface in, and the pool's inside prefix there. A
// static mapping in the pool's outside instance is refused (the
// replies would be dropped on the outside interface), so the tests'
// mappings are in an inside instance of their own, as a deployment's
// are.
const redInside = `{"network-instances": {"network-instance": [
  {"config": {"name": "red", "type": "L3VRF"},
   "interfaces": {"interface": [
     {"config": {"id": "red-up1", "user-plane": "up1", "type": "UPLINK", "port": "core0", "vlan": 30, "ipv4-address": ["10.3.1.1/24"]}},
     {"config": {"id": "red-up2", "user-plane": "up2", "type": "UPLINK", "port": "core0", "vlan": 30, "ipv4-address": ["10.3.2.1/24"]}}]}}]},
 "nat": {"pools": {"pool": [{"config": {"name": "a"},
   "inside-prefixes": {"inside-prefix": [{"config": {"prefix": "100.64.0.0/24", "network-instance": "red"}}]}}]}}}`

const detStatic = `{"nat": {"pools": {"pool": [
  {"config": {"name": "det", "id": 9, "mode": "DETERMINISTIC", "outside-network-instance": "default", "block-size": 64, "max-sessions-per-subscriber": 1000, "max-sessions": 100000},
   "inside-prefixes": {"inside-prefix": [{"config": {"prefix": "100.64.5.0/28", "network-instance": "blue"}}]},
   "outside-prefixes": {"outside-prefix": [{"config": {"prefix": "203.0.113.8/30"}}]}}
]}}}`

// The verifier (design/cgnat.md, the fourth section's "What the
// verifier refuses at commit"): an address outside the pool's inside
// prefixes, an unknown instance, a pin without an address, a pin on a
// deterministic pool, a pin off the pool's addresses, a pin off the
// block grid, two pins on one block; the complete shapes commit.
func TestStaticMappingVerifier(t *testing.T) {
	ds := start(t)
	mustCommit(t, ds, base)
	mustCommit(t, ds, allocPools)
	// A pool's new inside prefix is entity-disruptive to the pool.
	if err := commitAck(t, ds, redInside, config.EntityDisruptive); err != nil {
		t.Fatal(err)
	}
	mustCommit(t, ds, detStatic)
	for name, c := range map[string]struct{ doc, want string }{
		// The mapping's instance is where the pool's outside interface
		// is: translation would run there too and drop every reply.
		"in the outside instance":     {statics(`{"config": {"network-instance": "default", "inside-address": "100.64.0.9", "pool": "a"}}`), `"default" is also pool a's outside-network-instance`},
		"outside the inside prefixes": {statics(static("red", "10.9.9.9", "a", "")), "in none of pool a's inside prefixes"},
		"unknown instance":            {statics(static("green", "100.64.0.9", "a", "")), `network-instance "green" does not exist`},
		"port without address":        {statics(static("red", "100.64.0.9", "a", `, "port-start": 1024`)), "port-start is set without outside-address"},
		"pin on deterministic":        {statics(static("blue", "100.64.5.1", "det", `, "outside-address": "203.0.113.9"`)), "a pinned block on deterministic pool det"},
		"pin off the pool":            {statics(static("red", "100.64.0.9", "a", `, "outside-address": "198.51.100.9"`)), "is not a usable address of pool a"},
		"pin off the grid":            {statics(static("red", "100.64.0.9", "a", `, "outside-address": "203.0.113.1", "port-start": 2000`)), "is not a block boundary"},
		"two pins on one block": {statics(static("red", "100.64.0.9", "a", `, "outside-address": "203.0.113.1", "port-start": 1024`),
			static("red", "100.64.0.10", "a", `, "outside-address": "203.0.113.1", "port-start": 1024`)), "is also pinned by"},
	} {
		if err := commit(t, ds, c.doc); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	mustCommit(t, ds, statics(
		static("red", "100.64.0.9", "a", `, "outside-address": "203.0.113.1", "port-start": 33280, "description": "pinned"`),
		static("red", "100.64.0.10", "a", ""),
		static("blue", "100.64.5.1", "det", "")))
}

// The allocator's static path (ADR 0062 points 8, 10 and 13): a pinned
// block is claimed exactly, an unpinned one as a session's, a
// deterministic range computed; the mapping's entity names no session
// and no circuit; a repeat allocates nothing; a changed pin releases
// and re-allocates; a session on the address refuses the static mapping
// and the mapping refuses a session; a pin held by another mapping is
// refused by name; the release returns the block.
func TestAllocateStatic(t *testing.T) {
	r := newRig(t)
	mustCommit(t, r.ds, detStatic)
	a := r.allocator()
	m, err := a.AllocateStatic("a", "", "100.64.0.9", netip.MustParseAddr("203.0.113.1"), 33280)
	if err != nil {
		t.Fatal(err)
	}
	if m.GetId() != "static:default/100.64.0.9" || m.GetSessionId() != "" || m.GetAcId() != "" || m.GetPoolId() != "a" || m.GetInsideIp() != "100.64.0.9" {
		t.Fatalf("static mapping %v", m)
	}
	wantBlock(t, m, 0, "203.0.113.1", 33280, 65535)
	if again, err := a.AllocateStatic("a", "", "100.64.0.9", netip.MustParseAddr("203.0.113.1"), 33280); err != nil || again.GetBlocks()[0].GetPortStart() != 33280 || r.j.appends != 1 {
		t.Fatalf("repeat: %v %v, appends %d", again, err, r.j.appends)
	}
	// The pinned block is taken: a session draws the other one of the
	// address, and a second pin on it is refused by name.
	s, err := a.Allocate("a", "", "100.64.0.1", "s1", "ac-1")
	if err != nil {
		t.Fatal(err)
	}
	wantBlock(t, s, 0, "203.0.113.0", 1024, 33279)
	if _, err := a.AllocateStatic("a", "", "100.64.0.11", netip.MustParseAddr("203.0.113.1"), 33280); err == nil || !strings.Contains(err.Error(), "is held by static:default/100.64.0.9") {
		t.Fatalf("a taken pin: %v", err)
	}
	// A session on a static address, and a static mapping on a
	// session's address, refuse each other.
	if _, err := a.Allocate("a", "", "100.64.0.9", "s2", "ac-1"); err == nil || !strings.Contains(err.Error(), "is a static mapping") {
		t.Fatalf("a session on a static address: %v", err)
	}
	if _, err := a.AllocateStatic("a", "", "100.64.0.1", netip.Addr{}, 0); err == nil || !strings.Contains(err.Error(), "is held by session s1") {
		t.Fatalf("a static mapping on a session's address: %v", err)
	}
	if holder, ok := a.Holder("", "100.64.0.1"); !ok || holder != "s1" {
		t.Fatalf("holder %q %v", holder, ok)
	}
	// Unpinned: the first free block; a deterministic pool computes.
	u, err := a.AllocateStatic("a", "", "100.64.0.10", netip.Addr{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	wantBlock(t, u, 0, "203.0.113.0", 33280, 65535)
	d, err := a.AllocateStatic("det", "blue", "100.64.5.1", netip.Addr{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if d.GetNetworkInstance() != "blue" || d.GetBlocks()[0].GetOutsideIp() != "203.0.113.8" || d.GetBlocks()[0].GetPortStart() != 1024+16128 {
		t.Fatalf("deterministic static %v", d)
	}
	if again, err := a.AllocateStatic("det", "blue", "100.64.5.1", netip.Addr{}, 0); err != nil || again.GetBlocks()[0].GetPortStart() != d.GetBlocks()[0].GetPortStart() {
		t.Fatalf("deterministic repeat %v %v", again, err)
	}
	// A journal refusing the record of a second block leaves the block
	// free: the moved pin below takes it.
	r.j.refuse = errors.New("disk full")
	if _, err := a.Extend("s1"); err == nil {
		t.Fatal("a refused record extended")
	}
	r.j.refuse = nil
	// A changed pin is a release and a new allocation; the occupancy
	// follows; the release returns the block.
	moved, err := a.AllocateStatic("a", "", "100.64.0.9", netip.MustParseAddr("203.0.113.1"), 1024)
	if err != nil {
		t.Fatal(err)
	}
	wantBlock(t, moved, 0, "203.0.113.1", 1024, 33279)
	if o := a.Occupancy()["a"]; o.BlocksAllocated != 3 || o.Subscribers != 3 {
		t.Fatalf("occupancy %+v", o)
	}
	a.ReleaseStatic("", "100.64.0.10")
	if o := a.Occupancy()["a"]; o.BlocksAllocated != 2 || o.Subscribers != 2 {
		t.Fatalf("occupancy after the release %+v", o)
	}
	if _, held := a.Lookup("static:default/100.64.0.10"); held {
		t.Fatal("released static mapping still held")
	}
	// The refusals by name: an unknown pool, a deterministic pool's
	// inside that is no address, a pin on a session's inside address, a
	// pin off the pool, a pin off the grid. The journal's failures: a
	// record refused leaves the block free for the next attempt (pool
	// quick, no rest); a release whose deletion record is refused frees
	// the block and logs; a session's release the same.
	if _, err := a.AllocateStatic("nope", "", "100.64.0.12", netip.Addr{}, 0); err == nil || !strings.Contains(err.Error(), `nat pool "nope" is not configured`) {
		t.Fatalf("unknown pool: %v", err)
	}
	if _, err := a.AllocateStatic("det", "blue", "not-an-address", netip.Addr{}, 0); err == nil || !strings.Contains(err.Error(), "is not an IPv4 address") {
		t.Fatalf("no address: %v", err)
	}
	if _, err := a.AllocateStatic("quick", "", "100.64.0.1", netip.MustParseAddr("192.0.2.1"), 1024); err == nil || !strings.Contains(err.Error(), "is held by session s1") {
		t.Fatalf("a pin on a session's address: %v", err)
	}
	if _, err := a.AllocateStatic("quick", "", "100.64.0.12", netip.MustParseAddr("198.51.100.9"), 1024); err == nil || !strings.Contains(err.Error(), "is not a usable outside address") {
		t.Fatalf("a pin off the pool: %v", err)
	}
	if _, err := a.AllocateStatic("quick", "", "100.64.0.12", netip.MustParseAddr("192.0.2.1"), 2000); err == nil || !strings.Contains(err.Error(), "is not a block boundary") {
		t.Fatalf("a pin off the grid: %v", err)
	}
	r.j.refuse = errors.New("disk full")
	if _, err := a.AllocateStatic("quick", "", "100.64.0.12", netip.MustParseAddr("192.0.2.1"), 1024); err == nil {
		t.Fatal("a refused record allocated a pinned block")
	}
	if _, err := a.Allocate("quick", "", "100.64.0.13", "s3", "ac-1"); err == nil {
		t.Fatal("a refused record allocated a session's block")
	}
	r.j.refuse = nil
	pinned, err := a.AllocateStatic("quick", "", "100.64.0.12", netip.MustParseAddr("192.0.2.1"), 1024)
	if err != nil {
		t.Fatal(err)
	}
	wantBlock(t, pinned, 0, "192.0.2.1", 1024, 33279)
	r.j.refuse = errors.New("disk full")
	a.ReleaseStatic("", "100.64.0.12")
	r.j.refuse = nil
	if _, held := a.Lookup("static:default/100.64.0.12"); held || !strings.Contains(r.log.String(), "nat mapping deletion record failed") {
		t.Fatalf("release under a refused deletion: held %v, log %s", held, r.log.String())
	}
	// The record the refused deletion left is cleared by the next
	// allocation and release of the key.
	if _, err := a.AllocateStatic("quick", "", "100.64.0.12", netip.MustParseAddr("192.0.2.1"), 1024); err != nil {
		t.Fatal(err)
	}
	a.ReleaseStatic("", "100.64.0.12")
	// The refusal events the pipeline reports for a session are written
	// when a log is bound, by the session's mapping; an unknown session
	// writes nothing.
	events := nat.NewEvents(slog.Default(), r.j)
	events.SetEnabled(true)
	a.SetEvents(events)
	a.RecordPortsExhausted("s1", 17)
	a.RecordQuota("s1", 6)
	a.RecordPortsExhausted("nobody", 17)
	a.RecordQuota("nobody", 6)
	if n := len(r.j.live(journalv1.Kind_KIND_NAT_EVENT)); n != 2 {
		t.Fatalf("%d refusal events", n)
	}
	a.SetEvents(nil)
	// A restore over a populated allocator replaces its mappings: nothing
	// new, every one still held.
	if n, err := a.Restore(); err != nil || n != 0 {
		t.Fatalf("restore over the populated allocator: %d %v", n, err)
	}
	if _, held := a.Lookup("static:default/100.64.0.9"); !held {
		t.Fatal("the restore dropped a mapping")
	}
	r.j.refuse = errors.New("disk full")
	a.Release("s1")
	r.j.refuse = nil
	if _, held := a.Lookup("s1"); held {
		t.Fatal("a session released under a refused deletion is still held")
	}
	// The records restore as static mappings, the holder index with them
	// (s1's record stands: its deletion was refused).
	b := nat.NewAllocator(slog.Default(), r.ds, r.j, r.keys)
	if n, err := b.Restore(); err != nil || n != 3 {
		t.Fatalf("restored %d %v", n, err)
	}
	if _, err := b.Allocate("a", "", "100.64.0.9", "s9", "ac-1"); err == nil || !strings.Contains(err.Error(), "is a static mapping") {
		t.Fatalf("after the restore: %v", err)
	}
	if m, _ := b.Lookup("static:default/100.64.0.9"); m.GetSessionId() != "" {
		t.Fatalf("restored static mapping names a session: %v", m)
	}
	if len(r.j.live(journalv1.Kind_KIND_NAT_MAPPING)) != 3 {
		t.Fatalf("%d mapping records", len(r.j.live(journalv1.Kind_KIND_NAT_MAPPING)))
	}
}

// The static-mapping reconciler (design/cgnat.md, the fourth section's
// "The static mappings"): every static mapping is allocated and placed
// as a NatMapping on the user planes of its inside instance (the
// default instance's on both, blue's on up1), the pipeline's session
// mappings on the same UP untouched; an unchanged commit sends nothing;
// a mapping gone from the tree is released and deleted; a UP that does
// not advertise CP_CENTRIC gets none and the error names it; the state
// shows the block and the UPs; before Bind the reconciler places
// nothing.
func TestStaticMappingReconciler(t *testing.T) {
	p := newFakePlacer(map[string]*upv1.Capabilities{"up1": {NatModes: []upv1.NatMode{upv1.NatMode_NAT_MODE_CP_CENTRIC}}})
	j := newMemJournal()
	keys := nat.NewKeys(j)
	st := nat.NewStatic()
	comp := startWith(t, newFakePlacer(nil), nat.NewKeys(newMemJournal()))
	ds := comp.Datastore()
	alloc := nat.NewAllocator(slog.Default(), ds, j, keys)
	if err := comp.AddProviders(st.StateProvider()); err != nil {
		t.Fatal(err)
	}
	var r config.Reconciler
	for _, rec := range nat.Registration(p, keys, nat.NewRecorder(slog.Default()), nil, st).Reconcilers {
		if rec.Name() == "nat-static-mappings" {
			r = rec
		}
	}
	if r == nil || r.Priority() != 2 {
		t.Fatal("reconciler identity")
	}
	mustCommit(t, ds, base)
	mustCommit(t, ds, allocPools)
	// A pool's new inside prefix is entity-disruptive to the pool.
	if err := commitAck(t, ds, redInside, config.EntityDisruptive); err != nil {
		t.Fatal(err)
	}
	mustCommit(t, ds, detStatic)
	// A pin with no port-start is the pool's first block of the address.
	mustCommit(t, ds, statics(
		static("red", "100.64.0.9", "a", `, "outside-address": "203.0.113.1", "port-start": 33280`),
		static("red", "100.64.0.11", "a", `, "outside-address": "203.0.113.0"`),
		static("blue", "100.64.5.1", "det", "")))
	tree, _ := ds.Running()
	if n, err := r.Reconcile(context.Background(), tree); err != nil || n != 0 {
		t.Fatalf("unbound: placed %d, %v", n, err)
	}
	// The state before the bind, and before the first reconcile after
	// it, shows the mappings without blocks.
	staticState := func() {
		if _, err := comp.State(context.Background(), nil, []config.Path{config.MustParsePath("/nat/static-mappings")}); err != nil {
			t.Fatalf("static state: %v", err)
		}
	}
	staticState()
	st.Bind(alloc, p)
	staticState()
	// A session mapping already on up1, which the static diff leaves.
	p.ApplyTo("up1", []*upv1.Entity{{Kind: &upv1.Entity_NatMapping{NatMapping: &upv1.NatMapping{Id: "sess-1", PoolId: "a", InsideIp: "100.64.0.2", SessionId: "sess-1", AcId: "ac-1"}}}}, nil)
	n, err := r.Reconcile(context.Background(), tree)
	if err != nil || n != 5 {
		t.Fatalf("placed %d, %v", n, err)
	}
	mapping := func(up, id string) *upv1.NatMapping {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.placed[up]["nat_mapping/"+id].GetNatMapping()
	}
	for _, up := range []string{"up1", "up2"} {
		m := mapping(up, "static:red/100.64.0.9")
		if m == nil || m.GetSessionId() != "" || m.GetAcId() != "" || m.GetBlocks()[0].GetPortStart() != 33280 {
			t.Fatalf("%s holds %v", up, m)
		}
	}
	if mapping("up1", "static:blue/100.64.5.1") == nil || mapping("up2", "static:blue/100.64.5.1") != nil || mapping("up1", "sess-1") == nil {
		t.Fatalf("blue's mapping or the session mapping misplaced: up1 %v up2 %v", p.placed["up1"], p.placed["up2"])
	}
	calls := p.calls
	if n, err := r.Reconcile(context.Background(), tree); err != nil || n != 0 || p.calls != calls {
		t.Fatalf("re-placed %d, %v", n, err)
	}
	// The state: the block and the user planes. The config leaves of the
	// state container are re-exported from the generation the component
	// reports applied, which its reconcile loop reaches after the commit
	// has returned, so the read waits for the last commit's mapping to
	// be in the state (hosted CI's two cores let the read win the race
	// on vbng #474; the blocks are keyed under that entry).
	lastStatic := config.MustParsePath("/nat/static-mappings/static-mapping[network-instance=red][inside-address=100.64.0.11]/state/pool")
	waitFor(t, "the component applied the mappings' generation", func() bool {
		s, err := comp.State(context.Background(), nil, []config.Path{config.MustParsePath("/nat/static-mappings")})
		if err != nil {
			return false
		}
		_, err = s.Get(lastStatic)
		return err == nil
	})
	state, err := comp.State(context.Background(), nil, []config.Path{config.MustParsePath("/nat")})
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		"/nat/static-mappings/static-mapping[network-instance=red][inside-address=100.64.0.9]/state/blocks/block[outside-address=203.0.113.1][port-start=33280]/state/port-end":  "65535",
		"/nat/static-mappings/static-mapping[network-instance=blue][inside-address=100.64.5.1]/state/blocks/block[outside-address=203.0.113.8][port-start=17152]/state/port-end": "33279",
		"/nat/static-mappings/static-mapping[network-instance=red][inside-address=100.64.0.9]/state/pool":                                                                        "a",
		"/nat/static-mappings/static-mapping[network-instance=red][inside-address=100.64.0.11]/state/blocks/block[outside-address=203.0.113.0][port-start=1024]/state/port-end":  "33279",
	} {
		n, err := state.Get(config.MustParsePath(path))
		if err != nil || n.Lexical() != want {
			t.Errorf("%s = %v %v, want %s", path, n, err, want)
		}
	}
	// A user plane refusing the placement is named; the next pass places
	// what it refused.
	mustCommit(t, ds, statics(static("red", "100.64.0.12", "a", "")))
	tree, _ = ds.Running()
	p.fail = errors.New("the user plane is away")
	if _, err := r.Reconcile(context.Background(), tree); err == nil || !strings.Contains(err.Error(), `place on "up1"`) {
		t.Fatalf("placement refused: %v", err)
	}
	p.fail = nil
	if n, err := r.Reconcile(context.Background(), tree); err != nil || n != 2 || mapping("up2", "static:red/100.64.0.12") == nil {
		t.Fatalf("after the refusal: placed %d, %v", n, err)
	}
	// The tree drops blue's mapping: released, deleted from up1.
	mustCommit(t, ds, base)
	_, err = ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.Delete(config.MustParsePath("/nat/static-mappings/static-mapping[network-instance=blue][inside-address=100.64.5.1]"))
	})
	if err != nil {
		t.Fatal(err)
	}
	tree, _ = ds.Running()
	if n, err := r.Reconcile(context.Background(), tree); err != nil || n != 1 || mapping("up1", "static:blue/100.64.5.1") != nil {
		t.Fatalf("after the drop: placed %d, %v, up1 %v", n, err, p.placed["up1"])
	}
	if _, held := alloc.Lookup("static:blue/100.64.5.1"); held {
		t.Fatal("the dropped mapping is still allocated")
	}
	// A UP without the mode: named, nothing placed there.
	gated := newFakePlacer(map[string]*upv1.Capabilities{"up2": {}})
	st.Bind(alloc, gated)
	if _, err := r.Reconcile(context.Background(), tree); err == nil || !strings.Contains(err.Error(), "up2 does not advertise nat_mode CP_CENTRIC") {
		t.Fatalf("gated: %v", err)
	}
	if gated.placed["up2"]["nat_mapping/static:red/100.64.0.9"] != nil || gated.placed["up1"]["nat_mapping/static:red/100.64.0.9"] == nil {
		t.Fatalf("gated placement %v", gated.placed)
	}
	// The verifier refuses a static mapping on a live session's address
	// once the allocator is bound.
	if _, err := alloc.Allocate("a", "red", "100.64.0.2", "sess-1", "ac-1"); err != nil {
		t.Fatal(err)
	}
	verify := nat.Registration(p, keys, nat.NewRecorder(slog.Default()), nil, st).Verifiers["nat-static-mapping"]
	cand, _ := config.DecodeJSON([]byte(statics(static("red", "100.64.0.2", "a", ""))))
	_, err = ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		if err := tree.MergeJSON(config.Path{}, cand, false); err != nil {
			return err
		}
		return verify(tree)
	})
	if err == nil || !strings.Contains(err.Error(), "is held by live session sess-1") {
		t.Fatalf("a live session's address: %v", err)
	}
}

func staticPrefixes(entries ...string) string {
	return `{"nat": {"static-prefixes": {"static-prefix": [` + strings.Join(entries, ",") + `]}}}`
}

func staticPrefix(instance, prefix, pool string) string {
	return `{"config": {"network-instance": "` + instance + `", "prefix": "` + prefix + `", "pool": "` + pool + `"}}`
}

// osvbng #681 (ADR 0062 point 13 as amended 2026-12-15): a static
// prefix is every host address of it as a static mapping of its pool.
// Refused at commit: a prefix shorter than a /16, one outside the
// pool's inside prefixes in its instance, the pool's outside instance,
// and more addresses than the pool has blocks for, with the
// arithmetic. Placed: both hosts of a /30 and neither its network nor
// its broadcast address, both addresses of a /31; an address with a
// static mapping of its own keeps its pin and the prefix adds nothing
// for it; the prefix gone, its mappings are released and deleted.
func TestStaticPrefixIsEveryAddressAsAMapping(t *testing.T) {
	p := newFakePlacer(map[string]*upv1.Capabilities{"up1": {NatModes: []upv1.NatMode{upv1.NatMode_NAT_MODE_CP_CENTRIC}}})
	j := newMemJournal()
	keys := nat.NewKeys(j)
	st := nat.NewStatic()
	comp := startWith(t, newFakePlacer(nil), nat.NewKeys(newMemJournal()))
	ds := comp.Datastore()
	alloc := nat.NewAllocator(slog.Default(), ds, j, keys)
	var r config.Reconciler
	for _, rec := range nat.Registration(p, keys, nat.NewRecorder(slog.Default()), nil, st).Reconcilers {
		if rec.Name() == "nat-static-mappings" {
			r = rec
		}
	}
	mustCommit(t, ds, base)
	mustCommit(t, ds, allocPools)
	if err := commitAck(t, ds, redInside, config.EntityDisruptive); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct{ doc, want string }{
		"too large":                   {staticPrefixes(staticPrefix("red", "100.0.0.0/8", "a")), "a /8 is more addresses than one prefix maps, no shorter than a /16"},
		"outside the inside prefixes": {staticPrefixes(staticPrefix("red", "10.9.0.0/30", "a")), "static-prefix red/10.9.0.0/30: address 10.9.0.1: 10.9.0.1 is in none of pool a's inside prefixes"},
		"in the outside instance":     {staticPrefixes(staticPrefix("default", "100.64.0.0/30", "a")), `static-prefix default/100.64.0.0/30: address 100.64.0.1: "default" is also pool a's outside-network-instance`},
		"more addresses than blocks":  {staticPrefixes(staticPrefix("red", "100.64.0.0/29", "a")), "pool a: 6 static mappings, its static-prefixes' addresses among them, and the pool has 4 blocks (2 outside addresses of 2 blocks each)"},
		"an unknown network instance": {staticPrefixes(staticPrefix("green", "100.64.0.0/30", "a")), `network-instance "green" does not exist`},
	} {
		if err := commit(t, ds, c.doc); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}

	// A /30 with one of its two hosts pinned by a mapping of its own.
	mustCommit(t, ds, statics(static("red", "100.64.0.1", "a", `, "outside-address": "203.0.113.1", "port-start": 33280`)))
	mustCommit(t, ds, staticPrefixes(staticPrefix("red", "100.64.0.0/30", "a")))
	st.Bind(alloc, p)
	tree, _ := ds.Running()
	if n, err := r.Reconcile(context.Background(), tree); err != nil || n != 4 {
		t.Fatalf("placed %d, %v", n, err)
	}
	mapping := func(up, id string) *upv1.NatMapping {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.placed[up]["nat_mapping/"+id].GetNatMapping()
	}
	for _, up := range []string{"up1", "up2"} {
		if m := mapping(up, "static:red/100.64.0.1"); m == nil || m.GetBlocks()[0].GetOutsideIp() != "203.0.113.1" || m.GetBlocks()[0].GetPortStart() != 33280 {
			t.Fatalf("%s: the pinned host %v", up, m)
		}
		if m := mapping(up, "static:red/100.64.0.2"); m == nil || m.GetPoolId() != "a" || m.GetSessionId() != "" || len(m.GetBlocks()) != 1 {
			t.Fatalf("%s: the prefix's other host %v", up, m)
		}
		if mapping(up, "static:red/100.64.0.0") != nil || mapping(up, "static:red/100.64.0.3") != nil {
			t.Fatalf("%s: the network or the broadcast address was mapped", up)
		}
	}
	// A /31 beside it is both of its addresses (rfc3021), which with
	// the two above is the pool's four blocks.
	mustCommit(t, ds, staticPrefixes(staticPrefix("red", "100.64.0.4/31", "a")))
	tree, _ = ds.Running()
	if n, err := r.Reconcile(context.Background(), tree); err != nil || n != 4 || mapping("up1", "static:red/100.64.0.4") == nil || mapping("up2", "static:red/100.64.0.5") == nil {
		t.Fatalf("the /31: placed %d, %v", n, err)
	}
	// The /30 gone: its own host is released, the pinned mapping stays.
	if _, err := ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.Delete(config.Path{{Name: "nat"}, {Name: "static-prefixes"},
			{Name: "static-prefix", Keys: map[string]string{"network-instance": "red", "prefix": "100.64.0.0/30"}}})
	}); err != nil {
		t.Fatal(err)
	}
	tree, _ = ds.Running()
	if _, err := r.Reconcile(context.Background(), tree); err != nil {
		t.Fatal(err)
	}
	if mapping("up1", "static:red/100.64.0.2") != nil || mapping("up1", "static:red/100.64.0.1") == nil || mapping("up1", "static:red/100.64.0.4") == nil {
		t.Fatalf("after the /30 left: %v", p.placed["up1"])
	}
	if _, held := alloc.Lookup("static:red/100.64.0.2"); held {
		t.Fatal("the released host still holds its block")
	}
}
