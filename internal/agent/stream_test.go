// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// scriptedStream plays the CP's side of an association to serve and
// fails the n-th send. Over bufconn these send errors only happen when
// a test's cancel lands inside a handler, a coin flip the ratchet
// cannot live with (ADR 0027); here each one is a case.
type scriptedStream struct {
	grpc.ClientStream
	ctx    context.Context
	msgs   chan *upv1.CpMessage
	sends  int
	failAt int
	// failWhen fails a send by what it is and what went before it,
	// where a position would depend on timing (a retry tick racing a
	// message).
	failWhen func(prev, m *upv1.UpMessage) bool
	sent     []*upv1.UpMessage
	mu       sync.Mutex // sent, for a test reading while serve runs
}

var errStreamGone = errors.New("stream gone")

func (s *scriptedStream) sentCopy() []*upv1.UpMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*upv1.UpMessage(nil), s.sent...)
}

func (s *scriptedStream) Send(m *upv1.UpMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sends++
	var prev *upv1.UpMessage
	if n := len(s.sent); n > 0 {
		prev = s.sent[n-1]
	}
	s.sent = append(s.sent, m)
	if s.sends == s.failAt || (s.failWhen != nil && s.failWhen(prev, m)) {
		return errStreamGone
	}
	return nil
}

func (s *scriptedStream) Recv() (*upv1.CpMessage, error) {
	select {
	case m, ok := <-s.msgs:
		if !ok {
			return nil, io.EOF
		}
		return m, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

func gen(v uint64) *upv1.Generation { return &upv1.Generation{Value: v} }

// The CP script: Welcome, an empty full sync, a live Apply of one
// entity, a heartbeat, an audit request, then the stream closes. The
// agent answers with seven sends in a fixed order: Hello, status,
// SyncAck, status, the entity's status, status (UPS-15: a live batch
// is reported), audit report. The CP's heartbeat is not answered: the
// Welcome names no interval, so the agent sends none of its own.
func cpScript() []*upv1.CpMessage {
	return []*upv1.CpMessage{
		{Kind: &upv1.CpMessage_Welcome{Welcome: &upv1.Welcome{CpInstance: "shard-test", AssociationEpoch: 1, FullSync: true}}},
		{Kind: &upv1.CpMessage_SyncBegin{SyncBegin: &upv1.SyncBegin{Generation: gen(1)}}},
		{Kind: &upv1.CpMessage_SyncEnd{SyncEnd: &upv1.SyncEnd{Generation: gen(1)}}},
		{Kind: &upv1.CpMessage_Apply{Apply: &upv1.Apply{Generation: gen(2), Upserts: []*upv1.Entity{
			{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "vrf-1"}}}}}}},
		{Kind: &upv1.CpMessage_Heartbeat{Heartbeat: &upv1.Heartbeat{}}},
		{Kind: &upv1.CpMessage_Action{Action: &upv1.Action{Id: "noop"}}},
		{Kind: &upv1.CpMessage_AuditRequest{AuditRequest: &upv1.AuditRequest{}}},
	}
}

func runScript(t *testing.T, a *Agent, failAt int, script []*upv1.CpMessage) (*scriptedStream, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	st := &scriptedStream{ctx: ctx, msgs: make(chan *upv1.CpMessage, len(script)), failAt: failAt}
	for _, m := range script {
		st.msgs <- m
	}
	close(st.msgs)
	done := make(chan error, 1)
	go func() { done <- a.serve(st) }()
	// The guard catches a hang, not slowness: the mirror's synced
	// writes took over 5 s under make ci's parallel packages.
	select {
	case err := <-done:
		return st, err
	case <-time.After(30 * time.Second):
		t.Fatal("serve did not return")
		return nil, nil
	}
}

func TestServeAnswersTheScriptAndEndsWithTheStreamClose(t *testing.T) {
	a := New(slog.Default(), "node-1", "up-lab-1", NewMock(), testMirror(t))
	st, err := runScript(t, a, 0, cpScript())
	if !errors.Is(err, io.EOF) {
		t.Fatalf("serve ended with %v, want the stream's EOF", err)
	}
	kinds := []string{}
	for _, m := range st.sent {
		switch m.GetKind().(type) {
		case *upv1.UpMessage_Hello:
			kinds = append(kinds, "hello")
		case *upv1.UpMessage_StatusReport:
			kinds = append(kinds, "status")
		case *upv1.UpMessage_SyncAck:
			kinds = append(kinds, "syncack")
		case *upv1.UpMessage_EntityStatus:
			kinds = append(kinds, "entity")
		case *upv1.UpMessage_Heartbeat:
			kinds = append(kinds, "heartbeat")
		case *upv1.UpMessage_AuditReport:
			kinds = append(kinds, "audit")
		}
	}
	// The live batch is acked (ADR 0010's window) after its entity's
	// status and before the report.
	want := []string{"hello", "status", "syncack", "status", "entity", "syncack", "status", "audit"}
	if len(kinds) != len(want) {
		t.Fatalf("sent %v, want %v", kinds, want)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("sent %v, want %v", kinds, want)
		}
	}
	// The live batch's generation is the applied one once it is in,
	// and the report after it says so.
	if a.AppliedGeneration() != 2 {
		t.Fatalf("applied %d after the live batch", a.AppliedGeneration())
	}
	if st.sent[5].GetSyncAck().GetGeneration().GetValue() != 2 || st.sent[5].GetSyncAck().GetApplied() != 1 {
		t.Fatalf("the live batch's ack: %v", st.sent[5])
	}
	if st.sent[6].GetStatusReport().GetAppliedGeneration().GetValue() != 2 {
		t.Fatalf("the report after the live batch: %v", st.sent[6])
	}
}

// Every send in the handler can be the one that finds the stream gone,
// and each returns that error at once rather than carrying on with a
// dead association.
func TestServeReturnsTheFailedSendWhereverItHappens(t *testing.T) {
	for failAt := 1; failAt <= 8; failAt++ {
		a := New(slog.Default(), "node-1", "up-lab-1", NewMock(), testMirror(t))
		st, err := runScript(t, a, failAt, cpScript())
		if failAt == 5 {
			// An entity's status is best effort: the batch's ack and
			// report (sends 6 and 7) and the audit carry the truth, so
			// a lost EntityStatus does not end the association.
			if !errors.Is(err, io.EOF) || st.sends != 8 {
				t.Fatalf("send %d failing: serve ended with %v after %d sends", failAt, err, st.sends)
			}
			continue
		}
		if !errors.Is(err, errStreamGone) {
			t.Fatalf("send %d failing: serve ended with %v", failAt, err)
		}
		if st.sends != failAt {
			t.Fatalf("send %d failing: the agent went on to send %d messages", failAt, st.sends)
		}
	}
}

// runOpen serves a stream the CP keeps open and silent, so what the
// agent queued is the only thing it can do: with runScript's empty
// script the stream's EOF raced the queued work in the loop's select.
func runOpen(t *testing.T, a *Agent, failAt int) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	st := &scriptedStream{ctx: ctx, msgs: make(chan *upv1.CpMessage), failAt: failAt}
	done := make(chan error, 1)
	go func() { done <- a.serve(st) }()
	select {
	case err := <-done:
		return err
	case <-time.After(30 * time.Second):
		t.Fatal("serve did not return")
		return nil
	}
}

func TestServeSendsARequestedStatusAndStopsIfThatFails(t *testing.T) {
	a := New(slog.Default(), "node-1", "up-lab-1", NewMock(), testMirror(t))
	a.RequestStatus()
	a.RequestStatus() // coalesces: one slot
	// Hello is send 1; the requested status is send 2 and fails.
	err := runOpen(t, a, 2)
	if !errors.Is(err, errStreamGone) {
		t.Fatalf("serve ended with %v", err)
	}
}

func TestServeRefusesAStaleAssociationEpoch(t *testing.T) {
	a := New(slog.Default(), "node-1", "up-lab-1", NewMock(), testMirror(t))
	a.epoch = 5
	_, err := runScript(t, a, 0, cpScript()[:1])
	if err == nil || err.Error() != "stale association epoch 1 < 5" {
		t.Fatalf("serve ended with %v", err)
	}
}

// A retry that converges a pending entity reports (UPS-15) and the
// association ends with the send error when that report finds the
// stream gone, as every other send does. The stream stays open after
// the script so the retry tick, not the stream's close, is what moves.
func TestServeReturnsTheFailedSendAfterARetryConverges(t *testing.T) {
	a := New(slog.Default(), "node-1", "up-lab-1", &dependentMock{Mock: NewMock()}, testMirror(t))
	a.RetryInterval = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	// The AC is refused until the vrf lands; the retry converges it
	// and the report right after its OK status is the send that fails.
	// By shape, not by position: a retry tick that fires between the
	// two batches on a slow runner adds no send but could reorder none
	// the less, and the ratchet cannot live with a coin flip (ADR 0027).
	st := &scriptedStream{ctx: ctx, msgs: make(chan *upv1.CpMessage, 8), failWhen: func(prev, m *upv1.UpMessage) bool {
		return m.GetStatusReport() != nil && prev.GetEntityStatus().GetEntityId() == "ac-1" &&
			prev.GetEntityStatus().GetResult() == upv1.ApplyResult_APPLY_RESULT_OK
	}}
	for _, m := range []*upv1.CpMessage{
		{Kind: &upv1.CpMessage_Welcome{Welcome: &upv1.Welcome{CpInstance: "shard-test", AssociationEpoch: 1, FullSync: true}}},
		{Kind: &upv1.CpMessage_SyncBegin{SyncBegin: &upv1.SyncBegin{Generation: gen(1)}}},
		{Kind: &upv1.CpMessage_SyncEnd{SyncEnd: &upv1.SyncEnd{Generation: gen(1)}}},
		{Kind: &upv1.CpMessage_Apply{Apply: &upv1.Apply{Generation: gen(2), Upserts: []*upv1.Entity{
			{Kind: &upv1.Entity_AttachmentCircuit{AttachmentCircuit: &upv1.AttachmentCircuit{Id: "ac-1",
				Transport: &upv1.AttachmentCircuit_Vlan{Vlan: &upv1.VlanTransport{Port: "access0", OuterVlan: 100}}, Enabled: true}}}}}}},
		{Kind: &upv1.CpMessage_Apply{Apply: &upv1.Apply{Generation: gen(3), Upserts: []*upv1.Entity{
			{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "vrf-1"}}}}}}},
	} {
		st.msgs <- m
	}
	done := make(chan error, 1)
	go func() { done <- a.serve(st) }()
	select {
	case err := <-done:
		if !errors.Is(err, errStreamGone) {
			t.Fatalf("serve ended with %v, want the failed report after the retry", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return")
	}
	sent := st.sentCopy()
	// The live batches are reported with their generation applied,
	// each on its own or both in one report when the second was
	// already waiting (one flush covers both); nothing is left pending
	// after the retry, so its report carries the mirror's generation as
	// the applied one. Reports are picked by shape, so an extra one
	// from a retry tick between the batches changes nothing.
	var reports []*upv1.StatusReport
	for _, m := range sent {
		if r := m.GetStatusReport(); r != nil {
			reports = append(reports, r)
		}
	}
	if n := len(reports); n < 4 || reports[2].GetAppliedGeneration().GetValue() < 2 ||
		reports[len(reports)-2].GetAppliedGeneration().GetValue() != 3 {
		t.Fatalf("reports after the batches: %v", reports)
	}
	last := reports[len(reports)-1]
	if last.GetAppliedGeneration().GetValue() != 3 || last.GetMirrorGeneration().GetValue() != 3 {
		t.Fatalf("report after the retry converged: %v", last)
	}
}

// ADR 0113 point 5 (HOST-13): what the dataplane found its host to
// lack is in every status report, as the dataplane gave it.
func TestStatusCarriesWhatTheHostLacks(t *testing.T) {
	dp := NewMock()
	dp.HostFound = []string{"cpus-not-adaptive-tick", "siblings-not-isolated"}
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	st, err := runScript(t, a, 0, cpScript())
	if !errors.Is(err, io.EOF) {
		t.Fatalf("serve ended with %v", err)
	}
	reports := 0
	for _, m := range st.sent {
		r := m.GetStatusReport()
		if r == nil {
			continue
		}
		reports++
		if got := r.GetHostFindings(); len(got) != 2 || got[0] != "cpus-not-adaptive-tick" || got[1] != "siblings-not-isolated" {
			t.Fatalf("a report's findings: %v", got)
		}
	}
	if reports == 0 {
		t.Fatal("no status report was sent")
	}
	// A prepared host, and a dataplane that polls on no CPU: none.
	a = New(slog.Default(), "node-1", "up-lab-1", NewMock(), testMirror(t))
	st, _ = runScript(t, a, 0, cpScript())
	for _, m := range st.sent {
		if r := m.GetStatusReport(); r != nil && len(r.GetHostFindings()) != 0 {
			t.Fatalf("findings from a mock with none: %v", r.GetHostFindings())
		}
	}
}
