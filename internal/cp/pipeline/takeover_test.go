// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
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
// follower is level, then ends the stream (ADR 0055 point 3).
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
	// Level is an acknowledgement received, not a watermark that
	// happens to equal the log: a follower fed a snapshot starts at
	// zero, and an empty log is at zero too, so without the ack this
	// returned before the follower had applied anything and the cancel
	// below ended the stream first (vbng #406 and #410 on hosted CI:
	// "the acknowledgement did not ship").
	for i := 0; i < 500; i++ {
		for _, f := range s.Followers() {
			if !f.LastAckAt.IsZero() && f.Acked == leader.Last() && f.Lag == 0 {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the follower never caught up")
}

// CPT-13, ADR 0033 point 8: the accounting_on_acked metadata ships, so
// a core restored over the shipped journal sends no Accounting-On for
// a group the old leader's was acknowledged by, and the server never
// closes the live sessions; a group acknowledged by nobody gets one.
func TestTakeoverSendsNoAccountingOn(t *testing.T) {
	r, acct := acctRig(t)
	acct.groups = []string{"g1", "g2"}
	r.p.Tick(r.now)
	if acct.count("on:") != 2 {
		t.Fatalf("on calls %v", acct.calls)
	}
	r.p.AccountingAcked(AccountingAck{Kind: AckOn, Group: "g1"})
	followerJ, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { followerJ.Close() })
	shipTo(t, r.j, followerJ)
	// shipTo returns on an acknowledgement at the leader's level; the
	// snapshot that fed this follower carried the metadata and is
	// durable before its acknowledgement (CPT-8), and a log feed sends
	// the metadata positioned at the last record beside it, which may
	// trail the record's acknowledgement, so the arrival is waited for
	// rather than assumed.
	acked := false
	for i := 0; i < 500 && !acked; i++ {
		_, acked, _ = followerJ.GetMeta("accounting_on_acked/g1")
		if !acked {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if !acked {
		t.Fatal("the acknowledgement did not ship")
	}
	r2 := rigOver(t, r.ds, followerJ, r.redis.Addr())
	acct2 := &fakeAcct{enabled: true, groups: []string{"g1", "g2"}, store: r2.store}
	r2.p.SetAccounting(acct2)
	r2.p.Tick(r2.now)
	if acct2.count("on:") != 1 || acct2.last() != "on:g2" {
		t.Fatalf("after the takeover: %v", acct2.calls)
	}
}
