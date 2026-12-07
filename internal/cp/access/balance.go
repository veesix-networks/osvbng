// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package access

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// The active member by policy (ADR 0065 points 6 and 7 as amended on
// 2026-11-26; research/load-balancing.md LB-8, LB-9, LB-24; TR-459
// 4.4.4, R-74; design/access-handover-and-srg.md "The active member by
// policy (vbng #486)").
//
// A group whose `placement` is `balanced` has its `active-member`
// written by the CP, exactly as the Promoter writes one: a
// configuration generation of principal cp:access that the sci-render
// reconciler runs the 4.5.47.2 switchover from, journaled, visible in
// the tree and carried across CP failover with the rest of the
// configuration. The Balancer holds no state of its own.
//
// It writes on two occasions and no other:
//
//   - a balanced group with no usable active member (the leaf absent at
//     the group's creation, or naming a user-plane that is no longer a
//     member) is given one as soon as a member can serve, which is why
//     both a commit and a member's report are looked at;
//   - the operator's `rebalance` action recomputes every balanced
//     group.
//
// A group with a member as its active is never moved by a member
// joining, returning or reporting: that member is a backup until the
// operator rebalances (point 7), and a fault is the Promoter's, whose
// rules are the same under both policies.
//
// Rule 10: every move is the switchover tests/03 proves; nothing here
// is per protocol, and nothing is installed or removed.

// Members is what the rule reads of a member (cp.Server): its last
// report, absent while it is not associated, and the capabilities of
// its Hello.
type Members interface {
	Statuses
	Capabilities(logicalUP string) (*upv1.Capabilities, bool)
}

// Load is the core's count of installed sessions by resilience group
// (pipeline.Pipeline). The access component cannot import the
// pipeline, whose tests import access; main wires it.
type Load interface {
	GroupSessions() map[string]uint64
}

// Balancer is the writer of a balanced group's active member.
type Balancer struct {
	log     *slog.Logger
	ds      *config.Datastore
	members Members
	load    Load

	// mu makes a decision and its commit one step: a commit and a
	// report arrive on two bus goroutines, and two fills reading the
	// same running tree would write the same generation twice.
	mu sync.Mutex
}

// NewBalancer builds the writer.
func NewBalancer(log *slog.Logger, ds *config.Datastore, members Members, load Load) *Balancer {
	b := &Balancer{log: log, ds: ds, members: members, load: load}
	// A fill the running lock refused has no committed event to run
	// again on: it runs when the lock goes.
	ds.OnUnlock(b.fill)
	return b
}

// OnCommitted is the bus handler for TopicConfigCommitted: a balanced
// group created without an active member, or whose active member left
// the group in this generation.
func (b *Balancer) OnCommitted(bus.Event) { b.fill() }

// OnUpStatus is the bus handler for TopicUpStatus: a group that was
// left without an active member because nobody could serve gets one
// from the first member that can. A nil report (the association's
// end) makes nobody able to serve.
func (b *Balancer) OnUpStatus(ev bus.Event) {
	if r, ok := ev.Msg.(*upv1.StatusReport); ok && r != nil {
		b.fill()
	}
}

// move is one group's change of active member.
type move struct {
	group, from, to string
}

func isBalanced(g groupConfig) bool {
	return g.Config.Placement == "BALANCED" && !g.Config.TrackLogicalPort
}

func isMember(g groupConfig, up string) bool {
	for _, m := range g.Members.Member {
		if m.Config.UserPlane == up {
			return true
		}
	}
	return false
}

// fill gives every balanced group without a usable active member one.
func (b *Balancer) fill() {
	b.mu.Lock()
	defer b.mu.Unlock()
	tree, _ := b.ds.Running()
	cfg, err := decode(tree)
	if err != nil { // covskip: decode only fails in the two marked ways
		return
	}
	groups := cfg.ResilienceGroups.ResilienceGroup
	need := map[string]bool{}
	for _, g := range groups {
		if isBalanced(g) && !isMember(g, g.Config.ActiveMember) {
			need[g.Config.Name] = true
		}
	}
	if len(need) == 0 {
		return
	}
	moves := b.assign(groups, need)
	if len(moves) == 0 {
		return
	}
	gen, err := b.commit(moves, "balanced: "+describe(moves)+"; the group had no active member (placement balanced, ADR 0065 point 6)")
	if err != nil {
		// A commit racing this one: its own committed event runs fill
		// again on the tree it made. A held running lock (RFC 6241
		// 7.5): the unlock runs fill again (NewBalancer).
		b.log.Warn("balanced active member not written", "moves", describe(moves), "err", err)
		return
	}
	b.log.Info("balanced active member written", "moves", describe(moves), "generation", gen.Number)
}

// Rebalance recomputes every balanced group (ADR 0065 point 7) and
// commits what changed as one generation; it returns the groups moved
// and that generation, zero when nothing moved.
func (b *Balancer) Rebalance(principal, message string) ([]string, uint64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	tree, _ := b.ds.Running()
	cfg, err := decode(tree)
	if err != nil { // covskip: decode only fails in the two marked ways
		return nil, 0, err
	}
	groups := cfg.ResilienceGroups.ResilienceGroup
	all := map[string]bool{}
	for _, g := range groups {
		if isBalanced(g) {
			all[g.Config.Name] = true
		}
	}
	moves := b.assign(groups, all)
	moved := []string{}
	if len(moves) == 0 {
		b.log.Info("rebalance moved nothing", "balanced_groups", len(all), "principal", principal)
		return moved, 0, nil
	}
	msg := "rebalance: " + describe(moves) + " (placement balanced, ADR 0065 point 7)"
	if message != "" {
		msg += "; " + message
	}
	gen, err := b.commit(moves, msg)
	if err != nil {
		return nil, 0, err
	}
	for _, m := range moves {
		moved = append(moved, m.group)
	}
	b.log.Info("rebalanced", "moves", describe(moves), "generation", gen.Number, "principal", principal)
	return moved, gen.Number, nil
}

// assign runs the rule over the groups named in which, in group name
// order, and returns the changes. The load a member carries is the
// sessions of the groups it is active for: of every group not in which
// as configured, and of each group in which once it has been given its
// member, so the second group reads the first one's choice (point 7,
// "the counts updated as it assigns"). A group none of whose members
// can serve keeps what it has: nobody is made active on a guess, as
// the Promoter promotes nobody on one.
func (b *Balancer) assign(groups []groupConfig, which map[string]bool) []move {
	sorted := append([]groupConfig(nil), groups...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Config.Name < sorted[j].Config.Name })
	sessions := b.load.GroupSessions()
	load := map[string]uint64{} // member to the sessions it is active for
	held := map[string]int{}    // member to the groups it is active for
	give := func(g groupConfig, up string) {
		load[up] += sessions[g.Config.Name]
		held[up]++
	}
	for _, g := range sorted {
		if !which[g.Config.Name] && isMember(g, g.Config.ActiveMember) {
			give(g, g.Config.ActiveMember)
		}
	}
	var moves []move
	for _, g := range sorted {
		gc := g.Config
		if !which[gc.Name] {
			continue
		}
		to, ok := b.choose(g, load, held)
		if !ok {
			if isMember(g, gc.ActiveMember) {
				give(g, gc.ActiveMember)
			}
			continue
		}
		give(g, to)
		if to != gc.ActiveMember {
			moves = append(moves, move{group: gc.Name, from: gc.ActiveMember, to: to})
		}
	}
	return moves
}

// choose is the rule for one group (ADR 0065 point 6; TR-459 R-74: the
// UPs' current load and the UPs that are unavailable). The members
// that can serve are those ready for the group (notReady, the
// Promoter's test: associated, every logical port they hold for the
// group reported up, their condition for the group UP; ADR 0066 point
// 3, SWR-7), so a rebalance never moves a group onto a member whose
// routing has not converged. A group with no usable active member has
// nobody to stay with: when none of its members is ready it is given
// to one that is associated with its ports up, the test as it was
// (ADR 0066 point 5: readiness gates a move, never a first
// activation; a user-plane with a dead uplink still serves its access
// side). Among the candidates the
// one active for the fewest sessions: by the fraction of max-sessions
// in use when every such member advertises one (the capability is the
// weight), by the plain count otherwise. A tie stays with the group's
// current active member, so nothing is switched over for no gain; then
// it goes to the member active for the fewest groups, which is what
// spreads groups created before any subscriber exists; then to the
// first member name.
func (b *Balancer) choose(g groupConfig, load map[string]uint64, held map[string]int) (string, bool) {
	type option struct {
		up  string
		max uint64
	}
	var opts []option
	weighted := true
	candidates := func(can func(st *upv1.StatusReport, ports []string) bool) {
		opts, weighted = nil, true
		for _, m := range g.Members.Member {
			mc := m.Config
			if !can(b.members.UpStatus(mc.UserPlane), mc.LogicalPort) {
				continue
			}
			o := option{up: mc.UserPlane}
			if caps, ok := b.members.Capabilities(mc.UserPlane); ok {
				o.max = caps.GetMaxSessions()
			}
			if o.max == 0 {
				weighted = false
			}
			opts = append(opts, o)
		}
	}
	candidates(func(st *upv1.StatusReport, ports []string) bool {
		return notReady(st, ports, g.Config.Name) == ""
	})
	if len(opts) == 0 && !isMember(g, g.Config.ActiveMember) {
		candidates(func(st *upv1.StatusReport, ports []string) bool {
			return st != nil && portsUp(st, ports)
		})
	}
	if len(opts) == 0 {
		return "", false
	}
	sort.Slice(opts, func(i, j int) bool { return opts[i].up < opts[j].up })
	// cmp is the load of x against y: negative when x carries less.
	// The weighted comparison is sessions/max cross-multiplied, exact
	// in integers.
	cmp := func(x, y option) int {
		lx, ly := load[x.up], load[y.up]
		if weighted {
			lx, ly = lx*y.max, ly*x.max
		}
		switch {
		case lx < ly:
			return -1
		case lx > ly:
			return 1
		}
		return 0
	}
	best := opts[0]
	for _, o := range opts[1:] {
		c := cmp(o, best)
		switch {
		case c < 0:
			best = o
		case c > 0:
		case best.up == g.Config.ActiveMember:
		case o.up == g.Config.ActiveMember:
			best = o
		case held[o.up] < held[best.up]:
			// opts is in name order, so a strict less keeps the tie
			// with the first name.
			best = o
		}
	}
	return best.up, true
}

// errMoved refuses a commit whose group was changed between the
// decision and the transaction's own tree.
var errMoved = errors.New("active member changed under the decision")

// commit writes the moves as one generation, as an operator would
// (principal cp:access).
func (b *Balancer) commit(moves []move, msg string) (*config.Generation, error) {
	return b.ds.Transaction(config.CommitRequest{Principal: "cp:access", Frontend: "cp", Message: msg},
		func(t *config.Tree) error {
			cfg, err := decode(t)
			if err != nil { // covskip: decode only fails in the two marked ways
				return err
			}
			now := map[string]string{}
			for _, g := range cfg.ResilienceGroups.ResilienceGroup {
				now[g.Config.Name] = g.Config.ActiveMember
			}
			for _, m := range moves {
				if cur, ok := now[m.group]; !ok || cur != m.from { // covskip: only a commit landing between Running and Transaction reaches here
					return fmt.Errorf("%w: %s", errMoved, m.group)
				}
				path := config.MustParsePath(fmt.Sprintf("/access/resilience-groups/resilience-group[name=%s]/config/active-member", m.group))
				if err := t.SetLexical(path, m.to); err != nil { // covskip: the target is a member's name the tree just showed
					return err
				}
			}
			return nil
		})
}

// describe is the moves as a generation's message and a log line name
// them: "srg-a active on up1 (was up2), srg-b active on up2".
func describe(moves []move) string {
	parts := make([]string, 0, len(moves))
	for _, m := range moves {
		s := m.group + " active on " + m.to
		if m.from != "" {
			s += " (was " + m.from + ")"
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, ", ")
}

// RebalanceAction serves access/resilience-groups/rebalance (ADR 0044
// point 8, ADR 0065 point 7).
func (b *Balancer) RebalanceAction() config.ActionHandler { return rebalanceAction{b: b} }

type rebalanceAction struct{ b *Balancer }

func (rebalanceAction) Action() config.Path {
	return config.MustParsePath("/access/resilience-groups/rebalance")
}

func (h rebalanceAction) Invoke(_ context.Context, call config.ActionCall) (map[string]any, error) {
	message, _ := call.Input["message"].(string)
	moved, gen, err := h.b.Rebalance(call.Principal, message)
	if err != nil {
		return nil, status.Errorf(codes.Aborted, "rebalance: %v", err)
	}
	out := map[string]any{"moved": moved}
	if gen != 0 {
		out["generation"] = gen
	}
	return out, nil
}
