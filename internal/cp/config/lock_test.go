// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"errors"
	"testing"
	"time"
)

// ADR 0061 point 2: a candidate's key comes apart from the principal a
// commit records; two keys of one principal never collide, the
// principal's own candidate is the empty key's default.
func TestCandidateKeyAndPrincipal(t *testing.T) {
	d := openTest(t, NewMemory(10))
	c1, err := d.Enter("netconf/1")
	if err != nil {
		t.Fatal(err)
	}
	c2, err := d.Enter("netconf/2")
	if err != nil {
		t.Fatal(err)
	}
	if c1.Key != "netconf/1" || c2.Key != "netconf/2" {
		t.Fatalf("keys %q %q", c1.Key, c2.Key)
	}
	if err := c1.Tree().SetLexical(mustPath(t, "/system/hostname"), "one"); err != nil {
		t.Fatal(err)
	}
	g, err := d.Commit(CommitRequest{Principal: "ems", Frontend: "netconf", Candidate: "netconf/1"})
	if err != nil {
		t.Fatal(err)
	}
	if g.Principal != "ems" || g.Frontend != "netconf" {
		t.Fatalf("generation records %q %q", g.Principal, g.Frontend)
	}
	if _, err := d.Candidate("netconf/1"); !errors.Is(err, ErrNoCandidate) {
		t.Fatal("committed candidate kept")
	}
	if _, err := d.Candidate("netconf/2"); err != nil {
		t.Fatal("the other session's candidate went with it")
	}
	// The second session's candidate is stale now and kept on refusal.
	if _, err := d.Commit(CommitRequest{Principal: "ems", Candidate: "netconf/2"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale candidate: %v", err)
	}
	if _, err := d.Candidate("netconf/2"); err != nil {
		t.Fatal("stale candidate discarded")
	}
	d.Discard("netconf/2")
	// The empty key is the principal's own, the CLI's shape.
	setHost(t, d, "op", "two")
	if _, err := d.Commit(CommitRequest{Principal: "op"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Commit(CommitRequest{Principal: "op", Candidate: "netconf/9"}); !errors.Is(err, ErrNoCandidate) {
		t.Fatalf("unknown key: %v", err)
	}
}

// RFC 6241 7.5 and 8.3.4.1 (NC-20, NC-21): a lock held by one owner
// refuses a Transaction, a Commit and a Rollback by another and from a
// frontend with no owner, lets the holder's through, refuses a second
// lock and an unlock by anyone else, and is released by its holder.
func TestLockBlocksEveryCommit(t *testing.T) {
	d := openTest(t, NewMemory(10))
	setHost(t, d, "op", "base")
	if _, err := d.Commit(CommitRequest{Principal: "op"}); err != nil {
		t.Fatal(err)
	}
	if owner, _ := d.LockHolder(); owner != "" {
		t.Fatal("lock held before anyone took it")
	}
	if err := d.Lock("netconf/1"); err != nil {
		t.Fatal(err)
	}
	if owner, since := d.LockHolder(); owner != "netconf/1" || since.IsZero() {
		t.Fatalf("holder %q since %v", owner, since)
	}
	var locked *ErrLocked
	if err := d.Lock("netconf/2"); !errors.As(err, &locked) || locked.Holder != "netconf/1" {
		t.Fatalf("second lock: %v", err)
	}
	set := func(tree *Tree) error { return tree.SetLexical(mustPath(t, "/system/hostname"), "x") }
	if _, err := d.Transaction(CommitRequest{Principal: "gnmi-user"}, set); !errors.As(err, &locked) {
		t.Fatalf("gNMI transaction under the lock: %v", err)
	}
	setHost(t, d, "op", "cli")
	if _, err := d.Commit(CommitRequest{Principal: "op"}); !errors.As(err, &locked) {
		t.Fatalf("mi commit under the lock: %v", err)
	}
	if _, err := d.Rollback(1, CommitRequest{Principal: "op"}); !errors.As(err, &locked) {
		t.Fatalf("rollback under the lock: %v", err)
	}
	if _, err := d.Transaction(CommitRequest{Principal: "ems", LockOwner: "netconf/2"}, set); !errors.As(err, &locked) {
		t.Fatalf("another session under the lock: %v", err)
	}
	if _, err := d.Transaction(CommitRequest{Principal: "ems", LockOwner: "netconf/1"}, set); err != nil {
		t.Fatalf("the holder's transaction: %v", err)
	}
	if err := d.Unlock("netconf/2"); !errors.As(err, &locked) {
		t.Fatalf("unlock by another: %v", err)
	}
	if err := d.Unlock("netconf/1"); err != nil {
		t.Fatal(err)
	}
	if err := d.Unlock("netconf/1"); err == nil {
		t.Fatal("unlock of a free lock accepted")
	}
	// The CLI's candidate was opened before the holder's commit and is
	// stale; a fresh one commits once the lock is gone.
	d.Discard("op")
	setHost(t, d, "op", "cli")
	if _, err := d.Commit(CommitRequest{Principal: "op"}); err != nil {
		t.Fatalf("mi commit after unlock: %v", err)
	}
	if locked.Error() == "" {
		t.Fatal("empty message")
	}
}

// RFC 6241 7.5's third condition (NC-20): a lock is refused while a
// confirmed commit another owner issued is pending, granted to the
// issuing owner, and a system revert under a lock goes through.
func TestLockRefusedWhilePending(t *testing.T) {
	d := openTest(t, NewMemory(10))
	var fired []func()
	d.after = func(_ time.Duration, f func()) *time.Timer {
		fired = append(fired, f)
		return time.NewTimer(time.Hour)
	}
	setHost(t, d, "op", "base")
	if _, err := d.Commit(CommitRequest{Principal: "op"}); err != nil {
		t.Fatal(err)
	}
	// A gNMI confirmed commit (no owner) blocks every NETCONF lock.
	setHost(t, d, "op", "risky")
	if _, err := d.Commit(CommitRequest{Principal: "op", Confirmed: true}); err != nil {
		t.Fatal(err)
	}
	if err := d.Lock("netconf/1"); !errors.Is(err, ErrPendingConfirm) {
		t.Fatalf("lock under a pending commit: %v", err)
	}
	token, _, _ := d.Pending()
	if err := d.Confirm(token); err != nil {
		t.Fatal(err)
	}
	// A NETCONF session's own confirmed commit does not block its lock,
	// and blocks another session's.
	c, _ := d.Enter("netconf/1")
	c.Tree().SetLexical(mustPath(t, "/system/hostname"), "nc") //nolint:errcheck // the path is the test's
	if _, err := d.Commit(CommitRequest{Principal: "ems", Candidate: "netconf/1", LockOwner: "netconf/1", Confirmed: true}); err != nil {
		t.Fatal(err)
	}
	if err := d.Lock("netconf/2"); !errors.Is(err, ErrPendingConfirm) {
		t.Fatalf("another session's lock: %v", err)
	}
	if err := d.Lock("netconf/1"); err != nil {
		t.Fatalf("the issuing session's lock: %v", err)
	}
	// The timeout's revert is no session's change: it passes the lock.
	fired[len(fired)-1]()
	tree, _ := d.Running()
	if n, _ := tree.Get(mustPath(t, "/system/hostname")); n.Lexical() != "risky" {
		t.Fatalf("revert under the lock: %q", n.Lexical())
	}
	if err := d.Unlock("netconf/1"); err != nil {
		t.Fatal(err)
	}
}

// The exported validation (ADR 0061 point 7): the schema rules and the
// verifiers over any tree, joined under ErrInvalid.
func TestValidateTree(t *testing.T) {
	calls := 0
	d := openTest(t, NewMemory(10), func(o *DatastoreOptions) {
		o.Verifiers = map[string]Verifier{"hostname": func(tr *Tree) error {
			calls++
			if n, err := tr.Get(mustPath(t, "/system/hostname")); err == nil && n.Lexical() == "bad" {
				return errors.New("hostname bad is refused")
			}
			return nil
		}}
	})
	tr := NewTree(d.Schema())
	if err := d.ValidateTree(tr); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty tree with a mandatory leaf: %v", err)
	}
	if err := tr.SetLexical(mustPath(t, "/system/hostname"), "bad"); err != nil {
		t.Fatal(err)
	}
	if err := d.ValidateTree(tr); !errors.Is(err, ErrInvalid) || err.Error() == "" {
		t.Fatalf("verifier refusal: %v", err)
	}
	if err := tr.SetLexical(mustPath(t, "/system/hostname"), "good"); err != nil {
		t.Fatal(err)
	}
	if err := d.ValidateTree(tr); err != nil {
		t.Fatal(err)
	}
	if calls != 3 {
		t.Fatalf("verifier called %d times", calls)
	}
}
