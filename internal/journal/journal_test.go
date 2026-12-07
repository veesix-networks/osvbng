// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package journal

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
)

func openT(t *testing.T, dir string) *Journal {
	t.Helper()
	j, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	return j
}

func lease(key, address string) *journalv1.Record {
	return &journalv1.Record{Kind: journalv1.Kind_KIND_LEASE, Key: key,
		Body: &journalv1.Record_Lease{Lease: &journalv1.Lease{Address: address}}}
}

func sessionContext(key, circuit string) *journalv1.Record {
	return &journalv1.Record{Kind: journalv1.Kind_KIND_SESSION_CONTEXT, Key: key,
		Body: &journalv1.Record_SessionContext{SessionContext: &journalv1.SessionContext{Circuit: circuit}}}
}

func admission(key string, stage journalv1.AdmissionStage) *journalv1.Record {
	return &journalv1.Record{Kind: journalv1.Kind_KIND_ADMISSION, Key: key,
		Body: &journalv1.Record_Admission{Admission: &journalv1.Admission{Stage: stage}}}
}

func vrf(id string) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: id}}}
}

func session(id, ac string) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{Id: id, AcId: ac}}}
}

func apply(logicalUP string, upserts []*upv1.Entity, deletions ...*upv1.Deletion) *journalv1.Record {
	return &journalv1.Record{Kind: journalv1.Kind_KIND_APPLY,
		Body: &journalv1.Record_Apply{Apply: &upv1.Apply{LogicalUp: logicalUP, Upserts: upserts, Deletions: deletions}}}
}

func mustAppend(t *testing.T, j *Journal, rec *journalv1.Record) uint64 {
	t.Helper()
	gen, err := j.Append(rec)
	if err != nil {
		t.Fatal(err)
	}
	return gen
}

var kinds = []journalv1.Kind{journalv1.Kind_KIND_APPLY, journalv1.Kind_KIND_LEASE,
	journalv1.Kind_KIND_SESSION_CONTEXT, journalv1.Kind_KIND_ADMISSION,
	journalv1.Kind_KIND_NAT_POOL, journalv1.Kind_KIND_NAT_MAPPING, journalv1.Kind_KIND_NAT_EVENT}

func replay(t *testing.T, j *Journal, kind journalv1.Kind) []*journalv1.Record {
	t.Helper()
	var out []*journalv1.Record
	if err := j.Replay(kind, func(rec *journalv1.Record) error {
		out = append(out, rec)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// ADR 0031 point 1: one generation sequence across kinds, each kind
// replayed on its own in order, deletions as records.
func TestKindsShareOneSequenceAndReplayApart(t *testing.T) {
	j := openT(t, t.TempDir())
	recs := []*journalv1.Record{
		apply("", []*upv1.Entity{vrf("v1")}),
		lease("10.0.0.2", "10.0.0.2"),
		sessionContext("s1", "ac-1"),
		admission("ac-1/aa:bb", journalv1.AdmissionStage_ADMISSION_STAGE_IDENTIFIED),
		lease("10.0.0.3", "10.0.0.3"),
	}
	for i, rec := range recs {
		if gen := mustAppend(t, j, rec); gen != uint64(i+1) || rec.GetGeneration() != gen {
			t.Fatalf("record %d got generation %d, record says %d", i, gen, rec.GetGeneration())
		}
	}
	if gen, err := j.Delete(journalv1.Kind_KIND_LEASE, "10.0.0.2"); err != nil || gen != 6 {
		t.Fatalf("delete: %d %v", gen, err)
	}

	leases := replay(t, j, journalv1.Kind_KIND_LEASE)
	if len(leases) != 3 || leases[0].GetGeneration() != 2 || leases[1].GetGeneration() != 5 ||
		!leases[2].GetDeleted() || leases[2].GetKey() != "10.0.0.2" || leases[2].GetGeneration() != 6 {
		t.Fatalf("lease replay %v", leases)
	}
	if got := replay(t, j, journalv1.Kind_KIND_SESSION_CONTEXT); len(got) != 1 || got[0].GetSessionContext().GetCircuit() != "ac-1" {
		t.Fatalf("session-context replay %v", got)
	}
	if got := replay(t, j, journalv1.Kind_KIND_ADMISSION); len(got) != 1 || got[0].GetGeneration() != 4 {
		t.Fatalf("admission replay %v", got)
	}
	if got := replay(t, j, journalv1.Kind_KIND_APPLY); len(got) != 1 || got[0].GetApply().GetUpserts()[0].GetVrf().GetId() != "v1" {
		t.Fatalf("apply replay %v", got)
	}
}

func TestAppendRefusesAMalformedRecord(t *testing.T) {
	j := openT(t, t.TempDir())
	for _, c := range []struct {
		name string
		rec  *journalv1.Record
		want string
	}{
		{"no kind", &journalv1.Record{Key: "k"}, "no kind"},
		{"keyed apply", &journalv1.Record{Kind: journalv1.Kind_KIND_APPLY, Key: "k", Body: &journalv1.Record_Apply{Apply: &upv1.Apply{}}}, "never keyed"},
		{"deleted apply", &journalv1.Record{Kind: journalv1.Kind_KIND_APPLY, Deleted: true}, "never keyed or deleted"},
		{"no key", &journalv1.Record{Kind: journalv1.Kind_KIND_LEASE, Body: &journalv1.Record_Lease{Lease: &journalv1.Lease{}}}, "needs a key"},
		{"deletion with body", &journalv1.Record{Kind: journalv1.Kind_KIND_LEASE, Key: "k", Deleted: true, Body: &journalv1.Record_Lease{Lease: &journalv1.Lease{}}}, "carries no body"},
		{"wrong body", &journalv1.Record{Kind: journalv1.Kind_KIND_LEASE, Key: "k", Body: &journalv1.Record_Admission{Admission: &journalv1.Admission{}}}, "does not match"},
		{"no body", &journalv1.Record{Kind: journalv1.Kind_KIND_ADMISSION, Key: "k"}, "does not match"},
	} {
		if _, err := j.Append(c.rec); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	for _, kind := range kinds {
		if len(replay(t, j, kind)) != 0 {
			t.Fatalf("%s: a refused record was stored", kind)
		}
	}
}

func TestDurabilityAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	j, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 100; i++ {
		mustAppend(t, j, lease("k", "a"))
		mustAppend(t, j, apply("", nil))
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}

	j2 := openT(t, dir)
	if len(replay(t, j2, journalv1.Kind_KIND_LEASE)) != 100 || len(replay(t, j2, journalv1.Kind_KIND_APPLY)) != 100 {
		t.Fatal("records lost across reopen")
	}
	// The sequence continues where it stopped: a generation is never
	// reused.
	if gen := mustAppend(t, j2, lease("k", "a")); gen != 201 {
		t.Fatalf("generation after reopen %d, want 201", gen)
	}
}

// live folds a replay the way the owners do (a keyed kind replaces per
// key, apply per placement and entity key), keyed so the state rebuilt
// from the log and from the snapshot can be compared entry by entry.
func live(t *testing.T, j *Journal) map[string]*journalv1.Record {
	t.Helper()
	out := map[string]*journalv1.Record{}
	for _, kind := range kinds {
		for _, rec := range replay(t, j, kind) {
			if kind != journalv1.Kind_KIND_APPLY {
				k := kind.String() + "/" + rec.GetKey()
				if rec.GetDeleted() {
					delete(out, k)
				} else {
					out[k] = rec
				}
				continue
			}
			a := rec.GetApply()
			for _, e := range a.GetUpserts() {
				typeName, id, err := contract.EntityKey(e)
				if err != nil {
					continue
				}
				out["apply/"+a.GetLogicalUp()+"/"+typeName+"/"+id] = &journalv1.Record{Kind: kind, Generation: rec.GetGeneration(),
					Body: &journalv1.Record_Apply{Apply: &upv1.Apply{LogicalUp: a.GetLogicalUp(), Upserts: []*upv1.Entity{e}}}}
			}
			for _, d := range a.GetDeletions() {
				delete(out, "apply/"+a.GetLogicalUp()+"/"+d.GetEntityType()+"/"+d.GetEntityId())
			}
		}
	}
	return out
}

func sameLive(t *testing.T, what string, got, want map[string]*journalv1.Record) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: %d live records, want %d", what, len(got), len(want))
	}
	for k, w := range want {
		if g, ok := got[k]; !ok || !proto.Equal(g, w) {
			t.Fatalf("%s: %s = %v, want %v", what, k, g, w)
		}
	}
}

// RS-13 and RS-8: the state rebuilt from the compacted journal is the
// state rebuilt from the full log, for every kind and every placement,
// each keyed record keeping the generation it was written at; the log
// is empty after the fold and the sequence continues above the floor.
func TestCompactionReplaysToTheSameState(t *testing.T) {
	dir := t.TempDir()
	j, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	mustAppend(t, j, apply("", []*upv1.Entity{vrf("v1"), session("s1", "ac-1")}))
	mustAppend(t, j, apply("up-1", []*upv1.Entity{session("s1", "ac-1"), session("s2", "ac-2")}))
	mustAppend(t, j, lease("10.0.0.2", "10.0.0.2"))
	mustAppend(t, j, lease("10.0.0.3", "10.0.0.3"))
	mustAppend(t, j, sessionContext("s1", "ac-1"))
	mustAppend(t, j, admission("ac-1/aa", journalv1.AdmissionStage_ADMISSION_STAGE_IDENTIFIED))
	mustAppend(t, j, admission("ac-1/aa", journalv1.AdmissionStage_ADMISSION_STAGE_INSTALLED))
	if _, err := j.Delete(journalv1.Kind_KIND_ADMISSION, "ac-1/aa"); err != nil {
		t.Fatal(err)
	}
	mustAppend(t, j, lease("10.0.0.2", "10.0.0.2 rebound"))
	if _, err := j.Delete(journalv1.Kind_KIND_LEASE, "10.0.0.3"); err != nil {
		t.Fatal(err)
	}
	// An entity this build cannot key is skipped by the fold, as the
	// server skips it on replay.
	mustAppend(t, j, apply("", []*upv1.Entity{{}, vrf("v2")}, &upv1.Deletion{EntityType: "ipoe_session", EntityId: "s1"}))
	mustAppend(t, j, apply("up-1", nil, &upv1.Deletion{EntityType: "ipoe_session", EntityId: "s2"}))
	// Live: two vrfs shard-wide, s1 on up-1, the rebound lease, s1's
	// context.
	want := live(t, j)
	if len(want) != 5 {
		t.Fatalf("the script left %d live records, want 5", len(want))
	}

	if err := j.Compact(); err != nil {
		t.Fatal(err)
	}
	sameLive(t, "after compaction", live(t, j), want)
	if j.Compacted() != 12 || j.logLen != 0 {
		t.Fatalf("floor %d, log length %d after compaction", j.Compacted(), j.logLen)
	}
	if got := replay(t, j, journalv1.Kind_KIND_APPLY); len(got) != 3 || len(got[0].GetApply().GetUpserts()) != 1 {
		t.Fatalf("the apply snapshot is not one entry per placed entity: %v", got)
	}
	if want["KIND_LEASE/10.0.0.2"].GetGeneration() != 9 || want["apply/up-1/ipoe_session/s1"].GetGeneration() != 2 {
		t.Fatal("the fold restamped a record")
	}

	// A second round folds onto the snapshot: a key the snapshot holds
	// is withdrawn by a tail deletion, a placement grows, the sequence
	// continues above the floor.
	if gen := mustAppend(t, j, apply("up-2", []*upv1.Entity{session("s3", "ac-3")})); gen != 13 {
		t.Fatalf("generation after compaction %d, want 13", gen)
	}
	if _, err := j.Delete(journalv1.Kind_KIND_SESSION_CONTEXT, "s1"); err != nil {
		t.Fatal(err)
	}
	mustAppend(t, j, apply("", nil, &upv1.Deletion{EntityType: "vrf", EntityId: "v1"}))
	want = live(t, j)
	if err := j.Compact(); err != nil {
		t.Fatal(err)
	}
	sameLive(t, "after the second compaction", live(t, j), want)

	// The snapshot is what a restart replays.
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	j2 := openT(t, dir)
	sameLive(t, "after reopen", live(t, j2), want)
	if gen := mustAppend(t, j2, lease("k", "a")); gen != 16 {
		t.Fatalf("generation after reopen %d, want 16", gen)
	}
}

// A record appended while a compaction runs is above the point the
// compaction read and stays in the log for the next one. Staged here
// by writing the record past the allocation point, which is what the
// race looks like from the fold's side.
func TestCompactionLeavesRecordsAppendedDuringIt(t *testing.T) {
	j := openT(t, t.TempDir())
	mustAppend(t, j, lease("k", "a"))
	late := lease("k", "late")
	late.Generation = 9
	raw, _ := proto.Marshal(late)
	// The writer commits generation 1 first, as the allocation point
	// the compaction reads is the last committed generation.
	if err := j.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := j.db.Set(logKey(journalv1.Kind_KIND_LEASE, 9), raw, nil); err != nil {
		t.Fatal(err)
	}
	if err := j.Compact(); err != nil {
		t.Fatal(err)
	}
	got := replay(t, j, journalv1.Kind_KIND_LEASE)
	if j.Compacted() != 1 || len(got) != 2 || got[0].GetGeneration() != 1 || got[1].GetGeneration() != 9 {
		t.Fatalf("floor %d, replay %v", j.Compacted(), got)
	}
}

func TestCompactionRunsAtTheThreshold(t *testing.T) {
	j := openT(t, t.TempDir())
	j.CompactAfter = 3
	for i := 0; i < 3; i++ {
		mustAppend(t, j, lease("k", "a"))
	}
	deadline := time.Now().Add(5 * time.Second)
	for j.Compacted() != 3 {
		if time.Now().After(deadline) {
			t.Fatalf("floor %d, the threshold compaction did not run", j.Compacted())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := replay(t, j, journalv1.Kind_KIND_LEASE); len(got) != 1 || got[0].GetGeneration() != 3 {
		t.Fatalf("after the threshold compaction %v", got)
	}
}

func TestReplayRefusesACorruptEntry(t *testing.T) {
	j := openT(t, t.TempDir())
	for i := 0; i < 7; i++ {
		mustAppend(t, j, lease("k", "a"))
	}
	// Committed first, or the writer's commit of record 7 would
	// overwrite the corruption.
	if err := j.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := j.db.Set(logKey(journalv1.Kind_KIND_LEASE, 7), []byte{0xff, 0xff, 0xff}, nil); err != nil {
		t.Fatal(err)
	}
	if err := j.Replay(journalv1.Kind_KIND_LEASE, func(*journalv1.Record) error { return nil }); err == nil || !strings.Contains(err.Error(), "journal record 7") {
		t.Fatalf("corrupt record: %v", err)
	}
	if err := j.ReplayAfter(journalv1.Kind_KIND_LEASE, "", 0, func(*journalv1.Record) error { return nil }); err == nil || !strings.Contains(err.Error(), "journal record 7") {
		t.Fatalf("corrupt record under the cursor read: %v", err)
	}
	if err := j.Compact(); err == nil || !strings.Contains(err.Error(), "journal record 7") {
		t.Fatalf("compaction over a corrupt record: %v", err)
	}
	if _, err := j.Records(5, 10); err == nil || !strings.Contains(err.Error(), "journal record 7") {
		t.Fatalf("shipping a corrupt record: %v", err)
	}
	if err := j.db.Set(snapshotKey(journalv1.Kind_KIND_ADMISSION, "ac-1"), []byte{0xff, 0xff, 0xff}, nil); err != nil {
		t.Fatal(err)
	}
	if err := j.Replay(journalv1.Kind_KIND_ADMISSION, func(*journalv1.Record) error { return nil }); err == nil || !strings.Contains(err.Error(), `journal snapshot "ac-1"`) {
		t.Fatalf("corrupt snapshot entry: %v", err)
	}
	if err := j.ReplayAfter(journalv1.Kind_KIND_ADMISSION, "", 0, func(*journalv1.Record) error { return nil }); err == nil || !strings.Contains(err.Error(), `journal snapshot "ac-1"`) {
		t.Fatalf("corrupt snapshot entry under the cursor read: %v", err)
	}
}

func BenchmarkAppend(b *testing.B) {
	j, err := Open(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	defer j.Close()
	rec := lease("10.0.0.2", "10.0.0.2")
	rec.GetLease().ClientIdentity = strings.Repeat("x", 200)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := j.Append(rec); err != nil {
			b.Fatal(err)
		}
	}
}

// vbng #298 and RS-4: appenders racing get every generation once, the
// stored record decodes at the generation its appender was given, and
// the log a reader sees at any instant is a contiguous prefix, because
// one writer commits the generations in Pebble's commit order. A
// replica or a restart reading mid-storm can therefore never meet a
// hole.
func TestConcurrentAppendsCommitAContiguousPrefix(t *testing.T) {
	j := openT(t, t.TempDir())
	const writers, each = 32, 200
	stop := make(chan struct{})
	holes := make(chan string, 1)
	var readers sync.WaitGroup
	readers.Add(1)
	go func() {
		defer readers.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			var gens []uint64
			for _, kind := range kinds {
				for _, rec := range replay(t, j, kind) {
					gens = append(gens, rec.GetGeneration())
				}
			}
			slices.Sort(gens)
			for i, g := range gens {
				if g != uint64(i+1) {
					select {
					case holes <- fmt.Sprintf("generation %d visible at position %d of %d", g, i, len(gens)):
					default:
					}
					return
				}
			}
		}
	}()
	got := make([][]uint64, writers)
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < each; i++ {
				rec := sessionContext(fmt.Sprintf("w%d-%d", w, i), "ac")
				gen, err := j.Append(rec)
				if err != nil || rec.GetGeneration() != gen {
					t.Errorf("append: gen %d, record at %d, err %v", gen, rec.GetGeneration(), err)
					return
				}
				got[w] = append(got[w], gen)
			}
		}()
	}
	wg.Wait()
	close(stop)
	readers.Wait()
	select {
	case h := <-holes:
		t.Fatal(h)
	default:
	}
	seen := map[uint64]string{}
	for w, gens := range got {
		for i, g := range gens {
			seen[g] = fmt.Sprintf("w%d-%d", w, i)
		}
	}
	if len(seen) != writers*each {
		t.Fatalf("%d distinct generations for %d appends", len(seen), writers*each)
	}
	for _, rec := range replay(t, j, journalv1.Kind_KIND_SESSION_CONTEXT) {
		if seen[rec.GetGeneration()] != rec.GetKey() {
			t.Fatalf("generation %d holds %q, appended as %q", rec.GetGeneration(), rec.GetKey(), seen[rec.GetGeneration()])
		}
	}
}

func TestAppendAfterCloseIsRefused(t *testing.T) {
	j, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	rec := lease("k", "a")
	if gen, err := j.Append(rec); !errors.Is(err, ErrClosed) || gen != 0 || rec.GetGeneration() != 0 {
		t.Fatalf("append after close: gen %d, record at %d, err %v", gen, rec.GetGeneration(), err)
	}
	// The reads the shipper makes are refused the same way rather than
	// reaching a closed pebble (hosted CI on vbng #397 faulted in one).
	if _, err := j.Records(0, 10); !errors.Is(err, ErrClosed) {
		t.Fatalf("records after close: %v", err)
	}
	if _, err := j.Snapshot(func(Entry) error { return nil }); !errors.Is(err, ErrClosed) {
		t.Fatalf("snapshot after close: %v", err)
	}
	// Metadata too: the CP's association handler records an ended
	// stream during shutdown, and that write panicked in a closed
	// pebble before.
	if err := j.SetMeta("up_last_seen", []byte("{}")); !errors.Is(err, ErrClosed) {
		t.Fatalf("set meta after close: %v", err)
	}
}

// The storm's shape: the pipeline's punt workers appending at once
// (pipeline.PuntWorkers, 32). Measures the box's disk as well as the
// journal, so compare runs on one box only.
func BenchmarkAppendParallel(b *testing.B) {
	j, err := Open(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	defer j.Close()
	b.ReportAllocs()
	b.SetParallelism(32)
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		rec := lease("10.0.0.2", "10.0.0.2")
		rec.GetLease().ClientIdentity = strings.Repeat("x", 200)
		for pb.Next() {
			if _, err := j.Append(rec); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

func TestMetaRoundTrip(t *testing.T) {
	j := openT(t, t.TempDir())
	if _, ok, _ := j.GetMeta("epoch"); ok {
		t.Fatal("unexpected meta before set")
	}
	if err := j.SetMeta("epoch", []byte("7")); err != nil {
		t.Fatal(err)
	}
	val, ok, err := j.GetMeta("epoch")
	if err != nil || !ok || string(val) != "7" {
		t.Fatalf("meta = %q %v %v", val, ok, err)
	}
}
