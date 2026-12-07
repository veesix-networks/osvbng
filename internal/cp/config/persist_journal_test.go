// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"bytes"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/journal"
)

// CPP-10: the journal store keeps the newest retain generations in
// order, a confirmation rewrites one in place, and a reopened journal
// (a restart, or the follower that takes over) loads the same.
func TestJournalStoreKeepsTheRetention(t *testing.T) {
	dir := t.TempDir()
	j, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s := NewJournal(slog.Default(), j, 3)
	at := time.Unix(1700000000, 0).UTC()
	for n := uint64(1); n <= 5; n++ {
		if err := s.Save(Record{Number: n, Principal: "admin", At: at, Tree: []byte(`{"n":1}`), Unconfirmed: n == 5, RevertTo: 4}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Confirm(5); err != nil {
		t.Fatal(err)
	}
	if err := s.Confirm(1); err != nil {
		t.Fatal("a generation no longer retained:", err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	j, err = journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	got, err := NewJournal(slog.Default(), j, 3).Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Number != 3 || got[2].Number != 5 || got[2].Unconfirmed || got[2].Principal != "admin" || !got[2].At.Equal(at) {
		t.Fatalf("generations %+v", got)
	}
	if s := NewJournal(slog.Default(), j, 0); s.retain != 1 {
		t.Fatalf("retain %d", s.retain)
	}
}

type failingLog struct {
	JournalLog
	append, replay error
}

func (f failingLog) Append(*journalv1.Record) (uint64, error) { return 0, f.append }

func (f failingLog) Replay(journalv1.Kind, func(*journalv1.Record) error) error { return f.replay }

// A journal that refuses the write of a generation, or the read of
// them, is the store's error, never a generation half kept.
func TestJournalStoreReturnsTheJournalsErrors(t *testing.T) {
	boom := errors.New("boom")
	if err := NewJournal(slog.Default(), failingLog{append: boom}, 3).Save(Record{Number: 1}); !errors.Is(err, boom) {
		t.Fatalf("save %v", err)
	}
	if err := NewJournal(slog.Default(), failingLog{replay: boom}, 3).Confirm(1); !errors.Is(err, boom) {
		t.Fatalf("confirm %v", err)
	}
	if _, err := NewJournal(slog.Default(), failingLog{replay: boom}, 3).Load(); !errors.Is(err, boom) {
		t.Fatalf("load %v", err)
	}
}

// refusingLog is a working journal whose appends, deletions or replays
// are refused while their error is set: the step that fails after the
// one before it succeeded.
type refusingLog struct {
	*journal.Journal
	append, delete, replay error
}

func (r *refusingLog) Append(rec *journalv1.Record) (uint64, error) {
	if r.append != nil {
		return 0, r.append
	}
	return r.Journal.Append(rec)
}

func (r *refusingLog) Delete(kind journalv1.Kind, key string) (uint64, error) {
	if r.delete != nil {
		return 0, r.delete
	}
	return r.Journal.Delete(kind, key)
}

func (r *refusingLog) Replay(kind journalv1.Kind, fn func(*journalv1.Record) error) error {
	if r.replay != nil {
		return r.replay
	}
	return r.Journal.Replay(kind, fn)
}

// refusingStore is the journal store over a refusingLog, with its log
// lines in a buffer and a Load that fails the test on an error.
func refusingStore(t *testing.T, retain int) (*Journal, *refusingLog, *bytes.Buffer, func() []Record) {
	t.Helper()
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	refusing := &refusingLog{Journal: j}
	var out bytes.Buffer
	s := NewJournal(slog.New(slog.NewTextHandler(&out, nil)), refusing, retain)
	loaded := func() []Record {
		t.Helper()
		got, err := s.Load()
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	return s, refusing, &out, loaded
}

func numbers(records []Record) []uint64 {
	var out []uint64
	for _, r := range records {
		out = append(out, r.Number)
	}
	return out
}

// The generation written is the commit; trimming the ones past the
// retention is housekeeping, as the Kubernetes store's prune is. A
// deletion or a read the journal refuses there is logged and never the
// save's error, since the generation is in the journal and a restart
// runs it; the next save trims back to the retention.
func TestJournalStoreRetriesARefusedTrimAtTheNextSave(t *testing.T) {
	s, refusing, out, loaded := refusingStore(t, 2)
	boom := errors.New("boom")
	for n := uint64(1); n <= 2; n++ {
		if err := s.Save(Record{Number: n}); err != nil {
			t.Fatal(err)
		}
	}
	refusing.delete = boom
	if err := s.Save(Record{Number: 3}); err != nil {
		t.Fatalf("a refused deletion failed the save: %v", err)
	}
	if got := numbers(loaded()); !slices.Equal(got, []uint64{1, 2, 3}) {
		t.Fatalf("after the refused deletion %v", got)
	}
	if !strings.Contains(out.String(), "config generation not pruned") || !strings.Contains(out.String(), "generation=00000000000000000001 err=boom") {
		t.Fatalf("log:\n%s", out)
	}
	refusing.delete, refusing.replay = nil, boom
	if err := s.Save(Record{Number: 4}); err != nil {
		t.Fatalf("a refused read failed the save: %v", err)
	}
	refusing.replay = nil
	if got := numbers(loaded()); !slices.Equal(got, []uint64{1, 2, 3, 4}) {
		t.Fatalf("after the refused read %v", got)
	}
	if !strings.Contains(out.String(), "saved=4 err=boom") {
		t.Fatalf("log:\n%s", out)
	}
	if err := s.Save(Record{Number: 5}); err != nil {
		t.Fatal(err)
	}
	if got := numbers(loaded()); !slices.Equal(got, []uint64{4, 5}) {
		t.Fatalf("after the next save %v", got)
	}
}

// A confirmation whose rewrite is refused is the error with the
// generation still unconfirmed, so the retry confirms it.
func TestJournalStoreConfirmRefusedStaysUnconfirmed(t *testing.T) {
	s, refusing, _, loaded := refusingStore(t, 2)
	boom := errors.New("boom")
	if err := s.Save(Record{Number: 4, Unconfirmed: true}); err != nil {
		t.Fatal(err)
	}
	refusing.append = boom
	if err := s.Confirm(4); !errors.Is(err, boom) {
		t.Fatalf("confirm with the rewrite refused %v", err)
	}
	if got := loaded(); len(got) != 1 || !got[0].Unconfirmed {
		t.Fatalf("after the refused confirm %+v", got)
	}
	refusing.append = nil
	if err := s.Confirm(4); err != nil {
		t.Fatal(err)
	}
	if got := loaded(); len(got) != 1 || got[0].Unconfirmed {
		t.Fatalf("after the retried confirm %+v", got)
	}
}

// A record that is not a generation's JSON names its key.
func TestJournalStoreRefusesACorruptGeneration(t *testing.T) {
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if _, err := j.Append(&journalv1.Record{Kind: journalv1.Kind_KIND_CONFIG_GENERATION, Key: genKey(7),
		Body: &journalv1.Record_ConfigGeneration{ConfigGeneration: &journalv1.ConfigGeneration{Record: []byte("{")}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := NewJournal(slog.Default(), j, 3).Load(); err == nil {
		t.Fatal("a corrupt generation loaded")
	}
}
