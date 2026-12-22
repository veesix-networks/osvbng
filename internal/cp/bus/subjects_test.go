// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package bus

import (
	"fmt"
	"log/slog"
	"slices"
	"testing"
	"time"

	eventsv1 "github.com/veesix-networks/osvbng/gen/events/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// held subscribes a handler that blocks on its first event until
// release, and collects what every event says.
func held(t *testing.T, b *Local, topic string, says func(Event) string) (release func(), got func(n int) []string) {
	t.Helper()
	entered, gate, out := make(chan struct{}, 1), make(chan struct{}), make(chan string, 100000)
	first := true
	b.Subscribe(topic, func(ev Event) {
		if first {
			first = false
			entered <- struct{}{}
			<-gate
		}
		out <- says(ev)
	})
	b.Publish(Event{Topic: topic, Key: "first", Msg: &eventsv1.StateChanged{Path: "first"}})
	<-entered
	return func() { close(gate) }, func(n int) []string {
		t.Helper()
		var all []string
		for len(all) < n {
			select {
			case s := <-out:
				all = append(all, s)
			case <-time.After(5 * time.Second):
				t.Fatalf("%d of %d events delivered: %v", len(all), n, all)
			}
		}
		select {
		case s := <-out:
			t.Fatalf("one event more than %d: %s", n, s)
		case <-time.After(20 * time.Millisecond):
		}
		return all
	}
}

// #866: however many entries change while a subscriber is busy, each is
// told of once, and none is dropped at the queue's depth.
func TestStateChangedIsToldOncePerEntryAndNeverDropped(t *testing.T) {
	const entries = 5000
	b := NewLocal(slog.Default(), 4)
	defer b.Close()
	release, got := held(t, b, TopicStateChanged, func(ev Event) string { return ev.Msg.(*eventsv1.StateChanged).GetPath() })
	want := []string{"first"}
	for round := range 3 {
		for i := range entries {
			p := fmt.Sprintf("/entries/entry[id=%d]", i)
			b.Publish(StateChanged("c", p))
			if round == 0 {
				want = append(want, p)
			}
		}
	}
	release()
	if all := got(len(want)); !slices.Equal(all, want) {
		t.Fatal("the entries are not each told of once, in the order they changed")
	}
	if s := b.Stats(); s.Dropped != 0 || s.Published != 3*entries+1 {
		t.Fatalf("%+v", s)
	}
}

// A subscriber that was busy is handed the status each UP reported
// last, not the ones before it, an association's end included.
func TestUpStatusIsTheLastReportOfEachUserPlane(t *testing.T) {
	b := NewLocal(slog.Default(), 4)
	defer b.Close()
	release, got := held(t, b, TopicUpStatus, func(ev Event) string {
		r, ok := ev.Msg.(*upv1.StatusReport)
		switch {
		case !ok:
			return ev.Key
		case r == nil:
			return ev.Key + " gone"
		}
		return fmt.Sprintf("%s %d", ev.Key, r.GetDataplaneEpoch())
	})
	for epoch := range uint64(1000) {
		for _, up := range []string{"up1", "up2"} {
			b.Publish(Event{Topic: TopicUpStatus, Key: up, Msg: &upv1.StatusReport{DataplaneEpoch: epoch}})
		}
	}
	b.Publish(Event{Topic: TopicUpStatus, Key: "up2", Msg: (*upv1.StatusReport)(nil)})
	release()
	if all := got(3); !slices.Equal(all, []string{"first", "up1 999", "up2 gone"}) {
		t.Fatalf("delivered %v", all)
	}
}
