// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package access

import (
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"

	eventsv1 "github.com/veesix-networks/osvbng/gen/events/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// Statuses is where the members' last StatusReports are read from
// (cp.Server): the port links a promotion decides on (TR-459 R-35)
// and the group states the members' operational leaves render.
type Statuses interface {
	UpStatus(logicalUP string) *upv1.StatusReport
}

// Promoter is the access component's consumer of the members'
// StatusReports (the one bus handler on TopicUpStatus), with two
// duties.
//
// The first is the CP's half of TR-459 4.4.7 (ADR 0038 point 9): when
// the active member of a group reports a logical port of the group
// down, the member has already held the group backup, withdrawn its
// prefixes and stopped its offloaded control packets on its own; what
// is left to decide is who serves the subscribers now, and that is the
// group's `promote-on-port-down` leaf, never a reflex (rule 8a). With
// the leaf set the Promoter commits `active-member` to a member whose
// ports in the group are reported up, as an operator would: the change
// is a configuration generation with its own message, the sci-render
// reconciler runs the 4.5.47.2 switchover from it, it survives CP
// failover with the rest of the configuration, and it does not revert
// when the port comes back (v0 preempted on recovery, research/
// routing.md v0 defect 3). Under track-logical-port the members decide
// and the Promoter stays out.
//
// The second is state.changed per group (ADR 0044 point 3, OS-27): the
// members' operational-state, condition and detail are the report's,
// so the handler keeps what it last saw per UP and group and publishes
// the group's entry when any of the three moved, and once per group a
// UP held state for when the UP's association ends (the nil report of
// bus/topics.go), before the promotion runs.
//
// Every trigger is about the member that serves the group (Serving,
// ADR 0067 point 7), which is the configured active member except
// while a switchover is held: a fault of the member that still holds
// the role is acted on then too. A member the group is already moving
// away from, onto a member that is ready, triggers nothing.
type Promoter struct {
	log    *slog.Logger
	ds     *config.Datastore
	status StateSource
	bus    bus.Bus
	// reconcile asks the access reconciler for a run (SetReconcile):
	// a held switchover is released by the report that shows its
	// member ready, not by the driver's backoff.
	reconcile func(component string)

	mu   sync.Mutex
	seen map[string]map[string]srgSeen // UP -> group -> last reported
	// owed is, per group, the promotion that found no ready member
	// (ADR 0066 point 6, SWR-6): made when a member becomes ready while
	// its cause still holds, looked at on every member's report. In
	// process memory only: a CP that takes over declares loss itself
	// by ADR 0046's rules and owes nothing from its predecessor.
	owed map[string]owedPromotion
}

// owedPromotion is one promotion waiting for a ready member: who held
// the group, which trigger asked and why, and for a lost member
// whether the move needs `promote-on-member-loss` (an association
// declared down) or is R-174's MUST (a state epoch, the fault window).
type owedPromotion struct {
	was, trigger, why string
	needsLeaf         bool
}

// srgSeen is the three reported leaves of one member's group as last
// published, enough to tell a changed report from a repeated one.
type srgSeen struct {
	state     upv1.SrgStatus_OperationalState
	condition upv1.SrgStatus_Condition
	detail    string
}

// NewPromoter builds the consumer; a nil bus publishes no state.changed
// (the tests of the promotion alone).
func NewPromoter(log *slog.Logger, ds *config.Datastore, status StateSource, b bus.Bus) *Promoter {
	p := &Promoter{log: log, ds: ds, status: status, bus: b,
		seen: map[string]map[string]srgSeen{}, owed: map[string]owedPromotion{}}
	// A promotion the running lock refused is made when the lock goes
	// (promote).
	ds.OnUnlock(p.retry)
	return p
}

// SetReconcile gives the Promoter the access reconciler's kick, called
// when a member's report changed a group's state, condition or detail
// (ADR 0067 point 8: the held order runs when the member reports
// ready). The kick takes the component's name, which is this
// package's to say, so the main package passes the config
// component's Reconcile as it is and holds no closure of its own
// (rule 6). Call before the bus delivers.
func (p *Promoter) SetReconcile(kick func(component string)) { p.reconcile = kick }

// triggers reports whether a fault of up is one to act on for the
// group: up serves it, the members do not decide for themselves, and
// the group is not already on its way to a member that is ready (the
// 4.5.47.2 switchover in progress, where the old member still holds
// the role for a moment and its fault changes nothing the CP has not
// already asked).
func (p *Promoter) triggers(g groupConfig, up string) bool {
	gc := g.Config
	if gc.TrackLogicalPort || serving(p.status, g) != up {
		return false
	}
	if gc.ActiveMember == up {
		return true
	}
	for _, m := range g.Members.Member {
		if m.Config.UserPlane == gc.ActiveMember {
			return notReady(p.status.UpStatus(gc.ActiveMember), m.Config.LogicalPort, gc.Name) != ""
		}
	}
	return true
}

// OnUpStatus is the bus handler for TopicUpStatus.
func (p *Promoter) OnUpStatus(ev bus.Event) {
	r, ok := ev.Msg.(*upv1.StatusReport)
	if !ok {
		return
	}
	p.publishChanges(ev.Key, r)
	if r == nil {
		return
	}
	p.consider(ev.Key, r)
	p.retry()
}

// retry makes each owed promotion whose cause still holds, now that a
// member has reported and may have become ready (ADR 0066 point 6).
// The cause of a lost member holds while it has not reported again; a
// port's while the member that held the group still reports it down.
// A promotion whose cause is gone, whose group moved or went, or whose
// leaf was cleared is forgotten: the group stays where it is, as it
// would have had the member never been lost.
func (p *Promoter) retry() {
	p.mu.Lock()
	if len(p.owed) == 0 {
		p.mu.Unlock()
		return
	}
	owed := make(map[string]owedPromotion, len(p.owed))
	for g, o := range p.owed {
		owed[g] = o
	}
	p.mu.Unlock()
	tree, _ := p.ds.Running()
	cfg, err := decode(tree)
	if err != nil { // covskip: decode only fails in the two marked ways
		return
	}
	groups := map[string]groupConfig{}
	for _, g := range cfg.ResilienceGroups.ResilienceGroup {
		groups[g.Config.Name] = g
	}
	for name, o := range owed {
		g, ok := groups[name]
		if !ok || !p.causeHolds(g, o) {
			p.mu.Lock()
			delete(p.owed, name)
			p.mu.Unlock()
			p.log.Info("owed promotion dropped, its cause no longer holds", "srg", name,
				"active_member", g.Config.ActiveMember, "was", o.was, "trigger", o.trigger)
			continue
		}
		p.promote(g, o.was, o.trigger, o.why, o.needsLeaf)
	}
}

func (p *Promoter) causeHolds(g groupConfig, o owedPromotion) bool {
	gc := g.Config
	if !p.triggers(g, o.was) {
		return false
	}
	st := p.status.UpStatus(o.was)
	var ports []string
	for _, m := range g.Members.Member {
		if m.Config.UserPlane == o.was {
			ports = m.Config.LogicalPort
		}
	}
	switch o.trigger {
	case "promote-on-port-down":
		return gc.PromoteOnPortDown && st != nil && len(portsDown(st, ports)) > 0
	case "promote-on-isolation":
		return gc.PromoteOnIsolation && isolated(st, ports, gc.Name) != ""
	}
	// A lost member: still lost while it has not reported again.
	return st == nil && (gc.PromoteOnMemberLoss || !o.needsLeaf)
}

// publishChanges compares the report's groups with what this UP last
// reported and publishes one state.changed per group whose leaves
// moved, appeared or (a nil report, the association's end) went.
func (p *Promoter) publishChanges(up string, r *upv1.StatusReport) {
	p.mu.Lock()
	last := p.seen[up]
	now := map[string]srgSeen{}
	for _, st := range r.GetSrgs() {
		now[st.GetSrgId()] = srgSeen{state: st.GetOperationalState(), condition: st.GetCondition(), detail: st.GetDetail()}
	}
	var changed, unready []string
	for id, cur := range now {
		prev, ok := last[id]
		if !ok || prev != cur {
			changed = append(changed, id)
		}
		// A member that took the active role while it says it could
		// not serve the group. The Promoter and the Balancer never
		// write such a member; the operator's own active-member is run
		// as committed until the switchover order can hold it (ADR
		// 0066 point 4 as amended on 2026-11-27: with vbng #501, where
		// the pipeline follows the member that holds the role), and a
		// group nobody was active for is activated whatever its
		// member's readiness (point 5). Said once, at the edge from
		// backup: a member's first report of an association says
		// nothing about a move (an agent that restarted under an
		// active group reports NOT_READY until its restore returns).
		if cur.state == upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE && cur.condition == upv1.SrgStatus_CONDITION_NOT_READY &&
			ok && prev.state == upv1.SrgStatus_OPERATIONAL_STATE_BACKUP {
			unready = append(unready, id)
		}
	}
	for id := range last {
		if _, ok := now[id]; !ok {
			changed = append(changed, id)
		}
	}
	if r == nil {
		delete(p.seen, up)
	} else {
		p.seen[up] = now
	}
	p.mu.Unlock()
	slices.Sort(unready)
	for _, id := range unready {
		p.log.Warn("member active for a group it reports not ready for", "srg", id, "logical_up", up, "detail", now[id].detail)
	}
	if len(changed) > 0 && p.reconcile != nil {
		p.reconcile("access")
	}
	if p.bus == nil {
		return
	}
	slices.Sort(changed)
	for _, id := range changed {
		p.bus.Publish(bus.StateChanged("access", GroupEntry(id).String()))
	}
}

// consider acts on one member's report. Only a report naming a port
// down counts: a report that carries no port (a dataplane without a
// link source) says nothing about the link.
func (p *Promoter) consider(up string, r *upv1.StatusReport) {
	tree, _ := p.ds.Running()
	cfg, err := decode(tree)
	if err != nil { // covskip: decode only fails in the two marked ways
		return
	}
	for _, g := range cfg.ResilienceGroups.ResilienceGroup {
		gc := g.Config
		if !(gc.PromoteOnPortDown || gc.PromoteOnIsolation) || !p.triggers(g, up) {
			continue
		}
		var ports []string
		for _, m := range g.Members.Member {
			if m.Config.UserPlane == up {
				ports = m.Config.LogicalPort
			}
		}
		if down := portsDown(r, ports); len(down) > 0 {
			if gc.PromoteOnPortDown {
				p.promote(g, up, "promote-on-port-down",
					fmt.Sprintf("%s reported %s link down (TR-459 4.4.7)", up, strings.Join(down, ",")), false)
			}
			continue
		}
		if detail := isolated(r, ports, gc.Name); detail != "" && gc.PromoteOnIsolation {
			p.promote(g, up, "promote-on-isolation",
				fmt.Sprintf("%s reported the group down with its ports up: %s (TR-459 4.4.5 trigger 7)", up, detail), false)
		}
	}
}

// isolated is the member's reason when its report says the group is
// DOWN while every logical port it holds for the group is up, "" when
// it does not: the third trigger (ADR 0067 point 2, SWR-12, SWR-15;
// TR-459 4.4.5 trigger 7, 6.7.6 Table 49: Down is a failure, the core
// network and routing among its causes). A port down is the other
// trigger, where the member has already held the group backup by
// itself (4.4.7); here it kept the role and only reports. NOT_READY is
// never this: the CP was told to wait (6.9.18), which is a member that
// is starting, an agent respawned under an active group among them.
// The condition is read, never the detail's text.
//
// The member must still report the group ACTIVE. A member whose port
// failed holds the group backup by itself and says DOWN for it, and
// its port's return is reported before its group follows (R-117: the
// port report is immediate), so for a moment its report is DOWN with
// every port up: that is the port's trigger ending, not a lost core,
// and the group promoted on it never went back to its member (found
// by tests/03's port cases). A lost core leaves the role where the CP
// asked it to be.
func isolated(r *upv1.StatusReport, ports []string, group string) string {
	st := reported(r, group)
	if st.GetCondition() != upv1.SrgStatus_CONDITION_DOWN || st.GetOperationalState() != upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE || !portsUp(r, ports) {
		return ""
	}
	if d := st.GetDetail(); d != "" {
		return d
	}
	return "no reason given"
}

// OnUpLost is the bus handler for TopicUpLost, the second trigger
// (ADR 0046 point 2): a member the CP declared gone (its association
// down past the declaration time, TR-459 4.4.5 trigger 2) moves the
// groups it was active for when `promote-on-member-loss` is set; one
// that lost its state (a new state epoch) or passed its fault window
// moves them whatever the leaf says, because R-174 makes that
// switchover a MUST (4.4.5 trigger 9, SRG-18). Under
// track-logical-port the members decide and the Promoter stays out.
func (p *Promoter) OnUpLost(ev bus.Event) {
	lost, ok := ev.Msg.(*eventsv1.UpLost)
	if !ok {
		return
	}
	up := lost.GetLogicalUp()
	tree, _ := p.ds.Running()
	cfg, err := decode(tree)
	if err != nil { // covskip: decode only fails in the two marked ways
		return
	}
	for _, g := range cfg.ResilienceGroups.ResilienceGroup {
		gc := g.Config
		if !p.triggers(g, up) {
			continue
		}
		var why string
		switch lost.GetReason() {
		case eventsv1.UpLost_REASON_ASSOCIATION:
			if !gc.PromoteOnMemberLoss {
				continue
			}
			why = fmt.Sprintf("%s association declared down (TR-459 4.4.5 trigger 2)", up)
		case eventsv1.UpLost_REASON_STATE:
			why = fmt.Sprintf("%s lost its state, a new state epoch (TR-459 R-174)", up)
		case eventsv1.UpLost_REASON_FAULT:
			why = fmt.Sprintf("%s fault window passed (TR-459 R-174, 4.4.5 trigger 9)", up)
		default:
			continue
		}
		p.promote(g, up, "promote-on-member-loss", why, lost.GetReason() == eventsv1.UpLost_REASON_ASSOCIATION)
	}
}

// promote commits active-member to the first other member that is
// ready for the group (notReady: associated, its ports in the group
// reported up, its condition for the group UP), as an operator would
// (principal cp:access): a configuration generation the sci-render
// reconciler runs the 4.5.47.2 switchover from, journaled, never
// reverted. With no such member nothing changes: nobody is promoted
// on a guess, a member not yet re-associated after a CP start is not
// a target, and neither is one whose routing has not converged or
// whose dataplane is still restoring (ADR 0066 point 3: a group moved
// onto such a member lost its upstream for as long as its BGP took).
// The promotion is then owed, and made by retry when a member becomes
// ready.
func (p *Promoter) promote(g groupConfig, was, trigger, why string, needsLeaf bool) {
	gc := g.Config
	target := ""
	for _, m := range g.Members.Member {
		mc := m.Config
		if mc.UserPlane == was {
			continue
		}
		if notReady(p.status.UpStatus(mc.UserPlane), mc.LogicalPort, gc.Name) == "" {
			target = mc.UserPlane
			break
		}
	}
	o := owedPromotion{was: was, trigger: trigger, why: why, needsLeaf: needsLeaf}
	p.mu.Lock()
	prev, waiting := p.owed[gc.Name]
	if target == "" {
		p.owed[gc.Name] = o
	} else {
		delete(p.owed, gc.Name)
	}
	p.mu.Unlock()
	if target == "" {
		// Said once per cause, not on every report while it waits.
		if !waiting || prev != o {
			p.log.Warn("no member ready to promote, the promotion waits for one", "srg", gc.Name,
				"active_member", was, "trigger", trigger, "why", why,
				"members", notReadyMembers(p.status, g, was))
		}
		return
	}
	path := config.MustParsePath(fmt.Sprintf("/access/resilience-groups/resilience-group[name=%s]/config/active-member", gc.Name))
	msg := fmt.Sprintf("%s: %s active on %s, %s", trigger, gc.Name, target, why)
	gen, err := p.ds.Transaction(config.CommitRequest{Principal: "cp:access", Frontend: "cp", Message: msg},
		func(t *config.Tree) error { return t.SetLexical(path, target) })
	if err != nil {
		// A commit refused is a promotion still owed, not one to
		// forget: the running lock an operator's session holds refuses
		// every commit but the holder's (RFC 6241 7.5: the server MUST
		// prevent any change other than those the locking session
		// asks; ADR 0061 point 3), and a member loss is reported once,
		// so a promotion dropped here was never made (Brandon,
		// 2026-11-27: owed until the lock is released). retry makes it
		// at the unlock (NewPromoter) and at the next member report,
		// while its cause holds. A commit racing this one is owed the
		// same way and dropped by retry if the group moved.
		p.mu.Lock()
		p.owed[gc.Name] = o
		p.mu.Unlock()
		if !waiting || prev != o {
			p.log.Warn("promotion refused by the datastore, owed until it commits", "srg", gc.Name,
				"target", target, "trigger", trigger, "err", err)
		}
		return
	}
	// One log message per trigger: the lab counts them apart.
	logMsg := "promoted on port down"
	switch trigger {
	case "promote-on-member-loss":
		logMsg = "promoted on member loss"
	case "promote-on-isolation":
		logMsg = "promoted on isolation"
	}
	p.log.Info(logMsg, "srg", gc.Name, "active_member", target, "was", was,
		"why", why, "generation", gen.Number)
}

// portsDown is the subset of ports the report says are down.
func portsDown(r *upv1.StatusReport, ports []string) []string {
	var down []string
	for _, ps := range r.GetPorts() {
		if !ps.GetLinkUp() && slices.Contains(ports, ps.GetPort()) {
			down = append(down, ps.GetPort())
		}
	}
	return down
}

// portsUp is true when the report says every port is up: a port the
// report does not carry is not known up, and nobody is promoted on a
// guess.
func portsUp(r *upv1.StatusReport, ports []string) bool {
	for _, p := range ports {
		found := false
		for _, ps := range r.GetPorts() {
			if ps.GetPort() == p {
				found = ps.GetLinkUp()
			}
		}
		if !found {
			return false
		}
	}
	return true
}
