// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipam

import (
	"context"
	"encoding/hex"
	"fmt"
	"log/slog"
	"math"
	"testing"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/access"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/routing"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
	"github.com/veesix-networks/osvbng/internal/journal"
)

type fakeRecords []pipeline.Record

func (f fakeRecords) EachRecord(prefix config.Path, fn func(pipeline.Record)) {
	id := pipeline.SubscriberOf(prefix)
	for _, r := range f {
		if id == "" || r.ID == id {
			fn(r)
		}
	}
}

// OS-29 (rfc8987 4.4 O-1), OS-23: the lease blocks are the bindings
// the allocator holds for the records' keys: the IPv4 lease with its
// pool, status and absolute instants, the IA_NA and IA_PD arms with
// the IAID, the DUID as hex, OFFERED, BOUND or RETIRED and their
// lifetimes; a key with no binding has no block, an arm the key does
// not hold is absent, and an offer reserved for an admission in flight
// shows OFFERED under it.
func TestLeaseBlocksFromTheRecords(t *testing.T) {
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)},
		userplanes.Registration(nil), netinst.Registration(noPlacer{}), access.Registration(noPlacer{}),
		routing.Registration(noPlacer{}), pipeline.Registration(), Registration())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := comp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { comp.Stop(context.Background()) })
	ds := comp.Datastore()
	if err := commit(t, ds, lab6); err != nil {
		t.Fatal(err)
	}
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	a := New(slog.Default(), ds, j)
	// k1: a bound IPv4 lease and both IPv6 arms bound; k2: an IPv4
	// offer alone; k3: a retired IA_NA; k4: no binding.
	if _, err := a.Offer(req("ac-1/k1", "dual"), nil, hold); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Bind("ac-1/k1", t0.Add(time.Hour), t0.Add(time.Hour), t0.Add(30*time.Minute), t0.Add(52*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.Offer6(req("ac-1/k1", "dual"), want6(true, true), hold); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Bind6("ac-1/k1", true, true, life6); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Offer(req("ac-1/k2", "dual"), nil, hold); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.Offer6(req("ac-1/k3", "dual"), want6(true, false), hold); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Bind6("ac-1/k3", true, false, life6); err != nil {
		t.Fatal(err)
	}
	a.RetireArm("ac-1/k3", pipeline.ArmNA)
	records := fakeRecords{{ID: "sess-k1", Key: "ac-1/k1"}, {ID: "sess-k2", Key: "ac-1/k2"}, {ID: "sess-k3", Key: "ac-1/k3"}, {ID: "sess-k4", Key: "ac-1/k4"}}
	if err := comp.AddProviders(a.StateProvider(records)); err != nil {
		t.Fatal(err)
	}
	rowsAreTheTree(t, comp, "sess-k1", "sess-k2", "sess-k3", "sess-k4")
	tree, err := comp.State(ctx, nil, []config.Path{pipeline.SubscribersPath})
	if err != nil {
		t.Fatal(err)
	}
	leaf := func(p string) string {
		n, err := tree.Get(config.MustParsePath("/subscriber-management/subscribers/subscriber" + p))
		if err != nil {
			return "<absent>"
		}
		return n.Lexical()
	}
	b1, _ := a.Lookup("ac-1/k1")
	for p, want := range map[string]string{
		"[id=sess-k1]/state/ipv4-lease/address":               b1.Address.String(),
		"[id=sess-k1]/state/ipv4-lease/pool":                  b1.Pool,
		"[id=sess-k1]/state/ipv4-lease/status":                "BOUND",
		"[id=sess-k1]/state/ipv4-lease/expires-at":            fmt.Sprint(t0.Add(time.Hour).UnixNano()),
		"[id=sess-k1]/state/ipv4-lease/renewal-at":            fmt.Sprint(t0.Add(30 * time.Minute).UnixNano()),
		"[id=sess-k1]/state/ipv4-lease/rebinding-at":          fmt.Sprint(t0.Add(52 * time.Minute).UnixNano()),
		"[id=sess-k1]/state/ipv6-lease/ia-na/address":         b1.NA.Address.String(),
		"[id=sess-k1]/state/ipv6-lease/ia-na/pool":            b1.NA.Pool,
		"[id=sess-k1]/state/ipv6-lease/ia-na/iaid":            "1",
		"[id=sess-k1]/state/ipv6-lease/ia-na/duid":            hex.EncodeToString(duid1),
		"[id=sess-k1]/state/ipv6-lease/ia-na/status":          "BOUND",
		"[id=sess-k1]/state/ipv6-lease/ia-na/preferred-until": fmt.Sprint(life6.PreferredUntil.UnixNano()),
		"[id=sess-k1]/state/ipv6-lease/ia-na/expires-at":      fmt.Sprint(life6.ExpiresAt.UnixNano()),
		"[id=sess-k1]/state/ipv6-lease/ia-na/renewal-at":      fmt.Sprint(life6.RenewalAt.UnixNano()),
		"[id=sess-k1]/state/ipv6-lease/ia-na/rebinding-at":    fmt.Sprint(life6.RebindingAt.UnixNano()),
		"[id=sess-k1]/state/ipv6-lease/ia-pd/address":         b1.PD.Prefix.String(),
		"[id=sess-k1]/state/ipv6-lease/ia-pd/iaid":            "2",
		"[id=sess-k1]/state/ipv6-lease/ia-pd/status":          "BOUND",
		"[id=sess-k2]/state/ipv4-lease/status":                "OFFERED",
		"[id=sess-k2]/state/ipv4-lease/expires-at":            fmt.Sprint(hold.UnixNano()),
		"[id=sess-k2]/state/ipv4-lease/renewal-at":            "<absent>",
		"[id=sess-k2]/state/ipv6-lease/ia-na/address":         "<absent>",
		"[id=sess-k3]/state/ipv4-lease/address":               "<absent>",
		"[id=sess-k3]/state/ipv6-lease/ia-na/status":          "RETIRED",
		"[id=sess-k3]/state/ipv6-lease/ia-pd/address":         "<absent>",
		"[id=sess-k4]/state/ipv4-lease/address":               "<absent>",
		"[id=sess-k4]/state/ipv6-lease/ia-na/address":         "<absent>",
	} {
		if got := leaf(p); got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
	// A narrowed read fills the one entry.
	tree, _ = comp.State(ctx, nil, []config.Path{pipeline.SubscriberEntry("sess-k2")})
	if leaf("[id=sess-k2]/state/ipv4-lease/status") != "OFFERED" || leaf("[id=sess-k1]/state/ipv4-lease/status") != "<absent>" {
		t.Fatalf("narrowed read: %v", tree.Root())
	}
}

// OS-38 (ADR 0044 point 7): every pool's allocated and free from the
// allocator's index: an offer or a bind counts as allocated, a declined
// address is neither allocated nor free, an IPv6 prefix's size is the
// prefix's, a delegation pool's the count of prefixes at its length;
// a pool kind's provider answers at its own wrapper.
func TestPoolOccupancy(t *testing.T) {
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)},
		userplanes.Registration(nil), netinst.Registration(noPlacer{}), access.Registration(noPlacer{}),
		routing.Registration(noPlacer{}), pipeline.Registration(), Registration())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := comp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { comp.Stop(context.Background()) })
	ds := comp.Datastore()
	if err := commit(t, ds, lab6); err != nil {
		t.Fatal(err)
	}
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	a := New(slog.Default(), ds, j)
	if err := comp.AddProviders(a.PoolProviders()...); err != nil {
		t.Fatal(err)
	}
	// The lab never converges in the component's sense (the network
	// instances reconciler re-places the VRF on noPlacer every run);
	// the applied generation is what the state read re-exports from.
	_, gen := ds.Running()
	applied := func() bool {
		for _, st := range comp.Statuses() {
			if st.Generation != gen {
				return false
			}
		}
		return true
	}
	for deadline := time.Now().Add(3 * time.Second); !applied(); {
		if time.Now().After(deadline) {
			t.Fatalf("the drivers did not apply generation %d", gen)
		}
		time.Sleep(5 * time.Millisecond)
	}
	// small is 10.0.0.0/29: six hosts. k1 holds one, k2 declined one.
	if _, err := a.Offer(req("ac-1/k1", "dual"), nil, hold); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.Offer6(req("ac-1/k1", "dual"), want6(true, true), hold); err != nil {
		t.Fatal(err)
	}
	b2, err := a.Offer(req("ac-1/k2", "v4"), nil, hold)
	if err != nil {
		t.Fatal(err)
	}
	a.Decline("ac-1/k2", b2.Address, hold)
	tree, err := comp.State(ctx, nil, []config.Path{config.MustParsePath("/subscriber-management")})
	if err != nil {
		t.Fatal(err)
	}
	leaf := func(p string) string {
		n, err := tree.Get(config.MustParsePath("/subscriber-management/" + p))
		if err != nil {
			return "<absent>"
		}
		return n.Lexical()
	}
	for p, want := range map[string]string{
		"ipv4-pools/ipv4-pool[name=small]/state/allocated": "1", "ipv4-pools/ipv4-pool[name=small]/state/free": "4",
		"ipv4-pools/ipv4-pool[name=small]/state/prefix": "10.0.0.0/29",
		"ipv6-pools/ipv6-pool[name=na]/state/allocated": "1", "ipv6-pools/ipv6-pool[name=na]/state/free": "3",
		"pd-pools/pd-pool[name=pd]/state/allocated": "1", "pd-pools/pd-pool[name=pd]/state/free": "1",
	} {
		if got := leaf(p); got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
	// A narrowed read of one kind renders that kind alone.
	one, err := comp.State(ctx, nil, []config.Path{config.MustParsePath("/subscriber-management/pd-pools")})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := one.Get(config.MustParsePath("/subscriber-management/pd-pools/pd-pool[name=pd]/state/free")); err != nil || n.Lexical() != "1" {
		t.Fatalf("pd-pools alone: %v %v", n, err)
	}
	if _, err := one.Get(config.MustParsePath("/subscriber-management/ipv4-pools/ipv4-pool[name=small]/state/free")); err == nil {
		t.Fatal("a read of pd-pools rendered ipv4-pools")
	}
	// A pool the allocator's view does not hold yet (its refresh lags
	// the applied generation) has no occupancy: nothing is in use.
	a.view.Store(&poolsView{generation: gen, pools: map[string]*pool{}, pools6: map[string]*pool6{}, pdPools: map[string]*pdPool{}})
	tree, err = comp.State(ctx, nil, []config.Path{config.MustParsePath("/subscriber-management")})
	if err != nil {
		t.Fatal(err)
	}
	if leaf("ipv4-pools/ipv4-pool[name=small]/state/free") != "<absent>" || leaf("ipv4-pools/ipv4-pool[name=small]/state/prefix") != "10.0.0.0/29" {
		t.Fatalf("unknown pool: free %q prefix %q", leaf("ipv4-pools/ipv4-pool[name=small]/state/free"), leaf("ipv4-pools/ipv4-pool[name=small]/state/prefix"))
	}
	// The size cap.
	if prefixSize(1) != 2 || prefixSize(31) != 1<<31 || prefixSize(32) != math.MaxUint32 || prefixSize(64) != math.MaxUint32 {
		t.Fatal("prefixSize")
	}
}
