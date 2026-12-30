// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package cp is the skeleton CP: desired state per shard, backed by the
// ADR 0011 journal, served to UP agents over the SCi association
// (ADR 0010 mechanics: epoch takeover, full-sync vs generation resume).
// Skeleton scope: one shard, in-process API for applying changes, no
// leases or followers yet.
package cp

import (
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"

	eventsv1 "github.com/veesix-networks/osvbng/gen/events/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/journal"
	"github.com/veesix-networks/osvbng/internal/logging"
)

const (
	epochMetaKey = "association_epoch"
	// ADR 0026: the shard's state epoch (TR-459 Recovery Time Stamp
	// role), the last known UP state epochs and the last time each
	// UP was heard from, all journal metadata so a CP replica or
	// restart judges a UP's silence from the same clock. The state
	// epoch's key is the journal's: the shipper reads it (ADR 0055).
	stateEpochMetaKey = journal.StateEpochMetaKey
	upEpochsMetaKey   = "up_state_epochs"
	upLastSeenMetaKey = "up_last_seen"
)

type entityKey struct {
	typeName string
	id       string
}

type association struct {
	epoch  uint64
	cancel context.CancelFunc
	// q holds the live Apply batches for the agent behind ADR 0010's
	// window (applyq.go).
	q *applyQueue
	// status is the UP's latest StatusReport (ADR 0022 convergence).
	status *upv1.StatusReport
	// capabilities is what the UP said in its Hello, kept for the life
	// of the association so a frontend can gate an admission on what
	// every member of a group can do (ADR 0032 point 5, TR-459 R-29).
	capabilities *upv1.Capabilities
	// audits carries on-demand audit requests to the stream loop.
	audits chan struct{}
	// queries carries the pipeline's StatsQuery to the stream loop
	// (TR-459 4.5.46 polling; ADR 0033 points 6 and 7).
	queries chan *upv1.StatsQuery
	// routingShows carries on-demand routing reads to the stream loop
	// (routing_show.go).
	routingShows chan *upv1.RoutingShowQuery
	// actions carries the consumed-once Actions (sci.proto; the
	// operator's announce, ADR 0044 point 8) to the stream loop.
	actions chan *upv1.Action
	// The last audit's outcome (ADR 0010): when, and which entity
	// types disagreed (none means clean).
	auditAt  time.Time
	auditBad []string
	// refused is what the UP does not hold of what is placed on it, and
	// why (Refusals). A new association starts with none: its full sync
	// asserts everything and is answered for everything.
	refused map[entityKey]contract.Refusal
}

type Server struct {
	upv1.UnimplementedStateControlServiceServer

	log *slog.Logger
	// sample carries the storm-shaped warnings and errors, one line per
	// message per interval (design/cp-performance-and-logging.md
	// logging rule 4).
	sample  *logging.Sampler
	shardID string
	journal *journal.Journal

	// AuditInterval paces the ADR 0010 digest audit per association;
	// five minutes by default, shortened by tests and labs.
	AuditInterval time.Duration
	// UpFaultWindow is how long a UP may be silent before the CP
	// deletes the non-resilient sessions it placed there (TR-459
	// R-174, ADR 0026); zero disables the timer.
	UpFaultWindow time.Duration
	// StartReconnect is how long after this CP's start a live agent
	// may take to find it: the cap on the agent's own redial
	// (contract.ReconnectCap), shortened by tests. With the
	// declaration time it is the hold before a UP the journal knows
	// and that never associated is a lost member (holdAtStart).
	StartReconnect time.Duration
	// HeartbeatInterval and HeartbeatMisses are ADR 0010's heartbeat:
	// the server sends one per interval and declares the association
	// down when nothing has arrived from the UP for misses intervals
	// (1 s and 3 by default, ADR 0046 amendment). Their product is
	// also how long a UP whose stream ended any other way has to
	// re-associate before it is a lost member. A zero interval sends
	// none and makes every stream end a loss at once.
	HeartbeatInterval time.Duration
	HeartbeatMisses   int
	// Bus carries SessionsDropped when the server deletes session
	// class entities on its own authority, so the pipeline ends those
	// sessions through its one routine (RS-12); nil publishes nothing.
	Bus bus.Bus

	// metaMu orders the synced metadata writes (persistMeta) and
	// applyMu the journaled batches (ApplyTo); neither is ever taken
	// under mu, and neither write runs under mu.
	metaMu  sync.Mutex
	applyMu sync.Mutex

	mu         sync.Mutex
	state      map[entityKey]*upv1.Entity
	gen        uint64
	epoch      uint64
	stateEpoch uint64
	assoc      map[string]*association
	// upEpochs is the last state epoch each logical UP advertised;
	// lastSeen is when each UP not currently associated was last
	// heard from. Both persist in journal metadata.
	upEpochs map[string]uint64
	lastSeen map[string]time.Time
	// Placement (ADR 0028, Apply.logical_up): state holds what every
	// UP of the shard gets; perUP holds what one UP gets on top, same
	// keys winning. A group lives here per member with its own
	// requested state (TR-459 4.4.4); the YANG reconcilers place
	// circuits and core interfaces on the UPs that own their ports.
	perUP map[string]map[entityKey]*upv1.Entity
	// srgOrders counts the applies that wrote or removed a group's
	// Srg entity: the requested states are the CP's orders, the member
	// that serves a group is read from them (contract.Serving, ADR 0067
	// point 7), and a reader that caches the answer (the pipeline's
	// view) compares this to know it moved.
	srgOrders atomic.Uint64
	// shows are the routing reads waiting for a UP's answer, by the
	// query id this server allocated (routing_show.go).
	shows   map[string]chan *upv1.RoutingShowReply
	showSeq uint64
}

func NewServer(log *slog.Logger, shardID string, j *journal.Journal) (*Server, error) {
	s := &Server{
		log:               log,
		sample:            logging.NewSampler(log),
		shardID:           shardID,
		journal:           j,
		AuditInterval:     5 * time.Minute,
		UpFaultWindow:     15 * time.Minute,
		StartReconnect:    contract.ReconnectCap,
		HeartbeatInterval: time.Second,
		HeartbeatMisses:   3,
		state:             make(map[entityKey]*upv1.Entity),
		assoc:             make(map[string]*association),
		upEpochs:          make(map[string]uint64),
		lastSeen:          make(map[string]time.Time),
		perUP:             make(map[string]map[entityKey]*upv1.Entity),
	}
	if err := s.recover(); err != nil {
		return nil, err
	}
	if err := s.loadRestartState(); err != nil {
		return nil, err
	}
	return s, nil
}

// loadRestartState reads the ADR 0026 metadata, minting the shard's
// state epoch when the journal is new: a journal without one is a CP
// with no sessions to resume, which is exactly what the UPs must learn.
func (s *Server) loadRestartState() error {
	raw, ok, err := s.journal.GetMeta(stateEpochMetaKey)
	if err != nil { // covskip: pebble panics rather than erroring on a closed journal and its disk cannot fail under a test
		return err
	}
	if ok && len(raw) == 8 {
		s.stateEpoch = binary.BigEndian.Uint64(raw)
	} else {
		s.stateEpoch = uint64(time.Now().UnixNano())
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], s.stateEpoch)
		if err := s.journal.SetMeta(stateEpochMetaKey, b[:]); err != nil { // covskip: pebble treats a WAL failure as fatal; only a journal closed under a shutdown returns here
			return err
		}
	}
	if raw, ok, err := s.journal.GetMeta(upEpochsMetaKey); err != nil { // covskip: as for the first GetMeta above
		return err
	} else if ok {
		if err := json.Unmarshal(raw, &s.upEpochs); err != nil {
			return fmt.Errorf("up state epochs: %w", err)
		}
	}
	if raw, ok, err := s.journal.GetMeta(upLastSeenMetaKey); err != nil { // covskip: as for the first GetMeta above
		return err
	} else if ok {
		var seen map[string]int64
		if err := json.Unmarshal(raw, &seen); err != nil {
			return fmt.Errorf("up last seen: %w", err)
		}
		for up, ns := range seen {
			s.lastSeen[up] = time.Unix(0, ns)
		}
	}
	return nil
}

// DesiredGeneration is the shard's SCi generation: the newest Apply
// journaled for any UP of the shard, what every associated UP is
// driven towards (the user-plane state's desired-generation, ADR 0044
// point 6).
func (s *Server) DesiredGeneration() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gen
}

// PlacedEntity is one entity as placed on a UP (its own placement
// first, the shard-wide set behind it), without the clone of the
// whole placement PlacedEntities makes: what a state provider reads
// per entry (the access component's requested-state of a member's
// group).
func (s *Server) PlacedEntity(logicalUP, typeName, id string) (*upv1.Entity, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := entityKey{typeName, id}
	if e, ok := s.perUP[logicalUP][k]; ok {
		return e, true
	}
	e, ok := s.state[k]
	return e, ok
}

// AssociationEpoch is the epoch of the UP's live association; false
// when it is not associated.
func (s *Server) AssociationEpoch(logicalUP string) (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.assoc[logicalUP]
	if !ok {
		return 0, false
	}
	return a.epoch, true
}

// stateChanged tells the gNMI frontend the UP's state moved (ADR 0044
// point 3): an association began or ended, a StatusReport arrived, an
// audit ran. The user-planes component provides the subtree; the
// server owns the memory and so publishes.
func (s *Server) stateChanged(logicalUP string) {
	if s.Bus == nil {
		return
	}
	s.Bus.Publish(bus.StateChanged("user-planes", "/user-planes/user-plane[name="+logicalUP+"]"))
}

// StateEpoch is the shard's state epoch, carried in Welcome.
func (s *Server) StateEpoch() uint64 { return s.stateEpoch }

// persistMeta writes one journal metadata key from a snapshot the
// encoder takes under s.mu, with the synced write outside it
// (design/cp-performance-and-logging.md rule 2, v0's measured lesson:
// no lock across I/O). s.mu is what every punt and every SCi receive
// loop takes, so an fsync under it stalls them all for as long as the
// disk does: tests/14 on a loaded box saw 10 s, long enough for the
// heartbeat to drop both UPs. metaMu keeps each snapshot and its write
// together, so an older snapshot never lands after a newer one. Never
// called under s.mu.
func (s *Server) persistMeta(key string, encodeLocked func() []byte) error {
	s.metaMu.Lock()
	defer s.metaMu.Unlock()
	s.mu.Lock()
	raw := encodeLocked()
	s.mu.Unlock()
	return s.journal.SetMeta(key, raw)
}

// jsonLocked encodes a map the server holds under s.mu.
func jsonLocked(v any) []byte {
	raw, _ := json.Marshal(v) // every caller passes a map of strings to scalars, which always marshals
	return raw
}

func (s *Server) persistUpEpochs() error {
	return s.persistMeta(upEpochsMetaKey, func() []byte { return jsonLocked(s.upEpochs) })
}

// persistEpoch records the association epoch last handed out, before
// the Welcome that carries it (ADR 0010: a restarted CP never reuses
// one). The snapshot may be a later association's, which is as good.
func (s *Server) persistEpoch() error {
	return s.persistMeta(epochMetaKey, func() []byte {
		var raw [8]byte
		binary.BigEndian.PutUint64(raw[:], s.epoch)
		return raw[:]
	})
}

// persistLastSeen records when every UP was last heard from: the
// associated ones now, the others when their stream ended.
func (s *Server) persistLastSeen() error {
	return s.persistMeta(upLastSeenMetaKey, func() []byte {
		seen := make(map[string]int64, len(s.lastSeen)+len(s.assoc))
		for up, t := range s.lastSeen {
			seen[up] = t.UnixNano()
		}
		now := time.Now().UnixNano()
		for up := range s.assoc {
			seen[up] = now
		}
		return jsonLocked(seen)
	})
}

// noteUpStateEpoch applies TR-459 R-174 on a Hello (ADR 0026): a UP
// state epoch different from the last one recorded means the UP has
// lost its state, so its non-resilient sessions are deleted and the
// groups it was active for move (ADR 0046 points 1 and 2). The first
// association of a UP, and an agent or VPP restart that kept the
// mirror, change nothing. Reports whether sessions were dropped.
func (s *Server) noteUpStateEpoch(logicalUP string, epoch uint64) bool {
	s.mu.Lock()
	prev := s.upEpochs[logicalUP]
	changed := prev != epoch
	if changed {
		s.upEpochs[logicalUP] = epoch
	}
	s.mu.Unlock()
	if changed {
		if err := s.persistUpEpochs(); err != nil { // covskip: pebble treats a WAL failure as fatal; only a journal closed under a shutdown returns here
			s.log.Error("persist up state epochs", "err", err)
		}
	}
	if prev != 0 && epoch != 0 && changed {
		s.dropUpSessions(logicalUP, "up state lost")
		s.upLost(logicalUP, eventsv1.UpLost_REASON_STATE)
		return true
	}
	return false
}

// upLost tells the access component a UP is gone or stateless, so it
// moves the groups the UP was active for (ADR 0046 point 2, TR-459
// 4.4.5 triggers 2 and 9, R-174).
func (s *Server) upLost(logicalUP string, reason eventsv1.UpLost_Reason) {
	s.log.Warn("up lost", "logical_up", logicalUP, "reason", reason)
	if s.Bus != nil {
		s.Bus.Publish(bus.Event{Topic: bus.TopicUpLost, Key: logicalUP, At: time.Now(),
			Msg: &eventsv1.UpLost{LogicalUp: logicalUP, Reason: reason}})
	}
}

// dropUpSessions journals the deletion of the session-class entities
// placed on a UP that are not resilient (TR-459 R-174, ADR 0046 point
// 1): the sessions of a group with two or more members stay in the
// journal and on every other member, and the switchover of the groups
// the UP was active for is the access component's on UpLost. Decided
// here, under the lock and before a returning UP's full sync, so the
// UP is never handed a session it is about to lose. The pipeline ends
// each dropped session through its one routine with the Accounting
// Stop (SessionsDropped, R-100, R-101, RS-12).
func (s *Server) dropUpSessions(logicalUP, reason string) {
	s.mu.Lock()
	drop := s.nonResilientLocked(logicalUP)
	var shared, placed []*upv1.Deletion
	for k, e := range s.state {
		if contract.IsSessionClass(k.typeName) && drop(e) {
			shared = append(shared, &upv1.Deletion{EntityType: k.typeName, EntityId: k.id})
		}
	}
	for k, e := range s.perUP[logicalUP] {
		if contract.IsSessionClass(k.typeName) && drop(e) {
			placed = append(placed, &upv1.Deletion{EntityType: k.typeName, EntityId: k.id})
		}
	}
	s.mu.Unlock()
	n := 0
	if len(shared) > 0 {
		if _, err := s.Apply(nil, shared); err != nil { // covskip: Apply fails only on a journal append, which pebble treats as fatal
			s.log.Error("drop up sessions", "logical_up", logicalUP, "reason", reason, "err", err)
			return
		}
		n += len(shared)
	}
	if len(placed) > 0 {
		if _, err := s.ApplyTo(logicalUP, nil, placed); err != nil { // covskip: as above
			s.log.Error("drop up sessions", "logical_up", logicalUP, "reason", reason, "err", err)
			return
		}
		n += len(placed)
	}
	s.log.Warn("up sessions dropped", "logical_up", logicalUP, "reason", reason, "deleted", n)
	if s.Bus != nil && n > 0 {
		ev := &eventsv1.SessionsDropped{LogicalUp: logicalUP, Reason: reason}
		for _, d := range append(shared, placed...) {
			ev.EntityIds = append(ev.EntityIds, d.GetEntityId())
		}
		s.Bus.Publish(bus.Event{Topic: bus.TopicSessionsDropped, Key: logicalUP, At: time.Now(), Msg: ev})
	}
}

// nonResilientLocked is R-174's test for one UP: a session goes when
// its circuit is on the UP (the UP's placement, or shard-wide) and in
// no group there or in a group of one member, where a circuit is in
// the group whose Srg on that UP lists its parent (srg.proto) and a
// group's members are the UPs it is placed on. A session on another
// UP's circuit stays. An entity naming no circuit follows the group it
// names (an L2TP tunnel) and goes when it names none, as it did before
// groups. An L2TP session is a session like any other here: its
// circuit is its tunnel group's, placed on every member of that
// circuit's one group, so it stays on the loss of a UP that does not
// hold the circuit and otherwise follows the group it names (ADR 0046
// point 1). The circuit has no parent an Srg lists, so the session's
// srg_id is all that says which group it is in, and one that names
// none is in no group and goes. Called under s.mu.
func (s *Server) nonResilientLocked(logicalUP string) func(*upv1.Entity) bool {
	srgMembers := map[string]int{}
	for _, placed := range s.perUP {
		for k := range placed {
			if k.typeName == "srg" {
				srgMembers[k.id]++
			}
		}
	}
	groupOf := map[string]string{} // parent -> group on this UP
	for k, e := range s.perUP[logicalUP] {
		if k.typeName == "srg" {
			for _, p := range e.GetSrg().GetLogicalPorts() {
				groupOf[p] = k.id
			}
		}
	}
	circuit := func(id string) *upv1.AttachmentCircuit {
		k := entityKey{"attachment_circuit", id}
		if e, ok := s.perUP[logicalUP][k]; ok {
			return e.GetAttachmentCircuit()
		}
		return s.state[k].GetAttachmentCircuit()
	}
	return func(e *upv1.Entity) bool {
		id := contract.SessionCircuit(e)
		if id == "" {
			// A tunnel names a group and no circuit (ADR 0069 point 1):
			// it stays while another member of its group carries it.
			if g := contract.SessionGroup(e); g != "" {
				return srgMembers[g] < 2
			}
			return true
		}
		ac := circuit(id)
		if ac == nil {
			return false
		}
		// The group the session names (ADR 0065 point 4) when its
		// circuit is in several; else the one that lists the parent.
		if g := contract.SessionGroup(e); g != "" {
			return srgMembers[g] < 2
		}
		g, grouped := groupOf[contract.CircuitParent(ac)]
		return !grouped || srgMembers[g] < 2
	}
}

// HasEntity reports whether the shared desired state holds an entity;
// the pipeline's restore re-applies a session whose context the
// journal holds and whose entity it lacks (RS-3, RS-12).
func (s *Server) HasEntity(typeName, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.state[entityKey{typeName, id}]
	return ok
}

// Associated reports whether the UP has a live SCi association, the
// pipeline's gate for its punts (an Apply reaches only associated UPs).
func (s *Server) Associated(logicalUP string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.assoc[logicalUP]
	return ok
}

// Capabilities is what an associated UP advertised in its Hello
// (TR-459 R-29, ADR 0032 point 5); absent while the UP is not
// associated, since a capability a UP cannot be asked to use is no
// capability.
func (s *Server) Capabilities(logicalUP string) (*upv1.Capabilities, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.assoc[logicalUP]
	if !ok {
		return nil, false
	}
	return a.capabilities, true
}

// WatchFaults applies R-174's long connectivity fault (ADR 0026): a UP
// silent for UpFaultWindow, counted from the last time it was heard
// from and persisted across CP restarts, has its non-resilient
// sessions dropped once and is a lost member (ADR 0046 points 1 and
// 2, 4.4.5 trigger 9). While a UP is associated its last-seen time is
// refreshed.
//
// It also holds the UPs this CP inherited to its start (holdAtStart).
// Returns when ctx ends.
func (s *Server) WatchFaults(ctx context.Context) {
	s.holdAtStart(ctx)
	if s.UpFaultWindow <= 0 {
		<-ctx.Done()
		return
	}
	t := time.NewTicker(time.Second)
	defer t.Stop()
	persistEvery := 5
	tick := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		var faulted []string
		s.mu.Lock()
		for up, at := range s.lastSeen {
			if _, associated := s.assoc[up]; associated {
				delete(s.lastSeen, up)
				continue
			}
			if time.Since(at) >= s.UpFaultWindow {
				faulted = append(faulted, up)
				delete(s.lastSeen, up)
			}
		}
		s.mu.Unlock()
		tick++
		if tick%persistEvery == 0 || len(faulted) > 0 {
			if err := s.persistLastSeen(); err != nil { // covskip: pebble treats a WAL failure as fatal; only a journal closed under a shutdown returns here
				s.log.Error("persist up last seen", "err", err)
			}
		}
		for _, up := range faulted {
			s.dropUpSessions(up, "up connectivity fault")
			s.upLost(up, eventsv1.UpLost_REASON_FAULT)
		}
	}
}

// holdAtStart is the loss a CP that has just started must declare for
// itself (ADR 0046 amendment of 2026-12-13): a UP its journal last saw,
// here or under the leader it took over from, that has not associated
// within the time an agent needs to find a CP (StartReconnect) plus
// the declaration time is a lost member by reason association, as one
// whose stream ended and did not come back. noteAssociationEnd cannot
// say it: an association this process never held never ends. Without
// this a pair that lost the box holding both the leading CP and a
// group's active member kept the group on the dead member until the
// fault window, fifteen minutes by default (tests/60-acceptance
// ACC-11). The groups move only under promote-on-member-loss and only
// onto a member that is ready (access.Promoter), so a UP that is
// merely late costs a switchover where another member was ready and
// nothing otherwise. A UP that associated and ended since has a newer
// last-seen instant and its own decision.
func (s *Server) holdAtStart(ctx context.Context) {
	s.mu.Lock()
	absent := make(map[string]time.Time, len(s.lastSeen))
	for up, at := range s.lastSeen {
		if _, associated := s.assoc[up]; !associated {
			absent[up] = at
		}
	}
	s.mu.Unlock()
	if len(absent) == 0 {
		return
	}
	time.AfterFunc(s.StartReconnect+s.declareAfter(), func() {
		if ctx.Err() != nil {
			return
		}
		for up, at := range absent {
			s.mu.Lock()
			_, back := s.assoc[up]
			same := s.lastSeen[up].Equal(at)
			s.mu.Unlock()
			if !back && same {
				s.upLost(up, eventsv1.UpLost_REASON_ASSOCIATION)
			}
		}
	})
}

// declareAfter is ADR 0010's declaration time: misses heartbeat
// intervals.
func (s *Server) declareAfter() time.Duration {
	return s.HeartbeatInterval * time.Duration(s.HeartbeatMisses)
}

// noteAssociationEnd decides whether an ended association is a lost
// member (ADR 0046 point 2 and its amendment): at once when the
// heartbeat declared it down; otherwise (an agent restart, a stream
// error, the CP's audit resync) only if the UP has not re-associated
// within the declaration time, so a resync never moves a group. The
// UP's last-seen instant names this ending: a later association that
// ended again sets a newer one and its own decision. A CP shutting
// down ends every stream together, so no member is left to promote to
// when the holds expire.
func (s *Server) noteAssociationEnd(logicalUP string, at time.Time, missed bool) {
	hold := s.declareAfter()
	if missed || hold <= 0 {
		s.upLost(logicalUP, eventsv1.UpLost_REASON_ASSOCIATION)
		return
	}
	time.AfterFunc(hold, func() {
		s.mu.Lock()
		_, back := s.assoc[logicalUP]
		same := s.lastSeen[logicalUP].Equal(at)
		s.mu.Unlock()
		if !back && same {
			s.upLost(logicalUP, eventsv1.UpLost_REASON_ASSOCIATION)
		}
	})
}

// recover rebuilds the in-memory state map by replaying the journal's
// apply kind, the one the server owns (ADR 0031 point 1): CP restart
// is a replay, exactly the ADR 0011 posture. The other kinds are
// replayed by their own owners.
func (s *Server) recover() error {
	if raw, ok, err := s.journal.GetMeta(epochMetaKey); err != nil { // covskip: pebble panics rather than erroring on a closed journal and its disk cannot fail under a test
		return err
	} else if ok {
		s.epoch = binary.BigEndian.Uint64(raw)
	}
	// The desired state is current at the newest apply generation, or
	// at the compaction floor when newer batches were folded away.
	s.gen = s.journal.Compacted()
	return s.journal.Replay(journalv1.Kind_KIND_APPLY, func(rec *journalv1.Record) error {
		s.applyToState(rec.GetApply())
		s.gen = max(s.gen, rec.GetGeneration())
		return nil
	})
}

// SrgOrders moves whenever a group's Srg entity was written or
// removed on any UP: a cached Serving answer is good while it stands.
func (s *Server) SrgOrders() uint64 { return s.srgOrders.Load() }

func (s *Server) applyToState(apply *upv1.Apply) {
	orders := false
	target := s.state
	if up := apply.GetLogicalUp(); up != "" {
		if s.perUP[up] == nil {
			s.perUP[up] = make(map[entityKey]*upv1.Entity)
		}
		target = s.perUP[up]
	}
	for _, e := range apply.GetUpserts() {
		typeName, id, err := contract.EntityKey(e)
		if err != nil {
			s.sample.Error("skipping unknown entity", "err", err)
			continue
		}
		target[entityKey{typeName, id}] = e
		if typeName == "srg" {
			orders = true
		}
	}
	for _, d := range apply.GetDeletions() {
		delete(target, entityKey{d.GetEntityType(), d.GetEntityId()})
		if d.GetEntityType() == "srg" {
			orders = true
		}
	}
	if orders {
		s.srgOrders.Add(1)
	}
	// A UP with nothing placed is not a placed UP: PlacedUPs drives
	// the reconcilers' removal pass and must not keep naming it.
	if up := apply.GetLogicalUp(); up != "" && len(s.perUP[up]) == 0 {
		delete(s.perUP, up)
	}
}

// reachesLocked is whether a shard-wide entity is part of one UP's
// desired state, the one rule the full sync, the audit and the apply
// fan-out share: not when the UP has its own placement of the key (the
// placement wins), and not a session whose circuit the UP does not
// hold. Sessions are placed shard-wide so every member of a group
// carries them (ADR 0028, rule 10), and every member holds the group's
// circuits; a session on a circuit placed on other UPs only (a port in
// no group, or on no member here) can never be programmed on this one,
// and sent anyway it stayed pending on the agent's retry and failed
// every audit, a full resync of the UP each audit interval (found by
// the ungrouped subscriber of tests/20). A session naming no circuit
// reaches every UP, as before. Nor a session whose access technology
// the UP's Hello did not advertise (ADR 0032 point 5 and ADR 0036
// point 6 as amended 2026-11-10, SGA-6): a member that associates
// without the plugin would refuse each one by name and retry it for
// ever; it gets them at its next Hello that advertises the
// technology, which the agent sends on any capability change. Caller
// holds s.mu.
func (s *Server) reachesLocked(logicalUP string, k entityKey, e *upv1.Entity) bool {
	own := s.perUP[logicalUP]
	if _, shadowed := own[k]; shadowed {
		return false
	}
	if !contract.IsSessionClass(k.typeName) {
		return true
	}
	// A handoff member asks for a second technology beside the
	// session's own (contract.HandoffTechnology).
	return s.advertisesLocked(logicalUP, contract.SessionTechnology(k.typeName)) && s.advertisesLocked(logicalUP, contract.HandoffTechnology(e)) &&
		s.holdsCircuitLocked(logicalUP, e) && s.holdsGroupLocked(logicalUP, e)
}

// holdsGroupLocked is whether the UP is a member of the group the
// session names, or the session names none (ADR 0065 point 4). A
// circuit in several groups is held by every member of each, and two
// groups of one port need not have the same members: a session placed
// in one of them is carried by that group's members (rule 10: projected
// to every member of its group), and a UP that holds the circuit for
// another group would refuse it by name on every apply (TR-459 6.7.6).
// A member is a UP the group's Srg is placed on. A session's NAT
// mapping names no group and follows the circuit as before. Caller
// holds s.mu.
func (s *Server) holdsGroupLocked(logicalUP string, e *upv1.Entity) bool {
	g := contract.SessionGroup(e)
	if g == "" {
		return true
	}
	_, ok := s.perUP[logicalUP][entityKey{"srg", g}]
	return ok
}

// holdsCircuitLocked is whether the UP holds the session's circuit, or
// the session names none. An L2TP session's is its tunnel group's
// circuit (contract.SessionCircuit), which the access component places
// on every member of the group, so the session reaches the members and
// no other UP. Caller holds s.mu.
func (s *Server) holdsCircuitLocked(logicalUP string, e *upv1.Entity) bool {
	ac := contract.SessionCircuit(e)
	if ac == "" {
		return true
	}
	circuit := entityKey{"attachment_circuit", ac}
	if _, ok := s.perUP[logicalUP][circuit]; ok {
		return true
	}
	_, ok := s.state[circuit]
	return ok
}

// advertisesLocked is whether the UP's Hello advertised the access
// technology; UNSPECIFIED is no requirement. A Hello that names no
// access technology at all says nothing yet and withholds nothing
// (Brandon, 2026-11-11): the agent's first Hello of a life goes out
// before its dataplane is attached, and withholding against it had
// the agent's sweep delete the sessions its mirror restored, re-added
// seconds later at the re-association (tests/20, the stopped member's
// boot). A box that truly runs no session technology keeps them
// pending, as before, and the gate refuses its admissions by name. A
// UP that is not associated advertised nothing. Caller holds s.mu.
func (s *Server) advertisesLocked(logicalUP string, tech upv1.AccessTechnology) bool {
	if tech == upv1.AccessTechnology_ACCESS_TECHNOLOGY_UNSPECIFIED {
		return true
	}
	a, ok := s.assoc[logicalUP]
	if !ok {
		return false
	}
	techs := a.capabilities.GetAccessTechnologies()
	return len(techs) == 0 || slices.Contains(techs, tech)
}

// withheldLocked counts the session entities the UP would hold but for
// its Hello's access technologies, by technology, for the one log line
// per association that says so. Caller holds s.mu.
func (s *Server) withheldLocked(logicalUP string) map[string]int {
	var out map[string]int
	for k, e := range s.state {
		tech := contract.SessionTechnology(k.typeName)
		if _, shadowed := s.perUP[logicalUP][k]; shadowed || !contract.IsSessionClass(k.typeName) ||
			s.advertisesLocked(logicalUP, tech) || !s.holdsCircuitLocked(logicalUP, e) {
			continue
		}
		if out == nil {
			out = map[string]int{}
		}
		out[tech.String()]++
	}
	return out
}

// entitiesForLocked is one UP's desired state: the shard-wide set it
// reaches with the UP's own placements on top. Caller holds s.mu.
func (s *Server) entitiesForLocked(logicalUP string) []*upv1.Entity {
	own := s.perUP[logicalUP]
	out := make([]*upv1.Entity, 0, len(s.state)+len(own))
	for k, e := range s.state {
		if s.reachesLocked(logicalUP, k, e) {
			out = append(out, e)
		}
	}
	for _, e := range own {
		out = append(out, e)
	}
	return out
}

// PlacedUPs lists the UPs that have placements of their own.
func (s *Server) PlacedUPs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.perUP))
	for up := range s.perUP {
		out = append(out, up)
	}
	return out
}

// PlacedEntities is what was placed on one UP specifically (empty for
// the shard-wide set), the view a reconciler diffs its rendering
// against.
func (s *Server) PlacedEntities(logicalUP string) []*upv1.Entity {
	s.mu.Lock()
	defer s.mu.Unlock()
	src := s.state
	if logicalUP != "" {
		src = s.perUP[logicalUP]
	}
	out := make([]*upv1.Entity, 0, len(src))
	for _, e := range src {
		out = append(out, e)
	}
	return out
}

// Apply is the in-process write API (the admission pipeline's install
// stage lands here eventually): journal first, memory second, connected
// agents third.
func (s *Server) Apply(upserts []*upv1.Entity, deletions []*upv1.Deletion) (uint64, error) {
	return s.ApplyTo("", upserts, deletions)
}

// ApplyTo places a batch on one logical UP, or on every UP of the
// shard when logicalUP is empty (ADR 0028 placement). Journaled with
// the placement so a replay and a replica agree on who got what.
func (s *Server) ApplyTo(logicalUP string, upserts []*upv1.Entity, deletions []*upv1.Deletion) (uint64, error) {
	// applyMu orders the writers, so generations reach the state and
	// the agents in the order the journal allocated them; s.mu covers
	// memory only. A journal write that stalls on the disk (a pebble
	// write stall) then holds up the next writer, never a reader: the
	// punt path and the SCi receive loops take s.mu alone
	// (design/cp-performance-and-logging.md rule 2).
	s.applyMu.Lock()
	defer s.applyMu.Unlock()

	// The journal allocates the generation across every record kind;
	// the Apply carries it on the wire, the record in its envelope.
	apply := &upv1.Apply{Upserts: upserts, Deletions: deletions, LogicalUp: logicalUP}
	narrowing := s.narrowing(logicalUP, upserts)
	next, err := s.journal.Append(&journalv1.Record{Kind: journalv1.Kind_KIND_APPLY, Body: &journalv1.Record_Apply{Apply: apply}})
	if err != nil { // covskip: the record is well formed by construction and a WAL failure is fatal in pebble
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	apply.Generation = &upv1.Generation{Value: next}
	s.gen = next
	s.applyToState(apply)
	for up, a := range s.assoc {
		if logicalUP != "" && up != logicalUP {
			continue
		}
		// On the wire the batch carries no placement: the UP it
		// reaches is the placement. A shard-wide upsert this UP does
		// not reach is not sent (reachesLocked, the rule the sync and
		// the audit use). A deletion is sent wherever no placement
		// shadows it: deleting what a UP never held is a no-op there.
		wire := &upv1.Apply{Generation: apply.Generation}
		for _, e := range upserts {
			typeName, id, _ := contract.EntityKey(e)
			if logicalUP == "" && !s.reachesLocked(up, entityKey{typeName, id}, e) {
				continue
			}
			wire.Upserts = append(wire.Upserts, e)
		}
		for _, del := range deletions {
			if _, shadowed := s.perUP[up][entityKey{del.GetEntityType(), del.GetEntityId()}]; logicalUP == "" && shadowed {
				continue
			}
			wire.Deletions = append(wire.Deletions, del)
			delete(a.refused, entityKey{del.GetEntityType(), del.GetEntityId()})
		}
		if len(wire.Upserts) == 0 && len(wire.Deletions) == 0 {
			continue
		}
		queued := false
		if narrowing {
			queued = a.q.pushNarrowing(wire)
		} else {
			queued = a.q.push(wire)
		}
		if !queued {
			// A UP this far behind the window is resynced on its
			// stream rather than fed a longer queue (applyq.go): the
			// full sync carries everything the queue held.
			s.sample.Warn("apply queue over its bound, resyncing", "logical_up", up)
		}
	}
	return next, nil
}

// narrowing reports whether a batch only takes addresses from sessions
// the state holds (contract.Narrows of each upsert against what the
// state holds for it, the shard's or the one UP's as the batch is
// placed): a family's release, which the queue may merge behind session
// deletions (applyQueue.next). Called under applyMu, before the state
// takes the upserts, so the entities read are the ones a UP was sent;
// a narrowed session names the circuit it did, so it reaches the UPs
// it reached.
func (s *Server) narrowing(logicalUP string, upserts []*upv1.Entity) bool {
	if len(upserts) == 0 {
		return false
	}
	prev := make([]*upv1.Entity, len(upserts))
	s.mu.Lock()
	held := s.state
	if logicalUP != "" {
		held = s.perUP[logicalUP]
	}
	for i, e := range upserts {
		typeName, id, _ := contract.EntityKey(e)
		prev[i] = held[entityKey{typeName, id}]
	}
	s.mu.Unlock()
	for i, e := range upserts {
		if prev[i] == nil || !contract.Narrows(prev[i], e) {
			return false
		}
	}
	return true
}

// sendSync sends a full sync of entities at gen: SyncBegin, the
// entities in batches of ADR 0010's size (the agent makes one batch
// durable at a time, so a batch per entity was a synced write per
// entity), SyncEnd.
func sendSync(send func(*upv1.CpMessage) error, entities []*upv1.Entity, gen uint64) error {
	if err := send(&upv1.CpMessage{Kind: &upv1.CpMessage_SyncBegin{SyncBegin: &upv1.SyncBegin{
		Generation: &upv1.Generation{Value: gen},
	}}}); err != nil {
		return err
	}
	for rest := entities; len(rest) > 0; {
		n := min(len(rest), applyBatchMax)
		if err := send(&upv1.CpMessage{Kind: &upv1.CpMessage_Apply{Apply: &upv1.Apply{
			Generation: &upv1.Generation{Value: gen},
			Upserts:    rest[:n],
		}}}); err != nil {
			return err
		}
		rest = rest[n:]
	}
	return send(&upv1.CpMessage{Kind: &upv1.CpMessage_SyncEnd{SyncEnd: &upv1.SyncEnd{
		Generation:  &upv1.Generation{Value: gen},
		EntityCount: uint64(len(entities)),
	}}})
}

func (s *Server) Register(g *grpc.Server) {
	upv1.RegisterStateControlServiceServer(g, s)
}

func (s *Server) Associate(stream grpc.BidiStreamingServer[upv1.UpMessage, upv1.CpMessage]) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	hello := first.GetHello()
	if hello == nil {
		return fmt.Errorf("first message must be Hello")
	}
	logicalUP := hello.GetLogicalUpId()
	if logicalUP == "" {
		return fmt.Errorf("hello missing logical_up_id")
	}

	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()

	// R-174 judged at the association as well as on the watcher's tick
	// (ADR 0026, ADR 0046 point 1): a UP back after a silence longer
	// than the fault window has deleted its sessions and its group
	// itself, so they are dropped here before the full sync, which
	// would otherwise reinstall what the UP deleted. The tick alone
	// missed it: an agent whose dial waits for the connection is back
	// within the reconnect cap of a restarted CP's listener, often
	// before the watcher's first second (tests/02 "CP Fault Window",
	// flaky since vbng #390 made the dial fast).
	s.mu.Lock()
	at, silent := s.lastSeen[logicalUP]
	faulted := silent && s.UpFaultWindow > 0 && time.Since(at) >= s.UpFaultWindow
	if faulted {
		delete(s.lastSeen, logicalUP)
	}
	s.mu.Unlock()
	if faulted {
		if err := s.persistLastSeen(); err != nil { // covskip: pebble treats a WAL failure as fatal; only a journal closed under a shutdown returns here
			s.log.Error("persist up last seen", "err", err)
		}
		s.dropUpSessions(logicalUP, "up connectivity fault")
		s.upLost(logicalUP, eventsv1.UpLost_REASON_FAULT)
	}

	s.mu.Lock()
	// ADR 0010 takeover: a new association supersedes any older stream
	// for the same logical UP.
	if prev, ok := s.assoc[logicalUP]; ok {
		prev.cancel()
	}
	// The Hello's epoch is the floor (ADR 0055 point 5, CPT-5): a CP
	// that took the shard over from a shipped journal may hold an
	// association epoch below what the UP last accepted (the window's
	// metadata never shipped, or a deposed leader kept issuing), and
	// the UP abandons any Welcome at or below its own; whatever the
	// UP holds, the Welcome exceeds it.
	if floor := hello.GetAssociationEpoch(); floor > s.epoch {
		s.epoch = floor
	}
	s.epoch++
	epoch := s.epoch
	a := &association{epoch: epoch, cancel: cancel, q: newApplyQueue(),
		audits: make(chan struct{}, 1), queries: make(chan *upv1.StatsQuery, 64), capabilities: hello.GetCapabilities(),
		routingShows: make(chan *upv1.RoutingShowQuery, 16), actions: make(chan *upv1.Action, 16)}
	s.assoc[logicalUP] = a
	delete(s.lastSeen, logicalUP) // heard from again; the fault window stops

	// Skeleton always full-syncs; generation resume needs the agent to
	// prove its applied_generation is within the journal, which lands
	// with journal compaction.
	entities := s.entitiesForLocked(logicalUP)
	withheld := s.withheldLocked(logicalUP)
	gen := s.gen
	s.mu.Unlock()
	if withheld != nil {
		s.log.Warn("sessions withheld, the hello does not advertise their access technology",
			"logical_up", logicalUP, "epoch", epoch, "withheld", withheld,
			"advertised", hello.GetCapabilities().GetAccessTechnologies())
	}

	// missed is set when the heartbeat declared the association down.
	var missed bool
	defer func() {
		s.mu.Lock()
		cur, ok := s.assoc[logicalUP]
		ended := ok && cur == a
		var at time.Time
		if ended {
			delete(s.assoc, logicalUP)
			// The fault window counts from here (R-174).
			at = time.Now()
			s.lastSeen[logicalUP] = at
		}
		s.mu.Unlock()
		// A superseded stream is no loss: the UP is associated again.
		if ended {
			if err := s.persistLastSeen(); err != nil { // covskip: pebble treats a WAL failure as fatal; only a journal closed under a shutdown returns here
				s.log.Error("persist up last seen", "err", err)
			}
			s.noteAssociationEnd(logicalUP, at, missed)
		}
		s.stateChanged(logicalUP)
		// The association ended: the members' reported group state
		// is no longer in use, which the access component's consumer
		// learns from a nil report on the status topic (bus/topics.go).
		if s.Bus != nil {
			s.Bus.Publish(bus.Event{Topic: bus.TopicUpStatus, Key: logicalUP, At: time.Now(), Msg: (*upv1.StatusReport)(nil)})
		}
	}()
	s.stateChanged(logicalUP)
	if err := s.persistEpoch(); err != nil { // covskip: pebble treats a WAL failure as fatal; only a journal closed under a shutdown returns here
		return err
	}

	// The capabilities the gates read (ADR 0032 point 5) are logged so
	// a lab proves what the CP believes the UP can do.
	s.log.Info("association", "logical_up", logicalUP, "epoch", epoch,
		"agent_applied_gen", hello.GetAppliedGeneration().GetValue(),
		"up_state_epoch", hello.GetStateEpoch(),
		"dataplane", hello.GetCapabilities().GetDataplane(),
		"lcp_echo_offload", hello.GetCapabilities().GetLcpEchoOffload())
	// R-174 before the sync: a UP that lost its state must not be
	// handed the sessions the CP still believed it held.
	if s.noteUpStateEpoch(logicalUP, hello.GetStateEpoch()) {
		s.mu.Lock()
		entities = s.entitiesForLocked(logicalUP)
		gen = s.gen
		s.mu.Unlock()
	}

	send := func(m *upv1.CpMessage) error { return stream.Send(m) }
	if err := send(&upv1.CpMessage{Kind: &upv1.CpMessage_Welcome{Welcome: &upv1.Welcome{
		CpInstance:       s.shardID,
		ContractVersion:  "v0.1",
		FullSync:         true,
		AssociationEpoch: epoch,
		StateEpoch:       s.stateEpoch,
		// The UP heartbeats at the CP's interval, so the two never
		// disagree on the declaration time.
		HeartbeatIntervalMs: uint32(s.HeartbeatInterval / time.Millisecond),
	}}}); err != nil {
		return err
	}
	if err := sendSync(send, entities, gen); err != nil {
		return err
	}

	// heard and reading are the heartbeat's clock: silence counts only
	// while this loop waits in Recv, from when it last had something
	// from the UP or finished its own work on it, so a CP that stalls
	// handling a message (a slow disk, a contended lock) never blames
	// the UP for the echoes it did not read (tests/14 saw both UPs
	// declared down by a 10 s CP-side stall). synced arms it at the
	// first SyncAck, so a large full sync on a slow dataplane is never
	// mistaken for a dead UP (ADR 0046 amendment).
	var heard atomic.Int64
	var reading, synced atomic.Bool
	recvErr := make(chan error, 1)
	go func() {
		for {
			heard.Store(time.Now().UnixNano())
			reading.Store(true)
			msg, err := stream.Recv()
			reading.Store(false)
			if err != nil {
				recvErr <- err
				return
			}
			heard.Store(time.Now().UnixNano())
			switch k := msg.GetKind().(type) {
			case *upv1.UpMessage_EntityStatus:
				s.noteRefusal(a, k.EntityStatus)
				// A session the UP will not take is the pipeline's to end
				// (ADR 0147): published as it arrived, keyed by the UP, as
				// a session event is.
				if st := k.EntityStatus; s.Bus != nil && st.GetResult() == upv1.ApplyResult_APPLY_RESULT_REJECTED && contract.IsSessionClass(st.GetEntityType()) {
					s.Bus.Publish(bus.Event{Topic: bus.TopicSessionRejected, Key: logicalUP, At: time.Now(), Msg: st})
				}
				if k.EntityStatus.GetResult() != upv1.ApplyResult_APPLY_RESULT_OK {
					s.sample.Warn("entity status",
						"logical_up", logicalUP,
						"type", k.EntityStatus.GetEntityType(),
						"entity", k.EntityStatus.GetEntityId(),
						"result", k.EntityStatus.GetResult(),
						"detail", k.EntityStatus.GetDetail())
				}
			case *upv1.UpMessage_SyncAck:
				// The first acknowledges the full sync; every later
				// one a live batch, releasing its place in the window
				// (ADR 0010: SyncAck is the ack). The stream is in
				// order, so the sync's comes before any live batch's.
				if synced.Swap(true) {
					a.q.acked()
					break
				}
				s.log.Info("sync ack", "logical_up", logicalUP,
					"gen", k.SyncAck.GetGeneration().GetValue(),
					"applied", k.SyncAck.GetApplied(), "failed", k.SyncAck.GetFailed())
			case *upv1.UpMessage_StatusReport:
				// The UP's own view of convergence (ADR 0022): kept
				// per association for the operational state tree
				// and logged so the lab can assert it.
				r := k.StatusReport
				s.mu.Lock()
				a.status = r
				s.mu.Unlock()
				s.stateChanged(logicalUP)
				if s.log.Enabled(context.Background(), slog.LevelDebug) {
					s.log.Debug("up status", "logical_up", logicalUP,
						"applied_generation", r.GetAppliedGeneration().GetValue(),
						"dataplane_epoch", r.GetDataplaneEpoch(),
						"mirror_generation", r.GetMirrorGeneration().GetValue(),
						"srgs", srgSummary(r.GetSrgs()), "ports", portSummary(r.GetPorts()))
				}
				if s.Bus != nil {
					s.Bus.Publish(bus.Event{Topic: bus.TopicUpStatus, Key: logicalUP, At: time.Now(), Msg: r})
				}
			case *upv1.UpMessage_AuditReport:
				if s.checkAudit(logicalUP, a, k.AuditReport) {
					// A drifted UP is resynced, not reasoned about,
					// on its stream (applyq.go; ADR 0010, per-type
					// dump-and-diff when generation resume lands).
					a.q.owe()
				}
			case *upv1.UpMessage_SessionEvent:
				// A UP-detected session fact (a keepalive timeout, a
				// quota crossed) is the pipeline's to act on through
				// its one routine (ADR 0032 point 4); the server only
				// publishes it, keyed by the reporting UP so the
				// pipeline can check it against placement.
				e := k.SessionEvent
				if s.log.Enabled(context.Background(), slog.LevelDebug) {
					s.log.Debug("session event", "logical_up", logicalUP, "session", e.GetSessionId(),
						"type", e.GetType(), "detail", e.GetDetail())
				}
				if s.Bus != nil {
					s.Bus.Publish(bus.Event{Topic: bus.TopicSessionEvents, Key: logicalUP, At: time.Now(), Msg: e})
				}
			case *upv1.UpMessage_SessionStats:
				// A session's counters (TR-459 4.5.46: pushed on the
				// interval, answered for a query, final before a
				// deletion's status): the pipeline's accounting source
				// (ADR 0033 point 6), published keyed by the reporting
				// UP so the pipeline attributes it to the member.
				r := k.SessionStats
				// Per session, so debug only and gated before the
				// attributes are built (design/cp-performance-and-
				// logging.md logging rule 3); "final" tells the last
				// report from the periodic ones, and the lab reads
				// the member's last counters from it with debug on.
				if s.log.Enabled(context.Background(), slog.LevelDebug) {
					s.log.Debug("session stats", "logical_up", logicalUP, "session", r.GetSessionId(), "final", r.GetFinal(),
						"rx_packets", r.GetCounters().GetIpv4RxPackets()+r.GetCounters().GetIpv6RxPackets()+r.GetCounters().GetL2RxPackets(),
						"rx_bytes", r.GetCounters().GetIpv4RxBytes()+r.GetCounters().GetIpv6RxBytes()+r.GetCounters().GetL2RxBytes(),
						"tx_packets", r.GetCounters().GetIpv4TxPackets()+r.GetCounters().GetIpv6TxPackets()+r.GetCounters().GetL2TxPackets(),
						"tx_bytes", r.GetCounters().GetIpv4TxBytes()+r.GetCounters().GetIpv6TxBytes()+r.GetCounters().GetL2TxBytes())
				}
				if s.Bus != nil {
					s.Bus.Publish(bus.Event{Topic: bus.TopicSessionStats, Key: logicalUP, At: time.Now(), Msg: r})
				}
			case *upv1.UpMessage_RoutingShow:
				s.showAnswered(k.RoutingShow)
			case *upv1.UpMessage_Heartbeat:
			default:
			}
		}
	}()

	audit := time.NewTicker(s.AuditInterval)
	defer audit.Stop()
	var beat <-chan time.Time
	if s.HeartbeatInterval > 0 {
		t := time.NewTicker(s.HeartbeatInterval)
		defer t.Stop()
		beat = t.C
	}
	var beats uint64
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-recvErr:
			return err
		case <-beat:
			// ADR 0010: the association is declared down after misses
			// intervals with nothing from the UP; the UP sends its own
			// at the Welcome's interval, and any message counts. The
			// CP's heartbeat is the other direction ADR 0010 names.
			if silent := time.Since(time.Unix(0, heard.Load())); synced.Load() && reading.Load() && silent >= s.declareAfter() {
				missed = true
				s.log.Warn("association declared down, heartbeats missed", "logical_up", logicalUP, "epoch", epoch, "silent", silent)
				return fmt.Errorf("association declared down: nothing from %s for %s", logicalUP, silent)
			}
			beats++
			if err := send(&upv1.CpMessage{Kind: &upv1.CpMessage_Heartbeat{Heartbeat: &upv1.Heartbeat{Sequence: beats}}}); err != nil {
				return err
			}
		case <-a.q.kick:
			// An owed resync first, once the window has drained
			// (applyq.go); then as many batches as the window has room
			// for. An ack from the receive loop kicks again.
			s.mu.Lock()
			resync := a.q.takeResync()
			if resync {
				entities, gen = s.entitiesForLocked(logicalUP), s.gen
			}
			s.mu.Unlock()
			if resync {
				s.log.Info("resync", "logical_up", logicalUP, "epoch", epoch, "gen", gen, "entities", len(entities))
				if err := sendSync(send, entities, gen); err != nil {
					return err
				}
			}
			for batch := a.q.next(); batch != nil; batch = a.q.next() {
				if err := send(&upv1.CpMessage{Kind: &upv1.CpMessage_Apply{Apply: batch}}); err != nil {
					return err
				}
			}
		case <-audit.C:
			if err := send(&upv1.CpMessage{Kind: &upv1.CpMessage_AuditRequest{AuditRequest: &upv1.AuditRequest{}}}); err != nil {
				return err
			}
		case <-a.audits:
			if err := send(&upv1.CpMessage{Kind: &upv1.CpMessage_AuditRequest{AuditRequest: &upv1.AuditRequest{}}}); err != nil {
				return err
			}
		case q := <-a.queries:
			if err := send(&upv1.CpMessage{Kind: &upv1.CpMessage_StatsQuery{StatsQuery: q}}); err != nil {
				return err
			}
		case q := <-a.routingShows:
			if err := send(&upv1.CpMessage{Kind: &upv1.CpMessage_RoutingShow{RoutingShow: q}}); err != nil {
				return err
			}
		case act := <-a.actions:
			if err := send(&upv1.CpMessage{Kind: &upv1.CpMessage_Action{Action: act}}); err != nil {
				return err
			}
		}
	}
}

// Announce sends the SrgAnnounce Action for the group to one
// associated UP (srg.proto; the operator's announce, ADR 0044 point
// 8): the member re-announces every gateway it holds for the group,
// so addresses stays empty. Consumed once, never acknowledged (the
// Action is an event, sci.proto): the answer is that it was sent. A
// UP that is not associated, or whose channel is full, is an error
// the handler reports.
func (s *Server) Announce(logicalUP, srgID string) error {
	s.mu.Lock()
	a, ok := s.assoc[logicalUP]
	s.mu.Unlock()
	if !ok {
		return fmt.Errorf("announce: %s is not associated", logicalUP)
	}
	act := &upv1.Action{Id: fmt.Sprintf("announce-%s-%d", srgID, time.Now().UnixNano()),
		Kind: &upv1.Action_SrgAnnounce{SrgAnnounce: &upv1.SrgAnnounce{SrgId: srgID}}}
	select {
	case a.actions <- act:
		s.log.Info("srg announce sent", "logical_up", logicalUP, "srg", srgID, "action", act.GetId())
		return nil
	default:
		return fmt.Errorf("announce: %s action channel full", logicalUP)
	}
}

// RestartDataplane sends the DataplaneRestart Action to one associated
// UP (ADR 0049 point 4; the operator's restart-dataplane): consumed
// once and never acknowledged, the handler answers from the UP's next
// report of a new dataplane epoch. A UP that is not associated, or
// whose channel is full, is an error the handler reports.
func (s *Server) RestartDataplane(logicalUP string) error {
	s.mu.Lock()
	a, ok := s.assoc[logicalUP]
	s.mu.Unlock()
	if !ok {
		return fmt.Errorf("dataplane restart: %s is not associated", logicalUP)
	}
	act := &upv1.Action{Id: fmt.Sprintf("restart-%s-%d", logicalUP, time.Now().UnixNano()),
		Kind: &upv1.Action_DataplaneRestart{DataplaneRestart: &upv1.DataplaneRestart{}}}
	select {
	case a.actions <- act:
		s.log.Info("dataplane restart sent", "logical_up", logicalUP, "action", act.GetId())
		return nil
	default:
		return fmt.Errorf("dataplane restart: %s action channel full", logicalUP)
	}
}

// QueryStats sends a StatsQuery for the sessions to one associated UP
// (TR-459 4.5.46 polling method, R-95); the answer comes back as a
// SessionStatsReport on the bus like a push. A UP that is not
// associated, or one whose query channel is full, is an error the
// pipeline counts and goes on without (it reports from what it holds).
func (s *Server) QueryStats(logicalUP string, sessionIDs []string) error {
	s.mu.Lock()
	a, ok := s.assoc[logicalUP]
	s.mu.Unlock()
	if !ok {
		return fmt.Errorf("stats query: %s is not associated", logicalUP)
	}
	select {
	case a.queries <- &upv1.StatsQuery{SessionIds: sessionIDs}:
		return nil
	default:
		return fmt.Errorf("stats query: %s query channel full", logicalUP)
	}
}

// checkAudit compares the UP's digests with this shard's own over the
// same entities (contract.Digests on both sides) and records the
// outcome on the association. Reports true on a mismatch.
func (s *Server) checkAudit(logicalUP string, a *association, report *upv1.AuditReport) bool {
	s.mu.Lock()
	// The report is the mirror at the request's place in the stream; it
	// agrees with the server's state only when every batch for this UP
	// has been applied and acknowledged. With batches queued or in the
	// window (ADR 0010) the difference is the window, not drift, and a
	// verdict now resynced a UP in the middle of a storm (vbng #279's
	// storm, five resyncs in one wave): the audit waits for the next
	// tick. ApplyTo pushes under s.mu, so the two reads agree.
	if !a.q.idle() {
		s.mu.Unlock()
		if s.log.Enabled(context.Background(), slog.LevelDebug) {
			s.log.Debug("audit deferred, applies in flight", "logical_up", logicalUP)
		}
		return false
	}
	entities := s.entitiesForLocked(logicalUP)
	gen := s.gen
	s.mu.Unlock()
	bad := contract.CompareDigests(contract.Digests(entities, gen), report.GetDigests())
	s.mu.Lock()
	a.auditAt = time.Now()
	a.auditBad = bad
	s.mu.Unlock()
	s.stateChanged(logicalUP)
	if len(bad) > 0 {
		s.log.Warn("audit mismatch, resyncing", "logical_up", logicalUP, "entity_types", bad)
		return true
	}
	s.log.Info("audit clean", "logical_up", logicalUP, "generation", gen)
	return false
}

// noteRefusal keeps an entity's refusal while it stands: the reason is
// the latest, since is when the refusals began, and the entity taken
// ends it. An agent older than the status's type names no entity.
func (s *Server) noteRefusal(a *association, st *upv1.EntityStatus) {
	if st.GetEntityType() == "" {
		return
	}
	key := entityKey{st.GetEntityType(), st.GetEntityId()}
	s.mu.Lock()
	defer s.mu.Unlock()
	if st.GetResult() == upv1.ApplyResult_APPLY_RESULT_OK {
		delete(a.refused, key)
		return
	}
	since := time.Now()
	if was, ok := a.refused[key]; ok {
		since = was.Since
	}
	if a.refused == nil {
		a.refused = map[entityKey]contract.Refusal{}
	}
	a.refused[key] = contract.Refusal{Type: key.typeName, ID: key.id, Reason: st.GetDetail(), Since: since}
}

// Refusals lists what the UP refuses of what is placed on it, by type and
// id; none for a UP that is not associated.
func (s *Server) Refusals(logicalUP string) []contract.Refusal {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.assoc[logicalUP]
	if !ok {
		return nil
	}
	out := make([]contract.Refusal, 0, len(a.refused))
	for key, r := range a.refused {
		// A status can cross the entity's deletion on the stream.
		_, own := s.perUP[logicalUP][key]
		if _, shared := s.state[key]; !own && !shared {
			delete(a.refused, key)
			continue
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(x, y contract.Refusal) int {
		return cmp.Or(strings.Compare(x.Type, y.Type), strings.Compare(x.ID, y.ID))
	})
	return out
}

// UpStatus is the connected UP's latest StatusReport, nil when it has
// not reported or is not associated.
func (s *Server) UpStatus(logicalUP string) *upv1.StatusReport {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a, ok := s.assoc[logicalUP]; ok {
		return a.status
	}
	return nil
}

// SrgOperational is what a member last reported for one group (R-33),
// the signal the switchover procedure waits on (4.5.47.2).
func (s *Server) SrgOperational(logicalUP, srgID string) (upv1.SrgStatus_OperationalState, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.assoc[logicalUP]
	if !ok || a.status == nil {
		return upv1.SrgStatus_OPERATIONAL_STATE_UNSPECIFIED, false
	}
	for _, st := range a.status.GetSrgs() {
		if st.GetSrgId() == srgID {
			return st.GetOperationalState(), true
		}
	}
	return upv1.SrgStatus_OPERATIONAL_STATE_UNSPECIFIED, false
}

// srgSummary renders group states for the log the lab asserts on:
// "srg-1=ACTIVE/UP srg-2=BACKUP/UP"; a group with a detail (the UP's
// reason for CONDITION_ERROR, a 6.9.22 prefix condition among them,
// RT-14) carries it after the condition in parentheses.
func srgSummary(srgs []*upv1.SrgStatus) string {
	parts := make([]string, 0, len(srgs))
	for _, s := range srgs {
		p := fmt.Sprintf("%s=%s/%s", s.GetSrgId(),
			strings.TrimPrefix(s.GetOperationalState().String(), "OPERATIONAL_STATE_"),
			strings.TrimPrefix(s.GetCondition().String(), "CONDITION_"))
		if s.GetDetail() != "" {
			p += "(" + s.GetDetail() + ")"
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, " ")
}

// portSummary renders port links for the same line: "access0=up
// core0=down" (R-35).
func portSummary(ports []*upv1.PortStatus) string {
	parts := make([]string, 0, len(ports))
	for _, p := range ports {
		link := "down"
		if p.GetLinkUp() {
			link = "up"
		}
		parts = append(parts, p.GetPort()+"="+link)
	}
	return strings.Join(parts, " ")
}

// RequestAudit asks the connected UP for its digests now (ADR 0010 on
// demand, after a recovery event). A UP that is not associated is
// ignored: it will be audited when it comes back.
func (s *Server) RequestAudit(logicalUP string) {
	s.mu.Lock()
	a, ok := s.assoc[logicalUP]
	s.mu.Unlock()
	if !ok {
		return
	}
	select {
	case a.audits <- struct{}{}:
	default:
	}
}

// LastAudit reports when the UP was last audited and which entity
// types disagreed; a zero time means never on this association.
func (s *Server) LastAudit(logicalUP string) (at time.Time, mismatched []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.assoc[logicalUP]
	if !ok {
		return time.Time{}, nil
	}
	return a.auditAt, append([]string(nil), a.auditBad...)
}
