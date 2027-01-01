// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"errors"
	"fmt"
	"net"
	"sort"
	"time"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// The Place stage (stage 2b of cp-admission-pipeline.md; ADR 0065
// points 2 and 3; design/access-handover-and-srg.md "Placement"): the
// resilience group a session belongs to is chosen once, at admission,
// among the candidate groups of its circuit, and every later frame of
// the subscriber resolves to the same group from the record. TR-459
// 4.4.3 tags a session with its SGRP at establishment, 4.4.8 lets the
// sessions of one logical port sit in different SGRPs, and R-71 and
// R-74 make the choice the CP's, by policy (LB-4, LB-7, LB-8).
//
// A frontend calls Place at its trigger as it calls Identify and
// learns the group, never the rule (rule 9: a new access protocol
// touches no core file).

// ErrNotGroupsActive is Place's answer to a frame punted by a member
// that is not the active member of the subscriber's group: on a port
// in several groups every member active for one of them punts the
// same frame (the driver's gate is "a port punts unless every group
// of the port is backup here"), and only the group's active member's
// copy is the subscriber's (ADR 0065 point 3, LB-25). The core has
// counted it; the frontend drops the frame and says nothing.
var ErrNotGroupsActive = errors.New("place stage: punt from a member that is not the group's active")

// ErrNoGroup is Place's answer for a circuit on a port that no
// resilience group lists (ADR 0149). No commit makes one: it is a
// configuration stored before the rule, which the control plane starts
// on as stored and says so (config.Open). Its subscribers are answered
// nothing, where a reply through the punting member would hand out an
// address for a session no user plane is given. Counted place-refused.
var ErrNoGroup = errors.New("its port is in no resilience-group, so its subscribers are not served: add the port to a member of one, a group of that one user plane included")

// accessView is what the core reads of the access subtree: the
// circuits with their parent, profile and candidate groups, and the
// groups with their members' logical ports.
type accessView struct {
	Circuits struct {
		Circuit []circuitView `json:"circuit"`
	} `json:"circuits"`
	ResilienceGroups struct {
		ResilienceGroup []struct {
			Config struct {
				Name             string `json:"name"`
				ActiveMember     string `json:"active-member"`
				TrackLogicalPort bool   `json:"track-logical-port"`
				SubscriberRoutes bool   `json:"subscriber-routes"`
			} `json:"config"`
			Members struct {
				Member []struct {
					Config struct {
						UserPlane   string   `json:"user-plane"`
						LogicalPort []string `json:"logical-port"`
					} `json:"config"`
				} `json:"member"`
			} `json:"members"`
		} `json:"resilience-group"`
	} `json:"resilience-groups"`
}

type circuitView struct {
	Config struct {
		ID                string   `json:"id"`
		SubscriberProfile string   `json:"subscriber-profile"`
		ResilienceGroups  []string `json:"resilience-groups"`
	} `json:"config"`
	Handover struct {
		Config struct {
			Port            string `json:"port"`
			VxlanTerminator string `json:"vxlan-terminator"`
		} `json:"config"`
		Tags struct {
			Tag []struct {
				Config struct {
					Any bool `json:"any"`
				} `json:"config"`
			} `json:"tag"`
		} `json:"tags"`
	} `json:"handover"`
}

// parent is the logical port the circuit hangs from: its VXLAN
// terminator, which osvbng-access sets only on a VXLAN_TERMINATOR parent
// with no port, or its port. A terminator is a logical port of its
// group (ADR 0028 point 2; design/vxlan.md "The tree"), so its name is
// read exactly as a port's here: the groups whose members list it are
// the circuit's candidates and placement is unchanged (ADR 0065).
func (c circuitView) parent() string {
	if t := c.Handover.Config.VxlanTerminator; t != "" {
		return t
	}
	return c.Handover.Config.Port
}

// candidates is every circuit's candidate groups in name order (ADR
// 0065 point 2): the groups the circuit names, else every group whose
// members' logical ports carry the circuit's port. A circuit on a port
// no group lists is present with none, and a circuit with no port is
// absent.
//
// Each group's active member is the member that serves it by the CP's
// orders (contract.Serving, ADR 0067 point 7, SWR-18): every reply,
// the drop of another member's punt, the load and the accounting
// member follow the member that holds the role, which is not the
// configured leaf while a switchover is held. Nil orders, a verifier
// reading a candidate tree, takes the leaf.
//
// The second result is every group by its name, whatever circuits it
// carries: what an inject addressed to an entity resolves its serving
// member from (handoff.go InjectEntity; ADR 0071 point 6).
func (a *accessView) candidates(orders contract.Orders) (map[string][]placement, map[string]placement) {
	byName := map[string]placement{}
	byPort := map[string][]string{}
	for _, g := range a.ResilienceGroups.ResilienceGroup {
		pl := placement{group: g.Config.Name, ports: map[string][]string{}}
		seen := map[string]bool{}
		for _, m := range g.Members.Member {
			pl.members = append(pl.members, m.Config.UserPlane)
			pl.ports[m.Config.UserPlane] = m.Config.LogicalPort
			for _, port := range m.Config.LogicalPort {
				if !seen[port] {
					seen[port] = true
					byPort[port] = append(byPort[port], g.Config.Name)
				}
			}
		}
		pl.active = contract.Serving(orders, g.Config.Name, g.Config.ActiveMember, pl.members, g.Config.TrackLogicalPort)
		byName[g.Config.Name] = pl
	}
	out := map[string][]placement{}
	for _, c := range a.Circuits.Circuit {
		names := c.Config.ResilienceGroups
		if len(names) == 0 {
			names = byPort[c.parent()]
		}
		names = append([]string(nil), names...)
		sort.Strings(names)
		if c.parent() != "" {
			// Present with no candidate: a circuit on a port no group
			// lists, which Place refuses (ADR 0149). A circuit with no
			// port (a tunnel group's) is placed by its tunnel and stays
			// absent.
			out[c.Config.ID] = nil
		}
		for _, name := range names {
			if pl, ok := byName[name]; ok {
				out[c.Config.ID] = append(out[c.Config.ID], pl)
			}
		}
	}
	return out, byName
}

// CircuitGroups is every circuit's candidate groups by name, in name
// order, from a tree: what a verifier of another module needs to hold
// a rule per candidate group (the ipam module's pools, ADR 0065 point
// 5). A circuit in no group is absent.
func CircuitGroups(t *config.Tree) map[string][]string {
	var access accessView
	// The module is compiled in and the path is its own; a decode
	// failure would be a schema the loader refused.
	_ = t.Decode(accessPath, &access)
	out := map[string][]string{}
	candidates, _ := access.candidates(nil)
	for circuit, cands := range candidates {
		for _, pl := range cands {
			out[circuit] = append(out[circuit], pl.group)
		}
	}
	return out
}

// placementOf is where a session of a circuit lives: its group's
// placement, every circuit being in a group (ADR 0149). A circuit of
// a configuration stored before that rule that is in none is placed
// nowhere, and so serves nobody until it is given one. The group is
// the session's record's; a record that names
// none, or one the circuit no longer has, resolves to the circuit's
// one group when it has exactly one (a record written before ADR
// 0065, a group renamed under its sessions), which is what the
// placement view derived from the port before the session carried its
// group. With several candidates and no match the session is placed
// nowhere: nothing is guessed (rule 8a). The operator sees such a
// session where sessions are read (vbng #513): its entry of the
// subscribers list has neither resilience-group nor forwarding-member,
// and statistics/sessions counts it in the one ESTABLISHED row whose
// resilience-group and user-plane are both empty.
func (v *profilesView) placementOf(acID, group string) placement {
	cands := v.candidates[acID]
	for _, pl := range cands {
		if pl.group == group {
			return pl
		}
	}
	if len(cands) == 1 {
		return cands[0]
	}
	return placement{}
}

// recordGroups writes its group to the record of every restored
// session that names none while its circuit is in exactly one group: a
// session admitted before the record carried the group (vbng #485) is
// that group's, and the name must be on the record before an operator
// adds a second group to the port, when placementOf could no longer
// tell. Called by Restore, before the first punt, which is why it
// reads the index without the mutex as the replay above it does. A
// write the journal refuses is logged and tried again at the next
// start. The group stays on the context in memory all the same, on
// purpose (vbng #513): it is the session's group whether or not the
// record says so yet, the session resolves to it meanwhile even if a
// second group joins the port, and every later write of the context
// (an accounting state, a renewal) carries it to the record.
func (p *Pipeline) recordGroups() {
	v := p.view()
	for id, s := range p.sessions {
		if s.sc.GetResilienceGroup() != "" {
			continue
		}
		cands := v.candidates[s.circuit]
		if len(cands) != 1 {
			continue
		}
		s.sc.ResilienceGroup = cands[0].group
		if _, err := p.j.Append(&journalv1.Record{Kind: journalv1.Kind_KIND_SESSION_CONTEXT, Key: id, Body: &journalv1.Record_SessionContext{SessionContext: s.sc}}); err != nil {
			p.sample.Error("recording a restored session's group failed", "key", s.key, "err", err)
		}
	}
}

// several reports whether the circuit's sessions are spread over more
// than one group, which is when a frame names its group (CpFrame.
// srg_id) and a punt from another member is another group's copy. A
// circuit in one group behaves exactly as before ADR 0065.
func (v *profilesView) several(acID string) bool { return len(v.candidates[acID]) > 1 }

// placementFor is the placement of an installed session, from its
// record.
func (v *profilesView) placementFor(sc interface {
	GetCircuit() string
	GetResilienceGroup() string
}) placement {
	return v.placementOf(sc.GetCircuit(), sc.GetResilienceGroup())
}

// forwarding is the member that forwards for a placement: the group's
// active member, or its first member while a group that names none
// (placement balanced) has not been ordered yet, which is the moment
// between its commit and its first reconcile (contract.Serving).
func (pl placement) forwarding() string {
	if pl.active != "" {
		return pl.active
	}
	if len(pl.members) > 0 {
		return pl.members[0]
	}
	return ""
}

// isActive reports whether a UP forwards for the placement: the
// group's active member, or any member in the moment forwarding
// describes.
func (pl placement) isActive(logicalUP string) bool {
	if pl.active != "" {
		return pl.active == logicalUP
	}
	for _, up := range pl.members {
		if up == logicalUP {
			return true
		}
	}
	return false
}

// Place is stage 2b: it resolves the group of the subscriber's session
// and binds the frame to it, so that every reply of the frame leaves
// through that group's active member, Members and the capability gates
// read that group's members, and Admit and Commit write the group to
// the admission record and the session context (LB-2, LB-23). Called
// before the first reply, under the key's serialization; a first frame
// whose reply holds no state (a PADI: rfc2516 sec 9, nothing is
// allocated until the PADR proves the host reachable) calls it outside
// one, which is safe because Place journals nothing: the frontend
// carries Group to the next step through its protocol (the AC-Cookie)
// and hands it back as carried.
//
// The order (ADR 0065 point 3):
//
//  1. The record: the key's session context, else its attempt in
//     flight, else the placement pending for it (pendingPlacement),
//     else its lease (a returning DHCP client keeps its address and so
//     its gateway and server, rfc2131 4.3.2 INIT-REBOOT and 4.4.5
//     RENEWING, DH4-29), whose pool is bound to the group.
//     A record that names a group the circuit no longer has (the
//     configuration changed in mid-exchange) is no record: the attempt
//     cannot go on in a group that cannot serve its circuit, so the
//     frame falls through to the rule and the session is installed in,
//     and its record names, the group chosen now. Refusing the frame
//     instead would hold the client to its retransmissions for a
//     change the operator made (vbng #513).
//  2. carried: the group an earlier step of this attempt was placed in
//     where the protocol itself carried it back (a PPPoE AC-Cookie,
//     rfc2516 sec 9: the PADO holds no state). "" when there is none.
//  3. The rule (chooseGroup).
//
// A frame that a member other than the placed group's active punted is
// refused with ErrNotGroupsActive and counted
// punts-dropped-not-the-groups-active: on a port in several groups
// every member active for one of them punts a subscriber's broadcast,
// and the copy answered is the one the group's active member punted
// (ADR 0065 point 3, LB-25). That holds for a first frame too: its
// placement is pending from the first copy to arrive, whichever member
// sent it, so the active member's copy lands in the same group and is
// the one answered, and the order two CPRi streams delivered the
// copies in costs nothing. A circuit in one group, or in none, is
// placed as before ADR 0065 and nothing is dropped.
func (f *FrameContext) Place(key, carried string) error {
	p := f.p
	v := p.view()
	now := p.now()
	acID, recorded, installed := f.trigger.ACID, "", false
	p.mu.Lock()
	if s, ok := p.sessions[SessionID(key)]; ok {
		acID, recorded, installed = s.circuit, s.sc.GetResilienceGroup(), true
	} else if a, ok := p.admissions[key]; ok {
		if a.circuit != "" {
			acID = a.circuit
		}
		recorded = a.group
	}
	if pend, ok := p.pending[key]; ok && recorded == "" && !installed && now.Sub(pend.seen) < pendingPlacementLife {
		recorded = pend.group
	}
	p.mu.Unlock()
	cands, onPort := v.candidates[acID]
	if onPort && len(cands) == 0 {
		p.count("place-refused")
		p.mu.Lock()
		p.dropPending(key)
		p.mu.Unlock()
		return fmt.Errorf("place stage: circuit %s: %w", acID, ErrNoGroup)
	}
	pl, ok := candidate(cands, recorded)
	if !ok && len(cands) > 1 {
		if bind, held := p.allocator.Lookup(key); held {
			pl, ok = candidate(cands, v.bindingGroup(bind))
		}
	}
	if !ok && len(cands) > 1 && carried != "" {
		if pl, ok = candidate(cands, carried); !ok {
			return fmt.Errorf("place stage: circuit %s is not in resilience-group %s", acID, carried)
		}
	}
	switch {
	case ok:
	case len(cands) < 2:
		// One group, or none: nothing to choose.
		pl = v.placementOf(acID, "")
	default:
		var err error
		if pl, err = p.chooseAndHold(v, key, acID, f.entityType(), cands, now); err != nil {
			p.count("place-refused")
			return err
		}
	}
	if !installed {
		err := f.refuseLine(key, acID, pl.members)
		if err == nil {
			err = f.refuseFull(v, key, pl)
		}
		if err != nil {
			p.count("place-refused")
			p.mu.Lock()
			p.dropPending(key)
			p.mu.Unlock()
			return err
		}
	}
	several := len(cands) > 1
	// The copy of another member: dropped. A frame that did not arrive
	// on the subscriber's circuit (a server's reply from the core side)
	// is no member's copy.
	other := several && acID == f.trigger.ACID && !pl.isActive(f.trigger.LogicalUP)
	if !installed {
		p.mu.Lock()
		// A dropped copy says nothing new of an attempt already
		// pending: it does not keep an abandoned one alive.
		if _, pending := p.pending[key]; !pending || !other {
			p.placePending(key, acID, pl.group, f.entityType(), now)
		}
		p.mu.Unlock()
	}
	if other {
		p.count("punts-dropped-not-the-groups-active")
		return ErrNotGroupsActive
	}
	f.placement, f.placed, f.several = pl, true, several
	return nil
}

// pendingPlacement is a subscriber placed and not yet installed: the
// group, and when a frame of it was last placed. It is the rule's view
// of the sessions on their way, without which every subscriber of a
// burst would see the same load and take the same group: after an
// outage, when everyone returns at once, the whole port would land on
// one member, which is the case the work package exists for. It is
// also what keeps a subscriber's frames in one group between its first
// frame and its admission record (a PADI's two copies, a DISCOVER's).
// Memory only and never journaled: an attempt cut short by a restart
// is the client's to retry (RS-12), and the record takes over the
// moment there is one. Dropped when the session is installed, when the
// attempt ends, and when no frame has placed it for
// pendingPlacementLife. Kept for every circuit: it is also what the
// members' session limit counts beside the sessions they hold
// (refuseFull), so entityType is the kind of session it is on its way
// to being.
type pendingPlacement struct {
	circuit, group string
	entityType     string
	seen           time.Time
}

// pendingPlacementLife bounds how long an abandoned first frame weighs
// on the load and holds its group: longer than any establishment's
// gap between frames (a DHCP retransmission, the PPP restart timer, an
// AAA exchange), short against a session's life. Not a leaf: it tunes
// nothing an operator observes.
const pendingPlacementLife = 30 * time.Second

// chooseAndHold is the rule and its pending entry as one step. The
// punt workers place different subscribers at the same instant, and a
// choice read from a load that another worker's choice has not yet
// entered sends both to the same group: six subscribers arriving
// together landed four and two. One choice at a time, each counted
// before the next reads the load. The key's own pending placement is
// read again under the lock, since a copy of the same first frame from
// another member may have been placed since Place looked.
func (p *Pipeline) chooseAndHold(v *profilesView, key, acID, entityType string, cands []placement, now time.Time) (placement, error) {
	p.placeMu.Lock()
	defer p.placeMu.Unlock()
	p.mu.Lock()
	held := ""
	if pend, ok := p.pending[key]; ok {
		if now.Sub(pend.seen) < pendingPlacementLife {
			held = pend.group
		} else {
			// The key's own attempt that no frame refreshed and the
			// timer has not dropped yet: it holds the subscriber to
			// nothing, so it must not weigh on the choice made for the
			// same subscriber either, or the returning client is pushed
			// away from the group its dead attempt still counts in
			// (vbng #513).
			p.dropPending(key)
		}
	}
	p.mu.Unlock()
	if pl, ok := candidate(cands, held); ok {
		return pl, nil
	}
	pl, err := p.chooseGroup(v, acID, cands)
	if err != nil {
		return placement{}, err
	}
	p.mu.Lock()
	p.placePending(key, acID, pl.group, entityType, now)
	p.mu.Unlock()
	return pl, nil
}

// placePending records or refreshes the key's pending placement.
// Caller holds p.mu.
func (p *Pipeline) placePending(key, circuit, group, entityType string, now time.Time) {
	if pend, ok := p.pending[key]; ok {
		if pend.group == group && pend.circuit == circuit && pend.entityType == entityType {
			pend.seen = now
			return
		}
		p.dropPending(key)
	}
	pend := &pendingPlacement{circuit: circuit, group: group, entityType: entityType, seen: now}
	p.pending[key] = pend
	p.pendingChanged(pend, true)
}

// dropPending forgets the key's pending placement, if it has one.
// Caller holds p.mu.
func (p *Pipeline) dropPending(key string) {
	if pend, ok := p.pending[key]; ok {
		delete(p.pending, key)
		p.pendingChanged(pend, false)
	}
}

// expirePending drops the pending placements no frame has refreshed
// for pendingPlacementLife; the timer calls it.
func (p *Pipeline) expirePending(now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for key, pend := range p.pending {
		if now.Sub(pend.seen) >= pendingPlacementLife {
			p.dropPending(key)
		}
	}
}

// pendingChanged adjusts the load for a pending placement entering
// (true) or leaving, as loadChanged does for a session. Caller holds
// p.mu.
func (p *Pipeline) pendingChanged(pend *pendingPlacement, entered bool) {
	v := p.profiles.Load()
	if !p.load.valid || v == nil || p.load.view != v.seq {
		p.load.valid = false
		return
	}
	p.load.adjust(v.placementOf(pend.circuit, pend.group), pend.entityType, entered)
}

// Group is the resilience group Place bound the frame to, "" for a
// circuit in no group: what a frontend reads its group-scoped facts by
// (the virtual MAC's link-local) and carries through its protocol.
func (f *FrameContext) Group() string { return f.placement.group }

func candidate(cands []placement, group string) (placement, bool) {
	if group == "" {
		return placement{}, false
	}
	for _, pl := range cands {
		if pl.group == group {
			return pl, true
		}
	}
	return placement{}, false
}

// chooseGroup is the rule for a subscriber with no record (ADR 0065
// point 3; TR-459 R-74: by policy, weighing the UPs' current load and
// the UPs that are unavailable). The candidates that can serve are
// those whose active member is associated and reports none of its
// logical ports in the group down (a member whose report carries no
// port says nothing about its links, as the Promoter reads it). Among
// them the group whose active member is active for the fewest
// sessions: by the fraction of max-sessions in use when the active of
// every such candidate advertises one (the capability is the weight),
// by the plain count otherwise; ties go to the first group name. None
// refuses the admission, naming the circuit and why each group was
// passed over.
func (p *Pipeline) chooseGroup(v *profilesView, acID string, cands []placement) (placement, error) {
	type option struct {
		pl       placement
		sessions uint64
		max      uint64
	}
	var opts []option
	var passed []string
	weighted := true
	load := p.activeSessions(v)
	for _, pl := range cands {
		if !p.store.Associated(pl.active) {
			passed = append(passed, pl.group+" (active member "+pl.active+" is not associated)")
			continue
		}
		if down := portsDown(p.store.UpStatus(pl.active), pl.ports[pl.active]); len(down) > 0 {
			passed = append(passed, fmt.Sprintf("%s (active member %s reports %v down)", pl.group, pl.active, down))
			continue
		}
		o := option{pl: pl, sessions: load[pl.active]}
		if caps, ok := p.store.Capabilities(pl.active); ok {
			o.max = caps.GetMaxSessions()
		}
		if o.max == 0 {
			weighted = false
		}
		opts = append(opts, o)
	}
	if len(opts) == 0 {
		return placement{}, fmt.Errorf("place stage: circuit %s has no resilience group that can serve: %v", acID, passed)
	}
	best := opts[0]
	for _, o := range opts[1:] {
		// cands is in name order, so a strict less keeps the tie with
		// the first name. The weighted comparison is sessions/max
		// cross-multiplied, exact in integers.
		less := o.sessions < best.sessions
		if weighted {
			less = o.sessions*best.max < best.sessions*o.max
		}
		if less {
			best = o
		}
	}
	return best.pl, nil
}

// portsDown is the subset of ports the member's report says are down;
// a nil report, or a port the report does not carry, is not known
// down.
func portsDown(r *upv1.StatusReport, ports []string) []string {
	var down []string
	for _, ps := range r.GetPorts() {
		if ps.GetLinkUp() {
			continue
		}
		for _, port := range ports {
			if ps.GetPort() == port {
				down = append(down, port)
			}
		}
	}
	return down
}

// sessionLoad is the sessions by forwarding member (the member the
// session-count list of ADR 0044 point 9 keys by): the installed ones
// and the ones on their way (pendingPlacement). Kept for the rule: a
// pass over every session per admission would be the admission rate's
// bound at scale. Valid for one view generation, since a switchover or
// a group edit moves the forwarding member of sessions that did not
// change; rebuilt on the first read after one and adjusted as sessions
// and pending placements come and go. Under p.mu.
type sessionLoad struct {
	// view is the seq of the view the counts were made under: a new
	// configuration generation and a moved order (a held switchover
	// released, ADR 0067 point 8) both build a new one.
	view     uint64
	valid    bool
	byMember map[string]uint64
	// held is the sessions of one kind on every member they are placed
	// on, the backup members included: a member holds a session entity
	// whether or not it forwards for it, and its table of that kind is
	// what max-sessions bounds (refuseFull).
	held map[heldKey]uint64
}

type heldKey struct{ up, entityType string }

func (l *sessionLoad) adjust(pl placement, entityType string, entered bool) {
	if up := pl.forwarding(); up != "" {
		if entered {
			l.byMember[up]++
		} else if l.byMember[up] > 0 {
			l.byMember[up]--
		}
	}
	for _, up := range pl.members {
		k := heldKey{up, entityType}
		if entered {
			l.held[k]++
		} else if l.held[k] > 0 {
			l.held[k]--
		}
	}
}

// GroupSessions is the installed sessions by the resilience group
// they carry, for the access component's balanced rule (ADR 0065
// point 6; access.Load): a group's sessions are what moves with its
// active member, so that rule weighs groups, where the Place stage
// weighs members. A pass over the index, read when a balanced group
// has no active member and on the operator's rebalance, never per
// admission. Pending placements are left out: they are a burst's
// tiebreak between groups and gone within seconds, and a group is not
// switched over on them.
func (p *Pipeline) GroupSessions() map[string]uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := map[string]uint64{}
	for _, s := range p.sessions {
		if g := s.sc.GetResilienceGroup(); g != "" {
			out[g]++
		}
	}
	return out
}

// activeSessions is the load under the view given; the map is a copy.
func (p *Pipeline) activeSessions(v *profilesView) map[string]uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.countLoad(v)
	out := make(map[string]uint64, len(p.load.byMember))
	for up, n := range p.load.byMember {
		out[up] = n
	}
	return out
}

// countLoad makes the load the view's: counted again when it is of
// another view, or was never counted. Caller holds p.mu.
func (p *Pipeline) countLoad(v *profilesView) {
	if p.load.valid && p.load.view == v.seq {
		return
	}
	p.load = sessionLoad{view: v.seq, valid: true, byMember: map[string]uint64{}, held: map[heldKey]uint64{}}
	for _, s := range p.sessions {
		p.load.adjust(v.placementFor(s.sc), s.entityType, true)
	}
	for _, pend := range p.pending {
		p.load.adjust(v.placementOf(pend.circuit, pend.group), pend.entityType, true)
	}
}

// loadChanged adjusts the load for a session entering (true) or
// leaving the index. Caller holds p.mu. A load of another generation
// than the cached view's is left alone: the next read rebuilds it.
func (p *Pipeline) loadChanged(s *session, entered bool) {
	v := p.profiles.Load()
	if !p.load.valid || v == nil || p.load.view != v.seq {
		p.load.valid = false
		return
	}
	p.load.adjust(v.placementFor(s.sc), s.entityType, entered)
}

// refuseFull is the gate of a member's session limit
// (Capabilities.max_sessions: "hard limits the CP must respect when
// placing load"). A user plane holds that many sessions of one kind and
// refuses the next, so a subscriber admitted past it would have its
// address and nothing forwarding for it (osvbng #1002). Asked at Place,
// before an address is given, of every member the session would be
// placed on: a backup member holds the entity too. What is counted is
// the sessions of the frame's kind each member holds and the ones on
// their way to it; the key's own pending placement is not held against
// it. A member that is absent, or advertises no limit, is not held
// against the others, as in refuseLine.
func (f *FrameContext) refuseFull(v *profilesView, key string, pl placement) error {
	p := f.p
	entityType := f.entityType()
	limits := make(map[string]uint64, len(pl.members))
	for _, up := range pl.members {
		if caps, ok := f.Capabilities(up); ok && caps.GetMaxSessions() > 0 {
			limits[up] = caps.GetMaxSessions()
		}
	}
	if len(limits) == 0 {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.countLoad(v)
	var own uint64
	if pend, ok := p.pending[key]; ok && pend.group == pl.group && pend.entityType == entityType {
		own = 1
	}
	for _, up := range pl.members {
		if max, ok := limits[up]; ok && p.load.held[heldKey{up, entityType}] >= max+own {
			return fmt.Errorf("place stage: user plane %s holds the %d sessions of kind %s it has room for (max-sessions)", up, max, entityType)
		}
	}
	return nil
}

// entityType is the kind of session the frame's frontend installs,
// which is what a member's table and so its limit are of.
// Asked of the frontend once: Place runs for every frame of a
// subscriber that has no session yet.
func (f *FrameContext) entityType() string {
	proto := f.fe.AccessProtocol()
	if kind, ok := f.p.kinds.Load(proto); ok {
		return kind.(string)
	}
	kind := entityTypeOf(f.fe, &journalv1.SessionContext{AccessProtocol: proto}, "")
	f.p.kinds.Store(proto, kind)
	return kind
}

// bindingGroup is the group a bound lease belongs to: the group the
// pool of a bound arm is bound to (ADR 0038 point 4: a pool is one
// group's), "" for a key that holds nothing bound or whose pools are
// bound to no group. An arm merely offered is an attempt's, and the
// attempt carries its group.
func (v *profilesView) bindingGroup(b Binding) string {
	if b.Bound {
		if g := v.poolGroup[poolKey("ipv4-pool", b.Pool)]; g != "" {
			return g
		}
	}
	for _, arm := range []struct {
		kind  string
		lease *Lease6
	}{{"ipv6-pool", b.NA}, {"pd-pool", b.PD}, {"pd-pool", b.SLAAC}} {
		if arm.lease == nil || !arm.lease.Bound {
			continue
		}
		if g := v.poolGroup[poolKey(arm.kind, arm.lease.Pool)]; g != "" {
			return g
		}
	}
	return ""
}

// poolKey names a pool across the three kinds, whose name spaces are
// separate lists.
func poolKey(kind, name string) string { return kind + "/" + name }

// groupAllocator is the Address stage provider as a placed frame sees
// it: every request that selects a pool carries the session's group,
// so the provider allocates from the profile's pool bound to that
// group (ADR 0065 point 5). The frontend builds its requests as it
// always did and learns nothing of the group's part in them.
//
// An IPv4 offer also carries the instance the provider named for the
// key (ADR 0151): the provider routes a static address no pool applies
// to in it.
type groupAllocator struct {
	Allocator
	group string
	p     *Pipeline
}

func (a groupAllocator) Offer(req AddressRequest, hint net.IP, until time.Time) (Binding, error) {
	req.ResilienceGroup = a.group
	req.NetworkInstance = a.p.instanceNamed(req.Key)
	return a.Allocator.Offer(req, hint, until)
}

// instanceNamed is the instance the provider named for a key, as the
// entity's vrf_id: the attempt's Accept while it is in flight, the
// session's record once it is installed, whose instance is the one
// its addresses were routed in. "" when neither names one.
func (p *Pipeline) instanceNamed(key string) string {
	v := p.view()
	p.mu.Lock()
	defer p.mu.Unlock()
	if a, ok := p.admissions[key]; ok && a.result != nil && a.result.NetworkInstance != "" {
		return v.instances[a.result.NetworkInstance]
	}
	if s, ok := p.sessions[SessionID(key)]; ok {
		return s.sc.GetNetworkInstance()
	}
	return ""
}

func (a groupAllocator) Grant(req AddressRequest, g Grant, until time.Time) (Binding, error) {
	req.ResilienceGroup = a.group
	return a.Allocator.Grant(req, g, until)
}

func (a groupAllocator) Offer6(req AddressRequest, want IA6Want, until time.Time) (Binding, IA6Result, error) {
	req.ResilienceGroup = a.group
	return a.Allocator.Offer6(req, want, until)
}

func (a groupAllocator) Grant6(req AddressRequest, g Grant6, until time.Time) (Binding, error) {
	req.ResilienceGroup = a.group
	return a.Allocator.Grant6(req, g, until)
}

func (a groupAllocator) OnLink6(req AddressRequest, addr net.IP) (onLink, known bool) {
	req.ResilienceGroup = a.group
	return a.Allocator.OnLink6(req, addr)
}

func (a groupAllocator) OfferSLAAC(req AddressRequest, until time.Time) (Binding, error) {
	req.ResilienceGroup = a.group
	return a.Allocator.OfferSLAAC(req, until)
}
