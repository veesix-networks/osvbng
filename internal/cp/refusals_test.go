// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cp

import (
	"log/slog"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// What a user plane refuses of what is placed on it is listed by type
// and id while the refusal stands. A status that names no entity, as
// an agent older than the field sends, is no refusal of anything, and
// a refusal of an entity since deleted is dropped: its status crossed
// the deletion on the stream.
func TestRefusalsAreListedInOrderForWhatIsStillPlaced(t *testing.T) {
	s, err := NewServer(slog.Default(), "shard-test", newJournal(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyTo("up-1", []*upv1.Entity{srgOn("g2"), srgOn("g1")}, nil); err != nil {
		t.Fatal(err)
	}
	a := &association{}
	s.assoc["up-1"] = a
	refused := func(typeName, id string) *upv1.EntityStatus {
		return &upv1.EntityStatus{EntityType: typeName, EntityId: id, Result: upv1.ApplyResult_APPLY_RESULT_REJECTED, Detail: "a port refuses the group"}
	}
	s.noteRefusal(a, &upv1.EntityStatus{Result: upv1.ApplyResult_APPLY_RESULT_REJECTED, Detail: "from an agent that names no entity"})
	if got := s.Refusals("up-1"); len(got) != 0 {
		t.Fatalf("a status that names no entity is listed: %v", got)
	}
	s.noteRefusal(a, refused("srg", "g2"))
	s.noteRefusal(a, refused("srg", "g1"))
	s.noteRefusal(a, refused("srg", "gone"))
	s.noteRefusal(a, refused("core_interface", "ci-9"))
	got := s.Refusals("up-1")
	if len(got) != 2 || got[0].ID != "g1" || got[1].ID != "g2" || got[0].Type != "srg" || got[0].Reason != "a port refuses the group" {
		t.Fatalf("refusals %+v, want the two groups still placed, by id", got)
	}
	if len(a.refused) != 2 {
		t.Fatalf("the refusals of what is no longer placed were kept: %v", a.refused)
	}
	// The entity taken ends its refusal.
	s.noteRefusal(a, &upv1.EntityStatus{EntityType: "srg", EntityId: "g1", Result: upv1.ApplyResult_APPLY_RESULT_OK})
	if got := s.Refusals("up-1"); len(got) != 1 || got[0].ID != "g2" {
		t.Fatalf("after g1 was taken: %+v", got)
	}
}
