// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cp

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/veesix-networks/osvbng/internal/cp/replica"
	"github.com/veesix-networks/osvbng/internal/journal"
)

// shipTo feeds follower from leader over a loopback stream until the
// follower is level, then ends the stream: the journal a replica takes
// over from (ADR 0055 point 5).
func shipTo(t *testing.T, leader, follower *journal.Journal) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := replica.NewShipper(slog.Default(), leader)
	g := grpc.NewServer()
	s.Register(g)
	go g.Serve(lis)
	defer g.Stop()
	_, port, _ := net.SplitHostPort(lis.Addr().String())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		replica.NewClient(slog.Default(), follower, "cp-1", port, func() string { return "127.0.0.1" }, 50*time.Millisecond).Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	// Level is the log acknowledged and every metadata of the leader
	// held by the follower. The watermark alone is not it: metadata is
	// sent after the follower is registered and is not acknowledged,
	// and a leader with an empty log shows a follower at its last
	// generation, zero, before the state epoch has left. A loaded box
	// ended the stream in that gap and the follower minted an epoch.
	metas, err := leader.Metas()
	if err != nil {
		t.Fatal(err)
	}
	holdsMetas := func() bool {
		for _, m := range metas {
			if got, ok, err := follower.GetMeta(m.Name); err != nil || !ok || !bytes.Equal(got, m.Val) {
				return false
			}
		}
		return true
	}
	for i := 0; i < 500; i++ {
		for _, f := range s.Followers() {
			if f.Acked == leader.Last() && f.Lag == 0 && holdsMetas() {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the follower never caught up")
}

// CPT-12: a server over the shipped journal holds the shard's state
// epoch, not a freshly minted one, so its Welcome carries what the
// UPs already hold and no UP runs R-173 at a takeover.
func TestTakeoverKeepsTheStateEpoch(t *testing.T) {
	leaderJ, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer leaderJ.Close()
	leader, err := NewServer(slog.Default(), "shard-test", leaderJ)
	if err != nil {
		t.Fatal(err)
	}
	followerJ, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer followerJ.Close()
	shipTo(t, leaderJ, followerJ)
	follower, err := NewServer(slog.Default(), "shard-test", followerJ)
	if err != nil {
		t.Fatal(err)
	}
	if follower.StateEpoch() != leader.StateEpoch() || follower.StateEpoch() == 0 {
		t.Fatalf("the takeover minted epoch %d over the shipped %d", follower.StateEpoch(), leader.StateEpoch())
	}
	freshJ, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer freshJ.Close()
	fresh, err := NewServer(slog.Default(), "shard-test", freshJ)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.StateEpoch() == leader.StateEpoch() {
		t.Fatal("a fresh journal took the leader's epoch")
	}
}
