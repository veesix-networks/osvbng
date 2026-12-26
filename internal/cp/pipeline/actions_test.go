// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// clearingFrontend is the capture frontend with bindings of its own
// for a circuit, as the ipoe frontend's transaction records are.
type clearingFrontend struct {
	*captureFrontend
	cleared []string
	held    int
	err     error
}

func (c *clearingFrontend) ClearCircuit(_ context.Context, acID string) (int, error) {
	c.cleared = append(c.cleared, acID)
	return c.held, c.err
}

func actionCall(path string) config.ActionCall {
	return config.ActionCall{Path: config.MustParsePath(path), Principal: "op"}
}

// OS-32 (RS-12; rfc2866 5.10 value 6; ADR 0044 point 8): the
// operator's clear runs the one routine with Admin Reset and answers
// what the records say afterwards: TERMINATING for an accounted
// session whose Stop is pending (the Stop carries cause 6), DELETED
// for an unaccounted one and for an attempt in flight; a second clear
// of a TERMINATING entry ends nothing and still says TERMINATING; an
// id with no entry is NotFound through the handler.
func TestClearActionEndsThroughTheRoutine(t *testing.T) {
	r, acct := acctRig(t)
	sc := r.online(t, "ac-1", key1, AuthResult{})
	r.p.AccountingAcked(AccountingAck{Kind: AckStart, SubscriberKey: key1, AcctSessionID: sc.GetAccountingSessionId()})
	h := r.p.ClearAction()
	if h.Action().String() != "/subscriber-management/subscribers/subscriber/clear" {
		t.Fatalf("path %s", h.Action())
	}
	out, err := h.Invoke(context.Background(), actionCall("/subscriber-management/subscribers/subscriber[id="+SessionID(key1)+"]/clear"))
	if err != nil || out["outcome"] != "TERMINATING" {
		t.Fatalf("clear: %v %v", out, err)
	}
	if got := r.fe.endings; len(got) != 1 || got[0].cause != journalv1.TerminateCause_TERMINATE_CAUSE_ADMIN_RESET {
		t.Fatalf("endings %+v", got)
	}
	if len(r.store.deletions) != 1 || r.store.deletions[0].GetEntityId() != SessionID(key1) {
		t.Fatalf("deletions %+v", r.store.deletions)
	}
	// The Stop waits for the final report; it carries cause 6.
	r.report("up1", SessionID(key1), counters(100), true)
	if acct.last() != fmt.Sprintf("stop:%s:100:6", sc.GetAccountingSessionId()) {
		t.Fatalf("stop %q", acct.last())
	}
	// Cleared again before the acknowledgement: nothing to end.
	if out, err := r.p.Clear(SessionID(key1)); err != nil || out != "TERMINATING" || len(r.fe.endings) != 1 {
		t.Fatalf("second clear: %v %v endings %d", out, err, len(r.fe.endings))
	}
	r.p.AccountingAcked(AccountingAck{Kind: AckStop, SubscriberKey: key1, AcctSessionID: sc.GetAccountingSessionId()})
	if _, err := r.p.Clear(SessionID(key1)); !errors.Is(err, ErrNoEntry) {
		t.Fatalf("after the ack: %v", err)
	}
	_, err = h.Invoke(context.Background(), actionCall("/subscriber-management/subscribers/subscriber[id="+SessionID(key1)+"]/clear"))
	if status.Code(err) != codes.NotFound {
		t.Fatalf("handler on a gone entry: %v", err)
	}

	// Unaccounted and an attempt in flight: DELETED, both through the
	// routine.
	r2 := newRig(t)
	f := r2.frame("ac-1")
	adm, _ := f.Admit(key1, "02:00:00:00:00:01", Evidence{}, Credentials{})
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, noFill); err != nil {
		t.Fatal(err)
	}
	if _, err := r2.frame("ac-1").Admit("ac-1/bb", "bb", Evidence{}, Credentials{}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{SessionID(key1), SessionID("ac-1/bb")} {
		if out, err := r2.p.Clear(id); err != nil || out != "DELETED" {
			t.Fatalf("clear %s: %v %v", id, out, err)
		}
	}
	if len(r2.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)) != 0 || len(r2.live(t, journalv1.Kind_KIND_ADMISSION)) != 0 || len(r2.alloc.released) != 2 {
		t.Fatalf("records survived the clear, released %v", r2.alloc.released)
	}
	if _, err := r2.p.ClearAction().Invoke(context.Background(), actionCall("/subscriber-management/subscribers/subscriber[id=nothing]/clear")); status.Code(err) != codes.NotFound {
		t.Fatalf("unknown id: %v", err)
	}
	// A frontend that holds no bindings is not asked for any.
	if ended, released, err := r2.p.ClearCircuit(context.Background(), "ac-1"); err != nil || ended != 0 || released != 0 {
		t.Fatalf("empty circuit: %d %d %v", ended, released, err)
	}
	// The key's lock refused (Redis away): Unavailable, the session
	// left as it was for the operator to clear again.
	f = r2.frame("ac-1")
	adm, _ = f.Admit(key1, "02:00:00:00:00:01", Evidence{}, Credentials{})
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, noFill); err != nil {
		t.Fatal(err)
	}
	r2.redisAway()
	call := actionCall("/subscriber-management/subscribers/subscriber[id=" + SessionID(key1) + "]/clear")
	if _, err := r2.p.ClearAction().Invoke(context.Background(), call); status.Code(err) != codes.Unavailable {
		t.Fatalf("lock refused: %v", err)
	}
	if ended, _, err := r2.p.ClearCircuit(context.Background(), "ac-1"); err == nil || ended != 0 {
		t.Fatalf("circuit with the lock refused: %d %v", ended, err)
	}
	if _, ok := r2.p.ref(SessionID(key1)); !ok {
		t.Fatal("the session went without its routine")
	}
}

// OS-30 (rfc8987 4.4 O-2, "all bindings on a port"; ADR 0044 point 8):
// the circuit's clear ends every session and every attempt in flight
// of that circuit through the routine with Admin Reset, leaves another
// circuit's alone, asks every frontend with bindings to release the
// circuit's, and reports both counts; a frontend's failure is
// Unavailable with the counts so far.
// osvbng #659: the commit that removes a circuit ends its sessions and
// its attempts in flight with Admin Reset and has the frontends
// release its bindings; another circuit's session stays, and a commit
// that removes nothing ends nothing.
func TestACommitThatRemovesACircuitEndsItsSessions(t *testing.T) {
	const other = "ac-timed/dd"
	r := newRig(t)
	cf := &clearingFrontend{captureFrontend: r.fe}
	r.p.byAccess[r.fe.AccessProtocol()] = cf
	f := r.frame("ac-1")
	adm, _ := f.Admit("ac-1/aa", "02:00:00:00:00:01", Evidence{}, Credentials{})
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, noFill); err != nil {
		t.Fatal(err)
	}
	if _, err := r.frame("ac-1").Admit("ac-1/bb", "bb", Evidence{}, Credentials{}); err != nil {
		t.Fatal(err)
	}
	f = r.frame("ac-timed")
	adm, _ = f.Admit(other, "dd", Evidence{}, Credentials{})
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 30), Bound: true}, noFill); err != nil {
		t.Fatal(err)
	}
	r.p.OnCommitted(bus.Event{})
	if len(r.fe.endings) != 0 || len(cf.cleared) != 0 {
		t.Fatalf("a commit that removed nothing ended %+v and cleared %v", r.fe.endings, cf.cleared)
	}
	if _, err := r.ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test", Acknowledge: []config.Impact{config.EntityDisruptive}}, func(tree *config.Tree) error {
		return tree.Delete(config.MustParsePath("/access/circuits/circuit[id=ac-1]"))
	}); err != nil {
		t.Fatal(err)
	}
	r.p.OnCommitted(bus.Event{})
	if len(cf.cleared) != 1 || cf.cleared[0] != "ac-1" {
		t.Fatalf("frontend asked for %v", cf.cleared)
	}
	for _, e := range r.fe.endings {
		if e.cause != adminReset || e.key == other {
			t.Fatalf("ending %+v", e)
		}
	}
	for _, key := range []string{"ac-1/aa", "ac-1/bb"} {
		if _, ok := r.p.ref(SessionID(key)); ok {
			t.Fatalf("%s survived its circuit", key)
		}
	}
	if _, ok := r.p.ref(SessionID(other)); !ok {
		t.Fatal("another circuit's session ended")
	}
}

func TestClearCircuitEndsSessionsAndReleasesBindings(t *testing.T) {
	const other = "ac-timed/dd"
	r := newRig(t)
	cf := &clearingFrontend{captureFrontend: r.fe, held: 2}
	r.p.byAccess[r.fe.AccessProtocol()] = cf
	for i, key := range []string{"ac-1/aa", "ac-1/cc"} {
		f := r.frame("ac-1")
		adm, _ := f.Admit(key, "02:00:00:00:00:0"+fmt.Sprint(i), Evidence{}, Credentials{})
		if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, byte(10+i)), Bound: true}, noFill); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.frame("ac-1").Admit("ac-1/bb", "bb", Evidence{}, Credentials{}); err != nil {
		t.Fatal(err)
	}
	f := r.frame("ac-timed")
	adm, _ := f.Admit(other, "dd", Evidence{}, Credentials{})
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 30), Bound: true}, noFill); err != nil {
		t.Fatal(err)
	}
	h := r.p.ClearCircuitAction()
	out, err := h.Invoke(context.Background(), actionCall("/access/circuits/circuit[id=ac-1]/clear-sessions"))
	if err != nil || out["sessions-ended"] != uint32(3) || out["bindings-released"] != uint32(2) {
		t.Fatalf("clear: %v %v", out, err)
	}
	if len(cf.cleared) != 1 || cf.cleared[0] != "ac-1" {
		t.Fatalf("frontend asked for %v", cf.cleared)
	}
	for _, e := range r.fe.endings {
		if e.cause != adminReset || e.key == other {
			t.Fatalf("ending %+v", e)
		}
	}
	if _, ok := r.p.ref(SessionID(other)); !ok {
		t.Fatal("another circuit's session ended")
	}
	for _, key := range []string{"ac-1/aa", "ac-1/bb", "ac-1/cc"} {
		if _, ok := r.p.ref(SessionID(key)); ok {
			t.Fatalf("%s survived", key)
		}
	}
	// Nothing left: zeros, not an error.
	cf.held = 0
	out, err = h.Invoke(context.Background(), actionCall("/access/circuits/circuit[id=ac-1]/clear-sessions"))
	if err != nil || out["sessions-ended"] != uint32(0) || out["bindings-released"] != uint32(0) {
		t.Fatalf("empty clear: %v %v", out, err)
	}
	cf.err = errors.New("redis away")
	if _, err := h.Invoke(context.Background(), actionCall("/access/circuits/circuit[id=ac-timed]/clear-sessions")); status.Code(err) != codes.Unavailable {
		t.Fatalf("frontend failure: %v", err)
	}
	if _, ok := r.p.ref(SessionID(other)); ok {
		t.Fatal("ac-timed's session survived its clear")
	}
}

// OS-32 (ADR 0033 points 4 and 5; ADR 0044 point 8): the accounting
// clear gives up a pending Stop (the provider drops the session's
// records, the STOP_PENDING context is deleted and the TERMINATING
// entry goes, a late acknowledgement is stale) or a pending Start (the
// session stays up, NONE from here, no interim and no Stop at its
// ending); a STARTED session has nothing pending (FailedPrecondition).
func TestClearAccountingGivesUpStartOrStop(t *testing.T) {
	r, acct := acctRig(t)
	sc := r.online(t, "ac-1", key1, AuthResult{})
	id := SessionID(key1)
	// START_PENDING: given up, the session stays up unaccounted.
	if got, err := r.p.ClearAccounting(id); err != nil || got != "START" {
		t.Fatalf("start: %v %v", got, err)
	}
	if acct.last() != "drop:"+sc.GetAccountingSessionId() {
		t.Fatalf("provider %q", acct.last())
	}
	if s := r.p.sessions[id]; s == nil || s.sc.GetAccountingState() != journalv1.AccountingState_ACCOUNTING_STATE_UNSPECIFIED {
		t.Fatal("the session went or kept its accounting")
	}
	live := r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)
	if live[id].GetSessionContext().GetAccountingState() != journalv1.AccountingState_ACCOUNTING_STATE_UNSPECIFIED {
		t.Fatal("the record still says START_PENDING")
	}
	if _, err := r.p.ClearAccounting(id); !errors.Is(err, ErrNothingPending) {
		t.Fatalf("NONE: %v", err)
	}
	stops := acct.count("stop:")
	if err := r.p.Terminate(key1, userRequest); err != nil {
		t.Fatal(err)
	}
	if acct.count("stop:") != stops {
		t.Fatal("an unaccounted session sent a Stop")
	}

	// STOP_PENDING: given up, the entry goes.
	sc = r.online(t, "ac-1", key1, AuthResult{})
	r.p.AccountingAcked(AccountingAck{Kind: AckStart, SubscriberKey: key1, AcctSessionID: sc.GetAccountingSessionId()})
	h := ClearAccountingFor(r.p)
	if _, err := h(id); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("STARTED: %v", err)
	}
	if err := r.p.Terminate(key1, userRequest); err != nil {
		t.Fatal(err)
	}
	if got, err := r.p.ClearAccounting(id); err != nil || got != "STOP" {
		t.Fatalf("stop: %v %v", got, err)
	}
	if _, ok := r.p.ref(id); ok {
		t.Fatal("the TERMINATING entry survived")
	}
	if _, ok := r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)[sc.GetAccountingSessionId()]; ok {
		t.Fatal("the STOP_PENDING record survived")
	}
	r.p.AccountingAcked(AccountingAck{Kind: AckStop, SubscriberKey: key1, AcctSessionID: sc.GetAccountingSessionId()})
	if r.p.counted()["accounting-given-up"] != 2 {
		t.Fatalf("counters %v", r.p.counted())
	}
	if _, err := r.p.ClearAccounting(id); !errors.Is(err, ErrNoEntry) {
		t.Fatalf("gone: %v", err)
	}
	// A deletion record the journal refuses is logged; the ending is
	// given up in memory all the same (the restore resumes its Stop,
	// which is the record's truth).
	sc = r.online(t, "ac-1", key1, AuthResult{})
	r.p.AccountingAcked(AccountingAck{Kind: AckStart, SubscriberKey: key1, AcctSessionID: sc.GetAccountingSessionId()})
	if err := r.p.Terminate(key1, userRequest); err != nil {
		t.Fatal(err)
	}
	r.p.j = failingJournal{errors.New("disk full")}
	if got, err := r.p.ClearAccounting(id); err != nil || got != "STOP" {
		t.Fatalf("refused deletion: %v %v", got, err)
	}
}

// ClearAccountingFor is the core's verb behind the handler's mapping,
// for the test above.
func ClearAccountingFor(p *Pipeline) func(string) (string, error) {
	return func(id string) (string, error) {
		out, err := p.ClearAccounting(id)
		if err != nil {
			return "", ActionStatus(err)
		}
		return out, nil
	}
}
