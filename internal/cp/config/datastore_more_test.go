// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestOpenDefaultsAndRecoveryRefusals(t *testing.T) {
	s := loadTest(t)
	d, err := Open(slog.Default(), s, DatastoreOptions{})
	if err != nil || d.persist == nil {
		t.Fatalf("open with defaults: %v", err)
	}
	cases := []struct {
		name string
		recs []Record
		want string
	}{
		{"corrupt tree", []Record{{Number: 1, Tree: []byte("{bad")}}, "generation 1: json"},
		{"tree off the schema", []Record{{Number: 1, Tree: []byte(`{"system":{"nope":1}}`)}}, "generation 1:"},
		{"revert target gone", []Record{{Number: 2, Tree: []byte(`{"system":{"hostname":"h"}}`), Unconfirmed: true, RevertTo: 1}}, "revert target is gone"},
	}
	for _, c := range cases {
		m := NewMemory(10)
		for _, r := range c.recs {
			m.Save(r)
		}
		_, err := Open(slog.Default(), s, DatastoreOptions{Persistence: m})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	// A restart with an unconfirmed commit reverts; a verifier that
	// now refuses the revert target fails the open.
	m := NewMemory(10)
	m.Save(Record{Number: 1, Tree: []byte(`{"system":{"hostname":"h1"}}`)})
	m.Save(Record{Number: 2, Tree: []byte(`{"system":{"hostname":"h2"}}`), Unconfirmed: true, RevertTo: 1})
	refuse := map[string]Verifier{"hostname": func(*Tree) error { return errors.New("not today") }}
	if _, err := Open(slog.Default(), s, DatastoreOptions{Persistence: m, Verifiers: refuse}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("revert refused by a verifier: %v", err)
	}
}

// The open path (vbng #513): a stored generation that does not pass
// today's validation is started on as stored, said in the log at error
// level, and held against the next commit, which is refused until the
// tree validates again. One that passes says nothing.
func TestOpenSaysWhenTheStoredRunningTreeDoesNotValidate(t *testing.T) {
	s := loadTest(t)
	m := NewMemory(10)
	m.Save(Record{Number: 1, Tree: []byte(`{"system":{"hostname":"h1"}}`)})
	var out bytes.Buffer
	log := slog.New(slog.NewTextHandler(&out, nil))
	refusing := true
	verifiers := map[string]Verifier{"hostname": func(*Tree) error {
		if refusing {
			return errors.New("not today")
		}
		return nil
	}}
	d, err := Open(log, s, DatastoreOptions{Persistence: m, Verifiers: verifiers})
	if err != nil {
		t.Fatalf("open on a stored tree that does not validate: %v", err)
	}
	if d.RunningGeneration() != 1 {
		t.Fatalf("running generation %d", d.RunningGeneration())
	}
	if got := out.String(); !strings.Contains(got, "level=ERROR") || !strings.Contains(got, "generation=1") || !strings.Contains(got, "not today") {
		t.Fatalf("log %q", got)
	}
	setHost(t, d, "op", "h2")
	if _, err := d.Commit(CommitRequest{Principal: "op"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a commit over the fault: %v", err)
	}

	out.Reset()
	refusing = false
	if _, err := Open(log, s, DatastoreOptions{Persistence: m, Verifiers: verifiers}); err != nil || out.Len() != 0 {
		t.Fatalf("open on a valid stored tree: %v, log %q", err, out.String())
	}
}

func TestHistoryTrimsAndGenerationLookup(t *testing.T) {
	d := openTest(t, NewMemory(10), func(o *DatastoreOptions) { o.Retain = 2 })
	for i, h := range []string{"a", "b", "c"} {
		setHost(t, d, "op", h)
		if _, err := d.Commit(CommitRequest{Principal: "op"}); err != nil {
			t.Fatalf("commit %d: %v", i, err)
		}
	}
	if len(d.history) != 2 {
		t.Fatalf("history %d, want 2", len(d.history))
	}
	if _, err := d.Generation(1); !errors.Is(err, ErrNoSuchGen) {
		t.Fatalf("trimmed generation: %v", err)
	}
	if g, err := d.Generation(3); err != nil || g.Number != 3 {
		t.Fatalf("generation 3: %v %v", g, err)
	}
}

func TestCandidateRefusalsAndDiffBases(t *testing.T) {
	d := openTest(t, NewMemory(10), func(o *DatastoreOptions) { o.Retain = 1 })
	for _, f := range []func() error{
		func() error { _, err := d.Diff("nobody"); return err },
		func() error { return d.Validate("nobody") },
		func() error { _, err := d.Commit(CommitRequest{Principal: "nobody"}); return err },
	} {
		if err := f(); !errors.Is(err, ErrNoCandidate) {
			t.Fatalf("without a candidate: %v", err)
		}
	}
	// Generation 0 is running itself, never in the history.
	c := setHost(t, d, "op", "h")
	if as, err := d.Diff("op"); err != nil || len(as) != 1 {
		t.Fatalf("diff at generation 0: %v %v", as, err)
	}
	if err := d.Validate("op"); err != nil {
		t.Fatal(err)
	}
	_ = c
	// Two commits by another principal with retain 1 leave the
	// candidate's base gone from the history.
	for _, h := range []string{"x", "y"} {
		setHost(t, d, "other", h)
		if _, err := d.Commit(CommitRequest{Principal: "other"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.Diff("op"); !errors.Is(err, ErrConflict) {
		t.Fatalf("base gone: %v", err)
	}
}

func TestTransactionConflictAndPersistFailure(t *testing.T) {
	d := openTest(t, NewMemory(10))
	// A commit that lands while the edit runs makes the transaction's
	// base stale.
	_, err := d.Transaction(CommitRequest{Principal: "op"}, func(tree *Tree) error {
		if _, err := d.Transaction(CommitRequest{Principal: "racer"}, func(inner *Tree) error {
			return inner.SetLexical(mustPath(t, "/system/hostname"), "racer")
		}); err != nil {
			return err
		}
		return tree.SetLexical(mustPath(t, "/system/hostname"), "op")
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("stale base: %v", err)
	}
	p := &failingPersistence{saveErr: errors.New("disk full")}
	d = openTest(t, p)
	setHost(t, d, "op", "h")
	if _, err := d.Commit(CommitRequest{Principal: "op"}); err == nil || !strings.Contains(err.Error(), "persist generation") {
		t.Fatalf("persistence failing: %v", err)
	}
}

func TestConfirmedCommitTokenRules(t *testing.T) {
	d := openTest(t, NewMemory(10))
	setHost(t, d, "op", "h1")
	if _, err := d.Commit(CommitRequest{Principal: "op", Token: "x"}); !errors.Is(err, ErrNoPending) {
		t.Fatalf("token without a pending commit: %v", err)
	}
	if err := d.SetTimeout("x", 0); err == nil {
		t.Fatal("zero timeout accepted")
	}
	if err := d.SetTimeout("x", time.Minute); !errors.Is(err, ErrNoPending) {
		t.Fatalf("set timeout without a pending commit: %v", err)
	}
	if _, err := d.CancelCommit("x"); !errors.Is(err, ErrNoPending) {
		t.Fatalf("cancel without a pending commit: %v", err)
	}
	g, err := d.Commit(CommitRequest{Principal: "op", Confirmed: true, Timeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	tok, _, _ := d.Pending()
	setHost(t, d, "op", "h2")
	if _, err := d.Commit(CommitRequest{Principal: "op", Token: "wrong"}); !errors.Is(err, ErrBadToken) {
		t.Fatalf("wrong token: %v", err)
	}
	if err := d.SetTimeout("wrong", time.Minute); !errors.Is(err, ErrBadToken) {
		t.Fatalf("set timeout with the wrong token: %v", err)
	}
	if _, err := d.CancelCommit("wrong"); !errors.Is(err, ErrBadToken) {
		t.Fatalf("cancel with the wrong token: %v", err)
	}
	if err := d.SetTimeout(tok, time.Minute); err != nil {
		t.Fatal(err)
	}
	// A confirming commit that also carries a change makes the
	// pending generation permanent and lands the change.
	if _, err := d.Commit(CommitRequest{Principal: "op", Token: tok}); err != nil {
		t.Fatalf("confirming commit: %v", err)
	}
	if _, _, pending := d.Pending(); pending {
		t.Fatal("still pending after the confirming commit")
	}
	if pg, _ := d.Generation(g.Number); pg.Unconfirmed {
		t.Fatal("confirmed generation still marked unconfirmed")
	}
	// A stale timer whose pending commit is already gone does nothing.
	d.expire(&pendingConfirm{})
}

// A confirmed commit whose revert target has been trimmed from the
// history cannot be cancelled or expired back; both report it.
func TestRevertTargetGone(t *testing.T) {
	d := openTest(t, NewMemory(10), func(o *DatastoreOptions) { o.Retain = 1 })
	setHost(t, d, "op", "h1")
	if _, err := d.Commit(CommitRequest{Principal: "op"}); err != nil {
		t.Fatal(err)
	}
	setHost(t, d, "op", "h2")
	if _, err := d.Commit(CommitRequest{Principal: "op", Confirmed: true, Timeout: time.Hour}); err != nil {
		t.Fatal(err)
	}
	tok, _, _ := d.Pending()
	if _, err := d.CancelCommit(tok); !errors.Is(err, ErrNoSuchGen) {
		t.Fatalf("cancel with the target gone: %v", err)
	}
	setHost(t, d, "op", "h3")
	if _, err := d.Commit(CommitRequest{Principal: "op", Confirmed: true, Timeout: time.Hour}); err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	p := d.pending
	d.mu.Unlock()
	d.expire(p) // logs the failed revert, nothing else to do
	if _, _, pending := d.Pending(); pending {
		t.Fatal("expired commit still pending")
	}
}
