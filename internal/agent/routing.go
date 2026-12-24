// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
)

// Routing is the UP's routing stack as the agent drives it (ADR 0038
// points 3, 6 and 8): the routing entities of the contract rendered
// into whatever stack the UP runs, the prefixes of each resilience
// group advertised under the state the dataplane holds the group in,
// and the two things the agent reports from it, the group's prefix
// conditions (TR-459 6.9.22) and the network instance connectivity
// (6.7.5.4). FRR is the first implementation; the mock is the
// conformance double and the compose rig's stack. The agent knows
// no daemon, no file and no command.
//
// Entity calls validate and store; nothing reaches the stack until
// Commit, which the agent calls once per batch (an Apply message, a
// full sync, a restore, a group state change), so a sync of a hundred
// entities is one reload (point 6: coalesced per reconcile).
type Routing interface {
	// Protocols is what this stack runs, for the Hello (RT-8's
	// capability gate at the CP): a protocol is listed only because
	// its daemon answers, never because it is installed.
	Protocols() []upv1.RoutingProtocol

	ApplyEntity(typeName, id string, e *upv1.Entity) error
	DeleteEntity(typeName, id string) error

	// SetGroupPrefixes is the group's prefix list as the Srg entity
	// carries it (6.7.7), both policies and the flag per prefix.
	SetGroupPrefixes(id string, prefixes []*upv1.SrgPrefix)
	// SetGroupState is the state the dataplane holds the group in
	// (SrgStatus operational state): active advertises with the active
	// policy, backup with the backup policy when the flag allows.
	SetGroupState(id string, active bool)
	DeleteGroup(id string)

	// Commit realizes everything stored since the last commit; an
	// error leaves the stack where it was and the agent retries while
	// Dirty says something is still uncommitted.
	Commit() error
	Dirty() bool

	// GroupErrors is the 6.9.22 detail of every group with a prefix
	// the stack could not place, keyed by group id; absent is fine.
	GroupErrors() map[string]string
	// InstanceStatuses is the connectivity of every network instance
	// this stack routes for (R-36).
	InstanceStatuses() []*upv1.NetworkInstanceStatus
	// DataplaneBack says a new dataplane life has begun. What the
	// stack knew of its neighbors is from before it: a session that
	// outlived the dataplane it crossed says nothing of the path until
	// it is heard from again, and an instance is not connected on it.
	DataplaneBack()

	// Show answers an on-demand read with the stack's own JSON.
	Show(ctx context.Context, q *upv1.RoutingShowQuery) (string, error)

	// Evpn says the stack announces VXLAN terminators' VNIs and learns
	// their remotes when its BGP runs (ADR 0091 point 3), what the
	// Hello's vxlan_evpn needs beside the dataplane's tunnel with no
	// remote and BGP among the protocols it advertises.
	Evpn() bool
	// SetEvpnVni is a VxlanTerminator learned by EVPN that the dataplane
	// accepted: its VNI announced with the terminator's RD and targets
	// and its remotes learned, from the next Commit. DeleteEvpnVni
	// withdraws it; an id never set is a no-op.
	SetEvpnVni(id string, vt *upv1.VxlanTerminator)
	DeleteEvpnVni(id string)
	// EvpnRemotes is the remote VTEPs learned per terminator id, the
	// terminator's own VTEP left out (another member of its group
	// announces it too, EVPN-10), and false until the stack has read
	// what it holds: an empty set read too early is not "no remote". A
	// change calls back as a group's prefix condition does.
	EvpnRemotes() (map[string][]netip.Addr, bool)

	// SetSubscriberGroup is a group's subscriber-route setting as the
	// Srg carries it (ADR 0118): with on, the routes of the group's
	// sessions reach the stack while the group is active here, and
	// never while it is backup (point 7 as amended).
	// SetSessionRoutes is one session's routes in its group, nil when
	// the session leaves. Both are stored and realized at the Commit,
	// one session at a time so a full sync costs one entry per session.
	SetSubscriberGroup(group string, on bool)
	SetSessionRoutes(session, group string, routes []contract.SubscriberRoute)
}

// ErrNoRoutingStack is what a UP with no routing driver answers a
// routing entity or a show with: the CP placed what the Hello did not
// advertise.
var ErrNoRoutingStack = errors.New("no routing stack on this UP")

// SetRouting gives the agent its routing stack; call before Run. A UP
// without one leaves it unset.
func (a *Agent) SetRouting(r Routing) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.routing = r
}

// applyEntity is the one dispatch between the dataplane and the routing
// stack: routing intent goes to the stack (stored, realized at the
// batch's commit), everything else to the dataplane. A group's prefixes
// follow the Srg the dataplane accepted.
func (a *Agent) applyEntity(typeName, id string, e *upv1.Entity) error {
	if contract.IsRoutingClass(typeName) {
		if a.routing == nil {
			return ErrNoRoutingStack
		}
		return a.routing.ApplyEntity(typeName, id, e)
	}
	// A group whose subscriber routes go to the routing stack needs one
	// (ADR 0118); the Hello did not advertise subscriber_routes.
	if typeName == "srg" && e.GetSrg().GetSubscriberRoutes() && a.routing == nil {
		return ErrNoRoutingStack
	}
	if err := a.dp.ApplyEntity(typeName, id, e); err != nil {
		return err
	}
	switch typeName {
	case "srg":
		a.mu.Lock()
		a.groupVrfs[id] = groupInstances(e.GetSrg())
		a.mu.Unlock()
		if a.routing != nil {
			a.routing.SetGroupPrefixes(id, groupRoutes(e.GetSrg()))
			a.routing.SetSubscriberGroup(id, e.GetSrg().GetSubscriberRoutes())
		}
	case "vxlan_terminator":
		a.evpnTerminator(id, e.GetVxlanTerminator())
	default:
		// A session's routes follow the session the dataplane accepted,
		// so a route reaches the stack only once VPP forwards for it
		// (ADR 0118 point 6). Every access protocol's session is read
		// the same way (contract.SubscriberRoutes).
		if a.routing != nil && contract.IsSessionClass(typeName) {
			a.routing.SetSessionRoutes(id, contract.SessionGroup(e), contract.SubscriberRoutes(e))
		}
	}
	return nil
}

func (a *Agent) deleteEntity(typeName, id string) error {
	if contract.IsRoutingClass(typeName) {
		if a.routing == nil {
			return nil
		}
		err := a.routing.DeleteEntity(typeName, id)
		// The instance may have lost its last protocol with this
		// entity: what it had connected is forgotten now, at the
		// removal, since the next report may already be of the
		// protocols configured again (noteConnected).
		a.noteConnected(a.routingInstances())
		return err
	}
	// A session's routes leave the stack with it, realized at the
	// batch's commit (ADR 0118): an ended session has no traffic left
	// for an advertisement to attract.
	if a.routing != nil && contract.IsSessionClass(typeName) {
		a.routing.SetSessionRoutes(id, "", nil)
	}
	if err := a.dp.DeleteEntity(typeName, id); err != nil {
		return err
	}
	switch typeName {
	case "srg":
		a.mu.Lock()
		delete(a.groupVrfs, id)
		a.mu.Unlock()
		if a.routing != nil {
			a.routing.DeleteGroup(id)
			a.routing.SetSubscriberGroup(id, false)
		}
	case "vxlan_terminator":
		a.evpnTerminator(id, nil)
	}
	return nil
}

// touchesRouting reports whether an entity type changes what the stack
// renders: a terminator learned by EVPN is a VNI the stack announces.
func touchesRouting(typeName string) bool {
	return contract.IsRoutingClass(typeName) || typeName == "srg" || typeName == "vxlan_terminator"
}

// commitRouting hands the stack the state the dataplane holds each
// group in and commits. Before the first dataplane epoch it commits
// nothing (see routingReady) and the epoch's restore commits.
func (a *Agent) commitRouting() error {
	a.mu.Lock()
	r, ready := a.routing, a.routingReady
	a.mu.Unlock()
	if r == nil || !ready {
		return nil
	}
	for _, st := range a.dp.SrgStatuses() {
		switch st.GetOperationalState() {
		case upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE:
			r.SetGroupState(st.GetSrgId(), true)
		case upv1.SrgStatus_OPERATIONAL_STATE_BACKUP:
			r.SetGroupState(st.GetSrgId(), false)
		}
	}
	if err := r.Commit(); err != nil {
		a.log.Error("routing commit failed", "err", err)
		return err
	}
	return nil
}

// GroupsChanged is the dataplane's group callback: a group's state
// changed, so the CP hears the new state at once (R-117) and the stack
// re-advertises its prefixes under the new state's policy (TR-459
// 6.7.7, RT-4). The report is asked for before the commit: when the
// dataplane decided the state itself on its port's failure, 4.4.7 has
// the member notify the CP before it withdraws (RT-7), and the commit
// takes vtysh time the report need not wait for. A failed commit is
// retried on the agent's tick.
func (a *Agent) GroupsChanged() {
	a.RequestStatus()
	_ = a.commitRouting()
}

// PortsChanged is the dataplane's port callback: a port's link changed
// and the CP hears it at once (R-35, R-117), before any group on it
// follows.
func (a *Agent) PortsChanged() { a.RequestStatus() }

// RoutingChanged is the stack's callback: a prefix condition, an
// instance's connectivity or the set of daemons changed (R-36, R-119).
// Reports whether the stack now answers for a protocol the last Hello
// left out, for the caller to re-associate as for a dataplane change:
// a Hello sent while a daemon restarted has the CP refuse that UP's
// routing until the next association (ADR 0038 point 3). A protocol
// lost since the Hello is not a reason: watchfrr restarts the daemon,
// and re-associating while it is down reloads FRR mid-restart and
// breaks graceful restart (tests/12, bgpd killed with GR).
//
// Only the stack calls it, so a.routing is set (SetRouting precedes the
// stack's Run).
func (a *Agent) RoutingChanged() bool {
	a.syncEvpnRemotes()
	a.RequestStatus()
	now := a.routing.Protocols()
	a.mu.Lock()
	adv := a.advertised
	a.mu.Unlock()
	if adv == nil {
		return false
	}
	for _, p := range now {
		if !slices.Contains(adv.GetRoutingProtocols(), p) {
			a.log.Info("routing protocol answering that the last hello left out, re-associating", "protocol", p)
			return true
		}
	}
	return false
}

// capabilities is what the Hello advertises: the dataplane's report and
// the protocols the stack answers for (ADR 0038 point 3).
func (a *Agent) capabilities() *upv1.Capabilities {
	caps := proto.Clone(a.dp.Capabilities()).(*upv1.Capabilities)
	if a.routing != nil {
		caps.RoutingProtocols = a.routing.Protocols()
		// Contract v0.29 (ADR 0118): every routing stack takes the
		// routes of a group's sessions.
		caps.SubscriberRoutes = true
	}
	// Contract v0.17: the dataplane holds a tunnel with no remote and
	// the stack learns the remote over BGP; either alone is no EVPN
	// terminator. BGP is read from the protocols this Hello carries, not
	// asked again, so the two always agree, and a Hello that lacked BGP
	// is replaced when it answers (RoutingChanged), vxlan_evpn with it.
	caps.VxlanEvpn = caps.GetVxlanEvpn() && a.routing != nil && a.routing.Evpn() &&
		slices.Contains(caps.GetRoutingProtocols(), upv1.RoutingProtocol_ROUTING_PROTOCOL_BGP)
	return caps
}

// srgStatuses is the dataplane's view of each group with what only the
// agent knows folded in, one condition per group in the order ERROR,
// DOWN, NOT_READY, UP (ADR 0066 point 1):
//
//   - a group whose prefix the stack could not place is
//     CONDITION_ERROR with the 6.9.22 reason (R-33, R-119, RT-14),
//     whatever its forwarding state;
//   - a group the dataplane holds UP that this member could not serve
//     if it were made active is CONDITION_NOT_READY with the reason
//     (TR-459 6.9.18 value 2, "not-ready for state changes"; SWR-1,
//     SWR-9, SWR-11): see notReady. The CP passes such a member over
//     when the active role moves (SWR-3); the condition is computed
//     from the instance and the restore, never from the role, so
//     nothing differs between an active and a backup member.
//
// A UP with no routing stack never reports NOT_READY for an instance
// (SWR-10): there is no signal to hold it by.
func (a *Agent) srgStatuses() []*upv1.SrgStatus {
	held := a.dp.SrgStatuses()
	var errs map[string]string
	if a.routing != nil {
		errs = a.routing.GroupErrors()
	}
	instances := a.routingInstances()
	a.noteConnected(instances)
	out := make([]*upv1.SrgStatus, 0, len(held))
	for _, st := range held {
		// The driver's own record is not the agent's to rewrite.
		st = proto.Clone(st).(*upv1.SrgStatus)
		out = append(out, st)
		if e, ok := errs[st.GetSrgId()]; ok {
			st.Condition = upv1.SrgStatus_CONDITION_ERROR
			st.Detail = joinDetail(st.GetDetail(), e)
			continue
		}
		if st.GetCondition() != upv1.SrgStatus_CONDITION_UP {
			continue
		}
		if cond, why := a.notReady(st.GetSrgId(), instances); why != "" {
			st.Condition = cond
			st.Detail = joinDetail(st.GetDetail(), why)
		}
	}
	return out
}

// routingInstances is each network instance the routing stack reports,
// by its vrf id; none with no stack.
func (a *Agent) routingInstances() map[string]*upv1.NetworkInstanceStatus {
	instances := map[string]*upv1.NetworkInstanceStatus{}
	if a.routing != nil {
		for _, s := range a.routing.InstanceStatuses() {
			instances[s.GetVrfId()] = s
		}
	}
	return instances
}

// noteConnected remembers each instance the stack reports connected,
// for the dataplane life that is running: what tells a core that was
// lost (DOWN) from one that has not come up yet (NOT_READY) in
// notReady. The restore of a new dataplane life forgets it, so a
// member whose VPP restarted is starting again, not failed. So does an
// instance the stack no longer reports: its routing protocols were
// removed by configuration, and one configured again under the same
// name has never connected. Without that, a configuration removed and
// committed again reads as a lost core on whichever member's routing
// converges second, and the group is promoted off the member it was
// asked to be active on.
func (a *Agent) noteConnected(instances map[string]*upv1.NetworkInstanceStatus) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for v := range a.connected {
		if _, reported := instances[v]; !reported {
			delete(a.connected, v)
		}
	}
	for v, s := range instances {
		if s.GetHealthy() {
			if a.connected == nil {
				a.connected = map[string]bool{}
			}
			a.connected[v] = true
		}
	}
}

func joinDetail(have, more string) string {
	if have == "" {
		return more
	}
	return have + "; " + more
}

// notReady is why this member could not serve a group if it were made
// active, empty when it could (ADR 0066 point 1). Three causes:
//
//   - the current dataplane life's restore has not finished: the group
//     is created early in the restore and reported at once, about a
//     second before its sessions are back (measured for the note);
//   - the group's own Srg entity is pending, so what the dataplane
//     holds is not what the CP last asked for;
//   - a network instance one of the group's prefixes lives in
//     (SrgPrefix.vrf_id) is not connected on this UP (the routing
//     driver's answer, TR-459 6.7.5.4): upstream would have no route
//     and the prefix no neighbor to be advertised to. An instance the
//     stack does not report (static routing only) holds nothing back.
//
// A pending session is deliberately not a cause: one entity the
// dataplane keeps refusing would hold a member out of every promotion
// of its group, and the sessions of a whole group would lose their
// failover to one broken session.
//
// The condition is the one TR-459 6.7.6 Table 49 gives each case (ADR
// 0067 point 1, SWR-14). NOT_READY tells the CP to wait for Up or Down
// before it changes the group, which is a member that is starting: the
// restore, the pending entity, an instance that has not connected yet
// in this dataplane life. DOWN is "not operational due to a failure",
// the core network and routing named among its causes: an instance
// that was connected in this dataplane life and is not any more. The
// CP may move the group off an active member that says DOWN
// (promote-on-isolation) and never off one that says NOT_READY, so an
// agent respawned under an active group, or a VPP that restarted, is
// not taken for a lost core. Neither is computed from the role.
func (a *Agent) notReady(group string, instances map[string]*upv1.NetworkInstanceStatus) (upv1.SrgStatus_Condition, string) {
	a.mu.Lock()
	restoring := a.restoring
	_, owed := a.pending[[2]string{"srg", group}]
	vrfs := a.groupVrfs[group]
	connected := make(map[string]bool, len(vrfs))
	for _, v := range vrfs {
		connected[v] = a.connected[v]
	}
	a.mu.Unlock()
	cond := upv1.SrgStatus_CONDITION_NOT_READY
	var why []string
	if restoring {
		why = append(why, "the dataplane's restore from the mirror is not finished")
	}
	if owed {
		why = append(why, "the group as the control plane last sent it is not applied yet")
	}
	for _, v := range vrfs {
		s, ok := instances[v]
		if !ok || s.GetHealthy() {
			continue
		}
		name := "network instance " + v
		if v == "" {
			name = "the default network instance"
		}
		if connected[v] {
			cond = upv1.SrgStatus_CONDITION_DOWN
			why = append(why, name+" lost its connectivity: "+s.GetDetail())
			continue
		}
		why = append(why, name+" is not connected: "+s.GetDetail())
	}
	return cond, strings.Join(why, "; ")
}

// groupRoutes is what the routing stack advertises for a group: its
// prefixes, then each local address as its host route (contract
// v0.15, ADR 0069 point 2). The host route moves by the group's state
// with the machinery that moves the prefixes, so it is handed over as
// one of them: advertise_only, because the dataplane owns the address
// on every member whatever the state and a blackhole static would
// take it from the member that holds it. A stack therefore needs
// nothing of its own for a local address. An address that does not
// parse is passed as written and the stack reports it with its 6.9.22
// reason, as it does a bad prefix.
func groupRoutes(srg *upv1.Srg) []*upv1.SrgPrefix {
	out := append([]*upv1.SrgPrefix(nil), srg.GetPrefixes()...)
	for _, la := range srg.GetLocalAddresses() {
		host := la.GetAddress()
		if addr, err := netip.ParseAddr(host); err == nil {
			host = netip.PrefixFrom(addr, addr.BitLen()).String()
		}
		out = append(out, &upv1.SrgPrefix{
			Prefix: host, VrfId: la.GetNetworkInstance(), AdvertiseWhenBackup: la.GetAdvertiseWhenBackup(),
			ActivePolicy: la.GetActivePolicy(), BackupPolicy: la.GetBackupPolicy(), AdvertiseOnly: true,
		})
	}
	return out
}

// groupInstances is the distinct network instances a group's prefixes
// and local addresses live in, sorted; the empty id is the default
// instance.
func groupInstances(srg *upv1.Srg) []string {
	var out []string
	for _, p := range groupRoutes(srg) {
		if !slices.Contains(out, p.GetVrfId()) {
			out = append(out, p.GetVrfId())
		}
	}
	slices.Sort(out)
	return out
}

func (a *Agent) instanceStatuses() []*upv1.NetworkInstanceStatus {
	if a.routing == nil {
		return nil
	}
	return a.routing.InstanceStatuses()
}

// answerShow runs the show off the stream loop and queues the reply for
// it: the dataplane's kinds through the dataplane driver (ADR 0044
// point 5), the rest through the routing stack. A show takes vtysh or
// dump time the loop must not block on.
func (a *Agent) answerShow(q *upv1.RoutingShowQuery) {
	r := a.routing
	go func() {
		reply := &upv1.RoutingShowReply{Id: q.GetId()}
		var out string
		var err error
		switch {
		case q.GetKind() == upv1.RoutingShowQuery_KIND_LOAD:
			reply.Load, err = a.dp.Load(context.Background())
		case DataplaneShow(q.GetKind()):
			out, err = a.dp.Show(context.Background(), q.GetKind())
		case r == nil:
			err = ErrNoRoutingStack
		default:
			out, err = r.Show(context.Background(), q)
		}
		if err != nil {
			reply.Error = err.Error()
		} else {
			reply.Json = out
		}
		select {
		case a.shows <- reply:
		default:
			a.sample.Warn("routing show reply dropped, queue full", "id", q.GetId())
		}
	}()
}

// runAction runs one consumed-once Action off the stream loop (sci.proto:
// an event, never acknowledged). SrgAnnounce is the operator's
// re-announce (ADR 0044 point 8); the dataplane's refusal (a group not
// held, or held backup) is a log line on this UP, and the CP's answer
// to the operator was which members it sent to. DataplaneRestart is
// the operator's restart (ADR 0049): the CP answers from the next
// dataplane epoch, so a refusal here is a log line and the CP's call
// runs out.
func (a *Agent) runAction(act *upv1.Action) {
	if act.GetDataplaneRestart() != nil {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			a.log.Info("dataplane restart requested", "id", act.GetId())
			if err := a.dp.RestartDataplane(ctx); err != nil {
				a.log.Warn("dataplane restart refused", "id", act.GetId(), "err", err)
				return
			}
			a.log.Info("dataplane stopped for restart", "id", act.GetId())
		}()
		return
	}
	ann := act.GetSrgAnnounce()
	if ann == nil {
		a.log.Warn("action of an unknown kind ignored", "id", act.GetId())
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := a.dp.AnnounceSrg(ctx, ann.GetSrgId()); err != nil {
			a.log.Warn("srg announce refused", "id", act.GetId(), "srg", ann.GetSrgId(), "err", err)
			return
		}
		a.log.Info("srg announce done", "id", act.GetId(), "srg", ann.GetSrgId())
	}()
}

// MockRouting records what the agent handed it and answers what a test
// staged; safe for concurrent use. It is also the compose rig's stack
// behind internal/routing/mock.
type MockRouting struct {
	mu        sync.Mutex
	entries   map[mockKey]*upv1.Entity
	prefixes  map[string][]*upv1.SrgPrefix
	states    map[string]bool
	commits   int
	backs     int
	commitErr error
	errors    map[string]string
	statuses  []*upv1.NetworkInstanceStatus
	protocols []upv1.RoutingProtocol
	shown     []*upv1.RoutingShowQuery
	showJSON  string
	vnis      map[string]*upv1.VxlanTerminator
	remotes   map[string][]netip.Addr
	// remotesUnread stages a stack that has not read its remotes yet.
	remotesUnread bool
	// subGroups and sessionRoutes are the subscriber routes as handed
	// over (ADR 0118).
	subGroups     map[string]bool
	sessionRoutes map[string][]contract.SubscriberRoute
}

func (m *MockRouting) SetSubscriberGroup(group string, on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.subGroups == nil {
		m.subGroups = map[string]bool{}
	}
	m.subGroups[group] = on
}

func (m *MockRouting) SetSessionRoutes(session, _ string, routes []contract.SubscriberRoute) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sessionRoutes == nil {
		m.sessionRoutes = map[string][]contract.SubscriberRoute{}
	}
	if routes == nil {
		delete(m.sessionRoutes, session)
		return
	}
	m.sessionRoutes[session] = routes
}

// SessionRoutes is a session's routes as the agent handed them over.
func (m *MockRouting) SessionRoutes(session string) []contract.SubscriberRoute {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessionRoutes[session]
}

func NewMockRouting() *MockRouting {
	return &MockRouting{
		entries:  make(map[mockKey]*upv1.Entity),
		prefixes: make(map[string][]*upv1.SrgPrefix),
		states:   make(map[string]bool),
		errors:   make(map[string]string),
		showJSON: "{}",
		vnis:     make(map[string]*upv1.VxlanTerminator),
		remotes:  make(map[string][]netip.Addr),
	}
}

// Evpn is true: the mock learns what a test stages (SetEvpnRemotes).
func (m *MockRouting) Evpn() bool { return true }

func (m *MockRouting) SetEvpnVni(id string, vt *upv1.VxlanTerminator) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.vnis[id] = vt
}

func (m *MockRouting) DeleteEvpnVni(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.vnis, id)
}

// EvpnVni is the terminator the agent announced under id, nil for none.
func (m *MockRouting) EvpnVni(id string) *upv1.VxlanTerminator {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.vnis[id]
}

func (m *MockRouting) EvpnRemotes() (map[string][]netip.Addr, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string][]netip.Addr, len(m.remotes))
	for id, r := range m.remotes {
		if m.vnis[id] != nil {
			out[id] = slices.Clone(r)
		}
	}
	return out, !m.remotesUnread
}

// SetEvpnRemotesUnread stages a stack that has not read its remotes yet.
func (m *MockRouting) SetEvpnRemotesUnread(unread bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.remotesUnread = unread
}

// SetEvpnRemotes stages the remotes a VNI learned; the caller calls the
// agent back as the stack would.
func (m *MockRouting) SetEvpnRemotes(id string, remotes ...netip.Addr) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.remotes[id] = remotes
}

func (m *MockRouting) Protocols() []upv1.RoutingProtocol {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]upv1.RoutingProtocol(nil), m.protocols...)
}

// SetProtocols stages what the next Hello advertises for the stack.
func (m *MockRouting) SetProtocols(p []upv1.RoutingProtocol) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.protocols = append([]upv1.RoutingProtocol(nil), p...)
}

func (m *MockRouting) ApplyEntity(typeName, id string, e *upv1.Entity) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries[mockKey{typeName, id}] = e
	return nil
}

func (m *MockRouting) DeleteEntity(typeName, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.entries, mockKey{typeName, id})
	return nil
}

func (m *MockRouting) SetGroupPrefixes(id string, prefixes []*upv1.SrgPrefix) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.prefixes[id] = append([]*upv1.SrgPrefix(nil), prefixes...)
}

func (m *MockRouting) SetGroupState(id string, active bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.states[id] = active
}

func (m *MockRouting) DeleteGroup(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.prefixes, id)
	delete(m.states, id)
}

func (m *MockRouting) Commit() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.commits++
	return m.commitErr
}

// Dirty is true while commits fail: the mock holds nothing uncommitted
// otherwise.
func (m *MockRouting) Dirty() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.commitErr != nil
}

// FailCommits makes every commit fail with err until cleared with nil.
func (m *MockRouting) FailCommits(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.commitErr = err
}

func (m *MockRouting) GroupErrors() map[string]string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]string, len(m.errors))
	for k, v := range m.errors {
		out[k] = v
	}
	return out
}

// SetGroupError stages a prefix condition for a group; empty clears it.
func (m *MockRouting) SetGroupError(id, detail string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if detail == "" {
		delete(m.errors, id)
		return
	}
	m.errors[id] = detail
}

func (m *MockRouting) DataplaneBack() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.backs++
}

// DataplaneBacks is how many dataplane lives the stack was told of.
func (m *MockRouting) DataplaneBacks() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.backs
}

func (m *MockRouting) InstanceStatuses() []*upv1.NetworkInstanceStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*upv1.NetworkInstanceStatus, 0, len(m.statuses))
	for _, s := range m.statuses {
		out = append(out, proto.Clone(s).(*upv1.NetworkInstanceStatus))
	}
	return out
}

// SetInstanceStatuses stages what the next report carries.
func (m *MockRouting) SetInstanceStatuses(s []*upv1.NetworkInstanceStatus) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.statuses = s
}

func (m *MockRouting) Show(_ context.Context, q *upv1.RoutingShowQuery) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.shown = append(m.shown, q)
	if q.GetKind() == upv1.RoutingShowQuery_KIND_UNSPECIFIED {
		return "", errors.New("mock routing: no kind")
	}
	return m.showJSON, nil
}

// Has reports whether an entity is applied.
func (m *MockRouting) Has(typeName, id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.entries[mockKey{typeName, id}]
	return ok
}

// Group reports the prefixes and the state the agent handed over for a
// group; known is false for a group the agent never named.
func (m *MockRouting) Group(id string) (prefixes []*upv1.SrgPrefix, active, known bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	prefixes, known = m.prefixes[id]
	active = m.states[id]
	return prefixes, active, known
}

// Commits is how many times the agent committed.
func (m *MockRouting) Commits() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.commits
}

// Shown lists the queries answered so far.
func (m *MockRouting) Shown() []*upv1.RoutingShowQuery {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]*upv1.RoutingShowQuery(nil), m.shown...)
}
