// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
)

// UPS-15, osvbng #965: a converged user plane reports a mirror
// generation equal to its applied one after deletions as after puts,
// live and across a reopen. A deletion leaves no record, so the
// applied generation is what carries it.
func TestMirrorGenerationFollowsAppliedDeletions(t *testing.T) {
	dir := t.TempDir()
	m, err := OpenMirror(slog.Default(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Put("vrf", "vrf-1", vrfEntity("vrf-1"), 5, 1); err != nil {
		t.Fatal(err)
	}
	if err := m.SetApplied(5); err != nil {
		t.Fatal(err)
	}
	// Generation 7 deletes the entity and is applied.
	if err := m.Delete("vrf", "vrf-1"); err != nil {
		t.Fatal(err)
	}
	if err := m.StageApplied(7); err != nil {
		t.Fatal(err)
	}
	if m.Generation() != m.Applied() || m.Generation() != 7 {
		t.Fatalf("after an applied deletion the mirror is at %d and applied is %d, want 7 and 7", m.Generation(), m.Applied())
	}
	if err := m.Flush(); err != nil {
		t.Fatal(err)
	}
	m.Close()
	m, err = OpenMirror(slog.Default(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if m.Generation() != 7 {
		t.Fatalf("reopened, the mirror is at %d with nothing in it and 7 applied", m.Generation())
	}
	// A batch mirrored and not yet applied is ahead of the applied
	// generation: that is the gap the two leaves show.
	if err := m.Put("vrf", "vrf-2", vrfEntity("vrf-2"), 9, 1); err != nil {
		t.Fatal(err)
	}
	if m.Generation() != 9 || m.Applied() != 7 {
		t.Fatalf("a mirrored batch not yet applied: mirror %d, applied %d, want 9 and 7", m.Generation(), m.Applied())
	}
}

// UPS-5, UPS-6, UPS-7: records survive a reopen, carry generation and
// epoch, decode back to the contract entity, and delete cleanly.
func TestMirrorPutListDeleteAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	m, err := OpenMirror(slog.Default(), dir)
	if err != nil {
		t.Fatal(err)
	}
	for i, e := range testEntities() {
		typeName, id, _ := contract.EntityKey(e)
		if err := m.Put(typeName, id, e, uint64(10+i), 3); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Delete("vrf", "never-existed"); err != nil {
		t.Fatalf("delete of an absent entity: %v", err)
	}
	m.Close()

	m, err = OpenMirror(slog.Default(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	recs, bad, err := m.List()
	if err != nil || bad != 0 || len(recs) != 3 {
		t.Fatalf("list after reopen: %d records, %d bad, %v", len(recs), bad, err)
	}
	if m.Generation() != 12 {
		t.Fatalf("mirror generation %d", m.Generation())
	}
	byID := map[string]Record{}
	for _, r := range recs {
		byID[r.ID] = r
	}
	sess := byID["sess-1"]
	if sess.Type != "ipoe_session" || sess.Epoch != 3 || sess.Entity.GetIpoeSession().GetClientMac() != "aa:bb:cc:dd:ee:01" {
		t.Fatalf("session record %+v", sess)
	}
	if err := m.Delete("ipoe_session", "sess-1"); err != nil {
		t.Fatal(err)
	}
	recs, _, _ = m.List()
	if len(recs) != 2 {
		t.Fatalf("after delete: %d records", len(recs))
	}
}

func TestMirrorMetadata(t *testing.T) {
	m := testMirror(t)
	if m.Applied() != 0 || m.AssociationEpoch() != 0 {
		t.Fatal("fresh mirror is not zero")
	}
	if id, ep := m.Dataplane(); id != "" || ep != 0 {
		t.Fatal("fresh mirror has a dataplane")
	}
	m.SetApplied(9)
	m.SetAssociationEpoch(4)
	m.SetDataplane("shm:1:2", 2)
	if m.Applied() != 9 || m.AssociationEpoch() != 4 {
		t.Fatalf("meta %d %d", m.Applied(), m.AssociationEpoch())
	}
	if id, ep := m.Dataplane(); id != "shm:1:2" || ep != 2 {
		t.Fatalf("dataplane %q %d", id, ep)
	}
}

// A write after Close is an error, never a pebble panic: the stream
// goroutine can outlive the mirror by a few calls during shutdown.
func TestMirrorClosedIsAnError(t *testing.T) {
	m := testMirror(t)
	m.Close()
	if err := m.SetApplied(1); !errors.Is(err, errMirrorClosed) {
		t.Fatalf("write after close: %v", err)
	}
	if err := m.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
}

// The agent keeps its in-memory truth and logs when the mirror cannot
// take a write; a mirror failure never stops the association.
func TestAgentLogsMirrorWriteFailure(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	m := testMirror(t)
	m.Close()
	a := New(log, "node-1", "up-lab-1", NewMock(), m)
	a.setApplied(7)
	if a.AppliedGeneration() != 7 {
		t.Fatalf("applied %d", a.AppliedGeneration())
	}
	if !strings.Contains(buf.String(), "mirror applied generation") {
		t.Fatalf("failure not logged: %s", buf.String())
	}
}

// UPS-19: a store pebble cannot open is moved aside and the agent
// starts empty rather than refusing to run.
func TestMirrorCorruptStoreStartsEmpty(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "mirror")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "CURRENT"), []byte("not a pebble manifest\n"), 0o644)
	m, err := OpenMirror(slog.Default(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	recs, _, _ := m.List()
	if len(recs) != 0 {
		t.Fatalf("records in a fresh store: %d", len(recs))
	}
	aside, _ := filepath.Glob(dir + ".corrupt-*")
	if len(aside) != 1 {
		t.Fatalf("corrupt store not moved aside: %v", aside)
	}
}

// UPS-5 and UPS-6 through the association: what the CP asserted is in
// the mirror with the applied generation, and what it deleted is not.
func TestAgentMirrorsWhatTheCpAsserts(t *testing.T) {
	h := newHarness(t)
	gen, err := h.server.Apply(testEntities(), nil)
	if err != nil {
		t.Fatal(err)
	}
	dp := NewMock()
	m := testMirror(t)
	a := New(slog.Default(), "node-1", "up-lab-1", dp, m)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx, h.dial(t)) }()
	// The run ends before the mirror's cleanup closes it under the
	// stream goroutine (ADR 0027: shutdown order is not a coin flip).
	defer func() { cancel(); <-done }()
	waitFor(t, "full sync applied", func() bool { return dp.Count() == 3 })
	waitFor(t, "mirror holds the sync", func() bool {
		recs, _, _ := m.List()
		return len(recs) == 3 && m.Applied() == gen
	})
	recs, _, _ := m.List()
	for _, r := range recs {
		if r.Generation != gen {
			t.Fatalf("record %s/%s at generation %d, want %d", r.Type, r.ID, r.Generation, gen)
		}
	}
	if m.AssociationEpoch() == 0 {
		t.Fatal("association epoch not recorded")
	}
	// UPS-15: the CP holds the UP's own view of convergence.
	waitFor(t, "status report", func() bool {
		st := h.server.UpStatus("up-lab-1")
		return st != nil && st.GetAppliedGeneration().GetValue() == gen &&
			st.GetMirrorGeneration().GetValue() == gen && st.GetDataplaneEpoch() == 0
	})
	gen2, err := h.server.Apply(nil, []*upv1.Deletion{{EntityType: "ipoe_session", EntityId: "sess-1"}})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "deletion mirrored", func() bool {
		recs, _, _ := m.List()
		return len(recs) == 2 && !dp.Has("ipoe_session", "sess-1")
	})
	// A live batch is reported as soon as it is applied, so the CP's
	// drift leaves follow placement, not only the sync (UPS-15).
	waitFor(t, "status after the live batch", func() bool {
		st := h.server.UpStatus("up-lab-1")
		return st != nil && st.GetAppliedGeneration().GetValue() == gen2
	})
}

// dependentMock refuses a circuit until its VRF exists and a session
// until its circuit does: the shape a real driver has, so a restore
// in key order (attachment_circuit, ipoe_session, vrf) must converge
// by itself (UPS-9).
type dependentMock struct{ *Mock }

func (m *dependentMock) ApplyEntity(typeName, id string, e *upv1.Entity) error {
	switch typeName {
	case "attachment_circuit":
		if !m.Has("vrf", "vrf-1") {
			return errors.New("vrf-1 not programmed")
		}
	case "ipoe_session":
		if !m.Has("attachment_circuit", e.GetIpoeSession().GetAcId()) {
			return errors.New("circuit not programmed")
		}
	}
	return m.Mock.ApplyEntity(typeName, id, e)
}

func TestRestoreConvergesDependencyOrderWithoutCp(t *testing.T) {
	m := testMirror(t)
	for _, e := range testEntities() {
		typeName, id, _ := contract.EntityKey(e)
		if err := m.Put(typeName, id, e, 4, 1); err != nil {
			t.Fatal(err)
		}
	}
	dp := &dependentMock{Mock: NewMock()}
	a := New(slog.Default(), "node-1", "up-lab-1", dp, m)
	if !a.OnDataplaneEpoch("shm:9:9") {
		t.Fatal("new identity not treated as a new epoch")
	}
	if dp.Count() != 3 {
		t.Fatalf("restore converged %d of 3 with no CP", dp.Count())
	}
	a.mu.Lock()
	pending := len(a.pending)
	a.mu.Unlock()
	if pending != 0 {
		t.Fatalf("%d entities left pending", pending)
	}
}

// UPS-8, UPS-9, UPS-13: the same dataplane identity is adopted with
// nothing reprogrammed; a new identity is reprogrammed from the
// mirror with no CP in sight, and the epoch counter advances.
func TestNewDataplaneEpochRestoresFromMirrorWithoutCp(t *testing.T) {
	m := testMirror(t)
	for _, e := range testEntities() {
		typeName, id, _ := contract.EntityKey(e)
		if err := m.Put(typeName, id, e, 7, 1); err != nil {
			t.Fatal(err)
		}
	}
	m.SetApplied(7)
	m.SetDataplane("shm:1:100", 1)

	dp := NewMock()
	a := New(slog.Default(), "node-1", "up-lab-1", dp, m)
	if a.AppliedGeneration() != 7 || a.DataplaneEpoch() != 1 {
		t.Fatalf("agent did not resume from the mirror: gen %d epoch %d", a.AppliedGeneration(), a.DataplaneEpoch())
	}
	if a.OnDataplaneEpoch("shm:1:100") {
		t.Fatal("same identity treated as a new epoch")
	}
	// The mirror is re-applied on adoption too; the driver is what
	// turns a matching entity into no programming (vpp adopt tests).
	if dp.Count() != 3 || a.DataplaneEpoch() != 1 {
		t.Fatalf("after adoption: %d entities, epoch %d", dp.Count(), a.DataplaneEpoch())
	}
	if !a.OnDataplaneEpoch("shm:1:200") {
		t.Fatal("new identity not treated as a new epoch")
	}
	if dp.Count() != 3 {
		t.Fatalf("restore programmed %d entities, want 3", dp.Count())
	}
	if a.DataplaneEpoch() != 2 || a.AppliedGeneration() != 7 {
		t.Fatalf("after restore: epoch %d gen %d", a.DataplaneEpoch(), a.AppliedGeneration())
	}
	if id, ep := m.Dataplane(); id != "shm:1:200" || ep != 2 {
		t.Fatalf("mirror dataplane %q %d", id, ep)
	}
}
