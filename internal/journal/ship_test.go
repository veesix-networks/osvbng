// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package journal

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"google.golang.org/protobuf/proto"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// The shipping entry points of ADR 0055 point 3 (design/cp-takeover.md
// "The pieces"): the committed log read in generation order across
// kinds, a record written at the leader's generation, metadata writes
// watched with their position, the snapshot and its restore, and the
// follower's compaction on instruction.

func records(t *testing.T, j *Journal, after uint64, limit int) []*journalv1.Record {
	t.Helper()
	recs, err := j.Records(after, limit)
	if err != nil {
		t.Fatal(err)
	}
	return recs
}

func gens(recs []*journalv1.Record) []uint64 {
	var out []uint64
	for _, r := range recs {
		out = append(out, r.GetGeneration())
	}
	return out
}

func equalGens(a []uint64, b ...uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// CPT-7: Records merges the kinds' logs on the generation, returns
// nothing above the committed point, stops at the limit and the byte
// bound, and says ErrBelowFloor once the record asked for is folded.
func TestRecordsReadsTheCommittedLogInGenerationOrder(t *testing.T) {
	j := openT(t, t.TempDir())
	if recs := records(t, j, 0, 10); len(recs) != 0 {
		t.Fatalf("an empty log returned %v", recs)
	}
	for _, rec := range []*journalv1.Record{
		apply("", []*upv1.Entity{vrf("v1")}), lease("10.0.0.2", "10.0.0.2"), sessionContext("s1", "ac-1"),
		admission("ac-1/aa", journalv1.AdmissionStage_ADMISSION_STAGE_IDENTIFIED), lease("10.0.0.3", "10.0.0.3"), apply("", []*upv1.Entity{vrf("v2")}),
	} {
		mustAppend(t, j, rec)
	}
	j.caughtUp()
	if got := gens(records(t, j, 0, 10)); !equalGens(got, 1, 2, 3, 4, 5, 6) {
		t.Fatalf("all: %v", got)
	}
	if got := gens(records(t, j, 2, 2)); !equalGens(got, 3, 4) {
		t.Fatalf("limited: %v", got)
	}
	if got := records(t, j, 6, 10); len(got) != 0 {
		t.Fatalf("beyond the log: %v", gens(got))
	}
	if got := records(t, j, 2, 0); len(got) != 0 {
		t.Fatalf("limit zero: %v", gens(got))
	}
	// A record at the byte bound ends the batch after itself.
	big := apply("", []*upv1.Entity{{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: strings.Repeat("x", ShipBatchBytes)}}}})
	mustAppend(t, j, big)
	mustAppend(t, j, lease("10.0.0.4", "10.0.0.4"))
	j.caughtUp()
	if got := gens(records(t, j, 6, 10)); !equalGens(got, 7) {
		t.Fatalf("byte bound: %v", got)
	}
	if got := gens(records(t, j, 7, 10)); !equalGens(got, 8) {
		t.Fatalf("after the byte bound: %v", got)
	}
	if err := j.Compact(); err != nil {
		t.Fatal(err)
	}
	if _, err := j.Records(3, 10); !errors.Is(err, ErrBelowFloor) {
		t.Fatalf("below the floor: %v", err)
	}
	if got := records(t, j, 8, 10); len(got) != 0 {
		t.Fatalf("at the floor: %v", gens(got))
	}
	mustAppend(t, j, lease("10.0.0.5", "10.0.0.5"))
	j.caughtUp()
	if got := gens(records(t, j, 8, 10)); !equalGens(got, 9) {
		t.Fatalf("above the floor: %v", got)
	}
}

// Committed wakes once per commit, so a reader that found nothing
// waits on it rather than polling.
func TestCommittedWakesAReader(t *testing.T) {
	j := openT(t, t.TempDir())
	j.caughtUp()
	wake := j.Committed()
	select {
	case <-wake:
		t.Fatal("woke with nothing committed")
	case <-time.After(20 * time.Millisecond):
	}
	mustAppend(t, j, lease("10.0.0.2", "10.0.0.2"))
	select {
	case <-wake:
	case <-time.After(time.Second):
		t.Fatal("no wake for the commit")
	}
	if j.Last() != 1 {
		t.Fatalf("last %d", j.Last())
	}
}

// CPT-7: WriteAt keeps the follower's log the leader's: a record lands
// at its own generation, a hole or a repeat is refused, and the log
// replays as the leader's does; the shipped generation then continues
// the follower's own allocation.
func TestWriteAtKeepsTheLogContiguous(t *testing.T) {
	leader := openT(t, t.TempDir())
	follower, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range []*journalv1.Record{lease("10.0.0.2", "10.0.0.2"), apply("up1", []*upv1.Entity{vrf("v1")}), sessionContext("s1", "ac-1")} {
		mustAppend(t, leader, rec)
	}
	leader.caughtUp()
	recs := records(t, leader, 0, 10)
	if err := follower.WriteAt(recs[1]); err == nil || !strings.Contains(err.Error(), "leaves a hole") {
		t.Fatalf("a hole: %v", err)
	}
	for _, rec := range recs {
		if err := follower.WriteAt(rec); err != nil {
			t.Fatal(err)
		}
	}
	if err := follower.WriteAt(recs[2]); err == nil || !strings.Contains(err.Error(), "leaves a hole") {
		t.Fatalf("a repeat: %v", err)
	}
	if err := follower.WriteAt(&journalv1.Record{Generation: 4}); err == nil || !strings.Contains(err.Error(), "no kind") {
		t.Fatalf("validation: %v", err)
	}
	if err := follower.Sync(); err != nil {
		t.Fatal(err)
	}
	if follower.Last() != 3 {
		t.Fatalf("follower last %d", follower.Last())
	}
	for _, kind := range kinds {
		a, b := replay(t, leader, kind), replay(t, follower, kind)
		if len(a) != len(b) {
			t.Fatalf("%s: %d records on the leader, %d on the follower", kind, len(a), len(b))
		}
		for i := range a {
			if !proto.Equal(a[i], b[i]) {
				t.Fatalf("%s record %d differs: %v %v", kind, i, a[i], b[i])
			}
		}
	}
	if gen := mustAppend(t, follower, lease("10.0.0.9", "10.0.0.9")); gen != 4 {
		t.Fatalf("the follower's own append took generation %d", gen)
	}
	follower.Close()
	if err := follower.WriteAt(recs[0]); !errors.Is(err, ErrClosed) {
		t.Fatalf("after close: %v", err)
	}
}

// CPT-7: a metadata write reaches a watcher with the position it
// followed, the last generation allocated before it; a compaction's
// floor arrives as the compacted_through write at the generation it
// folded through; a watcher that falls behind is closed, never waited
// for (CPT-9), and a stopped watcher receives nothing.
func TestWatchMetaCarriesThePosition(t *testing.T) {
	j := openT(t, t.TempDir())
	ch, stop := j.WatchMeta(2)
	mustAppend(t, j, lease("10.0.0.2", "10.0.0.2"))
	mustAppend(t, j, lease("10.0.0.3", "10.0.0.3"))
	if err := j.SetMeta("association_epoch", []byte{7}); err != nil {
		t.Fatal(err)
	}
	mw := <-ch
	if mw.Gen != 2 || mw.Name != "association_epoch" || !bytes.Equal(mw.Val, []byte{7}) {
		t.Fatalf("write %+v", mw)
	}
	j.caughtUp()
	if err := j.Compact(); err != nil {
		t.Fatal(err)
	}
	mw = <-ch
	if mw.Gen != 2 || mw.Name != CompactedMetaKey || len(mw.Val) != 8 {
		t.Fatalf("compaction %+v", mw)
	}
	for i := 0; i < 3; i++ {
		if err := j.SetMeta("k", []byte{byte(i)}); err != nil {
			t.Fatal(err)
		}
	}
	got := 0
	for range ch {
		got++
	}
	if got != 2 {
		t.Fatalf("a full watcher received %d then closed", got)
	}
	ch, stop = j.WatchMeta(1)
	stop()
	if err := j.SetMeta("k", []byte{9}); err != nil {
		t.Fatal(err)
	}
	select {
	case mw := <-ch:
		t.Fatalf("a stopped watcher received %+v", mw)
	default:
	}
	metas, err := j.Metas()
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(metas))
	for _, m := range metas {
		names = append(names, m.Name)
	}
	if strings.Join(names, ",") != "association_epoch,compacted_through,k" {
		t.Fatalf("metas %v", names)
	}
}

// CPT-10: a snapshot carries every live entry and metadata key at one
// instant with the floor; restored into another journal it replays to
// the same state and continues from the floor; a restore the stream
// ended first leaves an empty journal; a journal that crashed with the
// mark set opens empty.
func TestSnapshotRestoresToTheSameState(t *testing.T) {
	leader := openT(t, t.TempDir())
	for i := 0; i < 5; i++ {
		mustAppend(t, leader, lease(string(rune('a'+i)), "10.0.0.2"))
	}
	mustAppend(t, leader, apply("up1", []*upv1.Entity{vrf("v1"), session("s1", "ac-1")}))
	if _, err := leader.Delete(journalv1.Kind_KIND_LEASE, "b"); err != nil {
		t.Fatal(err)
	}
	if err := leader.SetMeta("state_epoch", []byte{1, 2, 3}); err != nil {
		t.Fatal(err)
	}
	leader.caughtUp()
	if err := leader.Compact(); err != nil {
		t.Fatal(err)
	}
	mustAppend(t, leader, sessionContext("s1", "ac-1"))
	leader.caughtUp()
	var entries []Entry
	floor, err := leader.Snapshot(func(e Entry) error {
		entries = append(entries, e)
		return nil
	})
	if err != nil || floor != 7 {
		t.Fatalf("snapshot floor %d, %v", floor, err)
	}
	// Four leases, two placed entities, two metadata keys; in key
	// order, the snapshot entries before the metadata.
	if len(entries) != 8 || entries[0].Key[0] != snapshotPrefix || entries[7].Key[0] != metaPrefix {
		t.Fatalf("%d entries", len(entries))
	}

	dir := t.TempDir()
	follower, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	mustAppend(t, follower, lease("stale", "10.9.9.9"))
	if err := follower.SetMeta("state_epoch", []byte{9}); err != nil {
		t.Fatal(err)
	}
	if err := follower.BeginRestore(); err != nil {
		t.Fatal(err)
	}
	during := lease("x", "10.0.0.2")
	during.Generation = 1
	if err := follower.WriteAt(during); err == nil || !strings.Contains(err.Error(), "being applied") {
		t.Fatalf("a record during the restore: %v", err)
	}
	if err := follower.RestoreEntries(entries[:4]); err != nil {
		t.Fatal(err)
	}
	if err := follower.RestoreEntries(entries[4:]); err != nil {
		t.Fatal(err)
	}
	if err := follower.EndRestore(true); err != nil {
		t.Fatal(err)
	}
	if follower.Last() != 7 || follower.Compacted() != 7 {
		t.Fatalf("after the restore: last %d floor %d", follower.Last(), follower.Compacted())
	}
	if raw, ok, _ := follower.GetMeta("state_epoch"); !ok || !bytes.Equal(raw, []byte{1, 2, 3}) {
		t.Fatalf("state epoch %v %v", raw, ok)
	}
	if _, marked, _ := follower.GetMeta(restoringMetaKey); marked {
		t.Fatal("the mark outlived the restore")
	}
	for _, rec := range records(t, leader, 7, 10) {
		if err := follower.WriteAt(rec); err != nil {
			t.Fatal(err)
		}
	}
	for _, kind := range kinds {
		a, b := replay(t, leader, kind), replay(t, follower, kind)
		if len(a) != len(b) {
			t.Fatalf("%s: %d on the leader, %d on the follower", kind, len(a), len(b))
		}
		for i := range a {
			if !proto.Equal(a[i], b[i]) {
				t.Fatalf("%s record %d differs", kind, i)
			}
		}
	}
	if len(replay(t, follower, journalv1.Kind_KIND_LEASE)) != 4 {
		t.Fatal("the stale lease survived the restore")
	}

	// A restore cut short empties the store in memory and on disk.
	if err := follower.BeginRestore(); err != nil {
		t.Fatal(err)
	}
	if err := follower.RestoreEntries(entries[:2]); err != nil {
		t.Fatal(err)
	}
	if err := follower.EndRestore(false); err != nil {
		t.Fatal(err)
	}
	if follower.Last() != 0 || len(replay(t, follower, journalv1.Kind_KIND_LEASE)) != 0 {
		t.Fatalf("after the cut restore: last %d", follower.Last())
	}
	if _, ok, _ := follower.GetMeta("state_epoch"); ok {
		t.Fatal("metadata survived the cut restore")
	}
	if gen := mustAppend(t, follower, lease("new", "10.0.0.2")); gen != 1 {
		t.Fatalf("after the cut restore the allocation is at %d", gen)
	}

	// A crash between the mark and the end: the next open is empty.
	if err := follower.BeginRestore(); err != nil {
		t.Fatal(err)
	}
	if err := follower.RestoreEntries(entries); err != nil {
		t.Fatal(err)
	}
	follower.Close()
	reopened := openT(t, dir)
	if reopened.Last() != 0 || reopened.Compacted() != 0 {
		t.Fatalf("reopened with half a snapshot: last %d floor %d", reopened.Last(), reopened.Compacted())
	}
	if _, ok, _ := reopened.GetMeta("state_epoch"); ok {
		t.Fatal("metadata of half a snapshot survived the open")
	}
	if metas, _ := reopened.Metas(); len(metas) != 0 {
		t.Fatalf("metas after the empty open: %v", metas)
	}
}

// CPT-11: the follower compacts on the leader's instruction to the
// same fold: the same floor, the same snapshot entries, the same
// replay; an instruction at or below the floor is done; a threshold of
// zero never compacts on its own.
func TestCompactThroughFoldsTheSame(t *testing.T) {
	leader := openT(t, t.TempDir())
	follower := openT(t, t.TempDir())
	follower.CompactAfter = 0
	leader.CompactAfter = 0
	ch, stop := leader.WatchMeta(8)
	defer stop()
	for i := 0; i < 6; i++ {
		mustAppend(t, leader, lease(string(rune('a'+i)), "10.0.0.2"))
		mustAppend(t, leader, apply("up1", []*upv1.Entity{session(string(rune('a'+i)), "ac-1")}))
	}
	if _, err := leader.Delete(journalv1.Kind_KIND_LEASE, "c"); err != nil {
		t.Fatal(err)
	}
	leader.caughtUp()
	if leader.Compacted() != 0 {
		t.Fatal("a zero threshold compacted")
	}
	for _, rec := range records(t, leader, 0, 100) {
		if err := follower.WriteAt(rec); err != nil {
			t.Fatal(err)
		}
	}
	if err := leader.Compact(); err != nil {
		t.Fatal(err)
	}
	mw := <-ch
	if mw.Name != CompactedMetaKey || mw.Gen != 13 {
		t.Fatalf("instruction %+v", mw)
	}
	mustAppend(t, leader, lease("z", "10.0.0.9"))
	// The follower holds the records already queued; the instruction
	// waits for the writer and folds through the same generation.
	if err := follower.CompactThrough(mw.Gen); err != nil {
		t.Fatal(err)
	}
	if follower.Compacted() != 13 || follower.Last() != 13 {
		t.Fatalf("follower floor %d last %d", follower.Compacted(), follower.Last())
	}
	var a, b []Entry
	if _, err := leader.Snapshot(func(e Entry) error { a = append(a, e); return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := follower.Snapshot(func(e Entry) error { b = append(b, e); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(a) != len(b) {
		t.Fatalf("%d entries on the leader, %d on the follower", len(a), len(b))
	}
	for i := range a {
		if !bytes.Equal(a[i].Key, b[i].Key) || !bytes.Equal(a[i].Val, b[i].Val) {
			t.Fatalf("entry %d differs: %q %q", i, a[i].Key, b[i].Key)
		}
	}
	if err := follower.CompactThrough(5); err != nil {
		t.Fatal(err)
	}
	if follower.Compacted() != 13 {
		t.Fatal("an instruction below the floor moved it")
	}
}

// CPT-7: the log above the floor is contiguous, so a hole met mid-read
// is a compaction that ran beside the read, and Records says so.
func TestRecordsRefusesAHole(t *testing.T) {
	j := openT(t, t.TempDir())
	for i := 0; i < 5; i++ {
		mustAppend(t, j, lease(string(rune('a'+i)), "10.0.0.2"))
	}
	if err := j.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := j.db.Delete(logKey(journalv1.Kind_KIND_LEASE, 3), pebble.Sync); err != nil {
		t.Fatal(err)
	}
	if _, err := j.Records(2, 10); !errors.Is(err, ErrBelowFloor) {
		t.Fatalf("a hole read as %v", err)
	}
	if got := gens(records(t, j, 3, 10)); !equalGens(got, 4, 5) {
		t.Fatalf("above the hole: %v", got)
	}
}

// CPT-11: an instruction ahead of the writer waits for the records it
// names to commit, never folds without them.
func TestCompactThroughWaitsForTheRecords(t *testing.T) {
	leader := openT(t, t.TempDir())
	follower := openT(t, t.TempDir())
	for i := 0; i < 4; i++ {
		mustAppend(t, leader, lease(string(rune('a'+i)), "10.0.0.2"))
	}
	leader.caughtUp()
	recs := records(t, leader, 0, 10)
	done := make(chan error, 1)
	go func() { done <- follower.CompactThrough(4) }()
	select {
	case err := <-done:
		t.Fatalf("compacted before the records: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	for _, rec := range recs {
		if err := follower.WriteAt(rec); err != nil {
			t.Fatal(err)
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if follower.Compacted() != 4 || len(replay(t, follower, journalv1.Kind_KIND_LEASE)) != 4 {
		t.Fatalf("floor %d", follower.Compacted())
	}
}

// CPT-10: a snapshot stops at its visitor's error, on an entry and on
// a metadata key alike, and never carries the restore mark.
func TestSnapshotStopsAtTheVisitorsError(t *testing.T) {
	j := openT(t, t.TempDir())
	mustAppend(t, j, lease("a", "10.0.0.2"))
	j.caughtUp()
	if err := j.Compact(); err != nil {
		t.Fatal(err)
	}
	if err := j.SetMeta("k", []byte{1}); err != nil {
		t.Fatal(err)
	}
	stop := errors.New("stop")
	seen := 0
	if _, err := j.Snapshot(func(Entry) error { seen++; return stop }); !errors.Is(err, stop) || seen != 1 {
		t.Fatalf("on an entry: %v after %d", err, seen)
	}
	seen = 0
	if _, err := j.Snapshot(func(e Entry) error {
		seen++
		if e.Key[0] == metaPrefix {
			return stop
		}
		return nil
	}); !errors.Is(err, stop) || seen != 2 {
		t.Fatalf("on a metadata key: %v after %d", err, seen)
	}
	if err := j.BeginRestore(); err != nil {
		t.Fatal(err)
	}
	if _, err := j.Snapshot(func(e Entry) error {
		t.Fatalf("an entry during the restore: %q", e.Key)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := j.EndRestore(false); err != nil {
		t.Fatal(err)
	}
}
