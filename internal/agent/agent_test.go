// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp"
	"github.com/veesix-networks/osvbng/internal/journal"
)

func testEntities() []*upv1.Entity {
	return []*upv1.Entity{
		{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "vrf-1", Name: "internet"}}},
		{Kind: &upv1.Entity_AttachmentCircuit{AttachmentCircuit: &upv1.AttachmentCircuit{
			Id: "ac-1",
			Transport: &upv1.AttachmentCircuit_Vlan{Vlan: &upv1.VlanTransport{
				Port: "access0", OuterVlan: 100, InnerVlan: 200,
			}},
			PuntProtocols: []upv1.PuntProtocol{upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4},
			Enabled:       true,
		}}},
		{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
			Id: "sess-1", AcId: "ac-1", ClientMac: "aa:bb:cc:dd:ee:01",
			Addressing: &upv1.SubscriberAddressing{VrfId: "vrf-1", Ipv4Address: "100.64.0.10"},
		}}},
	}
}

type harness struct {
	server *cp.Server
	dial   func(t *testing.T) *grpc.ClientConn
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })

	srv, err := cp.NewServer(slog.Default(), "shard-test", j)
	if err != nil {
		t.Fatal(err)
	}

	lis := bufconn.Listen(1 << 20)
	g := grpc.NewServer()
	srv.Register(g)
	go g.Serve(lis)
	t.Cleanup(g.Stop)

	dial := func(t *testing.T) *grpc.ClientConn {
		conn, err := grpc.NewClient("passthrough:///bufconn",
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
				return lis.DialContext(ctx)
			}),
			grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}
	return &harness{server: srv, dial: dial}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	// A ceiling, not a delay: the condition usually holds within
	// milliseconds, but the full instrumented run on a loaded box
	// (cover-update at load average 26, 2026-10-28) took longer than
	// 5 s for an agent's first dial and sync, and a redial's sync
	// waits on the CP's epoch fsync first, which a disk under a nightly
	// has held for 10 s (2026-12-07, 25 s for a sync that takes 1 s
	// alone).
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

// testMirror opens a fresh mirror for one agent life; a test that
// restarts an agent reopens the same directory itself.
func testMirror(t *testing.T) *Mirror {
	t.Helper()
	m, err := OpenMirror(slog.Default(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	return m
}

func TestFullSyncApplyAndSweep(t *testing.T) {
	h := newHarness(t)
	if _, err := h.server.Apply(testEntities(), nil); err != nil {
		t.Fatal(err)
	}

	dp := NewMock()
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx, h.dial(t)) }()

	waitFor(t, "full sync", func() bool { return dp.Count() == 3 })
	if !dp.Has("ipoe_session", "sess-1") || !dp.Has("vrf", "vrf-1") {
		t.Fatal("expected synced entities missing")
	}

	gen, err := h.server.Apply(
		[]*upv1.Entity{{Kind: &upv1.Entity_Srg{Srg: &upv1.Srg{
			Id: "srg-1", VirtualMac: "02:00:00:00:00:01",
			RequestedState: upv1.Srg_REQUESTED_STATE_ACTIVE,
		}}}},
		[]*upv1.Deletion{{EntityType: "ipoe_session", EntityId: "sess-1"}},
	)
	if err != nil {
		t.Fatal(err)
	}

	waitFor(t, "live apply", func() bool {
		return dp.Has("srg", "srg-1") && !dp.Has("ipoe_session", "sess-1")
	})
	waitFor(t, "generation advance", func() bool { return a.AppliedGeneration() == gen })

	cancel()
	<-done
}

func TestResyncSweepsStaleState(t *testing.T) {
	h := newHarness(t)
	if _, err := h.server.Apply(testEntities(), nil); err != nil {
		t.Fatal(err)
	}

	dp := NewMock()
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))

	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() { done1 <- a.Run(ctx1, h.dial(t)) }()
	waitFor(t, "first sync", func() bool { return dp.Count() == 3 })
	cancel1()
	<-done1

	if _, err := h.server.Apply(nil,
		[]*upv1.Deletion{{EntityType: "ipoe_session", EntityId: "sess-1"}}); err != nil {
		t.Fatal(err)
	}

	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	done2 := make(chan error, 1)
	go func() { done2 <- a.Run(ctx2, h.dial(t)) }()

	waitFor(t, "sweep of stale session", func() bool {
		return dp.Count() == 2 && !dp.Has("ipoe_session", "sess-1")
	})
	cancel2()
	<-done2
}

func TestAssociationTakeover(t *testing.T) {
	h := newHarness(t)
	if _, err := h.server.Apply(testEntities(), nil); err != nil {
		t.Fatal(err)
	}

	dp1 := NewMock()
	m1 := testMirror(t)
	a1 := New(slog.Default(), "node-1", "up-lab-1", dp1, m1)
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	done1 := make(chan error, 1)
	go func() { done1 <- a1.Run(ctx1, h.dial(t)) }()
	waitFor(t, "first association sync", func() bool { return dp1.Count() == 3 })

	// A takeover is a new agent life on the same node, so it carries
	// the same UP state epoch; two mirrors stand in for one here
	// because a test cannot open one pebble store twice. A different
	// epoch would be a UP state loss and the CP would, correctly,
	// drop the session first (ADR 0026, TestUpStateLossDropsSessionsOnCp).
	dp2 := NewMock()
	m2 := testMirror(t)
	if err := m2.setUint(metaStateEpoch, m1.StateEpoch()); err != nil {
		t.Fatal(err)
	}
	a2 := New(slog.Default(), "node-1", "up-lab-1", dp2, m2)
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	done2 := make(chan error, 1)
	go func() { done2 <- a2.Run(ctx2, h.dial(t)) }()

	waitFor(t, "second association sync", func() bool { return dp2.Count() == 3 })

	// The first stream must be cancelled by the takeover (ADR 0010).
	select {
	case <-done1:
	case <-time.After(5 * time.Second):
		t.Fatal("first association not superseded")
	}
	// The second life must be over before its mirror closes under
	// it, or the shutdown races the stream goroutine and the run's
	// coverage differs from one run to the next (ADR 0027).
	cancel2()
	<-done2
}

func TestCpRestartRecoversFromJournal(t *testing.T) {
	dir := t.TempDir()
	j1, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	srv1, err := cp.NewServer(slog.Default(), "shard-test", j1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv1.Apply(testEntities(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := srv1.Apply(nil,
		[]*upv1.Deletion{{EntityType: "vrf", EntityId: "vrf-1"}}); err != nil {
		t.Fatal(err)
	}
	j1.Close()

	j2, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer j2.Close()
	srv2, err := cp.NewServer(slog.Default(), "shard-test", j2)
	if err != nil {
		t.Fatal(err)
	}

	lis := bufconn.Listen(1 << 20)
	g := grpc.NewServer()
	srv2.Register(g)
	go g.Serve(lis)
	defer g.Stop()

	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	dp := NewMock()
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx, conn) }()

	waitFor(t, "recovered state sync", func() bool {
		return dp.Count() == 2 && !dp.Has("vrf", "vrf-1") && dp.Has("ipoe_session", "sess-1")
	})
	cancel()
	<-done
}

// orderingDataplane refuses an attachment circuit until the vrf it
// depends on exists, the shape the layer-3 lab hit live: the CP's
// apply order is not a contract, so the agent retries pending entities
// until the dataplane stops refusing (desired-state convergence).
type orderingDataplane struct {
	*Mock
	mu      sync.Mutex
	hasVrf  bool
	refused int
}

func (o *orderingDataplane) ApplyEntity(typeName, id string, e *upv1.Entity) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	switch typeName {
	case "vrf":
		o.hasVrf = true
	case "attachment_circuit":
		if !o.hasVrf {
			o.refused++
			return fmt.Errorf("vrf not programmed yet")
		}
	}
	return o.Mock.ApplyEntity(typeName, id, e)
}

func TestOutOfOrderEntitiesConverge(t *testing.T) {
	h := newHarness(t)
	// Only the AC exists when the agent associates. The vrf it depends
	// on is asserted after the first refusal, which is the only way to
	// make the order deterministic: a full sync walks the CP's state
	// map, so two entities applied before association arrive in random
	// order and the AC would sometimes never be refused.
	if _, err := h.server.Apply([]*upv1.Entity{
		{Kind: &upv1.Entity_AttachmentCircuit{AttachmentCircuit: &upv1.AttachmentCircuit{
			Id: "ac-1",
			Transport: &upv1.AttachmentCircuit_Vlan{Vlan: &upv1.VlanTransport{
				Port: "access0", OuterVlan: 100,
			}},
			Enabled: true,
		}}},
	}, nil); err != nil {
		t.Fatal(err)
	}

	dp := &orderingDataplane{Mock: NewMock()}
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	a.RetryInterval = 50 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx, h.dial(t)) }()

	// Two refusals: the apply's own and at least one retry tick's, so
	// the retry path is proven to keep refusing until the vrf lands,
	// not only to apply once it is there.
	waitFor(t, "refused by the apply and by a retry", func() bool {
		dp.mu.Lock()
		defer dp.mu.Unlock()
		return dp.refused >= 2
	})
	if _, err := h.server.Apply([]*upv1.Entity{
		{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "vrf-1"}}},
	}, nil); err != nil {
		t.Fatal(err)
	}

	// Both entities end up programmed: the pending AC converges once the
	// vrf is there, without the CP re-asserting it.
	waitFor(t, "convergence", func() bool {
		return dp.Has("attachment_circuit", "ac-1") && dp.Has("vrf", "vrf-1")
	})
	// The retry that converged the AC reports: nothing pending, so the
	// applied generation is the mirror's (UPS-15).
	waitFor(t, "status after the retry converged", func() bool {
		st := h.server.UpStatus("up-lab-1")
		return st != nil && st.GetAppliedGeneration().GetValue() != 0 &&
			st.GetAppliedGeneration().GetValue() == st.GetMirrorGeneration().GetValue()
	})
	dp.mu.Lock()
	refused := dp.refused
	dp.mu.Unlock()
	if refused < 1 {
		t.Fatal("test proved nothing: the AC was never refused")
	}
	cancel()
	<-done
}

// A pending entity the CP stops asserting must be dropped, not retried
// into existence against the CP's will.
func TestPendingEntityDroppedWhenNoLongerDesired(t *testing.T) {
	h := newHarness(t)
	if _, err := h.server.Apply([]*upv1.Entity{
		{Kind: &upv1.Entity_AttachmentCircuit{AttachmentCircuit: &upv1.AttachmentCircuit{
			Id: "ac-1",
			Transport: &upv1.AttachmentCircuit_Vlan{Vlan: &upv1.VlanTransport{
				Port: "access0", OuterVlan: 100,
			}},
			Enabled: true,
		}}},
	}, nil); err != nil {
		t.Fatal(err)
	}

	dp := &orderingDataplane{Mock: NewMock()} // never gets a vrf: AC pends forever
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	a.RetryInterval = 50 * time.Millisecond

	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan error, 1)
	go func() { done1 <- a.Run(ctx1, h.dial(t)) }()
	waitFor(t, "first refusal", func() bool {
		dp.mu.Lock()
		defer dp.mu.Unlock()
		return dp.refused >= 1
	})
	cancel1()
	<-done1

	// CP withdraws the AC; the re-association's sync no longer asserts
	// it, so the pending entry must die with the sync window.
	if _, err := h.server.Apply(nil,
		[]*upv1.Deletion{{EntityType: "attachment_circuit", EntityId: "ac-1"}}); err != nil {
		t.Fatal(err)
	}

	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	done2 := make(chan error, 1)
	go func() { done2 <- a.Run(ctx2, h.dial(t)) }()

	waitFor(t, "resync", func() bool { return a.AppliedGeneration() >= 2 })
	// Make the dataplane willing; a leaked pending entry would now
	// apply the withdrawn AC.
	dp.mu.Lock()
	dp.hasVrf = true
	dp.mu.Unlock()
	time.Sleep(200 * time.Millisecond)
	if dp.Has("attachment_circuit", "ac-1") {
		t.Fatal("withdrawn entity was retried into existence")
	}
	cancel2()
	<-done2
}
