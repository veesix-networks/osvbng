// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package journal

import (
	"fmt"
	"testing"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
)

func event(key string) *journalv1.Record {
	return &journalv1.Record{Kind: journalv1.Kind_KIND_NAT_EVENT, Key: key,
		Body: &journalv1.Record_NatEvent{NatEvent: &journalv1.NatEventRecord{Kind: journalv1.NatEventRecord_KIND_ALLOCATION, InsideAddress: key}}}
}

func keysAfter(t *testing.T, j *Journal, after string, limit int) []string {
	t.Helper()
	var out []string
	if err := j.ReplayAfter(journalv1.Kind_KIND_NAT_EVENT, after, limit, func(rec *journalv1.Record) error {
		out = append(out, rec.GetKey())
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// ADR 0062 point 12: the nat exporter reads the event log after its
// cursor in key order, at most a batch, the deleted keys skipped, from
// the log before a compaction and from the snapshot after it, and the
// two halves in order when a record follows a compaction.
func TestReplayAfterReadsTheEventLogInKeyOrder(t *testing.T) {
	j, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	j.SetCompactAfter(1000)
	for i := 0; i < 5; i++ {
		mustAppend(t, j, event(fmt.Sprintf("%020d", i)))
	}
	if got := keysAfter(t, j, "00000000000000000001", 2); fmt.Sprint(got) != "[00000000000000000002 00000000000000000003]" {
		t.Fatalf("after 1, limit 2: %v", got)
	}
	if got := keysAfter(t, j, "", 0); len(got) != 5 {
		t.Fatalf("all: %v", got)
	}
	if _, err := j.Delete(journalv1.Kind_KIND_NAT_EVENT, "00000000000000000003"); err != nil {
		t.Fatal(err)
	}
	if got := keysAfter(t, j, "00000000000000000002", 0); fmt.Sprint(got) != "[00000000000000000004]" {
		t.Fatalf("after a deletion: %v", got)
	}
	// Folded into the snapshot: the same answers, and a record appended
	// after the fold follows the snapshot's in order.
	if err := j.Compact(); err != nil {
		t.Fatal(err)
	}
	if got := keysAfter(t, j, "00000000000000000002", 0); fmt.Sprint(got) != "[00000000000000000004]" {
		t.Fatalf("after the compaction: %v", got)
	}
	mustAppend(t, j, event("00000000000000000005"))
	if _, err := j.Delete(journalv1.Kind_KIND_NAT_EVENT, "00000000000000000004"); err != nil {
		t.Fatal(err)
	}
	if got := keysAfter(t, j, "00000000000000000001", 0); fmt.Sprint(got) != "[00000000000000000002 00000000000000000005]" {
		t.Fatalf("snapshot then log: %v", got)
	}
	if got := keysAfter(t, j, "00000000000000000001", 1); fmt.Sprint(got) != "[00000000000000000002]" {
		t.Fatalf("limit across the halves: %v", got)
	}
	// The record's body is the event.
	if err := j.ReplayAfter(journalv1.Kind_KIND_NAT_EVENT, "00000000000000000004", 0, func(rec *journalv1.Record) error {
		if rec.GetNatEvent().GetInsideAddress() != "00000000000000000005" {
			return fmt.Errorf("body %v", rec)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
