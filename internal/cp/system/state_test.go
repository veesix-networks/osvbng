// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package system

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/replica"
)

// gated fails while told to, so one component stays unconverged.
type gated struct{ fail atomic.Bool }

func (g *gated) Name() string  { return "gated" }
func (g *gated) Priority() int { return 0 }
func (g *gated) Reconcile(context.Context, *config.Tree) (int, error) {
	if g.fail.Load() {
		return 0, errors.New("held")
	}
	return 0, nil
}

func waitState(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func stateLeaf(t *testing.T, tree *config.Tree, p string) string {
	t.Helper()
	n, err := tree.Get(config.MustParsePath(p))
	if err != nil {
		return "<absent>"
	}
	return n.Lexical()
}

// scriptedReplica is a Lease candidate's view as the test sets it.
type scriptedReplica struct {
	mu        sync.Mutex
	st        replica.State
	followers []replica.Follower
}

func (r *scriptedReplica) State() replica.State {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.st
}

func (r *scriptedReplica) Followers() []replica.Follower {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.followers
}

// OS-24, OS-22: system/components is Driver.Status as it is, read not
// recomputed, and converged is every component at the running
// generation with an empty diff; the system module's own re-exports
// come from its applied generation beside them. CPT-21: the replica
// container is the candidate's state: a follower's role and the
// holder, a leader's term and instant beside them.
func TestComponentsStateFromDriverStatus(t *testing.T) {
	id := &Identity{}
	g := &gated{}
	g.fail.Store(true)
	rep := &scriptedReplica{st: replica.State{Name: "cp-0", Holder: "cp-1", Transitions: 3}}
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)},
		Registration(id, rep), config.Registration{Component: "gated", Reconcilers: []config.Reconciler{g}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := comp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	<-comp.Ready()
	d := comp.Datastore()
	cand, _ := d.Enter("op")
	_ = cand.Tree().SetLexical(config.MustParsePath("/system/config/name"), "bng1")
	if _, err := d.Commit(config.CommitRequest{Principal: "op", Frontend: "test"}); err != nil {
		t.Fatal(err)
	}
	waitState(t, "system applied and gated failed", func() bool {
		st := comp.Statuses()
		return st["system"].Generation == 1 && st["gated"].Failures >= 1
	})
	tree, err := comp.State(ctx, nil, []config.Path{config.MustParsePath("/system")})
	if err != nil {
		t.Fatal(err)
	}
	if got := stateLeaf(t, tree, "/system/state/converged"); got != "false" {
		t.Fatalf("converged with a failing component: %q", got)
	}
	if got := stateLeaf(t, tree, "/system/state/name"); got != "bng1" {
		t.Fatalf("re-export %q", got)
	}
	sys := "/system/components/component[name=system]/state/"
	if stateLeaf(t, tree, sys+"applied-generation") != "1" || stateLeaf(t, tree, sys+"desired-generation") != "1" ||
		stateLeaf(t, tree, sys+"last-diff-size") != "0" || stateLeaf(t, tree, sys+"last-error") != "<absent>" ||
		stateLeaf(t, tree, sys+"last-run-at") == "<absent>" || stateLeaf(t, tree, sys+"runs") == "0" {
		t.Fatalf("system component: %v", tree.Root())
	}
	gt := "/system/components/component[name=gated]/state/"
	if stateLeaf(t, tree, gt+"applied-generation") != "0" || stateLeaf(t, tree, gt+"last-error") != "held" || stateLeaf(t, tree, gt+"failures") == "0" {
		t.Fatalf("gated component: %v", tree.Root())
	}
	rp := "/system/state/replica/"
	if stateLeaf(t, tree, rp+"role") != "FOLLOWER" || stateLeaf(t, tree, rp+"name") != "cp-0" || stateLeaf(t, tree, rp+"holder") != "cp-1" ||
		stateLeaf(t, tree, rp+"term") != "<absent>" || stateLeaf(t, tree, rp+"acquired-at") != "<absent>" || stateLeaf(t, tree, rp+"followers") != "<absent>" {
		t.Fatalf("follower replica state: %v", tree.Root())
	}
	g.fail.Store(false)
	waitState(t, "converged", comp.Converged)
	tree, _ = comp.State(ctx, nil, []config.Path{config.MustParsePath("/system/state/converged")})
	if stateLeaf(t, tree, "/system/state/converged") != "true" || stateLeaf(t, tree, gt+"last-error") != "<absent>" || stateLeaf(t, tree, gt+"applied-generation") != "1" {
		t.Fatalf("after the fix: %v", tree.Root())
	}
	acquired := time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC)
	rep.mu.Lock()
	rep.st = replica.State{Leading: true, Name: "cp-0", Holder: "cp-0", Term: 4, Transitions: 4, AcquiredAt: acquired}
	rep.followers = []replica.Follower{{Name: "cp-1", Acked: 40, Lag: 2, LastAckAt: acquired}, {Name: "cp-2", Acked: 0, Lag: 42}}
	rep.mu.Unlock()
	tree, _ = comp.State(ctx, nil, []config.Path{config.MustParsePath("/system/state/replica")})
	if stateLeaf(t, tree, rp+"role") != "LEADER" || stateLeaf(t, tree, rp+"holder") != "cp-0" || stateLeaf(t, tree, rp+"term") != "4" ||
		stateLeaf(t, tree, rp+"acquired-at") != strconv.FormatInt(acquired.UnixNano(), 10) {
		t.Fatalf("leader replica state: %v", tree.Root())
	}
	// The followers list (ADR 0055 point 8): a follower that has not
	// acknowledged yet has no instant.
	f1, f2 := rp+"followers/follower[name=cp-1]/state/", rp+"followers/follower[name=cp-2]/state/"
	if stateLeaf(t, tree, f1+"acknowledged-generation") != "40" || stateLeaf(t, tree, f1+"lag") != "2" ||
		stateLeaf(t, tree, f1+"last-ack-at") != strconv.FormatInt(acquired.UnixNano(), 10) ||
		stateLeaf(t, tree, f2+"acknowledged-generation") != "0" || stateLeaf(t, tree, f2+"lag") != "42" || stateLeaf(t, tree, f2+"last-ack-at") != "<absent>" {
		t.Fatalf("followers: %v", tree.Root())
	}
	if err := comp.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Without a Lease the replica is single, with nothing else to say.
	single, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)}, Registration(&Identity{}, nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := single.Start(ctx); err != nil {
		t.Fatal(err)
	}
	<-single.Ready()
	tree, _ = single.State(ctx, nil, []config.Path{config.MustParsePath("/system/state/replica")})
	if stateLeaf(t, tree, rp+"role") != "SINGLE" || stateLeaf(t, tree, rp+"name") != "<absent>" || stateLeaf(t, tree, rp+"holder") != "<absent>" {
		t.Fatalf("single replica state: %v", tree.Root())
	}
	if err := single.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}
