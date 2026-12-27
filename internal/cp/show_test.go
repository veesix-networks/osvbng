// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cp

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// RT-14 at the CP: a group's detail (a 6.9.22 prefix condition) is in
// the status line the lab reads, after its condition.
func TestSrgSummaryCarriesTheDetail(t *testing.T) {
	got := srgSummary([]*upv1.SrgStatus{
		{SrgId: "srg-1", OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE, Condition: upv1.SrgStatus_CONDITION_UP},
		{SrgId: "srg-2", OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_BACKUP, Condition: upv1.SrgStatus_CONDITION_ERROR,
			Detail: "prefix 10.1.1.0/24: no bgp process (TR-459 6.9.22 0x9)"},
	})
	if got != "srg-1=ACTIVE/UP srg-2=BACKUP/ERROR(prefix 10.1.1.0/24: no bgp process (TR-459 6.9.22 0x9))" {
		t.Fatal(got)
	}
}

// ADR 0038 point 8 and ADR 0044 point 5 at the server: a show reaches
// the UP's stream with an id, the UP's reply with that id is the
// answer, the driver's refusal is the error, and an unknown show, a UP
// that is not associated, a full queue and a UP that never answers are
// errors; the dataplane's kinds ride the same query.
func TestShowRoundTrip(t *testing.T) {
	s, err := NewServer(slog.Default(), "shard-test", newJournal(t))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := s.Show(ctx, "bgp-summary", "up-1", ""); err == nil || !strings.Contains(err.Error(), "not associated") {
		t.Fatalf("not associated: %v", err)
	}
	if _, err := s.Show(ctx, "rip-routes", "up-1", ""); err == nil || !strings.Contains(err.Error(), "unknown show") {
		t.Fatalf("unknown show: %v", err)
	}
	sctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st := &recordingStream{ctx: sctx, cancel: cancel, done: make(chan struct{}),
		in: make(chan *upv1.UpMessage, 8), out: make(chan *upv1.CpMessage, 256)}
	st.in <- &upv1.UpMessage{Kind: &upv1.UpMessage_Hello{Hello: &upv1.Hello{NodeId: "node-1", LogicalUpId: "up-1", StateEpoch: 1, Capabilities: advertising()}}}
	go func() { s.Associate(st); close(st.done) }()
	// The UP side: answer every show, the second with the stack's
	// refusal, and a reply for an id nobody waits for.
	go func() {
		n := 0
		for m := range st.out {
			q := m.GetRoutingShow()
			if q == nil {
				continue
			}
			n++
			reply := &upv1.RoutingShowReply{Id: q.GetId(), Json: `{"kind":"` + q.GetKind().String() + `","vrf":"` + q.GetInstanceId() + `"}`}
			if n == 2 {
				reply = &upv1.RoutingShowReply{Id: q.GetId(), Error: "vtysh: bgpd is not running"}
			}
			if n == 3 {
				continue // never answered
			}
			st.in <- &upv1.UpMessage{Kind: &upv1.UpMessage_RoutingShow{RoutingShow: &upv1.RoutingShowReply{Id: "stale"}}}
			st.in <- &upv1.UpMessage{Kind: &upv1.UpMessage_RoutingShow{RoutingShow: reply}}
		}
	}()
	var out string
	// The waits of this test bound how long an association may take to
	// come up or end, not what it does. Thirty seconds: the test takes
	// a quarter of a second alone, and the five these waits had ran
	// out once on the dev box behind a release cycle's last suites,
	// where an association writes its epoch to the journal before its
	// loop starts (run 48941184140).
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if out, err = s.Show(ctx, "ospf-neighbors", "up-1", "internet"); err == nil {
			break
		}
	}
	if err != nil || out != `{"kind":"KIND_OSPF_NEIGHBORS","vrf":"internet"}` {
		t.Fatalf("answer %q %v", out, err)
	}
	if _, err := s.Show(ctx, "bgp-summary", "up-1", ""); err == nil || !strings.Contains(err.Error(), "bgpd is not running") {
		t.Fatalf("refusal: %v", err)
	}
	tctx, tcancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer tcancel()
	if _, err := s.Show(tctx, "bgp-neighbors", "up-1", ""); err == nil || !strings.Contains(err.Error(), "did not answer") {
		t.Fatalf("silence: %v", err)
	}
	// A dataplane kind (ADR 0044 point 5) travels the same query, the
	// UP decides who answers it.
	for _, show := range []string{"srg", "pppoe-sessions", "pppoe-groups", "errors", "punt"} {
		kind := Shows[show]
		if out, err := s.Show(ctx, show, "up-1", ""); err != nil || out != `{"kind":"`+kind.String()+`","vrf":""}` {
			t.Fatalf("%s: %q %v", show, out, err)
		}
	}

	// A full queue refuses at once.
	s.mu.Lock()
	a := s.assoc["up-1"]
	s.mu.Unlock()
	blocked := &association{routingShows: make(chan *upv1.RoutingShowQuery)}
	s.mu.Lock()
	s.assoc["up-1"] = blocked
	s.mu.Unlock()
	if _, err := s.Show(ctx, "bgp-summary", "up-1", ""); err == nil || !strings.Contains(err.Error(), "full") {
		t.Fatalf("full: %v", err)
	}
	s.mu.Lock()
	s.assoc["up-1"] = a
	s.mu.Unlock()
	cancel()
	<-st.done

	// A duplicate reply for a waiter already answered never blocks the
	// association's receive loop.
	ch := make(chan *upv1.RoutingShowReply, 1)
	ch <- &upv1.RoutingShowReply{}
	s.mu.Lock()
	s.shows["dup"] = ch
	s.mu.Unlock()
	s.showAnswered(&upv1.RoutingShowReply{Id: "dup"})

	// The stream gone under the send ends the association.
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	st2 := &recordingStream{ctx: ctx2, cancel: cancel2, done: make(chan struct{}),
		in: make(chan *upv1.UpMessage, 8), out: make(chan *upv1.CpMessage, 256), failShow: true}
	st2.in <- &upv1.UpMessage{Kind: &upv1.UpMessage_Hello{Hello: &upv1.Hello{NodeId: "node-1", LogicalUpId: "up-1", StateEpoch: 1, Capabilities: advertising()}}}
	errs := make(chan error, 1)
	go func() { errs <- s.Associate(st2); close(st2.done) }()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		sctx, scancel := context.WithTimeout(ctx, 50*time.Millisecond)
		_, err := s.Show(sctx, "bgp-summary", "up-1", "")
		scancel()
		if err != nil && strings.Contains(err.Error(), "did not answer") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the show was never queued")
		}
	}
	select {
	case err := <-errs:
		if err == nil || !strings.Contains(err.Error(), "stream gone") {
			t.Fatalf("association ended with %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("a failed show send did not end the association")
	}
}

// ADR 0134 at the server: a UP's load is asked as a show and answered
// in the reply's own member, and a UP that is not associated is the
// error it is for any show.
func TestLoadIsAskedOfTheUPAsAShow(t *testing.T) {
	s, err := NewServer(slog.Default(), "shard-test", newJournal(t))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := s.Load(ctx, "up-1"); err == nil || !strings.Contains(err.Error(), "not associated") {
		t.Fatalf("not associated: %v", err)
	}
	sctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st := &recordingStream{ctx: sctx, cancel: cancel, done: make(chan struct{}),
		in: make(chan *upv1.UpMessage, 8), out: make(chan *upv1.CpMessage, 256)}
	st.in <- &upv1.UpMessage{Kind: &upv1.UpMessage_Hello{Hello: &upv1.Hello{NodeId: "node-1", LogicalUpId: "up-1", StateEpoch: 1, Capabilities: advertising()}}}
	go func() { s.Associate(st); close(st.done) }()
	go func() {
		for m := range st.out {
			if q := m.GetRoutingShow(); q != nil && q.GetKind() == upv1.RoutingShowQuery_KIND_LOAD {
				st.in <- &upv1.UpMessage{Kind: &upv1.UpMessage_RoutingShow{RoutingShow: &upv1.RoutingShowReply{Id: q.GetId(),
					Load: &upv1.DataplaneLoad{Workers: []*upv1.WorkerLoad{{Index: 0, Cpu: 3}}}}}}
			}
		}
	}()
	var load *upv1.DataplaneLoad
	// As in TestShowRoundTrip: the wait bounds how long the association
	// may take to come up, not what it does.
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if load, err = s.Load(ctx, "up-1"); err == nil {
			break
		}
	}
	if err != nil || len(load.GetWorkers()) != 1 || load.GetWorkers()[0].GetCpu() != 3 {
		t.Fatalf("the load: %v %v", load, err)
	}
}
