// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func openTest(t *testing.T, p Persistence, opts ...func(*DatastoreOptions)) *Datastore {
	t.Helper()
	s := loadTest(t)
	o := DatastoreOptions{Persistence: p}
	for _, f := range opts {
		f(&o)
	}
	d, err := Open(slog.Default(), s, o)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func setHost(t *testing.T, d *Datastore, principal, host string) *Candidate {
	t.Helper()
	c, err := d.Enter(principal)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Tree().SetLexical(mustPath(t, "/system/hostname"), host); err != nil {
		t.Fatal(err)
	}
	return c
}

// CFG-39: candidate, commit, discard; CFG-37: an invalid candidate
// never becomes running.
func TestCandidateCommitDiscard(t *testing.T) {
	d := openTest(t, NewMemory(10))
	setHost(t, d, "op", "bng1")
	g, err := d.Commit(CommitRequest{Principal: "op", Frontend: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if g.Number != 1 || len(g.Changes) != 1 || g.Changes[0].Change.Path.String() != "/system/hostname" {
		t.Fatalf("generation %+v", g)
	}
	tree, gen := d.Running()
	if n, _ := tree.Get(mustPath(t, "/system/hostname")); gen != 1 || n.Lexical() != "bng1" {
		t.Fatal("running not updated")
	}
	if _, err := d.Candidate("op"); !errors.Is(err, ErrNoCandidate) {
		t.Fatal("candidate not consumed by commit")
	}
	// Invalid: hostname is mandatory, so deleting it must be refused
	// and running must stay at generation 1.
	c, _ := d.Enter("op")
	if err := c.Tree().Delete(mustPath(t, "/system/hostname")); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Commit(CommitRequest{Principal: "op"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("want ErrInvalid, got %v", err)
	}
	if _, gen := d.Running(); gen != 1 {
		t.Fatal("running changed on a failed commit")
	}
	if _, err := d.Candidate("op"); err != nil {
		t.Fatal("candidate must survive a failed commit for the principal to fix it")
	}
	d.Discard("op")
	if _, err := d.Candidate("op"); !errors.Is(err, ErrNoCandidate) {
		t.Fatal("discard did not drop the candidate")
	}
	if _, err := d.Enter("op"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Enter("op"); !errors.Is(err, ErrCandidateExists) {
		t.Fatal("second candidate for one principal accepted")
	}
}

// Two principals: the second to commit on a stale base conflicts
// instead of merging.
func TestConflictOnStaleBase(t *testing.T) {
	d := openTest(t, NewMemory(10))
	setHost(t, d, "a", "one")
	setHost(t, d, "b", "two")
	if _, err := d.Commit(CommitRequest{Principal: "a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Commit(CommitRequest{Principal: "b"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("want ErrConflict, got %v", err)
	}
}

func TestVerifiersRunOnCommit(t *testing.T) {
	d := openTest(t, NewMemory(10), func(o *DatastoreOptions) {
		o.Verifiers = map[string]Verifier{
			"hostname": func(tr *Tree) error {
				n, err := tr.Get(mustPath(t, "/system/hostname"))
				if err == nil && strings.HasPrefix(n.Lexical(), "bad") {
					return errors.New("hostnames starting with bad are reserved")
				}
				return nil
			},
		}
	})
	setHost(t, d, "op", "badname")
	_, err := d.Commit(CommitRequest{Principal: "op"})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "hostname: hostnames starting with bad") {
		t.Fatalf("want verifier error, got %v", err)
	}
}

func TestRollbackIsAForwardCommit(t *testing.T) {
	d := openTest(t, NewMemory(10))
	setHost(t, d, "op", "one")
	if _, err := d.Commit(CommitRequest{Principal: "op"}); err != nil {
		t.Fatal(err)
	}
	setHost(t, d, "op", "two")
	if _, err := d.Commit(CommitRequest{Principal: "op"}); err != nil {
		t.Fatal(err)
	}
	g, err := d.Rollback(1, CommitRequest{Principal: "op", Frontend: "cli"})
	if err != nil {
		t.Fatal(err)
	}
	if g.Number != 3 {
		t.Fatalf("rollback must be a new generation, got %d", g.Number)
	}
	tree, _ := d.Running()
	if n, _ := tree.Get(mustPath(t, "/system/hostname")); n.Lexical() != "one" {
		t.Fatal("rollback did not restore generation 1")
	}
	if _, err := d.Rollback(99, CommitRequest{Principal: "op"}); !errors.Is(err, ErrNoSuchGen) {
		t.Fatalf("want ErrNoSuchGen, got %v", err)
	}
	h := d.History()
	if len(h) != 3 || h[2].Message != "rollback to generation 1" {
		t.Fatalf("history %+v", h)
	}
}

func TestTransactionIsAtomic(t *testing.T) {
	d := openTest(t, NewMemory(10))
	_, err := d.Transaction(CommitRequest{Principal: "gnmi"}, func(tr *Tree) error {
		if err := tr.SetLexical(mustPath(t, "/system/hostname"), "h"); err != nil {
			return err
		}
		return tr.SetLexical(mustPath(t, "/system/mtu"), "10") // out of range
	})
	if err == nil {
		t.Fatal("bad edit committed")
	}
	if _, gen := d.Running(); gen != 0 {
		t.Fatal("running changed by a failed transaction")
	}
	g, err := d.Transaction(CommitRequest{Principal: "gnmi"}, func(tr *Tree) error {
		return tr.SetLexical(mustPath(t, "/system/hostname"), "h")
	})
	if err != nil || g.Number != 1 {
		t.Fatalf("transaction: %v %v", g, err)
	}
}

// ADR 0022, CFG-45: disruptive changes need an acknowledgement and
// restart-class changes are staged.
func TestImpactGate(t *testing.T) {
	classify := func(c Change) (Impact, string) {
		p := c.Path.String()
		switch {
		case strings.HasPrefix(p, "/ports/port") && strings.HasSuffix(p, "/vlan"):
			return EntityDisruptive, "circuits on " + c.Path[1].Keys["name"]
		case p == "/system/mtu":
			return DataplaneRestart, "dataplane"
		}
		return Hitless, ""
	}
	d := openTest(t, NewMemory(10), func(o *DatastoreOptions) { o.Classifiers = []Classifier{classify} })
	// Baseline: a circuit exists. Creating it is hitless; retagging it
	// later is what drops sessions.
	c := setHost(t, d, "op", "h")
	if err := c.Tree().MergeJSON(mustPath(t, "/ports"), mustJSON(t, `{"port":[{"name":"a","vlan":100}]}`), false); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Commit(CommitRequest{Principal: "op"}); err != nil {
		t.Fatalf("baseline commit: %v", err)
	}
	c, _ = d.Enter("op")
	if err := c.Tree().SetLexical(mustPath(t, "/ports/port[name=a]/vlan"), "200"); err != nil {
		t.Fatal(err)
	}
	if err := c.Tree().SetLexical(mustPath(t, "/system/mtu"), "9000"); err != nil {
		t.Fatal(err)
	}
	if err := c.Tree().SetLexical(mustPath(t, "/system/hostname"), "h2"); err != nil {
		t.Fatal(err)
	}
	diff, err := d.Diff("op")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[Impact]int{}
	for _, a := range diff {
		seen[a.Impact]++
	}
	if seen[EntityDisruptive] != 1 || seen[DataplaneRestart] != 1 || seen[Hitless] < 1 {
		t.Fatalf("diff impacts %v", seen)
	}
	_, err = d.Commit(CommitRequest{Principal: "op"})
	var ei *ErrImpact
	if !errors.As(err, &ei) || len(ei.Unacknowledged) != 2 {
		t.Fatalf("want ErrImpact with 2 entries, got %v", err)
	}
	if !strings.Contains(err.Error(), "circuits on a") {
		t.Fatalf("error must name what drops: %v", err)
	}
	// Acknowledging only one class still refuses the other.
	_, err = d.Commit(CommitRequest{Principal: "op", Acknowledge: []Impact{EntityDisruptive}})
	if !errors.As(err, &ei) || len(ei.Unacknowledged) != 1 || ei.Unacknowledged[0].Impact != DataplaneRestart {
		t.Fatalf("partial ack: %v", err)
	}
	g, err := d.Commit(CommitRequest{Principal: "op", Acknowledge: []Impact{EntityDisruptive, DataplaneRestart}})
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Staged) != 1 || g.Staged[0].Change.Path.String() != "/system/mtu" {
		t.Fatalf("staged %+v", g.Staged)
	}
}

// RFC 6241 8.4, CFG-40: confirm, timeout revert, cancel, follow-up
// resetting the timer, token from another session, restart revert.
func TestConfirmedCommit(t *testing.T) {
	mem := NewMemory(10)
	d := openTest(t, mem)
	var fired []func()
	d.after = func(_ time.Duration, f func()) *time.Timer {
		fired = append(fired, f)
		return time.NewTimer(time.Hour)
	}
	setHost(t, d, "op", "base")
	if _, err := d.Commit(CommitRequest{Principal: "op"}); err != nil {
		t.Fatal(err)
	}
	// Confirmed commit, then confirm with the token from "another session".
	setHost(t, d, "op", "risky")
	g, err := d.Commit(CommitRequest{Principal: "op", Confirmed: true, Timeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	token, pending, ok := d.Pending()
	if !ok || pending != g.Number || token == "" {
		t.Fatal("no pending confirmed commit")
	}
	if err := d.Confirm("wrong"); !errors.Is(err, ErrBadToken) {
		t.Fatalf("wrong token: %v", err)
	}
	if err := d.Confirm(token); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := d.Pending(); ok {
		t.Fatal("still pending after confirm")
	}
	if gen, _ := d.Generation(g.Number); gen.Unconfirmed {
		t.Fatal("generation still marked unconfirmed")
	}
	// Timeout reverts as a forward commit.
	setHost(t, d, "op", "timeout")
	g2, _ := d.Commit(CommitRequest{Principal: "op", Confirmed: true})
	fired[len(fired)-1]()
	tree, gen := d.Running()
	if n, _ := tree.Get(mustPath(t, "/system/hostname")); n.Lexical() != "risky" || gen != g2.Number+1 {
		t.Fatalf("timeout did not revert: host %s gen %d", n.Lexical(), gen)
	}
	// Follow-up confirmed commit keeps the original revert target.
	setHost(t, d, "op", "step1")
	g3, _ := d.Commit(CommitRequest{Principal: "op", Confirmed: true})
	tok, _, _ := d.Pending()
	setHost(t, d, "op", "step2")
	if _, err := d.Commit(CommitRequest{Principal: "op", Confirmed: true, Token: tok}); err != nil {
		t.Fatal(err)
	}
	tok2, _, _ := d.Pending()
	if _, err := d.CancelCommit(tok2); err != nil {
		t.Fatal(err)
	}
	tree, _ = d.Running()
	if n, _ := tree.Get(mustPath(t, "/system/hostname")); n.Lexical() != "risky" {
		t.Fatalf("cancel after follow-up reverted to %q, want the state before %d", n.Lexical(), g3.Number)
	}
	// Restart with an unconfirmed commit pending restores the prior tree.
	setHost(t, d, "op", "unconfirmed")
	if _, err := d.Commit(CommitRequest{Principal: "op", Confirmed: true}); err != nil {
		t.Fatal(err)
	}
	d2 := openTest(t, mem)
	tree, _ = d2.Running()
	if n, _ := tree.Get(mustPath(t, "/system/hostname")); n.Lexical() != "risky" {
		t.Fatalf("restart did not revert the unconfirmed commit: %q", n.Lexical())
	}
	if _, _, ok := d2.Pending(); ok {
		t.Fatal("pending survived a restart")
	}
	if err := d.Confirm("x"); !errors.Is(err, ErrBadToken) && !errors.Is(err, ErrNoPending) {
		t.Fatalf("confirm with nothing matching: %v", err)
	}
}

func TestOpenRebuildsFromPersistence(t *testing.T) {
	mem := NewMemory(10)
	d := openTest(t, mem)
	setHost(t, d, "op", "one")
	if _, err := d.Commit(CommitRequest{Principal: "op", Message: "first"}); err != nil {
		t.Fatal(err)
	}
	setHost(t, d, "op", "two")
	if _, err := d.Commit(CommitRequest{Principal: "op"}); err != nil {
		t.Fatal(err)
	}
	d2 := openTest(t, mem)
	tree, gen := d2.Running()
	if n, _ := tree.Get(mustPath(t, "/system/hostname")); gen != 2 || n.Lexical() != "two" {
		t.Fatalf("rebuilt gen %d host %v", gen, n)
	}
	h := d2.History()
	if len(h) != 2 || h[0].Message != "first" || len(h[1].Changes) != 1 {
		t.Fatalf("history %+v", h)
	}
	// Retention bounds the memory history; rollback to a retained
	// generation still works after a restart.
	if _, err := d2.Rollback(1, CommitRequest{Principal: "op"}); err != nil {
		t.Fatal(err)
	}
}

func TestOnCommitFires(t *testing.T) {
	var got []uint64
	d := openTest(t, NewMemory(10), func(o *DatastoreOptions) {
		o.OnCommit = func(g *Generation) { got = append(got, g.Number) }
	})
	setHost(t, d, "op", "h")
	if _, err := d.Commit(CommitRequest{Principal: "op"}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != 1 {
		t.Fatalf("onCommit %v", got)
	}
}
