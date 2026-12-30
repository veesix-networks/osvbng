// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
)

// stubbornDataplane refuses every delete: a dataplane holding on to
// what it was told to drop.
type stubbornDataplane struct{ *Mock }

func (stubbornDataplane) DeleteEntity(string, string) error { return errors.New("busy") }

func captured() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(slog.NewTextHandler(&buf, nil)), &buf
}

func vrf(id string) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: id}}}
}

func circuit(id string) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_AttachmentCircuit{AttachmentCircuit: &upv1.AttachmentCircuit{Id: id}}}
}

func TestDataplaneEpochWithAClosedMirrorIsLogged(t *testing.T) {
	log, buf := captured()
	m := testMirror(t)
	m.Close()
	a := New(log, "node-1", "up-lab-1", NewMock(), m)
	if !a.OnDataplaneEpoch("dp-1") {
		t.Fatal("first epoch not new")
	}
	for _, want := range []string{"mirror dataplane epoch", "mirror list"} {
		if !strings.Contains(buf.String(), want) {
			t.Fatalf("%q not logged: %s", want, buf.String())
		}
	}
}

// A restore that makes no progress leaves the refused entities pending
// for the association's retry, rather than looping.
func TestRestoreStopsWhenNothingMoreCanBeApplied(t *testing.T) {
	m := testMirror(t)
	if err := m.Put("attachment_circuit", "ac-1", circuit("ac-1"), 3, 1); err != nil {
		t.Fatal(err)
	}
	dp := &orderingDataplane{Mock: NewMock()} // refuses the circuit until a vrf exists
	a := New(slog.Default(), "node-1", "up-lab-1", dp, m)
	a.OnDataplaneEpoch("dp-1")
	a.mu.Lock()
	p := a.pending[[2]string{"attachment_circuit", "ac-1"}]
	a.mu.Unlock()
	if p == nil || p.gen.GetValue() != 3 {
		t.Fatalf("refused entity not pending with its generation: %+v", p)
	}
}

func TestRunReportsAStreamItCannotOpen(t *testing.T) {
	conn, err := grpc.NewClient("passthrough:///down",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return nil, errors.New("down") }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	a := New(slog.Default(), "node-1", "up-lab-1", NewMock(), testMirror(t))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.Run(ctx, conn); err == nil {
		t.Fatal("run on a dead connection returned nil")
	}
}

func TestFaultWatcherDisabled(t *testing.T) {
	a := New(slog.Default(), "node-1", "up-lab-1", NewMock(), testMirror(t))
	a.FaultWindow = 0
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.WatchFaults(ctx); close(done) }()
	cancel()
	<-done
}

// Teardown skips a session the dataplane will not drop, logs it, and
// still clears pending sessions; with the mirror gone it only logs.
func TestTeardownAgainstAStubbornDataplaneAndAClosedMirror(t *testing.T) {
	log, buf := captured()
	m := testMirror(t)
	if err := m.Put("ipoe_session", "s1", testEntities()[2], 1, 1); err != nil {
		t.Fatal(err)
	}
	a := New(log, "node-1", "up-lab-1", stubbornDataplane{NewMock()}, m)
	a.mu.Lock()
	a.pending[[2]string{"ipoe_session", "s2"}] = &pendingEntity{entity: testEntities()[2], gen: &upv1.Generation{Value: 1}}
	a.pending[[2]string{"vrf", "v2"}] = &pendingEntity{entity: vrf("v2"), gen: &upv1.Generation{Value: 1}}
	a.mu.Unlock()
	if n := a.tearDownSessions("test"); n != 0 || !strings.Contains(buf.String(), "teardown failed") {
		t.Fatalf("deleted %d, log %s", n, buf.String())
	}
	a.mu.Lock()
	_, sessionPending := a.pending[[2]string{"ipoe_session", "s2"}]
	_, vrfPending := a.pending[[2]string{"vrf", "v2"}]
	a.mu.Unlock()
	if sessionPending || !vrfPending {
		t.Fatal("pending set after teardown: session kept or vrf dropped")
	}
	m.Close()
	a.tearDownSessions("test")
	if !strings.Contains(buf.String(), "mirror list") {
		t.Fatalf("closed mirror not logged: %s", buf.String())
	}
}

// The association handler with the mirror closed under it and a
// dataplane that refuses deletes: every failure is logged or reported
// to the CP, none ends the association.
func TestServeFailuresAreReportedNotFatal(t *testing.T) {
	log, buf := captured()
	m := testMirror(t)
	if err := m.Put("attachment_circuit", "ac-1", circuit("ac-1"), 1, 1); err != nil {
		t.Fatal(err)
	}
	dp := &orderingDataplane{Mock: NewMock()}
	a := New(log, "node-1", "up-lab-1", dp, m)
	a.RetryInterval = 5 * time.Millisecond
	a.OnDataplaneEpoch("dp-1") // the circuit is refused and goes pending
	dp.mu.Lock()
	dp.hasVrf = true // the retry would now succeed, but the mirror is gone
	dp.mu.Unlock()
	m.Close()
	// No sync in this script: the pending circuit must still be there
	// when the retry tick finds the dataplane willing and the mirror
	// not.
	script := append([]*upv1.CpMessage{
		{Kind: &upv1.CpMessage_Welcome{Welcome: &upv1.Welcome{CpInstance: "shard-test", AssociationEpoch: 1, StateEpoch: 5}}}},
		&upv1.CpMessage{Kind: &upv1.CpMessage_Apply{Apply: &upv1.Apply{Generation: gen(2),
			Upserts:   []*upv1.Entity{{}, vrf("v1")},
			Deletions: []*upv1.Deletion{{EntityType: "vrf", EntityId: "v1"}}}}},
		&upv1.CpMessage{Kind: &upv1.CpMessage_AuditRequest{AuditRequest: &upv1.AuditRequest{EntityTypes: []string{"vrf"}}}},
		&upv1.CpMessage{}, // a kind this build does not know
	)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st := &scriptedStream{ctx: ctx, msgs: make(chan *upv1.CpMessage, len(script))}
	for _, msg := range script {
		st.msgs <- msg
	}
	go func() {
		time.Sleep(60 * time.Millisecond) // a few retry ticks
		close(st.msgs)
	}()
	if err := a.serve(st); err == nil {
		t.Fatal("serve did not end with the stream")
	}
	for _, want := range []string{"mirror association epoch", "mirror cp state epoch", "mirror put", "mirror list for audit"} {
		if !strings.Contains(buf.String(), want) {
			t.Fatalf("%q not logged:\n%s", want, buf.String())
		}
	}
	rejected := false
	for _, sent := range st.sent {
		if es := sent.GetEntityStatus(); es != nil && es.GetResult() == upv1.ApplyResult_APPLY_RESULT_REJECTED {
			rejected = true
		}
	}
	if !rejected {
		t.Fatal("the empty envelope was not rejected")
	}
}

func TestDeletesTheDataplaneRefusesAreCountedAndSweptAgainLater(t *testing.T) {
	log, buf := captured()
	m := testMirror(t)
	if err := m.Put("vrf", "stale", vrf("stale"), 1, 1); err != nil {
		t.Fatal(err)
	}
	a := New(log, "node-1", "up-lab-1", stubbornDataplane{NewMock()}, m)
	a.OnDataplaneEpoch("dp-1")
	script := append(cpScript()[:2], // Welcome, SyncBegin: the sync does not re-assert "stale"
		&upv1.CpMessage{Kind: &upv1.CpMessage_Apply{Apply: &upv1.Apply{Generation: gen(1),
			Deletions: []*upv1.Deletion{{EntityType: "vrf", EntityId: "gone"}}}}},
		cpScript()[2], // SyncEnd: the sweep tries to delete "stale"
	)
	if _, err := runScript(t, a, 0, script); err == nil {
		t.Fatal("serve did not end with the stream")
	}
	for _, want := range []string{"delete failed", "sweep delete failed"} {
		if !strings.Contains(buf.String(), want) {
			t.Fatalf("%q not logged:\n%s", want, buf.String())
		}
	}
}

func TestMirrorListSkipsRecordsItCannotRead(t *testing.T) {
	m := testMirror(t)
	if err := m.Put("vrf", "good", vrf("good"), 1, 1); err != nil {
		t.Fatal(err)
	}
	// A key without the type separator, a value shorter than the
	// envelope, and an envelope wrapping bytes that are not an Entity.
	m.db.Set([]byte(entityPrefix+"nosep"), make([]byte, 20), pebble.Sync)
	m.db.Set(entityKey("vrf", "short"), []byte{1, 2}, pebble.Sync)
	m.db.Set(entityKey("vrf", "garbage"), append(make([]byte, envelopeHeader), 0xff, 0xff, 0xff), pebble.Sync)
	recs, bad, err := m.List()
	if err != nil || len(recs) != 1 || bad != 3 {
		t.Fatalf("list: %d records, %d bad, %v", len(recs), bad, err)
	}
	if m.Generation() != 1 {
		t.Fatalf("generation %d, want the good record's", m.Generation())
	}
}

// One record read by its key, for a deletion's order: nil for one the
// mirror does not hold, cannot read, or after Close.
func TestMirrorEntity(t *testing.T) {
	m := testMirror(t)
	if err := m.Put("vrf", "good", vrf("good"), 1, 1); err != nil {
		t.Fatal(err)
	}
	m.db.Set(entityKey("vrf", "short"), []byte{1, 2}, pebble.Sync)
	m.db.Set(entityKey("vrf", "garbage"), append(make([]byte, envelopeHeader), 0xff, 0xff, 0xff), pebble.Sync)
	if e := m.Entity("vrf", "good"); e.GetVrf().GetId() != "good" {
		t.Fatalf("good record read as %v", e)
	}
	for _, id := range []string{"absent", "short", "garbage"} {
		if e := m.Entity("vrf", id); e != nil {
			t.Fatalf("%s read as %v", id, e)
		}
	}
	m.Close()
	if e := m.Entity("vrf", "good"); e != nil {
		t.Fatalf("read after close as %v", e)
	}
}

func TestMirrorThatCannotBeMovedAsideIsAnError(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root can move anything")
	}
	parent := t.TempDir()
	dir := filepath.Join(parent, "mirror")
	m, err := OpenMirror(slog.Default(), dir)
	if err != nil {
		t.Fatal(err)
	}
	m.Close()
	// Corrupt the store, then make its parent read-only so the move
	// aside fails.
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		os.WriteFile(filepath.Join(dir, e.Name()), []byte("corrupt"), 0o600)
	}
	os.Chmod(parent, 0o500)
	defer os.Chmod(parent, 0o750)
	if _, err := OpenMirror(slog.Default(), dir); err == nil || !strings.Contains(err.Error(), "could not move it aside") {
		t.Fatalf("open with an unmovable corrupt store: %v", err)
	}
}

// refusingDataplane refuses every apply, as a driver does before its
// VPP is attached.
type refusingDataplane struct{ *Mock }

func (refusingDataplane) ApplyEntity(string, string, *upv1.Entity) error {
	return errors.New("vpp driver: not connected to the vpp api")
}

// verdictDataplane answers a session's apply by its id: "s-rejected"
// is one the dataplane will not take as it stands, "s-noroom" one it
// has no room for, "s-waits" one that waits for something.
type verdictDataplane struct{ *Mock }

func (verdictDataplane) ApplyEntity(typeName, id string, _ *upv1.Entity) error {
	switch id {
	case "s-rejected":
		return contract.Rejected(errors.New("ipoe_session s-rejected: Invalid value"))
	case "s-noroom":
		return contract.NoRoom(errors.New("ipoe_session s-noroom: limit exceeded"))
	case "s-waits":
		return errors.New("ipoe_session s-waits: attachment_circuit not programmed")
	}
	return nil
}

// ADR 0147 (#1023): what the dataplane says of a session it did not
// take decides the result the CP is told. One it will not take as it
// stands is APPLY_RESULT_REJECTED, naming the session, from the first
// answer. One it has no room for is an error at first, since the
// batch's deletions follow its upserts, and rejected when it stands at
// a retry. One that waits for something is an error for as long as it
// lasts, told once. A rejection is told again at every retry, so a
// member that becomes active with one standing is heard; every one of
// them stays pending and keeps its text.
func TestWhatTheDataplaneSaysOfASessionIsTheResultTheCpIsTold(t *testing.T) {
	a := New(slog.Default(), "node-1", "up-lab-1", verdictDataplane{NewMock()}, testMirror(t))
	var sessions []*upv1.Entity
	for _, id := range []string{"s-rejected", "s-noroom", "s-waits"} {
		sessions = append(sessions, &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{Id: id}}})
	}
	script := append(cpScript()[:3],
		&upv1.CpMessage{Kind: &upv1.CpMessage_Apply{Apply: &upv1.Apply{Generation: gen(2), Upserts: sessions}}})
	st, err := runScript(t, a, 0, script)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("serve ended with %v", err)
	}
	told := func(from int) map[string][]upv1.ApplyResult {
		out := map[string][]upv1.ApplyResult{}
		for _, m := range st.sentCopy()[from:] {
			if s := m.GetEntityStatus(); s != nil && s.GetEntityType() == "ipoe_session" {
				out[s.GetEntityId()] = append(out[s.GetEntityId()], s.GetResult())
				if !strings.HasPrefix(s.GetDetail(), "ipoe_session "+s.GetEntityId()+": ") {
					t.Fatalf("detail %q", s.GetDetail())
				}
			}
		}
		return out
	}
	rejected, failed := upv1.ApplyResult_APPLY_RESULT_REJECTED, upv1.ApplyResult_APPLY_RESULT_ERROR
	want := map[string][]upv1.ApplyResult{"s-rejected": {rejected}, "s-noroom": {failed}, "s-waits": {failed}}
	if got := told(0); !reflect.DeepEqual(got, want) {
		t.Fatalf("the batch's answers %v, want %v", got, want)
	}
	for retry := 0; retry < 2; retry++ {
		from := len(st.sentCopy())
		a.retryPending(st)
		want = map[string][]upv1.ApplyResult{"s-rejected": {rejected}, "s-noroom": {rejected}}
		if got := told(from); !reflect.DeepEqual(got, want) {
			t.Fatalf("retry %d told %v, want %v", retry, got, want)
		}
	}
	a.mu.Lock()
	pending := len(a.pending)
	a.mu.Unlock()
	if pending != 3 {
		t.Fatalf("%d entities pending, want the three", pending)
	}
}

// UPS-6 (the mirror-aware sweep): a full sync that re-asserts an entity
// the dataplane refuses for now keeps it, in the dataplane's ledger and
// in the mirror, pending its retry; only what the sync did not assert
// is swept. Found by tests/20: a member booting with its mirror took
// the CP's sync before its VPP was attached and swept every session.
func TestASyncedEntityTheDataplaneRefusesIsNotSwept(t *testing.T) {
	m := testMirror(t)
	for _, id := range []string{"kept", "stale"} {
		if err := m.Put("vrf", id, vrf(id), 1, 1); err != nil {
			t.Fatal(err)
		}
	}
	dp := refusingDataplane{NewMock()}
	a := New(slog.Default(), "node-1", "up-lab-1", dp, m)
	script := append(cpScript()[:2],
		&upv1.CpMessage{Kind: &upv1.CpMessage_Apply{Apply: &upv1.Apply{Generation: gen(1), Upserts: []*upv1.Entity{vrf("kept")}}}},
		cpScript()[2],
	)
	if _, err := runScript(t, a, 0, script); err == nil {
		t.Fatal("serve did not end with the stream")
	}
	recs, _, _ := m.List()
	var ids []string
	for _, r := range recs {
		ids = append(ids, r.ID)
	}
	if len(ids) != 1 || ids[0] != "kept" {
		t.Fatalf("mirror after the sync: %v", ids)
	}
	a.mu.Lock()
	_, pending := a.pending[[2]string{"vrf", "kept"}]
	a.mu.Unlock()
	if !pending {
		t.Fatal("the refused entity is not pending its retry")
	}
}
