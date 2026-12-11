// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/cp/aaa"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/cp/ipam"
	"github.com/veesix-networks/osvbng/internal/cp/lock"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/ppp"
	"github.com/veesix-networks/osvbng/internal/journal"
)

// The component's end to end rig: a real pipeline over a real journal
// and the module's own tree (module_test.go's world), a frontend small
// enough to hand a session off by hand, a user plane that records
// what is applied and injected, and LNSs built from the codec that
// answer what a LAC sends them. Nothing waits on wall time for a
// protocol timer: the component's clock is the station's, moved by
// hand, and a tunnel is told to look at it.

// lacCapabilities is what a member that can carry a LAC tunnel
// advertises.
func lacCapabilities() *upv1.Capabilities {
	return &upv1.Capabilities{
		AccessTechnologies: []upv1.AccessTechnology{upv1.AccessTechnology_ACCESS_TECHNOLOGY_PPPOE, upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2TP_LAC},
		Transports:         []upv1.Transport{upv1.Transport_TRANSPORT_L2TP},
		LcpEchoOffload:     true, SrgLocalAddresses: true,
		L2TpDataSequencing: true, L2TpControlRateLimit: true, L2TpDscpMarking: true,
		L2TpUnderlayFamilies: []upv1.IpFamily{upv1.IpFamily_IP_FAMILY_IPV4, upv1.IpFamily_IP_FAMILY_IPV6},
	}
}

// applied is one entity or deletion as it was applied, in order.
type applied struct {
	typ, id string
	entity  *upv1.Entity // nil for a deletion
}

// plane is the association server as the pipeline and the component
// see it: it keeps what is applied, in order and as it stands.
type plane struct {
	mu       sync.Mutex
	log      []applied
	held     map[[2]string]*upv1.Entity
	caps     map[string]*upv1.Capabilities
	away     map[string]bool
	applyErr error
	// refuse fails an apply that carries an entity of this type.
	refuse string
}

func newPlane() *plane {
	return &plane{held: map[[2]string]*upv1.Entity{}, caps: map[string]*upv1.Capabilities{"up1": lacCapabilities(), "up2": lacCapabilities()}, away: map[string]bool{}}
}

func (p *plane) Apply(entities []*upv1.Entity, deletions []*upv1.Deletion) (uint64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.applyErr != nil {
		return 0, p.applyErr
	}
	for _, e := range entities {
		typ, id, _ := contract.EntityKey(e)
		if typ == p.refuse {
			return 0, errors.New("the user plane refuses " + typ)
		}
		p.held[[2]string{typ, id}] = e
		p.log = append(p.log, applied{typ, id, e})
	}
	for _, d := range deletions {
		delete(p.held, [2]string{d.GetEntityType(), d.GetEntityId()})
		p.log = append(p.log, applied{typ: d.GetEntityType(), id: d.GetEntityId()})
	}
	return 1, nil
}

// PlacedEntities is the shard-wide set as it stands.
func (p *plane) PlacedEntities(string) []*upv1.Entity {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]*upv1.Entity, 0, len(p.held))
	for _, e := range p.held {
		out = append(out, e)
	}
	return out
}

func (p *plane) HasEntity(typ, id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.held[[2]string{typ, id}] != nil
}

func (p *plane) Associated(up string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.away[up]
}

func (p *plane) Capabilities(up string) (*upv1.Capabilities, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.away[up] {
		return nil, false
	}
	return p.caps[up], true
}

func (p *plane) UpStatus(string) *upv1.StatusReport                       { return nil }
func (p *plane) PlacedEntity(string, string, string) (*upv1.Entity, bool) { return nil, false }
func (p *plane) SrgOrders() uint64                                        { return 0 }
func (p *plane) QueryStats(string, []string) error                        { return nil }

// history is everything applied so far, in order.
func (p *plane) history() []applied {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]applied(nil), p.log...)
}

// tunnel is the L2tpTunnel entity held under id, nil when none.
func (p *plane) tunnel(id string) *upv1.L2TpTunnel {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.held[[2]string{"l2tp_tunnel", id}].GetL2TpTunnel()
}

// tunnelIDs is the tunnel entities held, in the order first applied.
func (p *plane) tunnelIDs() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	seen := map[string]bool{}
	for _, a := range p.log {
		if a.typ == "l2tp_tunnel" && !seen[a.id] && p.held[[2]string{a.typ, a.id}] != nil {
			seen[a.id] = true
			out = append(out, a.id)
		}
	}
	return out
}

// session is the PppoeSession held for a subscriber key.
func (p *plane) session(key string) *upv1.PppoeSession {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.held[[2]string{"pppoe_session", pipeline.SessionID(key)}].GetPppoeSession()
}

// heard is one message an LNS received on a tunnel.
type heard struct {
	tunnel string
	w      wire
}

// lnsTunnel is one tunnel as an LNS holds it.
type lnsTunnel struct {
	// The LAC's Assigned Tunnel ID and ours.
	lac, id uint16
	ns, nr  uint16
	// Our session id by the LAC's.
	sessions map[uint16]uint16
}

// lnsScript is an LNS: it answers an SCCRQ with an SCCRP, an ICRQ with
// an ICRP, and acknowledges the rest, unless a case tells it not to.
type lnsScript struct {
	mu      sync.Mutex
	address string
	secret  []byte
	// hostName is the Host Name of its SCCRP.
	hostName string
	// silent answers nothing at all: a dead LNS.
	silent bool
	// stops answers an SCCRQ with a StopCCN, refuses an ICRQ with a
	// CDN, holds leaves an ICRQ acknowledged and unanswered, and mutes
	// does the same to an SCCRQ.
	stops, refuses, holds, mutes bool
	tunnels                      map[string]*lnsTunnel
	heard                        []heard
	nextID                       uint16
}

func newLNS(address string) *lnsScript {
	return &lnsScript{address: address, hostName: "lns.example", tunnels: map[string]*lnsTunnel{}, nextID: 0x2000}
}

// receive takes one datagram the LAC sent on a tunnel and returns what
// the LNS sends back.
func (l *lnsScript) receive(t *testing.T, tunnel string, raw []byte) [][]byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	h, body, drop := parseHeader(raw)
	if drop != headerOK {
		t.Errorf("the LAC sent a malformed header: %s", drop)
		return nil
	}
	if len(body) == 0 || l.silent {
		return nil
	}
	m, v, _ := parseMessage(body, l.secret)
	if v != verdictAccept {
		t.Errorf("the LAC sent a %s the codec does not accept", m.typ)
		return nil
	}
	tun := l.tunnels[tunnel]
	if tun == nil {
		l.nextID++
		tun = &lnsTunnel{id: l.nextID, sessions: map[uint16]uint16{}}
		l.tunnels[tunnel] = tun
	}
	if h.ns != tun.nr {
		// A retransmission: acknowledged again and nothing else.
		return [][]byte{header{tunnelID: tun.lac, ns: tun.ns, nr: tun.nr}.marshal(nil)}
	}
	tun.nr++
	l.heard = append(l.heard, heard{tunnel, wire{h: h, m: m}})
	reply := func(session uint16, typ messageType, avps ...avp) [][]byte {
		out, err := message{typ: typ, avps: avps}.marshal(header{tunnelID: tun.lac, sessionID: session, ns: tun.ns, nr: tun.nr}, l.secret)
		if err != nil {
			t.Errorf("the LNS cannot build its %s: %v", typ, err)
			return nil
		}
		tun.ns++
		return [][]byte{out}
	}
	switch m.typ {
	case msgSCCRQ:
		tun.lac, _ = m.u16(attrAssignedTunnelID)
		if l.mutes {
			break
		}
		if l.stops {
			return reply(0, msgStopCCN, avpU16(attrAssignedTunnelID, tun.id), avpResult(result{code: stopGeneralRequest}))
		}
		avps := []avp{
			avpU16(attrProtocolVersion, protocolVersion),
			avpU32(attrFramingCapabilities, framingSync|framingAsync),
			avpOctets(attrHostName, []byte(l.hostName)),
			avpU16(attrAssignedTunnelID, tun.id),
		}
		if challenge, ok := m.value(0, attrChallenge); ok {
			avps = append(avps, avpOctets(attrChallengeResponse, challengeResponse(msgSCCRP, l.secret, challenge)))
		}
		return reply(0, msgSCCRP, avps...)
	case msgICRQ:
		lac, _ := m.u16(attrAssignedSessionID)
		switch {
		case l.refuses:
			return reply(lac, msgCDN, avpResult(result{code: cdnNoFacilityTemporary}), avpU16(attrAssignedSessionID, 0))
		case l.holds:
		default:
			l.nextID++
			tun.sessions[lac] = l.nextID
			return reply(lac, msgICRP, avpU16(attrAssignedSessionID, l.nextID))
		}
	}
	return [][]byte{header{tunnelID: tun.lac, ns: tun.ns, nr: tun.nr}.marshal(nil)}
}

// say builds a message the LNS sends of its own accord on a tunnel.
func (l *lnsScript) say(t *testing.T, tunnel string, session uint16, typ messageType, avps ...avp) []byte {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	tun := l.tunnels[tunnel]
	if tun == nil {
		t.Fatalf("the LNS holds no tunnel %s", tunnel)
	}
	out, err := message{typ: typ, avps: avps}.marshal(header{tunnelID: tun.lac, sessionID: session, ns: tun.ns, nr: tun.nr}, l.secret)
	if err != nil {
		t.Fatal(err)
	}
	tun.ns++
	return out
}

// idOf is the LNS's own Assigned Tunnel ID of a tunnel.
func (l *lnsScript) idOf(tunnel string) uint16 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.tunnels[tunnel].id
}

// unassigned is say with tunnel id zero in the header: what a peer
// that does not use our Assigned Tunnel ID sends (rfc2661 4.4.3).
func (l *lnsScript) unassigned(t *testing.T, tunnel string, typ messageType, avps ...avp) []byte {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	tun := l.tunnels[tunnel]
	// The Ns is not spent: a case sends several, and only the one that
	// reaches the tunnel takes it.
	out, err := message{typ: typ, avps: avps}.marshal(header{ns: tun.ns, nr: tun.nr}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// take returns what the LNS heard since the last take.
func (l *lnsScript) take() []heard {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.heard
	l.heard = nil
	return out
}

// waiting is how many messages were heard since the last take.
func (l *lnsScript) waiting() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.heard)
}

// kinds is the message types heard since the last take, in order.
func (l *lnsScript) kinds() string {
	var s []string
	for _, h := range l.take() {
		s = append(s, h.w.m.typ.String())
	}
	return strings.Join(s, " ")
}

// lacSessionOf is the LAC's session id the LNS answered with its own
// id, by that id.
func (l *lnsScript) lacSessionOf(tunnel string, own uint16) uint16 {
	l.mu.Lock()
	defer l.mu.Unlock()
	for lac, id := range l.tunnels[tunnel].sessions {
		if id == own {
			return lac
		}
	}
	return 0
}

// ending is one Ending the frontend was called with.
type ending struct {
	key   string
	cause journalv1.TerminateCause
}

// accessFrontend is a PPP-carrying frontend reduced to what a handoff
// needs: it keeps the frame's context for the case to admit and hand
// off with, builds the session's entity with its bridge member from
// the record's l2tp evidence as the pppoe frontend does, and records
// what it is told.
type accessFrontend struct {
	mu      sync.Mutex
	fctx    *pipeline.FrameContext
	handed  []*journalv1.SessionContext
	endings []ending
}

func (f *accessFrontend) Protocols() []cpriv1.Protocol {
	return []cpriv1.Protocol{cpriv1.Protocol_PROTOCOL_PPPOE_SESSION}
}
func (f *accessFrontend) AccessProtocol() string                   { return "PPPOE" }
func (f *accessFrontend) HandleFrame(fctx *pipeline.FrameContext)  { f.fctx = fctx }
func (f *accessFrontend) LinkMTU(*journalv1.SessionContext) uint32 { return 1492 }
func (f *accessFrontend) LinkHeld(*journalv1.SessionContext) bool  { return true }
func (f *accessFrontend) Narrowed(*journalv1.SessionContext) bool  { return false }
func (f *accessFrontend) HandedOff(sc *journalv1.SessionContext) {
	f.note(func() { f.handed = append(f.handed, sc) })
}
func (f *accessFrontend) note(fn func()) { f.mu.Lock(); fn(); f.mu.Unlock() }
func (f *accessFrontend) Ending(sc *journalv1.SessionContext, cause journalv1.TerminateCause) {
	f.note(func() { f.endings = append(f.endings, ending{sc.GetSubscriberKey(), cause}) })
}

func (f *accessFrontend) Entity(sc *journalv1.SessionContext, common pipeline.EntityCommon) *upv1.Entity {
	e := &upv1.PppoeSession{Id: common.ID, AcId: common.Circuit, ClientMac: common.ClientMAC, SrgId: common.SrgID, PppoeSessionId: sc.GetPppoe().GetSessionId()}
	if ev := sc.GetL2Tp(); ev != nil {
		e.Handoff = &upv1.PppoeSession_L2Tp{L2Tp: &upv1.L2TpBridge{TunnelId: ev.GetTunnelId(), LocalSessionId: ev.GetLocalSessionId(), PeerSessionId: ev.GetPeerSessionId()}}
	}
	return &upv1.Entity{Kind: &upv1.Entity_PppoeSession{PppoeSession: e}}
}

// ended is the endings so far.
func (f *accessFrontend) ended() []ending {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ending(nil), f.endings...)
}

// handedOff is how many sessions the frontend was told are handed off.
func (f *accessFrontend) handedOff() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.handed)
}

// station is one CP life.
type station struct {
	t      *testing.T
	comp   *config.Component
	ds     *config.Datastore
	j      *journal.Journal
	redis  string
	plane  *plane
	lns    map[string]*lnsScript
	pipe   *pipeline.Pipeline
	fe     *accessFrontend
	c      *Component
	cancel context.CancelFunc
	done   chan struct{}

	mu    sync.Mutex
	clock time.Time
	// injectErr fails every inject; frames is what was injected for a
	// tunnel, by its entity id.
	injectErr error
	frames    map[string]int
	// link is the PPP record the next handoff carries.
	link ppp.Record
	// front, when set, is the access frontend of the station in place
	// of the hand-driven one, and access is what was injected toward
	// its subscribers.
	front  func(*station) pipeline.Frontend
	access []*cpriv1.CpFrame

	// rec, when set, is the frontend of the L2TP access protocol each
	// life attaches, and lacs the peers that open tunnels to a tunnel
	// group (group_test.go).
	rec  *recorder
	lacs []*lacPeer
	// serve attaches the real frontend in each life in place of rec
	// (lns_test.go): lnsFe is the life's, mini the lock's server, and
	// faults, when set, stands between the pipeline and its allocator.
	serve  bool
	lnsFe  *LNS
	mini   *miniredis.Miniredis
	faults *faultyAllocator
}

// Inject is the CPRi as the pipeline sends on it: a control message
// for a tunnel goes to the LNS the tunnel's entity names, and what
// the LNS answers comes back as the UP redirects it, by the entity.
func (st *station) Inject(up string, frame *cpriv1.CpFrame) error {
	st.mu.Lock()
	err := st.injectErr
	id := frame.GetTunnelEntity()
	if err == nil {
		st.frames[id]++
	}
	if err == nil && id == "" {
		st.access = append(st.access, frame)
	}
	st.mu.Unlock()
	if err != nil || id == "" {
		return err
	}
	if frame.GetProtocol() != cpriv1.Protocol_PROTOCOL_L2TP {
		st.t.Errorf("a tunnel was sent a %v frame", frame.GetProtocol())
	}
	e := st.plane.tunnel(id)
	if e == nil {
		// The mock and the driver refuse a frame for an entity not
		// held.
		return errors.New("l2tp_tunnel " + id + " is not held by this UP")
	}
	// A tunnel a peer opened answers that peer, which is found by its
	// address and the Assigned Tunnel ID of its SCCRQ.
	st.mu.Lock()
	lacs := st.lacs
	st.mu.Unlock()
	for _, l := range lacs {
		if l.address == e.GetPeerIp() && uint32(l.id) == e.GetPeerTunnelId() {
			l.hear(id, frame.GetPayload())
			return nil
		}
	}
	if l := st.lns[e.GetPeerIp()]; l != nil {
		for _, reply := range l.receive(st.t, id, frame.GetPayload()) {
			st.deliver(id, reply)
		}
	}
	return nil
}

// cdn has the LNS end an established call with a result code, and
// stopCCN has it close a tunnel.
func (st *station) cdn(l *lnsScript, ev *journalv1.L2TpEvidence, code uint16) {
	st.t.Helper()
	st.deliver(ev.GetTunnelId(), l.say(st.t, ev.GetTunnelId(), uint16(ev.GetLocalSessionId()), msgCDN,
		avpResult(result{code: code}), avpU16(attrAssignedSessionID, uint16(ev.GetPeerSessionId()))))
}

func (st *station) stopCCN(l *lnsScript, tunnel string) {
	st.t.Helper()
	st.deliver(tunnel, l.say(st.t, tunnel, 0, msgStopCCN, avpU16(attrAssignedTunnelID, l.idOf(tunnel)), avpResult(result{code: stopShuttingDown})))
}

// zero hands the component a control message with tunnel id zero as a
// member redirects it for a tunnel group's circuit: the circuit and
// who sent it (L2tpArrival's third shape).
func (st *station) zero(circuit, peer string, port uint32, raw []byte) {
	st.c.HandleFrame("up1", &cpriv1.UpFrame{Protocol: cpriv1.Protocol_PROTOCOL_L2TP, Payload: raw,
		Circuit: &cpriv1.CircuitRef{AcId: circuit, Arrival: &cpriv1.CircuitRef_L2Tp{L2Tp: &cpriv1.L2TpArrival{PeerAddress: peer, PeerPort: port}}}})
	// A tunnel id zero message is placed on the provider goroutine.
	st.provider(func() {})
}

// deliver hands the component one control message as the serving
// member redirects it for a held tunnel: the tunnel's entity id and
// the port the datagram came from (L2tpArrival's first shape), which
// is the LNS's own and not 1701, so every tunnel here learns its
// peer's port from the SCCRP's arrival (L2TP-184).
func (st *station) deliver(tunnel string, raw []byte) {
	st.c.HandleFrame("up1", &cpriv1.UpFrame{Protocol: cpriv1.Protocol_PROTOCOL_L2TP, Payload: raw,
		Circuit: &cpriv1.CircuitRef{Arrival: &cpriv1.CircuitRef_L2Tp{L2Tp: &cpriv1.L2TpArrival{TunnelId: tunnel, PeerPort: lnsPort}}}})
}

func (st *station) now() time.Time {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.clock
}

// advance moves the clock and has every tunnel look at it.
func (st *station) advance(d time.Duration) {
	st.mu.Lock()
	st.clock = st.clock.Add(d)
	st.mu.Unlock()
	st.c.mu.Lock()
	defer st.c.mu.Unlock()
	for _, ht := range st.c.tunnels {
		ht.t.queue.put(item{kind: itemTimer})
	}
}

// eventually waits for what the goroutines are about to make true.
func (st *station) eventually(what string, cond func() bool) {
	st.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if cond() {
			return
		}
	}
	st.t.Fatalf("never: %s", what)
}

// until moves the clock a second at a time until cond holds: a
// protocol timer running out, with no wall time spent on it.
func (st *station) until(what string, cond func() bool) {
	st.t.Helper()
	for range 600 {
		if cond() {
			return
		}
		st.advance(time.Second)
		// Every tunnel takes the step before the clock moves again: a
		// fixed sleep let a loaded runner stack several steps into one
		// timer pass, and a dead LNS's seven seconds read as up to 32
		// (the gate of vbng #624).
		st.settled()
	}
	st.t.Fatalf("never, in ten minutes of the clock: %s", what)
}

// provider runs fn on the provider goroutine, where the sessions and
// the tunnels of a key may be read, and waits for it.
func (st *station) provider(fn func()) {
	done := make(chan struct{})
	st.c.post(func() {
		fn()
		close(done)
	})
	<-done
}

// held sessions, as the provider counts them.
func (st *station) sessions() int {
	n := 0
	st.provider(func() { n = len(st.c.sessions) })
	return n
}

// settled waits until the provider and every tunnel have nothing
// queued and the provider is idle, twice in a row.
func (st *station) settled() {
	st.t.Helper()
	idle := func() bool {
		done := make(chan struct{})
		st.c.post(func() { close(done) })
		<-done
		st.c.mu.Lock()
		defer st.c.mu.Unlock()
		for _, ht := range st.c.tunnels {
			ht.t.queue.mu.Lock()
			n := len(ht.t.queue.items)
			ht.t.queue.mu.Unlock()
			if n > 0 {
				return false
			}
		}
		return true
	}
	st.eventually("the component settles", func() bool { return idle() && idle() })
}

const firstMAC = "02:00:00:00:00:01"

func keyOf(mac string) string { return "ac-1/" + mac }

// handOff admits a subscriber on ac-1 and hands the session off, as a
// PPP frontend does after its authentication (ADR 0071 point 3).
func (st *station) handOff(mac string) string {
	st.t.Helper()
	key := keyOf(mac)
	if err := st.tryHandOff(mac); err != nil {
		st.t.Fatalf("handoff of %s: %v", key, err)
	}
	return key
}

func (st *station) tryHandOff(mac string) error {
	st.t.Helper()
	key := keyOf(mac)
	st.pipe.HandlePunt("up1", &cpriv1.UpFrame{Protocol: cpriv1.Protocol_PROTOCOL_PPPOE_SESSION,
		Circuit: &cpriv1.CircuitRef{AcId: "ac-1", Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0", OuterVlan: 100, InnerVlan: 7}}}})
	f := st.fe.fctx
	if f == nil {
		st.t.Fatal("the punt did not reach the frontend")
	}
	adm, err := f.Admit(key, mac, pipeline.Evidence{CircuitID: "olt-1/1/2", RemoteID: "cpe-" + mac[len(mac)-2:], PeerID: "alice"}, pipeline.Credentials{Protocol: "PAP", Password: "pw"})
	if err != nil {
		return err
	}
	return f.HandOff(adm, st.link, func(sc *journalv1.SessionContext) {
		sc.AccessProtocol = "PPPOE"
		sc.Evidence = &journalv1.SessionContext_Pppoe{Pppoe: &journalv1.PppoeEvidence{SessionId: 77}}
	})
}

// evidence is the l2tp evidence on a session's record, nil when it
// has none or the session is gone.
func (st *station) evidence(key string) *journalv1.L2TpEvidence {
	var ev *journalv1.L2TpEvidence
	st.pipe.EachRecord(pipeline.SubscriberEntry(pipeline.SessionID(key)), func(r pipeline.Record) {
		if e := r.Context.GetL2Tp(); e != nil {
			ev = &journalv1.L2TpEvidence{TunnelId: e.GetTunnelId(), LocalSessionId: e.GetLocalSessionId(), PeerSessionId: e.GetPeerSessionId(), CallSerialNumber: e.GetCallSerialNumber()}
		}
	})
	return ev
}

// established waits for a session's call and returns its evidence.
func (st *station) established(key string) *journalv1.L2TpEvidence {
	st.t.Helper()
	st.eventually(key+" is established", func() bool { return st.evidence(key) != nil })
	st.settled()
	return st.evidence(key)
}

// endedWith waits for the frontend's Ending of a session.
func (st *station) endedWith(key string, cause journalv1.TerminateCause) {
	st.t.Helper()
	st.eventually(key+" ends", func() bool {
		for _, e := range st.fe.ended() {
			if e.key == key {
				return true
			}
		}
		return false
	})
	for _, e := range st.fe.ended() {
		if e.key == key && e.cause != cause {
			st.t.Fatalf("%s ended with %v, want %v", key, e.cause, cause)
		}
	}
}

// counter and dropped read the component's counters.
func (st *station) counter(leaf string) uint64 {
	st.c.cmu.Lock()
	defer st.c.cmu.Unlock()
	return st.c.counts[leaf]
}

func (st *station) dropped(reason string) uint64 {
	st.c.cmu.Lock()
	defer st.c.cmu.Unlock()
	return st.c.drops[reason]
}

// held is the component's tunnel under an entity id.
func (st *station) held(id string) *heldTunnel {
	st.c.mu.Lock()
	defer st.c.mu.Unlock()
	return st.c.tunnels[id]
}

// gone waits until the component holds no tunnel under the id.
func (st *station) gone(id string) {
	st.t.Helper()
	st.until("tunnel "+id+" is removed", func() bool { return st.held(id) == nil && st.plane.tunnel(id) == nil })
}

// stop ends the life: the provider goroutine and every tunnel's.
func (st *station) stop() {
	st.cancel()
	<-st.done
}

// newStation starts a CP life over the world's document, with one LNS
// per endpoint of the document's tunnel set answering.
func newStation(t *testing.T, w world, endpoints ...string) *station {
	t.Helper()
	return newStationOf(t, w, nil, endpoints...)
}

// newStationOf is newStation with the access frontend given.
func newStationOf(t *testing.T, w world, front func(*station) pipeline.Frontend, endpoints ...string) *station {
	t.Helper()
	return startStation(t, w, func(st *station) { st.front = front }, endpoints...)
}

// startStation is the station with what a case sets before its first
// life starts.
func startStation(t *testing.T, w world, before func(*station), endpoints ...string) *station {
	t.Helper()
	comp := startComponent(t)
	ds := comp.Datastore()
	if err := commit(t, ds, w.doc()); err != nil {
		t.Fatal(err)
	}
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	mini := miniredis.RunT(t)
	st := &station{t: t, comp: comp, ds: ds, j: j, redis: mini.Addr(), mini: mini, plane: newPlane(), lns: map[string]*lnsScript{}}
	for _, endpoint := range append([]string{"198.51.100.1"}, endpoints...) {
		st.lns[endpoint] = newLNS(endpoint)
	}
	before(st)
	st.life(time.Unix(2_000_000, 0))
	return st
}

// life builds one leader over the station's tree, journal and user
// plane, restores as main does and starts the component. A second
// call is a takeover.
func (st *station) life(now time.Time) {
	t := st.t
	t.Helper()
	st.clock, st.frames = now, map[string]int{}
	locker := lock.New(st.redis, "shard-test")
	locker.Acquire = 100 * time.Millisecond
	t.Cleanup(func() { locker.Close() })
	alloc := ipam.New(slog.Default(), st.ds, st.j)
	if _, err := alloc.Restore(); err != nil {
		t.Fatal(err)
	}
	authn := aaa.New(slog.Default(), st.ds)
	var addresses pipeline.Allocator = alloc
	if st.faults != nil {
		st.faults.Allocator = alloc
		addresses = st.faults
	}
	st.pipe = pipeline.New(slog.Default(), st.plane, st, st.ds, st.j, locker, authn, addresses)
	st.fe = &accessFrontend{}
	if st.front != nil {
		st.pipe.Register(st.front(st))
	} else {
		st.pipe.Register(st.fe)
	}
	st.c = New(slog.Default(), st.ds, st.pipe, st.plane, st.j, "v1.4.2")
	st.c.clock = st.now
	switch {
	case st.serve:
		st.lnsFe = st.c.ServeLNS()
		// As main wires it: the PPP relay's records in the lock's Redis.
		tx := dhcpv6.NewTransactions(st.redis, "shard-test")
		t.Cleanup(func() { tx.Close() })
		st.lnsFe.SetTransactions(tx)
		st.pipe.Register(st.lnsFe)
	case st.rec != nil:
		st.c.lns = st.rec
	}
	st.pipe.RegisterHandoff(st.c)
	authn.SetUserTunnels(st.c.UserTunnels)
	if _, _, err := st.pipe.Restore(); err != nil {
		t.Fatal(err)
	}
	if err := st.c.Restore(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	st.cancel, st.done = cancel, make(chan struct{})
	go func() {
		st.c.Run(ctx)
		close(st.done)
	}()
	t.Cleanup(st.stop)
}
