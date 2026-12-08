// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cp

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"google.golang.org/grpc"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/journal"
)

// scripted plays the UP's side of an association: Recv hands out the
// script then returns recvErr, or blocks until the context ends when
// recvErr is nil; Send fails at the n-th call.
type scripted struct {
	grpc.ServerStream
	ctx     context.Context
	msgs    chan *upv1.UpMessage
	recvErr error
	failAt  int

	mu    sync.Mutex
	sends int
}

var errAgentGone = errors.New("agent gone")

func (s *scripted) Context() context.Context { return s.ctx }

func (s *scripted) Recv() (*upv1.UpMessage, error) {
	select {
	case m, ok := <-s.msgs:
		if !ok {
			return nil, s.recvErr
		}
		return m, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

func (s *scripted) Send(*upv1.CpMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sends++
	if s.sends == s.failAt {
		return errAgentGone
	}
	return nil
}

func hello(up string, epoch uint64) *upv1.UpMessage {
	return &upv1.UpMessage{Kind: &upv1.UpMessage_Hello{Hello: &upv1.Hello{NodeId: "node-1", LogicalUpId: up, StateEpoch: epoch, Capabilities: advertising()}}}
}

// advertising is the Hello capabilities of a UP that runs both
// session technologies: what a test's UP says so the shard's sessions
// reach it (reachesLocked withholds a session from a Hello without
// its technology, SGA-6).
func advertising() *upv1.Capabilities {
	return &upv1.Capabilities{AccessTechnologies: []upv1.AccessTechnology{
		upv1.AccessTechnology_ACCESS_TECHNOLOGY_IPOE, upv1.AccessTechnology_ACCESS_TECHNOLOGY_PPPOE}}
}

func script(t *testing.T, failAt int, recvErr error, msgs ...*upv1.UpMessage) (*scripted, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	st := &scripted{ctx: ctx, msgs: make(chan *upv1.UpMessage, len(msgs)), recvErr: recvErr, failAt: failAt}
	for _, m := range msgs {
		st.msgs <- m
	}
	if recvErr != nil {
		close(st.msgs)
	}
	return st, cancel
}

func newJournal(t *testing.T) *journal.Journal {
	t.Helper()
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	return j
}

func session(id string) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{Id: id, AcId: "ac-1"}}}
}

func TestServerRefusesACorruptJournal(t *testing.T) {
	for _, c := range []struct {
		name, key, want string
	}{
		{"up epochs", upEpochsMetaKey, "up state epochs"},
		{"last seen", upLastSeenMetaKey, "up last seen"},
	} {
		j := newJournal(t)
		if err := j.SetMeta(c.key, []byte("{bad")); err != nil {
			t.Fatal(err)
		}
		if _, err := NewServer(slog.Default(), "shard-test", j); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	// A record the journal cannot decode stops the replay: a CP that
	// cannot trust its journal must not serve from half of it. Written
	// under the journal's API, at its log key for the apply kind.
	dir := t.TempDir()
	db, err := pebble.Open(dir, &pebble.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Set(append([]byte{'r', byte(journalv1.Kind_KIND_APPLY)}, 0, 0, 0, 0, 0, 0, 0, 1), []byte{0xff, 0xff, 0xff}, pebble.Sync); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	corrupt, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer corrupt.Close()
	if _, err := NewServer(slog.Default(), "shard-test", corrupt); err == nil || !strings.Contains(err.Error(), "journal record 1") {
		t.Fatalf("garbage record: %v", err)
	}
	// An entity of a kind this build does not know is skipped, not
	// fatal: a newer CP wrote it.
	j := newJournal(t)
	rec := &journalv1.Record{Kind: journalv1.Kind_KIND_APPLY,
		Body: &journalv1.Record_Apply{Apply: &upv1.Apply{Upserts: []*upv1.Entity{{}, session("s1")}}}}
	if _, err := j.Append(rec); err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(slog.Default(), "shard-test", j)
	if err != nil || len(s.state) != 1 {
		t.Fatalf("unknown entity: %v %d", err, len(s.state))
	}
}

// RS-13 replay equivalence at the owner: the desired state per
// placement rebuilt from a compacted journal is the state rebuilt from
// the full log, which is the state the server held before it closed.
// A group Backup on one member and Active on another is two
// placements of one key, and both survive the fold (rule 10).
func TestRecoverFromACompactedJournalMatchesTheFullLog(t *testing.T) {
	dir := t.TempDir()
	j, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(slog.Default(), "shard-test", j)
	if err != nil {
		t.Fatal(err)
	}
	vrf := &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "vrf-1"}}}
	steps := []func() (uint64, error){
		func() (uint64, error) { return s.Apply([]*upv1.Entity{vrf, session("s1"), session("s2")}, nil) },
		func() (uint64, error) {
			return s.ApplyTo("up-1", []*upv1.Entity{srgPlacement(upv1.Srg_REQUESTED_STATE_ACTIVE)}, nil)
		},
		func() (uint64, error) {
			return s.ApplyTo("up-2", []*upv1.Entity{srgPlacement(upv1.Srg_REQUESTED_STATE_BACKUP)}, nil)
		},
		func() (uint64, error) { return s.ApplyTo("up-3", []*upv1.Entity{session("s3")}, nil) },
		func() (uint64, error) {
			return s.Apply(nil, []*upv1.Deletion{{EntityType: "ipoe_session", EntityId: "s2"}})
		},
		func() (uint64, error) {
			return s.ApplyTo("up-3", nil, []*upv1.Deletion{{EntityType: "ipoe_session", EntityId: "s3"}})
		},
		func() (uint64, error) { return s.Apply([]*upv1.Entity{session("s1")}, nil) },
	}
	for i, step := range steps {
		if gen, err := step(); err != nil || gen != uint64(i+1) {
			t.Fatalf("step %d: gen %d, %v", i, gen, err)
		}
	}
	want := views(s)
	if err := j.Compact(); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}

	j2, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer j2.Close()
	s2, err := NewServer(slog.Default(), "shard-test", j2)
	if err != nil {
		t.Fatal(err)
	}
	if got := views(s2); !reflect.DeepEqual(got, want) {
		t.Fatalf("after compaction and replay:\n%v\nwant\n%v", got, want)
	}
	if s2.gen != 7 {
		t.Fatalf("generation after replay %d, want 7", s2.gen)
	}
	// The next batch continues the sequence above the fold.
	if gen, err := s2.Apply(nil, []*upv1.Deletion{{EntityType: "vrf", EntityId: "vrf-1"}}); err != nil || gen != 8 {
		t.Fatalf("apply after replay: %d %v", gen, err)
	}
}

// views is the server's desired state per placement in a comparable
// shape: the shard-wide set under "" and each placed UP's own set.
func views(s *Server) map[string]map[string]string {
	out := map[string]map[string]string{}
	ups := append([]string{""}, s.PlacedUPs()...)
	for _, up := range ups {
		out[up] = map[string]string{}
		for _, e := range s.PlacedEntities(up) {
			typeName, id, _ := contract.EntityKey(e)
			out[up][typeName+"/"+id] = e.String()
		}
	}
	return out
}

func TestFaultWatcherDisabledAndAssociatedUpsForgotten(t *testing.T) {
	s, err := NewServer(slog.Default(), "shard-test", newJournal(t))
	if err != nil {
		t.Fatal(err)
	}
	s.UpFaultWindow = 0
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.WatchFaults(ctx); close(done) }()
	cancel()
	<-done

	// A UP heard from again before its window expires is no longer
	// counted as silent.
	s.UpFaultWindow = time.Hour
	if s.Associated("up-1") {
		t.Fatal("associated before any stream")
	}
	s.mu.Lock()
	s.lastSeen["up-1"] = time.Now().Add(-time.Minute)
	s.assoc["up-1"] = &association{q: newApplyQueue(), audits: make(chan struct{}, 1), capabilities: advertising()}
	s.mu.Unlock()
	if !s.Associated("up-1") {
		t.Fatal("not associated with a live association")
	}
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	go s.WatchFaults(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		_, silent := s.lastSeen["up-1"]
		s.mu.Unlock()
		if !silent {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("re-associated UP still counted as silent")
}

// An audit report that lands with batches queued or unacknowledged is
// no verdict: the mirror is behind by the window, not drifted, so the
// UP is not resynced and the outcome waits for the next audit.
func TestAuditWaitsForTheWindowToDrain(t *testing.T) {
	s, err := NewServer(slog.Default(), "shard-test", newJournal(t))
	if err != nil {
		t.Fatal(err)
	}
	a := &association{q: newApplyQueue(), audits: make(chan struct{}, 1), capabilities: advertising()}
	s.mu.Lock()
	s.assoc["up-1"] = a
	s.mu.Unlock()
	if _, err := s.Apply([]*upv1.Entity{circuitOn("ac-1", "access0"), session("s1")}, nil); err != nil {
		t.Fatal(err)
	}
	empty := &upv1.AuditReport{}
	if s.checkAudit("up-1", a, empty) || !a.auditAt.IsZero() {
		t.Fatal("a report behind a queued batch was judged")
	}
	a.q.next()
	if s.checkAudit("up-1", a, empty) {
		t.Fatal("a report behind an unacknowledged batch was judged")
	}
	a.q.acked()
	if !s.checkAudit("up-1", a, empty) || a.auditAt.IsZero() {
		t.Fatal("a drained window's report missing the session was not a mismatch")
	}
}

// A UP whose queue is at its bound is owed a resync on its stream
// (applyq.go), never sent a partial picture and never disassociated;
// the batch is journaled all the same and reaches it in the full sync,
// as does everything applied while the sync is owed.
func TestStalledAgentPastTheQueueBoundIsResynced(t *testing.T) {
	s, err := NewServer(slog.Default(), "shard-test", newJournal(t))
	if err != nil {
		t.Fatal(err)
	}
	ended := false
	q := newApplyQueue()
	q.queued = applyQueueMax // nobody reads
	s.mu.Lock()
	s.assoc["up-1"] = &association{q: q, cancel: func() { ended = true }, audits: make(chan struct{}, 1), capabilities: advertising()}
	s.mu.Unlock()
	gen, err := s.Apply([]*upv1.Entity{circuitOn("ac-1", "access0"), session("s1")}, nil)
	if err != nil || gen != 1 || ended || !q.resync || len(q.pending) != 0 || q.queued != 0 {
		t.Fatalf("apply with a stalled agent: gen %d err %v ended %v resync %v pending %d", gen, err, ended, q.resync, len(q.pending))
	}
	if _, err := s.Apply([]*upv1.Entity{session("s2")}, nil); err != nil || len(q.pending) != 0 || !s.Associated("up-1") {
		t.Fatalf("an apply while the resync is owed was queued (%d) or ended the association", len(q.pending))
	}
	// An audit request for a UP that is not associated is dropped; a
	// second one while the first is pending coalesces.
	s.RequestAudit("nobody")
	s.RequestAudit("up-1")
	s.RequestAudit("up-1")
}

func TestAssociateRefusals(t *testing.T) {
	s, err := NewServer(slog.Default(), "shard-test", newJournal(t))
	if err != nil {
		t.Fatal(err)
	}
	st, cancel := script(t, 0, errAgentGone)
	if err := s.Associate(st); !errors.Is(err, errAgentGone) {
		t.Fatalf("gone before hello: %v", err)
	}
	cancel()
	st, cancel = script(t, 0, errAgentGone, &upv1.UpMessage{Kind: &upv1.UpMessage_Heartbeat{}})
	if err := s.Associate(st); err == nil || !strings.Contains(err.Error(), "must be Hello") {
		t.Fatalf("not a hello: %v", err)
	}
	cancel()
	st, cancel = script(t, 0, errAgentGone, hello("", 1))
	if err := s.Associate(st); err == nil || !strings.Contains(err.Error(), "missing logical_up_id") {
		t.Fatalf("no identity: %v", err)
	}
	cancel()
}

// Every send in the association can be the one that finds the agent
// gone: Welcome, SyncBegin, each Apply, SyncEnd, and the audit
// requests from the ticker and from RequestAudit.
func TestAssociationEndsOnEachFailedSend(t *testing.T) {
	s, err := NewServer(slog.Default(), "shard-test", newJournal(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply([]*upv1.Entity{session("s1")}, nil); err != nil {
		t.Fatal(err)
	}
	for failAt := 1; failAt <= 4; failAt++ {
		st, cancel := script(t, failAt, nil, hello("up-1", 1))
		if err := s.Associate(st); !errors.Is(err, errAgentGone) {
			t.Fatalf("send %d failing: %v", failAt, err)
		}
		cancel()
	}
	s.AuditInterval = 5 * time.Millisecond
	st, cancel := script(t, 5, nil, hello("up-1", 1))
	if err := s.Associate(st); !errors.Is(err, errAgentGone) {
		t.Fatalf("audit tick send failing: %v", err)
	}
	cancel()
	s.AuditInterval = time.Hour
	st, cancel = script(t, 5, nil, hello("up-1", 1))
	done := make(chan error, 1)
	go func() { done <- s.Associate(st) }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		_, ok := s.assoc["up-1"]
		s.mu.Unlock()
		if ok {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	s.RequestAudit("up-1")
	if err := <-done; !errors.Is(err, errAgentGone) {
		t.Fatalf("requested audit send failing: %v", err)
	}
	cancel()
}

func TestAssociationEndsWithTheReceiveErrorAfterOtherMessages(t *testing.T) {
	s, err := NewServer(slog.Default(), "shard-test", newJournal(t))
	if err != nil {
		t.Fatal(err)
	}
	st, cancel := script(t, 0, errAgentGone, hello("up-1", 1),
		&upv1.UpMessage{Kind: &upv1.UpMessage_Heartbeat{}},
		&upv1.UpMessage{Kind: &upv1.UpMessage_SyncAck{}},
		hello("up-1", 1)) // a second Hello is not a message the loop knows
	if err := s.Associate(st); !errors.Is(err, errAgentGone) {
		t.Fatalf("receive error: %v", err)
	}
	cancel()
}
