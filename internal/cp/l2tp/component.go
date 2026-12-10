// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/logging"
)

// The l2tp component (ADR 0071 point 1, ADR 0016; design/l2tp.md
// "internal/cp/l2tp"): it owns the tunnels, their entities and their
// records, takes the redirected control messages straight from the
// CPRi and is the pipeline's handoff provider for rfc2868 Tunnel-Type
// 3 (lac.go). For a tunnel group it is the receiver of 7.2.1 and the
// LNS of 7.4.2: it accepts a peer's tunnels and calls and hands each
// established call to the Frontend of the L2TP access protocol
// through lnsFrontend, below.
//
// Who owns what. A tunnel is its own goroutine (tunnel.go). Everything
// the provider decides (which LNS, which tunnel, what a failure
// means) happens on one more goroutine, the component's own, which
// takes events in arrival order: a session opened or released by the
// pipeline, and what the tunnels report. A tunnel never calls the
// pipeline and the pipeline never waits on a tunnel; the two meet in
// that queue. What other goroutines read (the tunnels by id for the
// dispatch, the state tree and the clear action; the dead list) is
// under mu, held for a map operation and nothing else.

// Core is what the component needs of the pipeline: the
// entity-addressed inject (ADR 0071 point 6), the one teardown routine
// for a session restored without its Handoff, and the records a
// restore reads the established calls from.
type Core interface {
	InjectEntity(kind pipeline.EntityKind, entityID, group string, protocol cpriv1.Protocol, payload []byte) error
	Terminate(key string, cause journalv1.TerminateCause) error
	EachRecord(prefix config.Path, fn func(pipeline.Record))
}

// Store is the association server as the component uses it: the
// shard-wide apply, which reaches exactly the members of the group a
// tunnel names (contract.SessionGroup), what each member advertised,
// and the entities it holds shard-wide (the empty UP), which a restore
// reads for the tunnel entities no record names.
type Store interface {
	Apply(upserts []*upv1.Entity, deletions []*upv1.Deletion) (uint64, error)
	PlacedEntities(logicalUP string) []*upv1.Entity
	Associated(logicalUP string) bool
	Capabilities(logicalUP string) (*upv1.Capabilities, bool)
}

// Journal is the shard journal as the component uses it: the tunnel
// records, their replay and the metadata key of the Call Serial Number
// counter (design "The journal").
type Journal interface {
	tunnelJournal
	metaStore
	Replay(kind journalv1.Kind, fn func(rec *journalv1.Record) error) error
}

// The drop reasons the dispatch counts (drops/drop[reason]); the
// tunnels add the header's own (header.go) and wen-received.
const (
	// A PROTOCOL_L2TP frame from a UP with no association: an Apply
	// reaches only associated UPs, so no tunnel of ours is behind it.
	dropNotAssociated = "up-not-associated"
	// A frame whose arrival is not an L2TP one.
	dropNoArrival = "no-l2tp-arrival"
	// The arrival names a tunnel this CP does not hold.
	dropUnknownTunnel = "unknown-tunnel"
	// A tunnel id zero message on a circuit that is no tunnel group.
	dropUnknownCircuit = "tunnel-id-zero-unknown-circuit"
	// A tunnel id zero message that matches no tunnel by its peer and
	// the Assigned Tunnel ID inside.
	dropUnmatched = "tunnel-id-zero-unmatched"
	// A peer's SCCRQ on a tunnel group no tunnel can be opened for: a
	// member lacks a capability (design reading 2: "its SCCRQs are
	// dropped the same way"), the group has no local address of the
	// peer's family, its profiles are not in the tree, or no tunnel id
	// is free.
	dropSCCRQ = "sccrq-not-served"
	// A peer's SCCRQ from an address no peer entry of its tunnel group
	// holds: the UP's filter passed it under a tree that has since
	// changed (ADR 0080 point 1: never answered).
	dropNoPeer = "sccrq-no-peer-entry"
	// A peer's SCCRQ on a tunnel group that already holds as many
	// tunnels that never established as its tunnel profile's
	// tunnel-limit (ADR 0087 point 14).
	dropNotEstablished = "sccrq-not-established-limit"
	// A peer's SCCRQ that met a tunnel of ours to it still waiting for
	// its SCCRP and did not win the tie (rfc2661 4.4.3): the peer
	// discards the tunnel it asked for.
	dropTieBreaker = "sccrq-tie-breaker"
	// A set whose Tunnel-Server-Endpoint is not an address literal
	// (ADR 0074 points 3 and 11: the FQDN form is refused and counted).
	dropEndpoint = "endpoint-not-an-address"
	// A member of the group was not associated when a tunnel was held
	// to the members' capabilities (research/srg-admission-with-a-
	// member-absent.md, SGA-1: the group absorbs it).
	dropMemberAbsent = "admitted: member absent"
)

// lnsCall is one established call of a peer's on a tunnel group's
// tunnel, as the frontend takes it: what the ICRQ and the ICCN said
// (connectedCall) and what the session inherits from its tunnel. Every
// value is the CP's, the peer's or a name of the tree (rule 5).
type lnsCall struct {
	connectedCall
	// restored: the call was found established by a restore. Then the
	// AVP values of connectedCall other than the two session ids and
	// sequencing are empty: the session's own record holds them, when
	// it has one.
	restored bool
	// The L2tpSession's entity id, pipeline.SessionID of the key: what
	// the component applied and what a PPP frame is injected to.
	entity string
	// The tunnel: its entity id, both tunnel ids, its addresses and
	// the Host Name the peer sent in its SCCRQ.
	tunnel        string
	localTunnelID uint16
	peerTunnelID  uint16
	localAddress  netip.Addr
	peerAddress   netip.Addr
	peerHostName  string
	// The tunnel group: its circuit, its resilience group and its
	// network instance.
	circuit         string
	resilienceGroup string
	networkInstance string
	// The tunnel profile and the l2tp profile by name, and the tunnel
	// profile's host-name: the Host Name of our SCCRP and the CHAP Name
	// of the session's link (ADR 0087 point 7).
	tunnelProfile string
	l2tpProfile   string
	hostName      string
}

// lnsFrontend is the frontend of the L2TP access protocol as the
// tunnel side sees it (ADR 0071 point 2). Both methods are called on
// the provider goroutine, one event at a time, in the order the
// tunnels reported: a tunnel never calls the frontend itself and
// nothing here may wait on a tunnel.
type lnsFrontend interface {
	// established hands over a call whose ICCN was accepted (7.4.2 row
	// N5), after its L2tpSession is on every member (ADR 0087 point
	// 1), or one a restore found established (call.restored). The
	// frontend ends it with endCall.
	established(call lnsCall)
	// ended says the far end ended an established call: a CDN, a
	// StopCCN, a tunnel cleared or exhausted, with the terminate cause
	// read as for a LAC's (design, after table R). No CDN answers it
	// (reading 18). It reports whether the pipeline held a session for
	// the call, which its one routine has then ended, the entity with
	// it; on false the component deletes the L2tpSession it applied.
	ended(key string, e callEnd) bool
	// resumed says every call a restore found has been handed over, at
	// the start of Run and before any other event: a session on record
	// that was handed no call has none any more (its tunnel did not
	// resume, or its call was withdrawn) and is the frontend's to end.
	resumed()
}

// heldCall is an established call of a peer's as the provider holds
// it, from established until either side ends it.
type heldCall struct {
	tunnel   *heldTunnel
	entity   string
	restored bool
}

// Component is the l2tp component of one CP.
type Component struct {
	log     *slog.Logger
	sample  *logging.Sampler
	ds      *config.Datastore
	core    Core
	store   Store
	journal Journal
	version string
	// clock is every tunnel's clock and the provider's; random is the
	// source of ids, Tie Breakers and Challenges. A test sets both.
	clock   func() time.Time
	random  func(n int) []byte
	serials *callSerials

	vmu  sync.Mutex
	view *configView

	cmu    sync.Mutex
	counts map[string]uint64
	drops  map[string]uint64

	mu      sync.Mutex
	tunnels map[string]*heldTunnel
	sel     *selector

	events eventQueue

	// The frontend of the L2TP access protocol, nil when the CP has
	// none. It is set before Run and Restore and never afterwards, so
	// every goroutine may read it. With none, a peer's ICRQ is refused.
	lns lnsFrontend

	// From here down, the provider goroutine's alone (lac.go).
	sessions map[string]*lacSession
	calls    map[string]*lacSession
	byKey    map[tunnelKey][]*heldTunnel
	ids      map[peerKey]*idAllocator
	callSeq  uint64
	// The tunnels in service that peers opened, by peer, and their
	// established calls by subscriber key.
	inbound  map[peerKey][]*heldTunnel
	lnsCalls map[string]*heldCall
	// Restored tunnels, started when Run does, and the established
	// calls of peers a restore found, handed to the frontend then.
	pending  []*tunnel
	restored []lnsCall
}

// New builds the component over the running tree, the pipeline, the
// association server and the journal. version is the build's, for the
// Firmware Revision AVP (design reading 26).
func New(log *slog.Logger, ds *config.Datastore, core Core, store Store, j Journal, version string) *Component {
	return &Component{
		log: log, sample: logging.NewSampler(log), ds: ds, core: core, store: store, journal: j, version: version,
		clock: time.Now, random: randomOctets, serials: newCallSerials(j),
		counts: map[string]uint64{}, drops: map[string]uint64{},
		tunnels: map[string]*heldTunnel{}, sel: newSelector(),
		events:   eventQueue{wake: make(chan struct{}, 1)},
		sessions: map[string]*lacSession{}, calls: map[string]*lacSession{},
		byKey: map[tunnelKey][]*heldTunnel{}, ids: map[peerKey]*idAllocator{},
		inbound: map[peerKey][]*heldTunnel{}, lnsCalls: map[string]*heldCall{},
	}
}

// current is the view of the running tree, rendered when the
// generation moved and outside the lock, so no caller waits on a
// render: a caller racing this one renders the same generation again,
// which is harmless.
func (c *Component) current() *configView {
	gen := c.ds.RunningGeneration()
	c.vmu.Lock()
	v := c.view
	c.vmu.Unlock()
	if v != nil && v.generation == gen {
		return v
	}
	v = renderView(c.ds.Running())
	c.vmu.Lock()
	c.view = v
	c.vmu.Unlock()
	return v
}

// count and drop are the component's counters: statistics/state/
// counters by leaf name and drops by reason. A reason never embeds a
// peer's value, so the list stays the code's size.
func (c *Component) count(leaf string, n uint64) {
	c.cmu.Lock()
	c.counts[leaf] += n
	c.cmu.Unlock()
}

func (c *Component) drop(reason string) {
	c.cmu.Lock()
	c.drops[reason]++
	c.cmu.Unlock()
}

// eventQueue is the provider goroutine's queue. It has no bound for
// the reason a tunnel's has none: a tunnel's goroutine puts and must
// never wait on the provider, which may be waiting on a session's key.
type eventQueue struct {
	mu   sync.Mutex
	fns  []func()
	wake chan struct{}
}

func (q *eventQueue) put(fn func()) {
	q.mu.Lock()
	q.fns = append(q.fns, fn)
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *eventQueue) take() (func(), bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.fns) == 0 {
		return nil, false
	}
	fn := q.fns[0]
	q.fns = q.fns[1:]
	return fn, true
}

// post queues one event for the provider goroutine.
func (c *Component) post(fn func()) { c.events.put(fn) }

// step runs every event queued, in order.
func (c *Component) step() {
	for fn, ok := c.events.take(); ok; fn, ok = c.events.take() {
		fn()
	}
}

// Run is the provider goroutine. It starts the tunnels the restore
// resumed, which send their Hello at once (ADR 0070 point 6), and
// returns when ctx ends, after every tunnel's goroutine has: a
// stopping component sends nothing and deletes nothing, the records
// resume the tunnels on the next leader (design row S21).
func (c *Component) Run(ctx context.Context) {
	for _, t := range c.pending {
		go t.run()
	}
	c.pending = nil
	for _, call := range c.restored {
		if c.lns == nil {
			// No frontend serves the call and no session can hold it.
			c.lnsRelease(call.key, 0, true)
			continue
		}
		c.lns.established(call)
	}
	c.restored = nil
	if c.lns != nil {
		c.lns.resumed()
	}
	for {
		c.step()
		select {
		case <-ctx.Done():
			c.mu.Lock()
			held := make([]*heldTunnel, 0, len(c.tunnels))
			for _, ht := range c.tunnels {
				held = append(held, ht)
			}
			c.mu.Unlock()
			for _, ht := range held {
				ht.t.halt()
			}
			return
		case <-c.events.wake:
		}
	}
}

// HandleFrame takes a redirected tunnel control message from the CPRi
// handler and reports whether the frame was one: false is a
// subscriber's frame, which goes to the punt workers. Tunnel control
// is not a subscriber frame and never passes Admit (ADR 0071 point
// 1), and it must not pass the punt workers either: they pick a
// worker by octets of the payload that for L2TP are the Session ID,
// Ns and Nr, which would reorder one tunnel's messages. Here a frame
// goes onto its tunnel's queue on the CPRi stream's own goroutine, so
// the messages of a tunnel that arrive through one member keep their
// order (rfc2661 5.8 survives the rest).
func (c *Component) HandleFrame(logicalUP string, frame *cpriv1.UpFrame) bool {
	if frame.GetProtocol() != cpriv1.Protocol_PROTOCOL_L2TP {
		return false
	}
	c.dispatch(logicalUP, frame)
	return true
}

// dispatch finds the tunnel of one control message (design
// "internal/cp/l2tp": "by the entity the arrival names, or for a
// tunnel id zero arrival by the circuit, the peer's address and port
// and the Assigned Tunnel ID inside"). What it cannot place is dropped
// and counted, never answered: the UP redirected it for a tunnel or a
// circuit it holds, so a miss here is a tunnel that has just gone.
func (c *Component) dispatch(logicalUP string, frame *cpriv1.UpFrame) {
	if !c.store.Associated(logicalUP) {
		c.drop(dropNotAssociated)
		c.sample.Warn("l2tp: control message from a user plane with no association", "logical_up", logicalUP)
		return
	}
	arrival := frame.GetCircuit().GetL2Tp()
	if arrival == nil {
		c.drop(dropNoArrival)
		return
	}
	// The UP checked the source address against the tunnel's peer and
	// redirects nothing from another (bng_l2tp's input; L2TP-SEC-7, the
	// note's choice), so the entity id is the whole match. The port is
	// what the arrival says of it: the tunnel learns it from the SCCRP
	// (rfc2661 8.1, L2TP-184).
	port := uint16(arrival.GetPeerPort())
	if id := arrival.GetTunnelId(); id != "" {
		c.mu.Lock()
		ht := c.tunnels[id]
		c.mu.Unlock()
		if ht == nil || !ht.t.deliver(frame.GetPayload(), port) {
			c.drop(dropUnknownTunnel)
		}
		return
	}
	// A tunnel id zero message is placed on the provider goroutine,
	// which is where a tunnel is opened for an SCCRQ: one that is
	// retransmitted while its tunnel is being made then finds the
	// tunnel and never a second one, and the messages of one peer keep
	// their order in that queue.
	circuit, peer, payload := frame.GetCircuit().GetAcId(), arrival.GetPeerAddress(), frame.GetPayload()
	c.post(func() { c.unassigned(circuit, peer, port, payload) })
}

// unassigned places a control message whose header carries tunnel id
// zero, redirected for a tunnel group's circuit (ADR 0080 point 1).
// Design reading 3: beside the first SCCRQ, "a StopCCN from a peer
// that gives up before it has our Assigned Tunnel ID also carries
// zero ... the CP matches it to its tunnel by the peer's address and
// port and the Assigned Tunnel ID AVP inside" (rfc2661 4.4.3, L2TP-60,
// L2TP-106). The instance is the circuit's: an address means a peer
// only inside one.
//
// An SCCRQ is the peer opening a tunnel of its own (7.2.1 rows C2 and
// C3). A retransmission of one "is matched to the tunnel it opened by
// the peer's address and port and its Assigned Tunnel ID, never opened
// twice" (design "The control channel"): it goes to that tunnel, whose
// channel acknowledges the duplicate (5.8, L2TP-121). One that matches
// no tunnel a peer opened is a new tunnel, another Assigned Tunnel ID
// from the same peer included (5.0, L2TP-96; row C15).
func (c *Component) unassigned(circuit, peerAddress string, port uint16, payload []byte) {
	v := c.current()
	group, ok := v.tunnelGroups[circuit]
	if !ok {
		c.drop(dropUnknownCircuit)
		return
	}
	h, body, bad := parseHeader(payload)
	if bad != headerOK {
		c.drop(string(bad))
		return
	}
	peer, err := netip.ParseAddr(peerAddress)
	if err != nil || len(body) == 0 {
		c.drop(dropUnmatched)
		return
	}
	// The secret a hidden AVP of the message would need is the peer
	// entry's, none when no entry holds the address; the Tie Breaker is
	// never hidden (4.4.3), and what cannot be read is the tunnel's to
	// answer.
	entry, allowed := group.peer(peer)
	m, _, _ := parseMessage(body, []byte(entry.secret))
	assigned, _ := m.u16(attrAssignedTunnelID)
	c.mu.Lock()
	var of []*heldTunnel
	// ADR 0087 point 14: the tunnels peers opened on this circuit that
	// have never been established and are still held, which is one
	// still in wait-ctl-conn and one kept only for the retention of the
	// StopCCN that refused or gave up on it. Each holds a tunnel id, a
	// goroutine, a record and an entity for a peer that has proved
	// nothing yet.
	var notEstablished uint32
	for _, ht := range c.tunnels {
		if ht.cfg.networkInstance == group.networkInstance && ht.cfg.peerAddress == peer {
			of = append(of, ht)
		}
		if ht.lns() && ht.cfg.circuit == circuit && ht.t.snapshot().establishedAt.IsZero() {
			notEstablished++
		}
	}
	c.mu.Unlock()
	for _, ht := range of {
		snap := ht.t.snapshot()
		// The port is part of the match once it is known, as on the UP
		// (ADR 0079 point 2: the address alone until then). An SCCRQ
		// finds only a tunnel a peer opened, whose id and port are its
		// SCCRQ's, an absent id included; anything else needs the id.
		named := assigned != 0
		if m.typ == msgSCCRQ {
			named = ht.lns()
		}
		if named && snap.peerTunnelID == assigned && (snap.peerPort == 0 || snap.peerPort == port) && ht.t.deliver(payload, port) {
			return
		}
	}
	// 5.8: "The message sequence number, Ns, begins at 0", so an SCCRQ
	// with another opens nothing.
	if m.typ != msgSCCRQ || h.ns != 0 {
		c.drop(dropUnmatched)
		return
	}
	if !allowed {
		c.drop(dropNoPeer)
		c.sample.Warn("l2tp: SCCRQ dropped, no peer entry of the tunnel group holds its source", "circuit", circuit, "peer", peer.String())
		return
	}
	// ADR 0087 point 14: once the circuit holds the tunnel profile's
	// tunnel-limit of tunnels that never established, a further SCCRQ
	// is dropped: nothing is sent and nothing is made for it, no id, no
	// goroutine, no record and no entity, so what an unauthenticated
	// peer can make this CP hold is bounded. It comes after the match
	// above, so a retransmission of an SCCRQ that has its tunnel is
	// still that tunnel's duplicate, and before the tie breaker, so a
	// dropped SCCRQ touches no tunnel of ours. A circuit whose profile
	// the tree does not hold is acceptSCCRQ's to name.
	if profile, known := v.tunnelProfiles[v.profiles[group.profile].tunnelProfile]; known && notEstablished >= profile.tunnelLimit {
		c.drop(dropNotEstablished)
		c.sample.Warn("l2tp: SCCRQ dropped, the tunnel group holds its limit of tunnels that are not established", "circuit", circuit, "peer", peer.String(), "tunnel_limit", profile.tunnelLimit)
		return
	}
	// 4.4.3: "The recipient of a SCCRQ must check to see if a SCCRQ has
	// been sent to the peer, and if so, must compare its Tie Breaker
	// value with the received one." Each tunnel of ours to the peer that
	// still waits for its SCCRP is told (row C8) and discards itself
	// when it loses. The peer's SCCRQ goes on to the idle state (row
	// C8: "Re-queue SCCRQ for idle state") only when it won against
	// every one of them: where ours won "the 'loser' MUST silently
	// discard its tunnel", and on equal values "both sides MUST discard
	// their tunnels", so in both cases the tunnel this SCCRQ asks for
	// is one its sender has given up, and nothing is answered.
	tieBreaker, _ := m.value(0, attrTieBreaker)
	stands := true
	for _, ht := range of {
		if ht.lns() {
			continue
		}
		// The state is read before the tunnel is told, which may end it.
		if ht.t.snapshot().state == tunnelWaitReply && !tieBreakerWon(tieBreaker, ht.t.tieBreaker) {
			stands = false
		}
		ht.t.collide(tieBreaker)
	}
	if !stands {
		c.drop(dropTieBreaker)
		return
	}
	if err := c.acceptSCCRQ(v, group, entry, peer, port, payload, assigned); err != nil {
		c.drop(dropSCCRQ)
		c.sample.Warn("l2tp: SCCRQ dropped, no tunnel can be opened for it", "circuit", circuit, "peer", peer.String(), "error", err)
	}
}

// acceptSCCRQ opens the tunnel of a peer's SCCRQ on a tunnel group
// (design "An LNS session, step by step", steps 1 and 2). An error is
// an SCCRQ no tunnel can be made for, which is dropped: nothing can be
// sent without an entity on the members (ADR 0073 point 5; design
// reading 2). Everything the SCCRQ itself can fail is the tunnel's to
// answer with a StopCCN (row C3).
//
// The tunnel's local address is the group's in the handover's
// instance, of the peer's family (ADR 0069 point 3), its profile the
// tunnel profile of the circuit's l2tp profile (ADR 0075 point 9), and
// the Host Name it requires and its secret the peer entry's (ADR 0075
// points 7 and 8).
func (c *Component) acceptSCCRQ(v *configView, group tunnelGroup, entry groupPeer, peer netip.Addr, port uint16, payload []byte, assigned uint16) error {
	l2tp := v.profiles[group.profile]
	profile, known := v.tunnelProfiles[l2tp.tunnelProfile]
	if !known {
		return fmt.Errorf("circuit %s names no l2tp profile with a tunnel profile", group.circuit)
	}
	local, ok := v.localAddresses[localAddressKey{group.resilienceGroup, group.networkInstance, peer.Is6()}]
	if !ok {
		return fmt.Errorf("resilience group %s has no local address of %s's family in network instance %s (ADR 0069 point 3)", group.resilienceGroup, peer, group.networkInstance)
	}
	if err := c.refuse(v, group.resilienceGroup, journalv1.L2TpTunnelRecord_ROLE_LNS, profile, peer); err != nil {
		return err
	}
	key := tunnelKey{instance: group.networkInstance, address: peer, group: group.resilienceGroup, profile: profile.name}
	ht := &heldTunnel{c: c, key: key, vrf: vrfOf(v, key.instance), l2tpProfile: l2tp.name}
	ht.cfg = c.config(c.newID(), key, local, profile, entry.hostName, []byte(entry.secret))
	ht.cfg.role, ht.cfg.circuit = journalv1.L2TpTunnelRecord_ROLE_LNS, group.circuit
	// ADR 0076 point 12: "its limits are the same profile leaves". The
	// tunnel is made all the same and refuses with row S2's StopCCN.
	over := uint32(c.peerTunnels(key.peer())) >= profile.tunnelLimit
	t, ok := acceptTunnel(ht.cfg, ht, c.clock(), payload, assigned, port, over)
	if !ok {
		return errors.New("no tunnel id is free for this local address")
	}
	ht.t = t
	c.hold(ht)
	c.log.Info("l2tp: SCCRQ taken", "tunnel", ht.cfg.id, "circuit", group.circuit, "peer", peer.String(), "local", local.String(),
		"network_instance", key.instance, "resilience_group", key.group, "tunnel_profile", key.profile)
	go t.run()
	return nil
}

// lnsCallOf is a peer's call with what it inherits from its tunnel.
func (ht *heldTunnel) lnsCallOf(call connectedCall, restored bool) lnsCall {
	cfg, snap := ht.cfg, ht.t.snapshot()
	return lnsCall{
		connectedCall: call, restored: restored,
		entity: pipeline.SessionID(call.key),
		tunnel: cfg.id, localTunnelID: snap.localTunnelID, peerTunnelID: snap.peerTunnelID,
		localAddress: cfg.localAddress, peerAddress: cfg.peerAddress, peerHostName: snap.peerHostName,
		circuit: cfg.circuit, resilienceGroup: cfg.resilienceGroup, networkInstance: cfg.networkInstance,
		tunnelProfile: cfg.profile.name, l2tpProfile: ht.l2tpProfile, hostName: cfg.profile.hostName,
	}
}

// lnsEstablished: a peer's call is established and its L2tpSession is
// on every member (7.4.2 row N5; ADR 0087 point 1). The frontend
// starts the session's PPP link.
func (c *Component) lnsEstablished(ht *heldTunnel, call connectedCall) {
	out := ht.lnsCallOf(call, false)
	c.lnsCalls[call.key] = &heldCall{tunnel: ht, entity: out.entity}
	c.log.Info("l2tp: call established", "key", call.key, "tunnel", ht.cfg.id,
		"local_session_id", call.localSessionID, "peer_session_id", call.peerSessionID, "call_serial_number", call.callSerialNumber)
	c.lns.established(out)
}

// lnsEnded: the far end ended an established call of a peer's, or its
// tunnel ended under it (rows N8, N10, R2 and R5; ADR 0071 point 5).
// The frontend ends the session through the routine; when the
// pipeline held none, the entity the component applied is the
// component's to delete (ADR 0087 point 1: "A session that ends before
// Commit is deleted by the component with its call"). It runs before
// the tunnel's own removal on this queue, so the tunnel's entity goes
// after its sessions'.
func (c *Component) lnsEnded(key string, e callEnd) {
	held := c.lnsCalls[key]
	if held == nil {
		// Ended from our side meanwhile.
		return
	}
	delete(c.lnsCalls, key)
	msg, how := e.line("call")
	c.log.Info(msg, append([]any{"key", key, "tunnel", held.tunnel.cfg.id}, how...)...)
	if !c.lns.ended(key, e) {
		c.unplaceSession(held.entity)
	}
}

// endCall is the frontend ending a call it was handed (7.4.2 row N9,
// the Local Close request): the CDN of row S25 for the terminate
// cause is sent, unless the far end ended the call first. unheld says
// the pipeline holds no session for the call, so nothing else deletes
// the L2tpSession the component applied and the component does (ADR
// 0087 point 1); a call a restore found that no session holds is
// withdrawn with the CDN of row S35 instead. Safe from any goroutine:
// it only queues.
func (c *Component) endCall(key string, cause journalv1.TerminateCause, unheld bool) {
	c.post(func() { c.lnsRelease(key, cause, unheld) })
}

// lnsRelease is endCall on the provider goroutine. A key that is not
// held is a call the far end already ended.
func (c *Component) lnsRelease(key string, cause journalv1.TerminateCause, unheld bool) {
	held := c.lnsCalls[key]
	if held == nil {
		return
	}
	delete(c.lnsCalls, key)
	if unheld {
		c.unplaceSession(held.entity)
	}
	if unheld && held.restored {
		held.tunnel.t.withdraw(key)
		return
	}
	held.tunnel.t.release(key, cause)
}

// transmit sends one control message of a tunnel through the member
// that serves its group now (ADR 0071 point 6). A failed inject is
// counted and nothing more: the message is in the tunnel's queue and
// its retransmission is what a lost message is for (rfc2661 5.8).
func (c *Component) transmit(id, group string, b []byte) {
	if err := c.core.InjectEntity(pipeline.TunnelEntity, id, group, cpriv1.Protocol_PROTOCOL_L2TP, b); err != nil {
		c.count("inject-failures", 1)
		c.sample.Warn("l2tp: control message not injected", "tunnel", id, "error", err)
	}
}

// allocator is the tunnel ids of one network instance and local
// address (ADR 0069 point 4; design "The control channel": "unique per
// network instance and local address").
func (c *Component) allocator(instance string, local netip.Addr) *idAllocator {
	k := peerKey{instance, local}
	if c.ids[k] == nil {
		c.ids[k] = newIDAllocator(c.random)
	}
	return c.ids[k]
}

// config is a tunnel's configuration: what is the same whether the
// tunnel is opened or resumed. The entity id is random and the CP's,
// the same on every member and across a takeover (rule 5).
func (c *Component) config(id string, key tunnelKey, local netip.Addr, profile tunnelProfile, serverName string, secret []byte) tunnelConfig {
	return tunnelConfig{
		log: c.log, id: id, role: journalv1.L2TpTunnelRecord_ROLE_LAC,
		resilienceGroup: key.group, networkInstance: key.instance,
		localAddress: local, peerAddress: key.address,
		profile: profile, clientName: key.clientName, serverName: serverName, assignmentID: key.assignmentID,
		secret: secret, version: c.version, random: c.random,
		journal: c.journal, ids: c.allocator(key.instance, local), serials: c.serials,
	}
}

// newID names a new tunnel's entity.
func (c *Component) newID() string {
	return "l2tp-" + hex.EncodeToString(c.random(8))
}

// hold registers a tunnel for the dispatch and the state tree, and
// puts it in service: in selection, or for a tunnel a peer opened in
// that peer's count, which no session of ours is ever placed on. A
// tunnel made only to refuse its SCCRQ was never in service: it is not
// counted toward the peer's tunnel-limit (row S2), or a correct SCCRQ
// that follows a refused one would be refused for the limit until the
// refusing tunnel's goroutine had said it ended. It is counted toward
// the circuit's bound of ADR 0087 point 14 for as long as it is held.
func (c *Component) hold(ht *heldTunnel) {
	c.mu.Lock()
	c.tunnels[ht.cfg.id] = ht
	c.mu.Unlock()
	if ht.lns() {
		if !ht.t.refusing {
			c.inbound[ht.key.peer()] = append(c.inbound[ht.key.peer()], ht)
		}
		return
	}
	c.byKey[ht.key] = append(c.byKey[ht.key], ht)
}

// restoredSession is one handed-off session's l2tp evidence as the
// restore read it from the session's context.
type restoredSession struct {
	key      string
	evidence *journalv1.L2TpEvidence
}

// Restore is the first act of a new leader for L2TP (ADR 0070 points
// 5 and 6; design "The journal"), after the pipeline's own restore:
// the tunnel records are replayed, each established tunnel resumes
// from its record with the calls its sessions' contexts hold, and
// every other record is withdrawn. A handed-off session whose context
// names a tunnel that did not resume, or holds no l2tp evidence (its
// call was still in its exchange and its Handoff died with the old
// leader), is terminated through the one routine: the frontend's
// Ending says the goodbye and accounting stops. The dead list starts
// empty (ADR 0076 point 8). The resumed tunnels start with Run.
func (c *Component) Restore() error {
	v := c.current()
	var contexts []restoredSession
	c.core.EachRecord(pipeline.SubscribersPath, func(r pipeline.Record) {
		// A record is the core's under its mutex: what is kept is a copy.
		if r.Context.GetHandoffTunnelType() == tunnelTypeL2TP {
			contexts = append(contexts, restoredSession{key: r.Key, evidence: proto.Clone(r.Context.GetL2Tp()).(*journalv1.L2TpEvidence)})
		}
	})
	records := map[string]*journalv1.L2TpTunnelRecord{}
	if err := c.journal.Replay(journalv1.Kind_KIND_L2TP_TUNNEL, func(rec *journalv1.Record) error {
		if rec.GetDeleted() {
			delete(records, rec.GetKey())
		} else {
			records[rec.GetKey()] = rec.GetL2TpTunnel()
		}
		return nil
	}); err != nil {
		return fmt.Errorf("l2tp: replay of the tunnel records: %w", err)
	}
	// ADR 0103: a tunnel's queue and its calls in their exchange are
	// records of their own, and each tunnel record is made whole from
	// them before anything reads it.
	messages := map[string]*journalv1.L2TpMessageRecord{}
	if err := c.journal.Replay(journalv1.Kind_KIND_L2TP_MESSAGE, func(rec *journalv1.Record) error {
		if rec.GetDeleted() {
			delete(messages, rec.GetKey())
		} else {
			messages[rec.GetKey()] = rec.GetL2TpMessage()
		}
		return nil
	}); err != nil {
		return fmt.Errorf("l2tp: replay of the message records: %w", err)
	}
	inExchange := map[string]*journalv1.L2TpCallRecord{}
	if err := c.journal.Replay(journalv1.Kind_KIND_L2TP_CALL, func(rec *journalv1.Record) error {
		if rec.GetDeleted() {
			delete(inExchange, rec.GetKey())
		} else {
			inExchange[rec.GetKey()] = rec.GetL2TpCall()
		}
		return nil
	}); err != nil {
		return fmt.Errorf("l2tp: replay of the call records: %w", err)
	}
	if err := assemble(c.journal, c.log, replayed{tunnels: records, messages: messages, calls: inExchange}); err != nil {
		return fmt.Errorf("l2tp: the tunnel records made whole: %w", err)
	}
	of := map[string][]restoredSession{}
	for _, s := range contexts {
		if s.evidence != nil {
			of[s.evidence.GetTunnelId()] = append(of[s.evidence.GetTunnelId()], s)
		}
	}
	// The established calls of peers: a call's L2tpSession is placed
	// when its ICCN is accepted and deleted when the call ends (ADR
	// 0087 point 1), so the sessions placed are the calls there were.
	placed := map[string][]*upv1.L2TpSession{}
	for _, e := range c.store.PlacedEntities("") {
		if s := e.GetL2TpSession(); s != nil {
			placed[s.GetTunnelId()] = append(placed[s.GetTunnelId()], s)
		}
	}
	now := c.clock()
	for id, rec := range records {
		if !c.resume(v, rec, of[id], placed[id], now) {
			// Its record is removed: the entity is one no record names,
			// and goes with those below, after its sessions.
			delete(records, id)
		}
	}
	// A session of a tunnel no record names has no call: its entity
	// goes before the tunnel's, below. A session the pipeline still
	// holds for it is the frontend's to end, which is handed no call
	// for it.
	for id, sessions := range placed {
		if records[id] != nil {
			continue
		}
		for _, s := range sessions {
			c.log.Warn("l2tp: session entity of a tunnel no record names, removed at the restore", "session", s.GetId(), "tunnel", id)
			c.unplaceSession(s.GetId())
		}
	}
	for _, s := range contexts {
		if c.sessions[s.key] != nil {
			continue
		}
		// The cause of a session a withdrawn tunnel took with it is the
		// cleared tunnel's (design, after table R).
		c.log.Info("l2tp: handed-off session ended at the restore", "key", s.key, "tunnel", s.evidence.GetTunnelId())
		if err := c.core.Terminate(s.key, journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE); err != nil {
			c.log.Error("l2tp: handed-off session not ended at the restore", "key", s.key, "error", err)
		}
	}
	// A tunnel entity no record names. ADR 0070 point 2 writes the
	// record before the entity is applied, so a live tunnel always has
	// one; the end of a tunnel is the other way about: its record is
	// deleted on the tunnel's goroutine and its entity on the
	// provider's, after it (tunnel.remove, restoreTunnel), and a CP
	// that dies between the two leaves an entity this restore, which
	// starts from the records, would never meet. It would hold its
	// tunnel id and its local address and port match on every member of
	// its group for good. It goes here, after the sessions above, so no
	// bridge member names it when it does: a supporting entity goes
	// after what names it, and the plugin refuses a tunnel that still
	// holds sessions, a refusal no UP retries before its next full
	// sync. The entity of a record resume removed goes here for the
	// same reason. A record this restore withdrew still names its
	// entity, which the withdrawal deletes when Run starts.
	for _, e := range c.store.PlacedEntities("") {
		if t := e.GetL2TpTunnel(); t != nil && records[t.GetId()] == nil {
			c.log.Warn("l2tp: tunnel entity no record names, removed at the restore", "tunnel", t.GetId())
			c.unplace(t.GetId())
		}
	}
	return nil
}

// resume does one tunnel record of a restore, and reports whether the
// record still names its tunnel: false is a record removed here.
//
// The record holds neither the profile's leaves nor the secret. The
// profile is read from the running tree by the name the record keeps;
// a record whose profile the tree no longer holds, or whose addresses
// do not parse, has nothing to run under and is removed, its sessions
// ending with every other the restore ends. Only the record is removed
// here: the entity is deleted by the restore after those sessions are
// ended, with the entities no record names (Restore), since a tunnel
// goes after the sessions that name it. A CP that dies between the
// two leaves the entity with no record and its sessions' contexts
// naming a tunnel that does not resume, which is what the next restore
// ends and then removes; a record that could not be deleted is met
// again by the next restore, which removes it here. The
// secret is rebuilt from the configured tunnel sets when they name
// exactly one for this tunnel (restoredSecret); a tunnel that was
// authenticated and whose secret cannot be rebuilt (a RADIUS
// Tunnel-Password, until vbng #562 keeps what names it) resumes
// without one, and sends no proxy authentication AVP for a new
// session, since it could not hide one (lac.go).
//
// A tunnel a peer opened (role LNS) needs its tunnel group as well:
// the circuit the record names must still be one, or the record is
// removed like one without its profile. Its secret is the peer entry's
// that holds the record's peer address now, none when no entry does
// (tunnelGroup.peer), and its established calls are the L2tpSessions
// placed for it (resumeCalls).
func (c *Component) resume(v *configView, rec *journalv1.L2TpTunnelRecord, sessions []restoredSession, placed []*upv1.L2TpSession, now time.Time) bool {
	profile, known := v.tunnelProfiles[rec.GetTunnelProfile()]
	local, lerr := netip.ParseAddr(rec.GetLocalAddress())
	peer, perr := netip.ParseAddr(rec.GetPeerAddress())
	lns := rec.GetRole() == journalv1.L2TpTunnelRecord_ROLE_LNS
	group, grouped := v.tunnelGroups[rec.GetCircuit()]
	if !known || lerr != nil || perr != nil || lns && !grouped {
		c.log.Error("l2tp: tunnel record cannot be resumed, removed", "tunnel", rec.GetId(), "tunnel_profile", rec.GetTunnelProfile(), "circuit", rec.GetCircuit())
		erase(tunnelConfig{id: rec.GetId(), journal: c.journal, log: c.log}, keptOf(rec))
		return false
	}
	key := tunnelKey{
		instance: rec.GetNetworkInstance(), address: peer, group: rec.GetResilienceGroup(),
		assignmentID: rec.GetAssignmentId(), profile: rec.GetTunnelProfile(), clientName: rec.GetClientName(),
	}
	if lns {
		// No entry holds the address any more: no secret.
		entry, _ := group.peer(peer)
		ht := &heldTunnel{c: c, key: key, vrf: vrfOf(v, key.instance), l2tpProfile: group.profile}
		ht.cfg = c.config(rec.GetId(), key, local, profile, "", []byte(entry.secret))
		ht.cfg.role, ht.cfg.circuit = journalv1.L2TpTunnelRecord_ROLE_LNS, group.circuit
		c.resumeCalls(ht, rec, placed, now)
		return true
	}
	secret := restoredSecret(v, peer, rec)
	ht := &heldTunnel{c: c, key: key, vrf: vrfOf(v, key.instance), secretLost: rec.GetAuthenticated() && len(secret) == 0}
	ht.cfg = c.config(rec.GetId(), key, local, profile, "", secret)
	// A call the record still lists and a context also holds is one
	// call: it keeps the key the record knows it by, so the tunnel does
	// not withdraw what it also resumes (record.go, restoreTunnel).
	listed := map[uint32]string{}
	for _, call := range rec.GetCalls() {
		listed[call.GetLocalSessionId()] = call.GetKey()
	}
	var calls []restoredCall
	var held []*lacSession
	for _, s := range sessions {
		callKey, ok := listed[s.evidence.GetLocalSessionId()]
		if !ok {
			callKey = c.callKey(s.key)
		}
		calls = append(calls, restoredCall{key: callKey, localSessionID: uint16(s.evidence.GetLocalSessionId()),
			peerSessionID: uint16(s.evidence.GetPeerSessionId()), callSerialNumber: s.evidence.GetCallSerialNumber()})
		held = append(held, &lacSession{key: s.key, callKey: callKey, tunnel: ht, established: true})
	}
	t := restoreTunnel(ht.cfg, ht, rec, calls, now)
	if t == nil {
		// Withdrawn: the tunnel's own end deletes the entity.
		return true
	}
	ht.t = t
	c.hold(ht)
	for _, s := range held {
		c.sessions[s.key], c.calls[s.callKey] = s, s
		ht.sessions++
	}
	c.pending = append(c.pending, t)
	if ht.secretLost {
		c.log.Warn("l2tp: tunnel resumed without its secret, no proxy authentication is sent on it", "tunnel", rec.GetId())
	}
	return true
}

// resumeCalls resumes or withdraws the record of a tunnel a peer
// opened, with the L2tpSessions placed for it (ADR 0070 point 5, ADR
// 0087 point 1). On an established tunnel a session placed is an
// established call, which the tunnel resumes and the frontend is
// handed when Run starts, to end those no session holds. One the
// record still lists was in its exchange when the record was written
// (the ICCN's effect is recorded with its acknowledgement), so it is
// withdrawn with the rest of the list, by the CDN of row S35, and its
// entity deleted here; so is every session of a tunnel that does not
// resume established.
func (c *Component) resumeCalls(ht *heldTunnel, rec *journalv1.L2TpTunnelRecord, placed []*upv1.L2TpSession, now time.Time) {
	listed := map[uint32]bool{}
	for _, call := range rec.GetCalls() {
		listed[call.GetLocalSessionId()] = true
	}
	var calls []restoredCall
	var found []connectedCall
	for _, s := range placed {
		if rec.GetState() != journalv1.L2TpTunnelRecord_STATE_ESTABLISHED || listed[s.GetLocalSessionId()] {
			c.unplaceSession(s.GetId())
			continue
		}
		local, peer := uint16(s.GetLocalSessionId()), uint16(s.GetPeerSessionId())
		key := lnsKey(ht.cfg.circuit, ht.cfg.id, local)
		calls = append(calls, restoredCall{key: key, localSessionID: local, peerSessionID: peer})
		found = append(found, connectedCall{key: key, localSessionID: local, peerSessionID: peer, sequencing: s.GetSendSequence()})
	}
	t := restoreTunnel(ht.cfg, ht, rec, calls, now)
	if t == nil {
		// Withdrawn with nothing to send: its end deletes the entity.
		return
	}
	ht.t = t
	c.hold(ht)
	c.pending = append(c.pending, t)
	for _, call := range found {
		out := ht.lnsCallOf(call, true)
		c.lnsCalls[call.key] = &heldCall{tunnel: ht, entity: out.entity, restored: true}
		c.restored = append(c.restored, out)
	}
}

// restoredSecret is the secret of a tunnel a restore resumes, which
// its record does not hold (ADR 0070 point 1). A configured tunnel
// set's entry carries one (ADR 0075 point 7), so the entries that
// would open this tunnel (the same LNS, client name and assignment
// id) say what it was, when they agree. No entry, or entries that
// name different secrets, is no answer and nothing is guessed (rule
// 8a).
func restoredSecret(v *configView, peer netip.Addr, rec *journalv1.L2TpTunnelRecord) []byte {
	secret, found := "", false
	for _, sets := range v.tunnelSets {
		for _, set := range sets {
			// The l2tp-tunnel-set verifier parsed the endpoint.
			if endpoint, _ := netip.ParseAddr(set.ServerEndpoint); endpoint != peer || set.ClientAuthID != rec.GetClientName() || set.AssignmentID != rec.GetAssignmentId() {
				continue
			}
			if found && set.Password != secret {
				return nil
			}
			secret, found = set.Password, true
		}
	}
	return []byte(secret)
}
