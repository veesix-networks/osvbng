// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

func vrfEntity(id string) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: id}}}
}

// A group of live batches shares one flush (vbng #287) and is answered
// in the order the batches came: each batch's statuses, then its ack,
// then one report carrying the last generation, which the mirror holds
// as the applied one for the next Hello.
func TestLiveGroupAnswersEachBatchInOrderAfterOneFlush(t *testing.T) {
	m := testMirror(t)
	a := New(slog.Default(), "node-1", "up-lab-1", NewMock(), m)
	st := &scriptedStream{ctx: context.Background()}
	group := []*upv1.Apply{
		{Generation: gen(2), Upserts: []*upv1.Entity{vrfEntity("vrf-1"), vrfEntity("vrf-2")}},
		{Generation: gen(3), Deletions: []*upv1.Deletion{{EntityType: "vrf", EntityId: "vrf-1"}}},
		{Generation: gen(4), Upserts: []*upv1.Entity{vrfEntity("vrf-3")}},
	}
	live := newLiveAcks(a)
	live.add(a.applyLive(st, group))
	live.settle(st)
	if live.err != nil {
		t.Fatal(live.err)
	}
	var shape []string
	for _, s := range st.sentCopy() {
		switch {
		case s.GetEntityStatus() != nil:
			shape = append(shape, "status:"+s.GetEntityStatus().GetEntityId())
		case s.GetSyncAck() != nil:
			shape = append(shape, fmt.Sprintf("ack:%d", s.GetSyncAck().GetGeneration().GetValue()))
		case s.GetStatusReport() != nil:
			shape = append(shape, fmt.Sprintf("report:%d", s.GetStatusReport().GetAppliedGeneration().GetValue()))
		}
	}
	want := []string{"status:vrf-1", "status:vrf-2", "ack:2", "ack:3", "status:vrf-3", "ack:4", "report:4"}
	if len(shape) != len(want) {
		t.Fatalf("sends %v, want %v", shape, want)
	}
	for i := range want {
		if shape[i] != want[i] {
			t.Fatalf("sends %v, want %v", shape, want)
		}
	}
	if got := m.Applied(); got != 4 {
		t.Fatalf("mirror applied generation %d, want 4", got)
	}
	recs, _, _ := m.List()
	if len(recs) != 2 {
		t.Fatalf("mirror holds %d records, want vrf-2 and vrf-3", len(recs))
	}
}

// A batch with a group in it is reported before its flush, with the
// generation that is durable then, and answered after it as any other.
func TestAGroupsStateIsReportedBeforeTheDisk(t *testing.T) {
	dp := NewMock()
	dp.SetSrgStatuses([]*upv1.SrgStatus{{SrgId: "srg-1", OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE}})
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	st := &scriptedStream{ctx: context.Background()}
	live := newLiveAcks(a)
	srg := &upv1.Entity{Kind: &upv1.Entity_Srg{Srg: &upv1.Srg{Id: "srg-1", RequestedState: upv1.Srg_REQUESTED_STATE_ACTIVE}}}
	g := a.applyLive(st, []*upv1.Apply{{Generation: gen(2), Upserts: []*upv1.Entity{srg}}})
	sent := st.sentCopy()
	if len(sent) != 1 || sent[0].GetStatusReport() == nil {
		t.Fatalf("before the flush: %v, want one report", sent)
	}
	r := sent[0].GetStatusReport()
	if r.GetAppliedGeneration().GetValue() != 0 || len(r.GetSrgs()) != 1 ||
		r.GetSrgs()[0].GetOperationalState() != upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE {
		t.Fatalf("the report before the flush: %v", r)
	}
	live.add(g)
	live.settle(st)
	if live.err != nil {
		t.Fatal(live.err)
	}
	last := st.sentCopy()
	if got := last[len(last)-1].GetStatusReport().GetAppliedGeneration().GetValue(); got != 2 {
		t.Fatalf("the report after the flush has generation %d, want 2", got)
	}
}

// A refused ack ends the group's answer with the send error; what the
// group applied stays applied and durable.
func TestLiveGroupReturnsAFailedAck(t *testing.T) {
	m := testMirror(t)
	a := New(slog.Default(), "node-1", "up-lab-1", NewMock(), m)
	st := &scriptedStream{ctx: context.Background(), failWhen: func(_, s *upv1.UpMessage) bool { return s.GetSyncAck() != nil }}
	live := newLiveAcks(a)
	live.add(a.applyLive(st, []*upv1.Apply{{Generation: gen(2), Upserts: []*upv1.Entity{vrfEntity("vrf-1")}}}))
	live.settle(st)
	if !errors.Is(live.err, errStreamGone) {
		t.Fatalf("settle recorded %v, want the failed ack", live.err)
	}
	if m.Applied() != 2 {
		t.Fatalf("mirror applied generation %d, want 2", m.Applied())
	}
}

// Through serve: an ack that cannot be sent when its flush returns
// ends serve with the send error at the loop's next turn, with no
// other message to wait for.
func TestServeEndsOnAFailedAckWhenItsFlushReturns(t *testing.T) {
	a := New(slog.Default(), "node-1", "up-lab-1", NewMock(), testMirror(t))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	st := &scriptedStream{ctx: ctx, msgs: make(chan *upv1.CpMessage, 2),
		failWhen: func(_, s *upv1.UpMessage) bool { return s.GetSyncAck() != nil }}
	st.msgs <- welcome()
	st.msgs <- applyMsg(2, []*upv1.Entity{vrfEntity("vrf-1")})
	done := make(chan error, 1)
	go func() { done <- a.serve(st) }()
	select {
	case err := <-done:
		if !errors.Is(err, errStreamGone) {
			t.Fatalf("serve ended with %v, want the failed ack", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return")
	}
}

// vbng #350: a batch read while a flush is in flight reaches the
// dataplane at once, not when the disk answers, and is acknowledged
// only by a flush of its own, after the batches the running flush
// covers. The running flush is held here by the test, which completes
// it by hand.
func TestBatchBehindARunningFlushIsProgrammedAtOnceAndAckedAfterIt(t *testing.T) {
	dp := NewMock()
	a := New(slog.Default(), "node-1", "up-lab-1", dp, testMirror(t))
	st := &scriptedStream{ctx: context.Background()}
	live := newLiveAcks(a)
	first := a.applyLive(st, []*upv1.Apply{{Generation: gen(2), Upserts: []*upv1.Entity{vrfEntity("vrf-1")}}})
	// As start does, with the fsync still running.
	live.inflight = true
	live.add(a.applyLive(st, []*upv1.Apply{{Generation: gen(3), Upserts: []*upv1.Entity{vrfEntity("vrf-2")}}}))
	if !dp.Has("vrf", "vrf-2") {
		t.Fatal("the batch behind the running flush is not in the dataplane")
	}
	for _, s := range st.sentCopy() {
		if s.GetSyncAck() != nil {
			t.Fatalf("an ack left before any flush returned: %v", s)
		}
	}
	live.done <- first
	live.settle(st)
	if live.err != nil {
		t.Fatal(live.err)
	}
	var acks []uint64
	for _, s := range st.sentCopy() {
		if ack := s.GetSyncAck(); ack != nil {
			acks = append(acks, ack.GetGeneration().GetValue())
		}
	}
	if len(acks) != 2 || acks[0] != 2 || acks[1] != 3 {
		t.Fatalf("acks %v, want 2 then 3", acks)
	}
	if a.AppliedGeneration() != 3 {
		t.Fatalf("applied generation %d, want 3", a.AppliedGeneration())
	}
}

// Through serve: live batches waiting behind each other are answered
// in order whether or not they were grouped, a message read while
// gathering is handled after the group's answer, and a stream that
// ends behind the batches ends serve once they are answered.
func TestServeAnswersWaitingBatchesThenTheHeldMessage(t *testing.T) {
	a := New(slog.Default(), "node-1", "up-lab-1", NewMock(), testMirror(t))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	script := []*upv1.CpMessage{
		welcome(),
		applyMsg(2, []*upv1.Entity{vrfEntity("vrf-1")}),
		applyMsg(3, []*upv1.Entity{vrfEntity("vrf-2")}),
		applyMsg(4, nil, &upv1.Deletion{EntityType: "vrf", EntityId: "vrf-1"}),
		{Kind: &upv1.CpMessage_AuditRequest{AuditRequest: &upv1.AuditRequest{}}},
		applyMsg(5, []*upv1.Entity{vrfEntity("vrf-3")}),
	}
	st := &scriptedStream{ctx: ctx, msgs: make(chan *upv1.CpMessage, len(script))}
	for _, m := range script {
		st.msgs <- m
	}
	close(st.msgs)
	done := make(chan error, 1)
	go func() { done <- a.serve(st) }()
	select {
	case err := <-done:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("serve ended with %v, want the stream's end", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return")
	}
	var acks []uint64
	auditAfter := -1
	for _, s := range st.sentCopy() {
		if ack := s.GetSyncAck(); ack != nil {
			acks = append(acks, ack.GetGeneration().GetValue())
		}
		if s.GetAuditReport() != nil {
			auditAfter = len(acks)
		}
	}
	if len(acks) != 4 || acks[0] != 2 || acks[1] != 3 || acks[2] != 4 || acks[3] != 5 {
		t.Fatalf("acks %v, want 2 3 4 5 in order", acks)
	}
	if auditAfter != 3 {
		t.Fatalf("audit report after %d acks, want after the batches before it", auditAfter)
	}
	if a.AppliedGeneration() != 5 {
		t.Fatalf("applied generation %d, want 5", a.AppliedGeneration())
	}
}
