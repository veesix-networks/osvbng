// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"errors"
	"log/slog"
	"net"
	"strings"
	"testing"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/logging"
)

// The model's bfd-state enumeration names every state rfc5880 4.1 has,
// and a state this build does not know is not reported.
func TestBfdStatesAreNamedAsTheModelNamesThem(t *testing.T) {
	for s, want := range map[upv1.BfdStatus_State]string{
		upv1.BfdStatus_STATE_ADMIN_DOWN:  "ADMIN_DOWN",
		upv1.BfdStatus_STATE_DOWN:        "DOWN",
		upv1.BfdStatus_STATE_INIT:        "INIT",
		upv1.BfdStatus_STATE_UP:          "UP",
		upv1.BfdStatus_STATE_UNSPECIFIED: "",
	} {
		if got := bfdState(s); got != want {
			t.Errorf("%v is %q, want %q", s, got, want)
		}
	}
}

// The depth a class may fill is read before the frame is queued, and
// other streams queue between the two: a queue that filled in between
// drops the frame and counts it, and never blocks the stream. The
// state is made here as that moment leaves it, a queue with less room
// than its class was read to have.
func TestAPuntQueueThatFilledBetweenTheReadAndTheSendDrops(t *testing.T) {
	w := &PuntWorkers{sample: logging.NewSampler(slog.Default()), shards: []chan punt{make(chan punt, 1)}}
	for i := range w.room {
		w.room[i] = 4
	}
	w.Handle("up-1", &cpriv1.UpFrame{PuntClass: cpriv1.PuntClass_PUNT_CLASS_ENDING})
	w.Handle("up-1", &cpriv1.UpFrame{PuntClass: cpriv1.PuntClass_PUNT_CLASS_ENDING})
	if n := w.Drops()["punt queue full: ending"]; n != 1 || len(w.shards[0]) != 1 {
		t.Fatalf("dropped %d, queued %d", n, len(w.shards[0]))
	}
}

// ADR 0060 point 4 with ADR 0124 point 4: a scheduler an AAA answer
// names needs a rate, the answer's own or the downstream-rate of the
// service profile the session will have, which is the subscriber
// profile's when the answer names none.
func TestAnAaaSchedulerTakesItsRateFromTheSubscriberProfilesService(t *testing.T) {
	v := &profilesView{
		schedulers: map[string]bool{"gold": true},
		service:    map[string]string{"homes": "shaped", "offices": "flat"},
		services:   map[string]serviceProfile{"shaped": {downstreamRate: 10_000_000}, "flat": {}},
	}
	if err := v.refuseAaaQos("homes", &AuthResult{DownstreamScheduler: "gold"}); err != nil {
		t.Fatalf("a scheduler under a subscriber profile whose service has a rate: %v", err)
	}
	err := v.refuseAaaQos("offices", &AuthResult{DownstreamScheduler: "gold"})
	if err == nil || !strings.Contains(err.Error(), "service profile flat has no downstream-rate and the provider sent none") {
		t.Fatalf("a scheduler with no rate anywhere: %v", err)
	}
	if err := v.refuseAaaQos("offices", &AuthResult{DownstreamScheduler: "gold", DownstreamRateBps: 5_000_000}); err != nil {
		t.Fatalf("a scheduler with the answer's own rate: %v", err)
	}
}

// ADR 0099 point 5: what the punt workers refused is in the drops list
// under each class's reason.
func TestPuntDropsAreInTheDropsList(t *testing.T) {
	sr := newStateRig(t)
	if err := sr.comp.AddProviders(sr.p.StatisticsProvider()); err != nil {
		t.Fatal(err)
	}
	w := NewPuntWorkers(slog.Default(), func(string, *cpriv1.UpFrame) {}, 1, 1)
	sr.p.CountPuntDrops(w)
	w.Handle("up-1", &cpriv1.UpFrame{PuntClass: cpriv1.PuntClass_PUNT_CLASS_NEW})
	w.Handle("up-1", &cpriv1.UpFrame{PuntClass: cpriv1.PuntClass_PUNT_CLASS_NEW})
	at := "/subscriber-management/drops/drop[reason=punt queue full: new]/state/count"
	if got := sr.read(t, "/subscriber-management")(at); got != "1" {
		t.Fatalf("one new frame refused, the drops list holds %q", got)
	}
}

// An ending the store refuses leaves its session on the index, and
// the next commit finds it again: a removed circuit's sessions, and
// the sessions of a circuit whose inner tag changed.
func TestAnEndingTheStoreRefusedIsFoundAgainAtTheNextCommit(t *testing.T) {
	refused := errors.New("journal full")

	r := newRig(t)
	f := r.frame("ac-1")
	adm, _ := f.Admit("ac-1/aa", "02:00:00:00:00:01", Evidence{}, Credentials{})
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, noFill); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test", Acknowledge: []config.Impact{config.EntityDisruptive}}, func(tree *config.Tree) error {
		return tree.Delete(config.MustParsePath("/access/circuits/circuit[id=ac-1]"))
	}); err != nil {
		t.Fatal(err)
	}
	r.store.err = refused
	r.p.OnCommitted(bus.Event{})
	if _, ok := r.p.ref(SessionID("ac-1/aa")); !ok {
		t.Fatal("a session whose ending was refused left the index")
	}
	r.store.err = nil
	r.p.OnCommitted(bus.Event{})
	if _, ok := r.p.ref(SessionID("ac-1/aa")); ok {
		t.Fatal("the session of a removed circuit survived the commit after")
	}

	r = newRig(t)
	r.innerTag(t, "ac-1", false)
	r.holdsLines("up1", "up2")
	exact := r.lineUp(t, "ac-1", 7, 10)
	r.innerTag(t, "ac-1", true)
	r.store.err = refused
	r.p.OnCommitted(bus.Event{})
	if _, held := r.p.sessions[SessionID(exact)]; !held {
		t.Fatal("a session whose ending was refused left the index")
	}
	r.store.err = nil
	r.p.OnCommitted(bus.Event{})
	if _, held := r.p.sessions[SessionID(exact)]; held {
		t.Fatal("the session under the old name survived the commit after")
	}
}

// AIV-9: a session stored under a key no frame finds is withdrawn at
// the restore. One the store refuses to withdraw is kept, not counted,
// and the restore goes on.
func TestARestoreKeepsAMovedSessionTheStoreWillNotWithdraw(t *testing.T) {
	r := newRig(t)
	r.innerTag(t, "ac-1", true)
	r.holdsLines("up1", "up2")
	old := "ac-1/" + lineMAC
	sc := &journalv1.SessionContext{SubscriberKey: old, Circuit: "ac-1", MacAddress: lineMAC, AccessProtocol: "IPOE", OuterVlan: 200, InnerVlan: 11}
	if _, err := r.j.Append(&journalv1.Record{Kind: journalv1.Kind_KIND_SESSION_CONTEXT, Key: SessionID(old), Body: &journalv1.Record_SessionContext{SessionContext: sc}}); err != nil {
		t.Fatal(err)
	}
	r2 := rigOver(t, r.ds, r.j, r.redis.Addr())
	r2.store.has = map[string]bool{SessionID(old): true}
	r2.store.err = errors.New("journal full")
	if _, withdrawn, err := r2.p.Restore(); err != nil || withdrawn != 0 {
		t.Fatalf("withdrawn %d, %v", withdrawn, err)
	}
	if _, held := r2.p.sessions[SessionID(old)]; !held {
		t.Fatal("the session the store would not withdraw left the index")
	}
}
