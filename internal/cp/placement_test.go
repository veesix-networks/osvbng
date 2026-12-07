// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cp

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/journal"
)

// recordingStream is an association driven by hand: the test feeds
// UpMessages and reads every CpMessage the CP sent.
type recordingStream struct {
	grpc.ServerStream
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	in     chan *upv1.UpMessage
	out    chan *upv1.CpMessage
	// failQuery makes the send of a StatsQuery fail, the stream gone
	// under the loop.
	failQuery bool
	// failShow does the same for a RoutingShowQuery, failAction for
	// an Action.
	failShow   bool
	failAction bool
}

// stop ends the association and waits for Associate to return, so the
// journal can be closed behind it.
func (r *recordingStream) stop() {
	r.cancel()
	<-r.done
}

func (r *recordingStream) Context() context.Context { return r.ctx }

func (r *recordingStream) Recv() (*upv1.UpMessage, error) {
	select {
	case m := <-r.in:
		return m, nil
	case <-r.ctx.Done():
		return nil, r.ctx.Err()
	}
}

func (r *recordingStream) Send(m *upv1.CpMessage) error {
	if r.failQuery && m.GetStatsQuery() != nil {
		return errors.New("stream gone")
	}
	if r.failShow && m.GetRoutingShow() != nil {
		return errors.New("stream gone")
	}
	if r.failAction && m.GetAction() != nil {
		return errors.New("stream gone")
	}
	// A stream whose reader stopped still ends with its context, as a
	// gRPC stream does.
	select {
	case r.out <- m:
		return nil
	case <-r.ctx.Done():
		return r.ctx.Err()
	}
}

// next returns the next apply the CP sent, nil when none arrives in
// time; syncs, welcomes and audit requests are skipped.
func (r *recordingStream) next(t *testing.T) *upv1.Apply {
	t.Helper()
	for {
		select {
		case m := <-r.out:
			if a := m.GetApply(); a != nil {
				return a
			}
		case <-time.After(300 * time.Millisecond):
			return nil
		}
	}
}

func srgPlacement(state upv1.Srg_RequestedState) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_Srg{Srg: &upv1.Srg{Id: "srg-1", RequestedState: state}}}
}

func associate(t *testing.T, s *Server, up string) *recordingStream {
	t.Helper()
	st, _ := associateWith(t, s, up, advertising())
	return st
}

// associateWith is associate with the Hello's capabilities chosen,
// returning the full sync's upserts as well.
func associateWith(t *testing.T, s *Server, up string, caps *upv1.Capabilities) (*recordingStream, []*upv1.Entity) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	st := &recordingStream{ctx: ctx, cancel: cancel, done: make(chan struct{}),
		in: make(chan *upv1.UpMessage, 8), out: make(chan *upv1.CpMessage, 64)}
	t.Cleanup(st.stop)
	st.in <- &upv1.UpMessage{Kind: &upv1.UpMessage_Hello{Hello: &upv1.Hello{NodeId: "node-" + up, LogicalUpId: up, StateEpoch: 1, Capabilities: caps}}}
	go func() { s.Associate(st); close(st.done) }()
	var synced []*upv1.Entity
	for {
		select {
		case m := <-st.out:
			if a := m.GetApply(); a != nil {
				synced = append(synced, a.GetUpserts()...)
			}
			if m.GetSyncEnd() != nil {
				return st, synced
			}
		case <-time.After(30 * time.Second): // the epoch's fsync first, on a loaded disk
			t.Fatal("full sync never finished")
		}
	}
}

// ADR 0032 point 5 and ADR 0036 point 6 as amended 2026-11-10 (SGA-6):
// a UP whose Hello names access technologies without a session's is
// not handed that session in its full sync nor in a live apply, while
// the rest of the shard reaches it; its next Hello with the technology
// (the agent re-associates on any capability change) carries it. A
// session entity naming no technology reaches every UP as before, and
// a Hello naming no technology at all (the agent's before its
// dataplane attaches) is handed everything.
func TestSyncWithholdsSessionsOfATechnologyTheHelloLacks(t *testing.T) {
	s, err := NewServer(slog.Default(), "shard-test", newJournal(t))
	if err != nil {
		t.Fatal(err)
	}
	ppp := &upv1.Entity{Kind: &upv1.Entity_PppoeSession{PppoeSession: &upv1.PppoeSession{Id: "p1", AcId: "ac-1"}}}
	nat := &upv1.Entity{Kind: &upv1.Entity_NatMapping{NatMapping: &upv1.NatMapping{Id: "n1"}}}
	if _, err := s.Apply([]*upv1.Entity{circuitOn("ac-1", "access0"), session("s1"), session("s0"), ppp, nat}, nil); err != nil {
		t.Fatal(err)
	}
	// A placement of the key on the UP wins over the shard-wide entity
	// whatever the Hello says (ADR 0028): the placer asserted it.
	if _, err := s.ApplyTo("up-1", []*upv1.Entity{session("s0")}, nil); err != nil {
		t.Fatal(err)
	}
	ids := func(es []*upv1.Entity) []string {
		var out []string
		for _, e := range es {
			_, id, _ := contract.EntityKey(e)
			out = append(out, id)
		}
		slices.Sort(out)
		return out
	}
	st, synced := associateWith(t, s, "up-1", nil)
	if got := ids(synced); !slices.Equal(got, []string{"ac-1", "n1", "p1", "s0", "s1"}) {
		t.Fatalf("synced to a hello naming no technology: %v", got)
	}
	st.stop()
	st, synced = associateWith(t, s, "up-1", &upv1.Capabilities{AccessTechnologies: []upv1.AccessTechnology{upv1.AccessTechnology_ACCESS_TECHNOLOGY_PPPOE}})
	if got := ids(synced); !slices.Equal(got, []string{"ac-1", "n1", "p1", "s0"}) {
		t.Fatalf("synced to a pppoe-only hello: %v", got)
	}
	if _, err := s.Apply([]*upv1.Entity{session("s2"), {Kind: &upv1.Entity_PppoeSession{PppoeSession: &upv1.PppoeSession{Id: "p2", AcId: "ac-1"}}}}, nil); err != nil {
		t.Fatal(err)
	}
	if a := st.next(t); a == nil || !slices.Equal(ids(a.GetUpserts()), []string{"p2"}) {
		t.Fatalf("live apply to a pppoe-only hello: %v", a)
	}
	st.stop()
	_, synced = associateWith(t, s, "up-1", advertising())
	if got := ids(synced); !slices.Equal(got, []string{"ac-1", "n1", "p1", "p2", "s0", "s1", "s2"}) {
		t.Fatalf("synced once ipoe is advertised: %v", got)
	}
}

// ADR 0028 placement on the wire: a placement shadows the shard-wide
// entity with the same key for that UP only, for upserts and for
// deletions, and the per-UP view the reconcilers diff against is
// exactly what was placed there.
func TestPlacementShadowsSharedEntities(t *testing.T) {
	dir := t.TempDir()
	j, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(slog.Default(), "shard-test", j)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyTo("up-1", []*upv1.Entity{srgPlacement(upv1.Srg_REQUESTED_STATE_ACTIVE)}, nil); err != nil {
		t.Fatal(err)
	}
	st1 := associate(t, s, "up-1")
	st2 := associate(t, s, "up-2")

	// Shared upsert of the shadowed key: up-2 gets it, up-1 does not;
	// the vrf in the same batch reaches both.
	vrf := &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "vrf-1"}}}
	if _, err := s.Apply([]*upv1.Entity{srgPlacement(upv1.Srg_REQUESTED_STATE_BACKUP), vrf}, nil); err != nil {
		t.Fatal(err)
	}
	if a := st1.next(t); a == nil || len(a.GetUpserts()) != 1 || a.GetUpserts()[0].GetVrf() == nil {
		t.Fatalf("up-1 apply %v, want the vrf only", a)
	}
	if a := st2.next(t); a == nil || len(a.GetUpserts()) != 2 {
		t.Fatalf("up-2 apply %v, want both", a)
	}
	if len(s.PlacedEntities("up-1")) != 1 || len(s.PlacedEntities("up-2")) != 0 || len(s.PlacedEntities("")) != 2 {
		t.Fatal("placed views wrong")
	}
	// The single-entity read (the access state provider's): a UP's own
	// placement first, the shared set behind it, false for neither.
	if e, ok := s.PlacedEntity("up-1", "srg", "srg-1"); !ok || e.GetSrg().GetRequestedState() != upv1.Srg_REQUESTED_STATE_ACTIVE {
		t.Fatalf("up-1's own placement: %v %v", e, ok)
	}
	if e, ok := s.PlacedEntity("up-2", "srg", "srg-1"); !ok || e.GetSrg().GetRequestedState() != upv1.Srg_REQUESTED_STATE_BACKUP {
		t.Fatalf("up-2's shared placement: %v %v", e, ok)
	}
	if _, ok := s.PlacedEntity("up-2", "srg", "srg-9"); ok {
		t.Fatal("an unplaced entity was found")
	}
	// The desired generation is the newest Apply journaled: the two
	// above.
	if s.DesiredGeneration() != 2 {
		t.Fatalf("desired generation %d", s.DesiredGeneration())
	}

	// Shared deletion of the shadowed key: again up-2 only, and a
	// batch that becomes empty for up-1 is not sent at all.
	if _, err := s.Apply(nil, []*upv1.Deletion{{EntityType: "srg", EntityId: "srg-1"}}); err != nil {
		t.Fatal(err)
	}
	if a := st1.next(t); a != nil {
		t.Fatalf("up-1 received a shadowed deletion: %v", a)
	}
	if a := st2.next(t); a == nil || len(a.GetDeletions()) != 1 {
		t.Fatalf("up-2 apply %v, want the deletion", a)
	}

	// The placement survives a CP restart through the journal.
	st1.stop()
	st2.stop()
	j.Close()
	j2, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer j2.Close()
	s2, err := NewServer(slog.Default(), "shard-test", j2)
	if err != nil {
		t.Fatal(err)
	}
	if ups := s2.PlacedUPs(); len(ups) != 1 || ups[0] != "up-1" {
		t.Fatalf("placed UPs after replay %v", ups)
	}
	if e := s2.PlacedEntities("up-1"); len(e) != 1 || e[0].GetSrg().GetRequestedState() != upv1.Srg_REQUESTED_STATE_ACTIVE {
		t.Fatalf("placement after replay %v", e)
	}
}

// ADR 0065 point 4 (rule 10: a placed session is projected to every
// member of its group): two groups of one circuit need not have the
// same members, and a session that names its group reaches that
// group's members only, where a UP that holds the circuit for the
// other group would refuse it by name on every apply (TR-459 6.7.6). A
// session that names no group follows its circuit as before.
func TestASessionReachesTheMembersOfItsGroup(t *testing.T) {
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	s, err := NewServer(slog.Default(), "shard-test", j)
	if err != nil {
		t.Fatal(err)
	}
	srg := func(id string) *upv1.Entity {
		return &upv1.Entity{Kind: &upv1.Entity_Srg{Srg: &upv1.Srg{Id: id, LogicalPorts: []string{"access0"}}}}
	}
	for up, groups := range map[string][]string{"up-1": {"srg-1"}, "up-2": {"srg-1", "srg-2"}, "up-3": {"srg-2"}} {
		var es []*upv1.Entity
		for _, g := range groups {
			es = append(es, srg(g))
		}
		if _, err := s.ApplyTo(up, es, nil); err != nil {
			t.Fatal(err)
		}
	}
	circuit := &upv1.Entity{Kind: &upv1.Entity_AttachmentCircuit{AttachmentCircuit: &upv1.AttachmentCircuit{Id: "ac-1"}}}
	if _, err := s.Apply([]*upv1.Entity{circuit}, nil); err != nil {
		t.Fatal(err)
	}
	streams := map[string]*recordingStream{"up-1": associate(t, s, "up-1"), "up-2": associate(t, s, "up-2"), "up-3": associate(t, s, "up-3")}
	defer func() {
		for _, st := range streams {
			st.stop()
		}
	}()
	session := func(id, group string) *upv1.Entity {
		return &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{Id: id, AcId: "ac-1", SrgId: group}}}
	}
	for _, c := range []struct {
		id, group string
		reaches   []string
	}{
		{"s-1", "srg-1", []string{"up-1", "up-2"}},
		{"s-2", "srg-2", []string{"up-2", "up-3"}},
		{"s-3", "", []string{"up-1", "up-2", "up-3"}},
	} {
		if _, err := s.Apply([]*upv1.Entity{session(c.id, c.group)}, nil); err != nil {
			t.Fatal(err)
		}
		for up, st := range streams {
			a := st.next(t)
			got := a != nil && len(a.GetUpserts()) == 1 && a.GetUpserts()[0].GetIpoeSession().GetId() == c.id
			if want := slices.Contains(c.reaches, up); got != want {
				t.Fatalf("session %s of %q on %s: reached %v, want %v", c.id, c.group, up, got, want)
			}
		}
	}
	// A tunnel names a group and no circuit (ADR 0069 point 1): it
	// reaches the group's members and nobody else.
	tunnel := func(id, group string) *upv1.Entity {
		return &upv1.Entity{Kind: &upv1.Entity_L2TpTunnel{L2TpTunnel: &upv1.L2TpTunnel{Id: id, SrgId: group}}}
	}
	if _, err := s.Apply([]*upv1.Entity{tunnel("t-1", "srg-1")}, nil); err != nil {
		t.Fatal(err)
	}
	for up, st := range streams {
		a := st.next(t)
		got := a != nil && len(a.GetUpserts()) == 1 && a.GetUpserts()[0].GetL2TpTunnel().GetId() == "t-1"
		if want := up != "up-3"; got != want {
			t.Fatalf("tunnel of srg-1 on %s: reached %v, want %v", up, got, want)
		}
	}
	// R-174 for one UP reads the group the session names: srg-2 has
	// two members, so its session survives up-3's loss of state, while
	// a session that names a group nobody else holds, and one in no
	// group, go.
	s.mu.Lock()
	gone := s.nonResilientLocked("up-3")
	stays, solo, ungrouped := !gone(session("s-2", "srg-2")), gone(session("s-9", "srg-solo")), gone(session("s-3", ""))
	tunnelStays, tunnelSolo := !gone(tunnel("t-2", "srg-2")), gone(tunnel("t-9", "srg-solo"))
	s.mu.Unlock()
	if !stays || !solo || !ungrouped {
		t.Fatalf("resilience on up-3: srg-2's session stays %v, a one-member group's goes %v, an ungrouped one goes %v", stays, solo, ungrouped)
	}
	if !tunnelStays || !tunnelSolo {
		t.Fatalf("resilience on up-3: srg-2's tunnel stays %v, a one-member group's goes %v", tunnelStays, tunnelSolo)
	}
}

// SrgOperational reads the member's last status report: nothing
// before the UP reported, nothing for a group it does not carry.
func TestSrgOperationalFromStatusReport(t *testing.T) {
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Cleanups run last in, first out: the association registered
	// below stops before the journal it writes its last-seen to closes.
	t.Cleanup(func() { j.Close() })
	s, err := NewServer(slog.Default(), "shard-test", j)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.SrgOperational("up-1", "srg-1"); ok {
		t.Fatal("state for a UP that never associated")
	}
	st := associate(t, s, "up-1")
	if _, ok := s.SrgOperational("up-1", "srg-1"); ok {
		t.Fatal("state before any report")
	}
	st.in <- &upv1.UpMessage{Kind: &upv1.UpMessage_StatusReport{StatusReport: &upv1.StatusReport{
		Srgs: []*upv1.SrgStatus{{SrgId: "srg-1", OperationalState: upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE}},
	}}}
	deadline := time.Now().Add(5 * time.Second)
	for {
		state, ok := s.SrgOperational("up-1", "srg-1")
		if ok && state == upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("status report never reached the server")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, ok := s.SrgOperational("up-1", "srg-9"); ok {
		t.Fatal("state for a group the UP does not carry")
	}
}

// ADR 0067 point 7 (SWR-19): the requested state of each member's
// group is the CP's order, journaled with the placed state, so a
// server that restarts over the same journal names the same serving
// member before any member has associated; and SrgOrders moves with an
// order and with nothing else, which is what a cached answer is
// compared against.
func TestServingSurvivesARestartAndOrdersCountGroupWritesOnly(t *testing.T) {
	dir := t.TempDir()
	j, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(slog.Default(), "shard-test", j)
	if err != nil {
		t.Fatal(err)
	}
	members := []string{"up-1", "up-2"}
	serving := func(s *Server) string { return contract.Serving(s, "srg-1", "up-2", members, false) }
	at := s.SrgOrders()
	if _, err := s.ApplyTo("up-1", []*upv1.Entity{srgPlacement(upv1.Srg_REQUESTED_STATE_ACTIVE)}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyTo("up-2", []*upv1.Entity{srgPlacement(upv1.Srg_REQUESTED_STATE_BACKUP)}, nil); err != nil {
		t.Fatal(err)
	}
	if got := s.SrgOrders(); got != at+2 {
		t.Fatalf("orders %d after two group writes, from %d", got, at)
	}
	if _, err := s.Apply([]*upv1.Entity{{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "vrf-1"}}}}, nil); err != nil {
		t.Fatal(err)
	}
	if got := s.SrgOrders(); got != at+2 {
		t.Fatalf("orders moved to %d on an apply with no group", got)
	}
	// The configuration names up-2 and the CP has asked up-1: a held
	// switchover.
	if got := serving(s); got != "up-1" {
		t.Fatalf("serving member %s", got)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	j2, err := journal.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer j2.Close()
	s2, err := NewServer(slog.Default(), "shard-test", j2)
	if err != nil {
		t.Fatal(err)
	}
	if got := serving(s2); got != "up-1" {
		t.Fatalf("serving member %s after a restart, with nobody associated", got)
	}
	// The group removed from a member is an order too.
	at = s2.SrgOrders()
	if _, err := s2.ApplyTo("up-1", nil, []*upv1.Deletion{{EntityType: "srg", EntityId: "srg-1"}}); err != nil {
		t.Fatal(err)
	}
	if got := s2.SrgOrders(); got != at+1 || serving(s2) != "up-2" {
		t.Fatalf("orders %d from %d, serving %s", got, at, serving(s2))
	}
}
