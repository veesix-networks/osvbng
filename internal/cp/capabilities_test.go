// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cp

import (
	"context"
	"log/slog"
	"testing"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
)

// TR-459 R-29, ADR 0032 point 5: what a UP advertised in its Hello is
// kept for the life of its association and gone with it, so a
// frontend gating an admission asks the live answer; and ADR 0032
// point 4: every SessionEvent the UP reports is published on the bus
// keyed by the reporting UP, as it arrived, for the pipeline to judge
// against placement.
func TestCapabilitiesAreKeptPerAssociation(t *testing.T) {
	s, err := NewServer(slog.Default(), "shard-test", newJournal(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Capabilities("up-1"); ok {
		t.Fatal("capabilities before any association")
	}
	b := bus.NewLocal(slog.Default(), 8)
	defer b.Close()
	events := make(chan bus.Event, 1)
	b.Subscribe(bus.TopicSessionEvents, func(ev bus.Event) { events <- ev })
	s.Bus = b

	ctx, cancel := context.WithCancel(context.Background())
	st := &recordingStream{ctx: ctx, cancel: cancel, done: make(chan struct{}),
		in: make(chan *upv1.UpMessage, 8), out: make(chan *upv1.CpMessage, 64)}
	st.in <- &upv1.UpMessage{Kind: &upv1.UpMessage_Hello{Hello: &upv1.Hello{NodeId: "node-1", LogicalUpId: "up-1", StateEpoch: 1,
		Capabilities: &upv1.Capabilities{Dataplane: "vpp/26.06", LcpEchoOffload: true}}}}
	go func() { s.Associate(st); close(st.done) }()
	for synced := false; !synced; {
		select {
		case m := <-st.out:
			synced = m.GetSyncEnd() != nil
		case <-time.After(30 * time.Second): // the epoch's fsync first, on a loaded disk
			t.Fatal("full sync never finished")
		}
	}
	caps, ok := s.Capabilities("up-1")
	if !ok || !caps.GetLcpEchoOffload() || caps.GetDataplane() != "vpp/26.06" {
		t.Fatalf("capabilities %v %v", caps, ok)
	}
	st.in <- &upv1.UpMessage{Kind: &upv1.UpMessage_SessionEvent{SessionEvent: &upv1.SessionEvent{
		SessionId: "sess-1", Type: upv1.SessionEvent_TYPE_KEEPALIVE_TIMEOUT, Detail: "3 missed"}}}
	select {
	case ev := <-events:
		e, _ := ev.Msg.(*upv1.SessionEvent)
		if ev.Key != "up-1" || e.GetSessionId() != "sess-1" || e.GetType() != upv1.SessionEvent_TYPE_KEEPALIVE_TIMEOUT {
			t.Fatalf("event %+v", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("session event not published")
	}
	// Without a bus the event is logged and dropped.
	s.Bus = nil
	st.in <- &upv1.UpMessage{Kind: &upv1.UpMessage_SessionEvent{SessionEvent: &upv1.SessionEvent{SessionId: "sess-2"}}}
	st.stop()
	if _, ok := s.Capabilities("up-1"); ok {
		t.Fatal("capabilities outlived the association")
	}
}

// ADR 0073 point 2, ADR 0087 point 2, rule 10: an L2tpSession is
// carried by the members of its tunnel group and by no other UP. It
// reaches a UP that holds the tunnel group's circuit and the group and
// advertises the LNS, and not one that lacks the circuit, the group or
// the technology.
func TestAnLnsSessionReachesTheMembersThatHoldItsTunnelGroupsCircuit(t *testing.T) {
	s, err := NewServer(slog.Default(), "shard-test", newJournal(t))
	if err != nil {
		t.Fatal(err)
	}
	lns, pppoe := upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2TP_LNS, upv1.AccessTechnology_ACCESS_TECHNOLOGY_PPPOE
	for up, c := range map[string]struct {
		techs    []upv1.AccessTechnology
		entities []*upv1.Entity
	}{
		"up-member":     {[]upv1.AccessTechnology{pppoe, lns}, []*upv1.Entity{tunnelGroupOn("ac-lns"), srgOn("g")}},
		"up-no-circuit": {[]upv1.AccessTechnology{pppoe, lns}, []*upv1.Entity{srgOn("g")}},
		"up-no-group":   {[]upv1.AccessTechnology{pppoe, lns}, []*upv1.Entity{tunnelGroupOn("ac-lns")}},
		"up-no-lns":     {[]upv1.AccessTechnology{pppoe}, []*upv1.Entity{tunnelGroupOn("ac-lns"), srgOn("g")}},
	} {
		if _, err := s.ApplyTo(up, c.entities, nil); err != nil {
			t.Fatal(err)
		}
		s.assoc[up] = &association{capabilities: &upv1.Capabilities{AccessTechnologies: c.techs}}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for up, want := range map[string]bool{"up-member": true, "up-no-circuit": false, "up-no-group": false, "up-no-lns": false} {
		if got := s.reachesLocked(up, entityKey{"l2tp_session", "s-1"}, lnsSessionOn("s-1", "ac-lns", "g")); got != want {
			t.Errorf("%s: reaches %v, want %v", up, got, want)
		}
	}
}

// session.proto, PppoeSession.handoff: "A session with a member is
// placed only on a UP that advertises what the member needs (for l2tp,
// ACCESS_TECHNOLOGY_L2TP_LAC)". The same session reaches a UP that
// advertises PPPoE alone before it has a member and not after; a UP
// that advertises both technologies gets it either way.
func TestASessionWithAHandoffMemberReachesOnlyAUpThatAdvertisesIt(t *testing.T) {
	s, err := NewServer(slog.Default(), "shard-test", newJournal(t))
	if err != nil {
		t.Fatal(err)
	}
	pppoe, lac := upv1.AccessTechnology_ACCESS_TECHNOLOGY_PPPOE, upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2TP_LAC
	s.assoc["up-pppoe"] = &association{capabilities: &upv1.Capabilities{AccessTechnologies: []upv1.AccessTechnology{pppoe}}}
	s.assoc["up-lac"] = &association{capabilities: &upv1.Capabilities{AccessTechnologies: []upv1.AccessTechnology{pppoe, lac}}}
	plain := &upv1.PppoeSession{Id: "sess-1"}
	bridged := &upv1.PppoeSession{Id: "sess-1", Handoff: &upv1.PppoeSession_L2Tp{L2Tp: &upv1.L2TpBridge{TunnelId: "tun-1"}}}
	k := entityKey{"pppoe_session", "sess-1"}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range []struct {
		up      string
		session *upv1.PppoeSession
		want    bool
	}{
		{"up-pppoe", plain, true},
		{"up-pppoe", bridged, false},
		{"up-lac", plain, true},
		{"up-lac", bridged, true},
	} {
		e := &upv1.Entity{Kind: &upv1.Entity_PppoeSession{PppoeSession: c.session}}
		if got := s.reachesLocked(c.up, k, e); got != c.want {
			t.Errorf("%s, member %v: reaches %v, want %v", c.up, c.session.GetL2Tp() != nil, got, c.want)
		}
	}
}
