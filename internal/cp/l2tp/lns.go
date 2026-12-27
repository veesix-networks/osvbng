// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/ppp"
)

// The LNS: the Frontend of the L2TP access protocol (ADR 0071 point 2;
// design/l2tp.md "An LNS session, step by step", steps 4 to 7, as ADR
// 0087 amended them). A call a peer placed on a tunnel group's tunnel
// is handed over established, its L2tpSession already on every member
// with no address (ADR 0087 point 1); from there the session is a PPP
// link run by the engine (ADR 0072) and a subscriber admitted,
// addressed and installed through the pipeline like a PPPoE one. What
// differs from PPPoE is the transport and nothing else: a frame is a
// PROTOCOL_PPP punt named by its session's entity and leaves through
// the entity-addressed inject (ADR 0073 point 6), the session has no
// MAC and no VLAN (ADR 0071 point 2), the link may start from the
// LAC's record of it (ADR 0077 points 6 to 8), and the goodbye is the
// call's CDN.
//
// Three locks, in this order, as the pppoe frontend has them: the
// pipeline's per-key lock (every frame path through Serialize, every
// ending), a session's own mutex, then mu for the table. The provider
// goroutine hands calls over and takes them back under no key lock; it
// ends a session through the pipeline's routine, which takes the key.

// accessProtocol is the identity an LNS session's record names
// (osvbng-l2tp's L2TP, as an ACCESS_PROTOCOL).
const accessProtocol = "L2TP"

const (
	// The IPv6 minimum link MTU (rfc8200 sec 5): a PPP link that
	// carries IPv6 allows an Information field at least this large
	// (rfc5072 sec 2).
	ipv6MinMTU = 1280
	// The octets of an IPv6CP Interface-Identifier (rfc5072 4.1), as
	// the record's hex is read back for the entity's next hop.
	interfaceIDLen = 8
	// rfc1661 5.1: the Code of a Configure-Request, put back in front
	// of a proxy LCP AVP's options (proxyRecord).
	lcpConfigureRequest = 1
)

// LNS is the frontend. Derived state (RS-7): the session-context
// record is the truth once a session is installed, and a session the
// table does not know is rebuilt from the record (rebuild).
type LNS struct {
	c *Component
	// The DHCPv6 engine, driven in-band over a session's PPP link as
	// the pppoe frontend drives it (ADR 0040 point 1; ADR 0087 point
	// 22). Stateless.
	engine6 dhcpv6.Server

	mu       sync.Mutex
	sessions map[string]*lnsSession // by the L2tpSession's entity id

	// The restored calls whose sessions are on record, by subscriber
	// key, from the hand-over of each until resumed. The provider
	// goroutine's alone.
	kept map[string]bool
}

// ServeLNS makes the component the LNS of its tunnel groups: the
// frontend it returns is registered with the pipeline by its caller,
// before the pipeline's restore, and takes every call a peer places
// from here on. Called once, before Restore and Run.
func (c *Component) ServeLNS() *LNS {
	f := &LNS{c: c, sessions: map[string]*lnsSession{}, kept: map[string]bool{}}
	c.lns = f
	return f
}

// Protocols: a session's PPP frames, from the Protocol field
// (cpri.proto PROTOCOL_PPP).
func (f *LNS) Protocols() []cpriv1.Protocol {
	return []cpriv1.Protocol{cpriv1.Protocol_PROTOCOL_PPP}
}

func (f *LNS) AccessProtocol() string { return accessProtocol }

// lnsDelivery is what a session takes of the running tree when its
// call is established, and is never re-read against it (delivery.go):
// the l2tp profile, the CHAP Name, our IPCP address and the link-local
// of the session's group.
type lnsDelivery struct {
	profile   l2tpProfile
	hostName  string
	local     net.IP
	linkLocal net.IP
	// The circuit's IPv6 gateway and its network instance, what the
	// session's DHCPv6 is relayed from and through under RELAY and
	// PROXY (ADR 0106 point 1); nil when the circuit has none.
	gateway6 net.IP
	instance string
}

// lnsSession is one LNS session from its established call until its
// ending: the PPP link and the admission as far as it got. It is the
// link's ppp.Host. Guarded by mu; the frame path holds it under the
// key's serialization and the timer takes it alone, so an ending is
// never run under it from the timer.
type lnsSession struct {
	mu sync.Mutex
	f  *LNS

	key string
	// entity is the L2tpSession's id, pipeline.SessionID of the key:
	// what a punt's arrival names and what a frame is injected to.
	entity  string
	circuit string
	// group is the tunnel's resilience group, which a frame is placed
	// by and injected through (ADR 0069 point 1).
	group string
	// identity is the client identity the key was built from, the
	// tunnel's entity id and our session id (ADR 0087 point 2), and the
	// client identity of the session's address requests.
	identity string
	d        lnsDelivery
	// ev is the session's l2tp evidence, written to the record at every
	// Commit (fill).
	ev *journalv1.L2TpEvidence
	// tunnel is the session's tunnel as AAA names it (aaa.go), in the
	// Access-Request and on the record the same way.
	tunnel *journalv1.TunnelAttributes

	fctx *pipeline.FrameContext // the frame being handled, nil between frames
	at   time.Time              // the instant of the frame or tick being handled

	link *ppp.Link
	// opened: Link.Open has run. A link whose record may be adopted
	// with its authentication is opened on the session's first frame
	// (established), and openBy is the instant a peer that sends none
	// is given up at.
	opened bool
	openBy time.Time
	// Why the IPv6 half is refused: IPv6CP is then never opened and the
	// peer's draws a Protocol-Reject (rfc1661 5.7).
	ipv6Refused string

	// The admission as far as it got, as the pppoe session keeps it:
	// admitted after the Authenticate stage, installed once the core
	// holds the session, and which NCPs the entity was committed with.
	adm         *pipeline.Admission
	admitted    bool
	installed   bool
	v4Installed bool
	v6Installed bool
	// An ending the timer decided and its cause, run once the mutex is
	// released.
	endPending bool
	closeCause journalv1.TerminateCause
	// The peer sent a Terminate-Request: the link's finish, which
	// nobody on our side closed, is then the peer's own request.
	peerAsked bool
}

// deliveryOf reads what a session of a circuit takes of the tree under
// an l2tp profile and in a group; the reason is why it cannot be
// served.
func deliveryOf(v *configView, circuit, group, profile string) (lnsDelivery, string) {
	p, known := v.profiles[profile]
	if !known {
		return lnsDelivery{}, "l2tp profile is not configured"
	}
	// A group of the tree has a virtual MAC and so a link-local; one
	// the tree no longer holds has no member to send a frame through.
	linkLocal, grouped := v.linkLocals[group]
	if !grouped {
		return lnsDelivery{}, "resilience group is not configured"
	}
	g := v.tunnelGroups[circuit]
	return lnsDelivery{
		profile:   p,
		hostName:  v.tunnelProfiles[p.tunnelProfile].hostName,
		local:     g.local,
		linkLocal: linkLocal,
		gateway6:  g.gateway6,
		instance:  g.subscriberInstance,
	}, ""
}

// established takes a call over (7.4.2 row N5, "Prepare for data";
// design step 4): the session and its link, with the l2tp profile's
// leaves and the transport's inputs. A restored call starts nothing:
// its session is on record or the call is ended (resume).
//
// When the link is opened. Open sends the first Configure-Request, or
// adopts the LAC's record, and an adopted link whose authentication is
// the record's, or that agreed none, runs the Authenticate stage from
// inside Open (ppp.Link.adopt). The stage is a frame's (pipeline
// .FrameContext.Admit), so such a link is opened on the session's
// first frame: the peer of one has finished its authentication with
// the LAC and speaks next, an NCP request or its repeated credential.
// Every other link is opened here, since its peer may be waiting for
// our Configure-Request or our Challenge. A peer that never speaks is
// given the time a negotiating LCP gives a silent peer, Max-Configure
// Restart timers (rfc1661 4.6), and its call is then ended.
func (f *LNS) established(call lnsCall) {
	if call.restored {
		f.resume(call)
		return
	}
	d, reason := deliveryOf(f.c.current(), call.circuit, call.resilienceGroup, call.l2tpProfile)
	if reason != "" {
		f.c.drop("refused: " + reason)
		f.c.sample.Warn("l2tp: call refused, its session cannot be served", "key", call.key, "l2tp_profile", call.l2tpProfile, "reason", reason)
		f.c.endCall(call.key, journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE, true)
		return
	}
	// The CHAP Name is the host-name the tunnel was opened under (ADR
	// 0087 point 7).
	d.hostName = call.hostName
	s := &lnsSession{f: f, key: call.key, entity: call.entity, circuit: call.circuit, group: call.resilienceGroup,
		identity: lnsIdentity(call.tunnel, call.localSessionID), d: d, ev: evidence(call), tunnel: lnsView(call).attributes()}
	in := s.inputs()
	in.Proxy, in.AdoptLCP, in.AdoptAuthentication = proxyRecord(call.connectedCall), d.profile.adoptLCP, d.profile.adoptAuthentication
	s.link = ppp.New(s, d.profile.ppp, in)
	now := f.c.clock()
	s.mu.Lock()
	defer s.mu.Unlock()
	f.mu.Lock()
	f.sessions[s.entity] = s
	f.mu.Unlock()
	if in.AdoptLCP && in.Proxy != nil && (d.profile.ppp.Authentication == "NONE" || in.AdoptAuthentication && in.Proxy.AuthenticationProtocol != 0) {
		s.openBy = now.Add(time.Duration(d.profile.ppp.MaxConfigure) * d.profile.ppp.RestartTimer)
		return
	}
	s.open(now)
}

// inputs is the L2TP transport's policy as the link takes it (ADR 0072
// point 3; design step 4): the profile's max-mru as the MRU ceiling
// (L2TP-SEC-4: the row's option of deriving it from the tunnel's
// interface is not taken), the tunnel profile's host-name as the CHAP
// Name (ADR 0087 point 7), and both rfc1662 3.2 forms received, so
// ACFC is acknowledged and asked for and never applied (ADR 0087 point
// 9, design reading 10).
func (s *lnsSession) inputs() ppp.Inputs {
	return ppp.Inputs{MRUCeiling: s.d.profile.maxMRU, Name: s.d.hostName, ReceivesCompressed: true}
}

// open starts the link and records what became of the LAC's record
// (ADR 0077 points 6 and 7): ADOPTED for a half Open took over,
// RENEGOTIATED for one this end runs itself, whether by the operator's
// word, for want of a record or because the record was not acceptable
// (reading 31).
func (s *lnsSession) open(now time.Time) {
	s.opened = true
	s.link.Open(now)
	lcp, authentication := s.link.Adopted()
	s.ev.ProxyLcp, s.ev.ProxyAuthentication = proxyOutcome(lcp), proxyOutcome(authentication)
}

func proxyOutcome(adopted bool) journalv1.L2TpEvidence_Proxy {
	if adopted {
		return journalv1.L2TpEvidence_PROXY_ADOPTED
	}
	return journalv1.L2TpEvidence_PROXY_RENEGOTIATED
}

// evidence is the call as the session's record keeps it (design
// reading 24, L2TP-RAD-35, reading 6): the ids, the connect speeds,
// the Calling Number, Called Number, Sub-Address and Private Group ID
// as received. They are kept and shown; no call is refused by them and
// no RADIUS attribute is made of them. send_sequence is what the ICCN
// required and nothing else (rfc2661 5.4, L2TP-109, L2TP-110; ADR 0069
// point 6).
func evidence(call lnsCall) *journalv1.L2TpEvidence {
	return &journalv1.L2TpEvidence{
		Role:             journalv1.L2TpTunnelRecord_ROLE_LNS,
		TunnelId:         call.tunnel,
		LocalSessionId:   uint32(call.localSessionID),
		PeerSessionId:    uint32(call.peerSessionID),
		CallSerialNumber: call.callSerialNumber,
		TxConnectSpeed:   uint64(call.txConnectSpeed),
		RxConnectSpeed:   uint64(call.rxConnectSpeed),
		CallingNumber:    call.callingNumber,
		CalledNumber:     call.calledNumber,
		SubAddress:       call.subAddress,
		PrivateGroupId:   call.privateGroupID,
		SendSequence:     call.sequencing,
		CallAvps:         call.requestAVPs,
	}
}

// proxyRecord is the LAC's record of the link as the engine takes it
// (rfc2661 4.4.5; ADR 0077 point 1), nil when the ICCN carried no proxy
// LCP AVP: there is then nothing to adopt, and authentication is never
// adopted over an LCP that was not (ADR 0077 point 6).
//
// The authentication is the record's only when the Proxy Authen Type
// is CHAP or PAP and every AVP the section requires with it came
// (connectedCall.proxyAuthenComplete). 4.4.5: the Type AVP "MUST be
// present if proxy authentication is to be utilized. If it is not
// present, then it is assumed that this peer cannot perform proxy
// authentication, requiring a restart of the authentication phase at
// the LNS" (L2TP-87, L2TP-88); a type the engine does not run (1, 4,
// 5) or an incomplete set is read the same way.
func proxyRecord(call connectedCall) *ppp.Record {
	if len(call.initialReceivedConfreq) == 0 && len(call.lastSentConfreq) == 0 && len(call.lastReceivedConfreq) == 0 {
		return nil
	}
	rec := &ppp.Record{
		FirstReceived: configureRequest(call.initialReceivedConfreq),
		LastSent:      configureRequest(call.lastSentConfreq),
		LastReceived:  configureRequest(call.lastReceivedConfreq),
	}
	if !call.proxyAuthenComplete {
		return rec
	}
	rec.AuthenticationProtocol = pppCHAP
	if call.proxyAuthenType == proxyAuthenPAP {
		rec.AuthenticationProtocol = pppPAP
	}
	rec.Name, rec.Challenge, rec.Response = call.proxyAuthenName, call.proxyAuthenChallenge, call.proxyAuthenResponse
	// 4.4.5, Proxy Authen ID: "the most significant octet MUST be 0",
	// the ID is the other.
	rec.Identifier = uint8(call.proxyAuthenID)
	return rec
}

// configureRequest is a proxy LCP AVP's value as a Configure-Request.
// 4.4.5: the AVP is "a copy of the body" of the request "starting at
// the first option within the body of the LCP message", so the four
// octets in front of the options are put back (rfc1661 5.1: Code 1, an
// Identifier, the Length of the whole packet). The Identifier was not
// carried and nothing reads it. Nil for an AVP that was absent.
func configureRequest(options []byte) []byte {
	if len(options) == 0 {
		return nil
	}
	n := 4 + len(options)
	return append([]byte{lcpConfigureRequest, 0, byte(n >> 8), byte(n)}, options...)
}

// resume is a call a restore found established (ADR 0087 point 1): it
// is kept when its session is on record, to be rebuilt by the
// session's next frame, and ended with its entity otherwise, "a call
// the CP holds no session context for after a restart is ended with a
// CDN and its entity deleted".
func (f *LNS) resume(call lnsCall) {
	held := false
	f.c.core.EachRecord(pipeline.SubscriberEntry(call.entity), func(r pipeline.Record) { held = live(r) })
	if !held {
		f.c.log.Info("l2tp: restored call has no session on record, ended", "key", call.key, "tunnel", call.tunnel)
		f.c.endCall(call.key, journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE, true)
		return
	}
	f.kept[call.key] = true
}

// live says a record is an LNS session the core holds, not one whose
// accounting Stop is still pending after its end.
func live(r pipeline.Record) bool {
	return r.Context.GetAccessProtocol() == accessProtocol && r.Context.GetTerminatedAt() == nil
}

// resumed ends every LNS session on record that a restore handed no
// call for: its tunnel did not resume or its call was withdrawn (an
// ICCN recorded only with its acknowledgement can be both committed
// here and still in its exchange there), so nothing carries it. The
// cause is the one a cleared tunnel's sessions end with (design, after
// table R). The component has deleted the entity already; the
// routine's deletion is of what is absent.
func (f *LNS) resumed() {
	var orphans []string
	f.c.core.EachRecord(pipeline.SubscribersPath, func(r pipeline.Record) {
		if live(r) && !f.kept[r.Key] {
			orphans = append(orphans, r.Key)
		}
	})
	f.kept = nil
	for _, key := range orphans {
		f.c.log.Info("l2tp: session ended at the restore, its call did not resume", "key", key)
		if err := f.c.core.Terminate(key, journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE); err != nil {
			f.c.log.Error("l2tp: session not ended at the restore", "key", key, "error", err)
		}
	}
}

// HandleFrame hands one PPP frame of a session to its link (design
// step 4; ADR 0087 point 2: the driver gives the punt its circuit and
// names the session's entity). A session the table does not know is
// rebuilt from its record (a restart, a takeover); a frame for no
// session is dropped and counted.
func (f *LNS) HandleFrame(fctx *pipeline.FrameContext) {
	id := fctx.Trigger().Circuit.GetL2Tp().GetSessionId()
	f.mu.Lock()
	s := f.sessions[id]
	f.mu.Unlock()
	key, carried := "", ""
	switch {
	case s != nil:
		key, carried = s.key, s.group
	case id != "":
		// The record names the key: the entity id is made from it and
		// does not give it back. A frame whose arrival names no session
		// has neither.
		f.c.core.EachRecord(pipeline.SubscriberEntry(id), func(r pipeline.Record) {
			if live(r) {
				key = r.Key
			}
		})
	}
	if key == "" {
		f.c.drop("dropped: frame for an unknown session")
		return
	}
	err := fctx.Serialize(key, func() {
		// Stage 2b, with the session's own group (ADR 0065 point 3). A
		// tunnel group's circuit is in exactly one group (the
		// l2tp-tunnel-group verifier), where the stage has nothing to
		// choose and refuses nothing; it speaks only for a frame that
		// came on a circuit of several groups, which is not the
		// session's and is dropped below if it gets that far.
		if err := fctx.Place(key, carried); err != nil {
			if !errors.Is(err, pipeline.ErrNotGroupsActive) {
				f.c.drop("refused: placement")
				f.c.sample.Warn("l2tp: frame refused at the place stage", "key", key, "error", err)
			}
			return
		}
		f.mu.Lock()
		s := f.sessions[id]
		f.mu.Unlock()
		if s == nil {
			s = f.rebuild(fctx, key, id)
		}
		// The Authenticate and Install stages read the frame's circuit,
		// which must be the session's own.
		if s == nil || fctx.Trigger().ACID != s.circuit {
			f.c.drop("dropped: frame for an unknown session")
			return
		}
		now := f.c.clock()
		s.mu.Lock()
		defer s.mu.Unlock()
		s.fctx, s.at = fctx, now
		defer func() { s.fctx = nil }()
		if !s.opened {
			s.open(now)
		}
		s.link.Receive(fctx.Payload(), now)
	})
	if err != nil {
		f.c.drop("refused: lock")
	}
}

// rebuild recreates a session's link from its record (RS-7; ADR 0032
// point 1, as the pppoe frontend rebuilds its own): LCP and the NCPs
// Opened with what the ppp arm holds, the authentication outcome kept,
// the binding from the Address stage. The DHCPv6 arm stays on the
// record, which no later Commit of the session rewrites (fill), and a
// Renew is served from the journaled binding with no new exchange
// (L2TP-V6-11). Nothing is renegotiated. The leaves are the running
// tree's under the profile the record names.
func (f *LNS) rebuild(fctx *pipeline.FrameContext, key, id string) *lnsSession {
	sc, ok := fctx.Context(key)
	if !ok {
		return nil
	}
	pe, ev := sc.GetPpp(), sc.GetL2Tp()
	d, reason := deliveryOf(f.c.current(), sc.GetCircuit(), sc.GetResilienceGroup(), pe.GetProfile())
	if reason != "" {
		f.c.drop("refused: " + reason)
		return nil
	}
	s := &lnsSession{f: f, key: key, entity: id, circuit: sc.GetCircuit(), group: sc.GetResilienceGroup(),
		identity: lnsIdentity(ev.GetTunnelId(), uint16(ev.GetLocalSessionId())), d: d, ev: proto.Clone(ev).(*journalv1.L2TpEvidence),
		opened: true, admitted: true, installed: true, v4Installed: pe.GetIpcpOpened()}
	// A record written before the tunnel view existed has none, and its
	// records go on without the tunnel attributes.
	if t := sc.GetTunnel(); t != nil {
		s.tunnel = proto.Clone(t).(*journalv1.TunnelAttributes)
	}
	st := ppp.State{
		LocalMRU: uint16(pe.GetLocalMru()), PeerMRU: uint16(pe.GetPeerMru()),
		LocalMagic: pe.GetLocalMagic(), PeerMagic: pe.GetPeerMagic(),
		AuthenticationProtocol: pe.GetAuthenticationProtocol(), AuthenticationOutcome: pe.GetAuthenticationOutcome(),
		LocalInterfaceID: pe.GetLocalInterfaceId(), PeerInterfaceID: pe.GetPeerInterfaceId(),
	}
	// IPv6CP is Opened again only under a profile that still serves
	// IPv6: every later step of the half reads the container's leaves
	// (the offer-timeout of a prefix offered again, the server's leaves
	// of an in-band DHCPv6 message), and a link whose profile lost it
	// is the link ipv6Eligible refuses, whose peer draws a
	// Protocol-Reject (rfc1661 5.7). Its IPv6 arms go here, as at an
	// IPv6CP that went down, since no later event of the link would
	// take them (vbng #601).
	var v6 *ppp.IPv6
	if c := d.profile.ipv6; pe.GetIpv6CpOpened() && c != nil && c.Enabled {
		v6 = &ppp.IPv6{LinkLocal: d.linkLocal}
	}
	bind, _ := fctx.Allocator().Lookup(key)
	s.link = ppp.Restore(s, d.profile.ppp, s.inputs(), st, s.ipv4(bind), pe.GetIpcpOpened(), v6)
	s.v6Installed = s.link.IPv6Opened()
	s.adm, _ = fctx.Admitted(key)
	if pe.GetIpv6CpOpened() && !s.v6Installed {
		// The frame's context for this step alone: the caller sets it
		// again under the session's mutex, and a frame it drops must
		// not leave a context a later tick would act on.
		s.fctx = fctx
		s.releaseIPv6()
		s.fctx = nil
	}
	f.mu.Lock()
	f.sessions[id] = s
	f.mu.Unlock()
	f.c.count("sessions-rebuilt", 1)
	return s
}

// Send injects one PPP packet toward the peer through the member that
// serves the session's group now, addressed by the session's entity:
// the payload starts at the Protocol field and the UP builds
// everything outside it (ADR 0073 point 6).
func (s *lnsSession) Send(protocol uint16, info []byte) {
	payload := append([]byte{byte(protocol >> 8), byte(protocol)}, info...)
	if err := s.f.c.core.InjectEntity(pipeline.SessionEntity, s.entity, s.group, cpriv1.Protocol_PROTOCOL_PPP, payload); err != nil {
		s.f.c.count("inject-failures", 1)
		s.f.c.sample.Warn("l2tp: ppp frame not injected", "key", s.key, "error", err)
	}
}

// Count and Drop are the link's counters, the component's own: the
// names are the engine's and the same for every frontend.
func (s *lnsSession) Count(leaf string)  { s.f.c.count(leaf, 1) }
func (s *lnsSession) Drop(reason string) { s.f.c.drop(reason) }

// Authenticate runs the Authenticate stage with the credential the
// link's Authentication phase produced, its own or the LAC's that it
// adopted (L2TP-RAD-43; ADR 0077 point 8: adopted credentials go "to
// the LNS's own AAA as the credentials of the subscriber"), none under
// NONE. The session has no MAC (ADR 0071 point 2, ADR 0087 point 5)
// and its evidence is the peer's name and the tunnel it arrived through
// (ADR 0074 point 9).
//
// An answer that carries tunnel sets is refused by the core, since
// this frontend takes no handoff: "A result with tunnels is a Reject:
// an LNS has no handoff" (design step 5).
func (s *lnsSession) Authenticate(peerID string, cred pipeline.Credentials) error {
	adm, err := s.fctx.Admit(s.key, "", pipeline.Evidence{PeerID: peerID, Tunnel: hints(s.tunnel)}, cred)
	if err != nil {
		s.f.c.sample.Warn("l2tp: admission refused", "key", s.key, "error", err)
		return err
	}
	s.adm, s.admitted = adm, true
	return nil
}

// request is the session's request to the Address stage: its client
// identity is the tunnel's and the session's ids (ADR 0087 point 2).
func (s *lnsSession) request() pipeline.AddressRequest {
	req := pipeline.AddressRequest{Key: s.key, Circuit: s.circuit, ClientIdentity: s.identity, SubscriberProfile: s.fctx.Trigger().SubscriberProfile}
	req.Addressing6(s.adm.AuthResult)
	return req
}

// errNoLocal refuses IPv4 on a tunnel group whose circuit gives IPCP
// no address of ours to negotiate with (tunnelGroup.local).
var errNoLocal = errors.New("the circuit has no unnumbered-interface with an ipv4-address")

// Network is the Network-Layer phase entered (design step 6: "IPCP and
// IPv6CP as for PPPoE"): IPCP over the address the Address stage
// offers with zero instants, held for the session's life, and IPv6CP
// beside it when the link serves IPv6. With no IPv4 address on a link
// that serves IPv6 the session is IPv6-only; with neither the link is
// closed, Lost Service after an accepted credential.
func (s *lnsSession) Network(now time.Time) {
	req := s.request()
	req.Address, req.Pool, req.Netmask, req.DNS = s.adm.IPv4Address, s.adm.IPv4Pool, s.adm.IPv4Netmask, s.adm.DNS
	v6 := s.ipv6Eligible()
	var bind pipeline.Binding
	err := errNoLocal
	if s.d.local != nil {
		bind, err = s.fctx.Allocator().Offer(req, nil, time.Time{})
	}
	switch {
	case err == nil:
		s.link.OpenIPCP(s.ipv4(bind), now)
	case v6:
		s.f.c.drop("ipv4 refused: address")
		s.f.c.log.Debug("l2tp: session is ipv6-only, no ipv4 address", "key", s.key, "error", err)
	default:
		s.f.c.drop("refused: address")
		s.f.c.sample.Warn("l2tp: address refused", "key", s.key, "error", err)
		s.link.Close(journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE, "address stage: "+err.Error(), now)
		return
	}
	if v6 {
		s.openIPv6(now)
	}
}

// ipv4 is what IPCP negotiates with: our IP-Address, the circuit's
// unnumbered address, and the binding the Address stage holds.
func (s *lnsSession) ipv4(bind pipeline.Binding) ppp.IPv4 {
	return ppp.IPv4{Local: s.d.local, Peer: bind.Address, DNS: bind.DNS}
}

// ipv6Eligible reports whether the link serves IPv6, recording the
// refusal otherwise: the profile's ipv6 enabled, the peer's MRU at
// least 1280 (rfc5072 sec 2), and every associated member of the group
// advertising IPv6 forwarding and the ND offload, which is where the
// link's Router Advertisement is sent from (ADR 0087 point 6; ADR 0040
// point 11, rule 10: a backup that lacks them could not take the
// session over). The drop's reason names no profile, value or user
// plane; the log line carries them.
func (s *lnsSession) ipv6Eligible() bool {
	reason := ""
	switch v6 := s.d.profile.ipv6; {
	case v6 == nil || !v6.Enabled:
		reason, s.ipv6Refused = "profile serves no ipv6", "profile "+s.d.profile.name+" serves no ipv6"
	case s.link.PeerMRU() < ipv6MinMTU:
		reason, s.ipv6Refused = "peer mru below 1280", fmt.Sprintf("peer mru %d below %d", s.link.PeerMRU(), ipv6MinMTU)
	default:
		for _, up := range s.fctx.Members() {
			if caps, ok := s.fctx.Capabilities(up); ok && (!caps.GetIpv6() || !caps.GetNdOffload()) {
				reason, s.ipv6Refused = "ipv6 or nd offload not advertised by a member", "ipv6 or nd offload not advertised by "+up
			}
		}
	}
	if reason == "" {
		return true
	}
	s.f.c.drop("refused ipv6: " + reason)
	s.f.c.sample.Warn("l2tp: ipv6 half refused", "key", s.key, "reason", s.ipv6Refused)
	return false
}

// offerSLAAC reserves the session's SLAAC prefix until the profile's
// offer-timeout, to be bound at the IPv6CP Configure-Ack. A session
// with no SLAAC source is offered none, which is not a refusal (ADR
// 0087 point 23).
func (s *lnsSession) offerSLAAC(now time.Time) (pipeline.Binding, error) {
	until := now.Add(time.Duration(s.d.profile.ipv6.OfferTimeout) * time.Second)
	return s.fctx.Allocator().OfferSLAAC(s.request(), until)
}

// openIPv6 offers the SLAAC prefix and opens IPv6CP (rfc5072 sec 3). A
// session with no SLAAC source opens all the same and advertises no
// prefix: its addresses come by DHCPv6, as a PPPoE link's do (ADR 0087
// point 23; rfc7084 WAA-7). Our identifier is the low 64 bits of the
// group's link-local; the one suggested to a peer that offers none is
// the Accept's Framed-Interface-Id, else random: the session has no
// MAC to form one from (ADR 0087 point 5; rfc5072 4.1).
func (s *lnsSession) openIPv6(now time.Time) {
	if _, err := s.offerSLAAC(now); err != nil {
		s.ipv6Refused = "slaac: " + err.Error()
		s.f.c.drop("refused ipv6: slaac")
		s.f.c.sample.Warn("l2tp: slaac prefix refused", "key", s.key, "error", err)
		return
	}
	s.link.OpenIPv6CP(ppp.IPv6{LinkLocal: s.d.linkLocal, InterfaceID: s.adm.InterfaceID}, now)
}

// InstallIPv4 and InstallIPv6 are stage 6 for a family before the
// link's Configure-Ack leaves, once.
func (s *lnsSession) InstallIPv4() bool { return s.v4Installed || s.installV4() }
func (s *lnsSession) InstallIPv6() bool { return s.v6Installed || s.installV6() }

// installV4 binds the address with zero instants and commits the
// session: the core asks Entity for the L2tpSession, which replaces
// the one the component applied at the ICCN in place (ADR 0087 point
// 1). Reports whether the IPv4 half is installed.
func (s *lnsSession) installV4() bool {
	bind, err := s.fctx.Allocator().Bind(s.key, time.Time{}, time.Time{}, time.Time{}, time.Time{})
	if err != nil {
		s.f.c.count("install-failures", 1)
		s.f.c.sample.Error("l2tp: session install failed", "key", s.key, "error", err)
		return false
	}
	s.v4Installed = true
	s.v4Installed = s.commit(bind)
	return s.v4Installed
}

// installV6 binds the SLAAC prefix when one was offered, offered again
// after an IPv6CP that went down alone, and commits or re-asserts the
// session with the peer's link-local and the link's RA (TR-459 4.5.18
// step 11: the link programmed before the IPv6CP ack). A session with
// no SLAAC source is committed without a prefix, as a PPPoE session is
// (ADR 0087 point 23): the RA with M or O is what starts the peer's
// DHCPv6, so the entity must exist.
func (s *lnsSession) installV6() bool {
	alloc := s.fctx.Allocator()
	bind, _ := alloc.Lookup(s.key)
	var err error
	if bind.SLAAC == nil {
		bind, err = s.offerSLAAC(s.at)
	}
	if err == nil && bind.SLAAC != nil && !bind.SLAAC.Bound {
		bind, err = alloc.BindSLAAC(s.key)
	}
	if err != nil {
		s.f.c.count("install-failures", 1)
		s.f.c.sample.Error("l2tp: slaac prefix not bound at the install", "key", s.key, "error", err)
		return false
	}
	// A session with no SLAAC source is one addressed by DHCPv6 alone
	// (ADR 0087 point 23): nothing was dropped, so no reason is
	// counted and the operator's drops list stays what was dropped.
	s.v6Installed = true
	s.v6Installed = s.commit(bind)
	return s.v6Installed
}

// commit is the one Commit of an LNS session: the first installs, the
// later ones re-assert the entity with the arms the binding now holds.
// installed follows what the core holds and never the Commit's error
// (a Commit that fails at the store's apply leaves the session with
// the core, whose routine will call Ending): it names who sends the
// CDN and who deletes the entity, Ending and the routine for a session
// the core holds, retire and the component for one it does not.
func (s *lnsSession) commit(bind pipeline.Binding) bool { return s.commitWith(bind, s.fill) }

// commitWith is commit with the fill of the caller, which is the
// session's own except at a DHCPv6 Reply (BindDhcpv6).
func (s *lnsSession) commitWith(bind pipeline.Binding, fill func(*journalv1.SessionContext)) bool {
	err := s.fctx.Commit(s.adm, bind, fill)
	first := !s.installed && (err == nil || s.fctx.Installed(s.key))
	if first {
		s.installed = true
		s.f.c.count("sessions-installed", 1)
	}
	if err != nil {
		s.f.c.count("install-failures", 1)
		s.f.c.sample.Error("l2tp: session install failed", "key", s.key, "error", err)
		return false
	}
	s.f.c.log.Debug("l2tp: session installed", "key", s.key, "first", first)
	return true
}

// fill is the session's arms of the context (ADR 0087 point 4): the
// ppp arm with what a restored CP needs to answer the peer and rebuild
// the entity without renegotiating, and the l2tp evidence beside the
// oneof, role LNS. The DHCPv6 arm is not written here: the Reply that
// binds an IA sets it in its own Commit (BindDhcpv6), the record keeps
// it from there and Narrowed drops it when the binding holds no
// DHCPv6 arm, so the session keeps no copy that could outlive the
// binding (vbng #601).
func (s *lnsSession) fill(sc *journalv1.SessionContext) {
	sc.AccessProtocol = accessProtocol
	st := s.link.State()
	pe := &journalv1.PppEvidence{
		Profile:                s.d.profile.name,
		LocalMru:               uint32(st.LocalMRU),
		PeerMru:                uint32(st.PeerMRU),
		LocalMagic:             st.LocalMagic,
		PeerMagic:              st.PeerMagic,
		AuthenticationProtocol: st.AuthenticationProtocol,
		AuthenticationOutcome:  st.AuthenticationOutcome,
		IpcpOpened:             s.v4Installed,
		EchoIntervalSeconds:    s.d.profile.ppp.EchoInterval,
		EchoMisses:             s.d.profile.ppp.EchoMisses,
	}
	// v6Installed is set under an IPv6CP the link holds, so both
	// identifiers are there.
	if s.v6Installed {
		pe.Ipv6CpOpened = true
		pe.LocalInterfaceId, pe.PeerInterfaceId = st.LocalInterfaceID, st.PeerInterfaceID
	}
	sc.Evidence = &journalv1.SessionContext_Ppp{Ppp: pe}
	// A copy: the record is the core's from here.
	sc.L2Tp = proto.Clone(s.ev).(*journalv1.L2TpEvidence)
	if s.tunnel != nil {
		sc.Tunnel = proto.Clone(s.tunnel).(*journalv1.TunnelAttributes)
	}
}

// IPCPFinished is IPCP finished without the network layer: the address
// offered with no release instant goes back when IPCP never opened.
func (s *lnsSession) IPCPFinished() {
	if !s.v4Installed && s.fctx != nil {
		s.fctx.Allocator().ReleaseArm(s.key, pipeline.ArmIPv4)
	}
}

// IPv6Refused is the link's IPv6 half closed by what the peer sent.
func (s *lnsSession) IPv6Refused(reason string) {
	s.f.c.drop("refused ipv6: " + reason)
	s.f.c.sample.Warn("l2tp: ipv6 half refused", "key", s.key, "reason", reason)
}

// IPv6CPDown is This-Layer-Down of IPv6CP alone: every IPv6 arm of the
// session goes, as a PPPoE link's does (releaseIPv6). When the link
// itself is leaving the Network phase every NCP goes down together and
// the session keeps its addressing for the accounting Stop; the ending
// releases it.
func (s *lnsSession) IPv6CPDown() {
	if !s.v6Installed || !s.link.InNetwork() || s.fctx == nil {
		return
	}
	s.v6Installed = false
	s.releaseIPv6()
}

// releaseIPv6 takes the IPv6 half off a session whose IPv6CP is no
// longer Opened: the SLAAC prefix, and the IA_NA address and the
// delegated prefix the in-band DHCPv6 bound, which were served on a
// link that no longer carries IPv6 (ADR 0040's amendment of
// 2026-12-06; before vbng #601 the two DHCPv6 arms stayed bound and
// installed with no next hop until their leases ran out). The session
// is re-asserted through Commit in the same step, whose fill drops
// IPv6CP from the record, so the entity loses the addresses, the
// peer's next hop and the RA together. The link stays whatever is
// left, with IPv4 or with nothing bound (rfc1661 3.7: an NCP that
// closed "is not sufficient reason to cause the termination of the PPP
// link, even if that NCP was the only NCP currently in the Opened
// state").
func (s *lnsSession) releaseIPv6() {
	alloc := s.fctx.Allocator()
	for _, arm := range []pipeline.Arm{pipeline.ArmSLAAC, pipeline.ArmNA, pipeline.ArmPD} {
		alloc.ReleaseArm(s.key, arm)
	}
	bind, _ := alloc.Lookup(s.key)
	s.commit(bind)
}

// IPv6 is an IPv6 datagram the UP punted from the session: the in-band
// DHCPv6 (rfc5072 Appendix A; ADR 0087 point 22), which the engine's
// in-band server answers as it answers a PPPoE link's (dhcpv6
// .ServePPP). The session is the link the message arrived on (rfc9915
// 13.1, L2TP-V6-10): its source must be the peer's link-local from
// IPv6CP, the binding is the session's key's, and the answer goes back
// into the session (Send). The session has no MAC and none is given
// (L2TP-V6-11, L2TP-V6-12). The link hands a datagram over with IPv6CP
// Opened only, which is an admitted session: adm is the Authenticate
// stage's or the record's (rebuild).
func (s *lnsSession) IPv6(info []byte, now time.Time) {
	if s.adm == nil { // covskip: an Opened IPv6CP implies the install, whose admission the core holds (Authenticate, rebuild)
		s.f.c.drop("dhcpv6 dropped: session has no admission")
		return
	}
	s.f.engine6.ServePPP(now, info, s.link6(), s)
}

// link6 is the session's facts for the in-band server and the relay
// (dhcpv6.PPPLink): its key and binding, the peer's link-local, the
// profile's delivery, and under RELAY and PROXY the circuit's gateway
// and the two formats rendered with the session's values (ADR 0106
// point 2). The session has no link-layer address, so no Client
// Link-Layer Address is added and $mac-address$ renders empty; a
// tunnel group's circuit has no port and no tags. Caller holds the
// session's mutex with s.fctx set and s.adm not nil.
func (s *lnsSession) link6() dhcpv6.PPPLink {
	v6 := s.d.profile.ipv6
	l := dhcpv6.PPPLink{
		Log: s.f.c.log, Sample: s.f.c.sample,
		Key: s.key, Circuit: s.circuit, SubscriberProfile: s.fctx.SubscriberProfileOf(s.circuit), Profile: s.d.profile.name,
		Peer: s.link.PeerLinkLocal(), Delivery: v6.server(s.d.linkLocal),
		Admission: s.adm, Allocator: s.fctx.Allocator(),
	}
	if v6.Relaying() {
		vars := dhcpv6.RelayVars{Circuit: s.circuit}
		l.Mode, l.Access = v6.Mode, s.f.AccessProtocol()
		l.RelayGateway, l.NetworkInstance = s.d.gateway6, s.d.instance
		l.RemoteID, l.SubscriberID = dhcpv6.RenderRelay(v6.RemoteID, vars), dhcpv6.RenderRelay(v6.SubscriberID, vars)
		l.Route = s.fctx.Route
	}
	return l
}

// SetTransactions gives the frontend the PPP relay's records (ADR 0106
// point 4), shared with the pppoe frontend. Without them a profile
// under RELAY or PROXY forwards nothing and counts it. Set before the
// first frame.
func (f *LNS) SetTransactions(tx *dhcpv6.Transactions) { f.engine6.Tx = tx }

// TakeReply takes a server's Relay-reply redirected from the core side
// when it answers a message this frontend relayed from one of its
// sessions (pipeline.ReplyTaker; ADR 0106 points 3 and 4), as the
// pppoe frontend takes its own: the session by the record's key, under
// the key's serialization and the session's mutex, then the PPP
// relay's server-to-client rules. A reply for a session this table
// does not hold is dropped and counted; the client's retransmission
// rebuilds the session and is answered.
func (f *LNS) TakeReply(fctx *pipeline.FrameContext) bool {
	return f.engine6.UpstreamPPP(f.c.clock(), fctx.Payload(), f.AccessProtocol(), func(key string, serve func(dhcpv6.PPPLink, dhcpv6.PPPSession)) {
		f.mu.Lock()
		s := f.sessions[pipeline.SessionID(key)]
		f.mu.Unlock()
		if s == nil {
			f.c.drop("dhcpv6 relay dropped: reply for no session")
			return
		}
		err := fctx.Serialize(key, func() {
			// Stage 2b for a reply from the core side: the session's own
			// group, whose active member the reply leaves through.
			if err := fctx.Place(key, s.group); err != nil { // covskip: a tunnel group's circuit is in exactly one resilience group (module.go), and Place refuses nothing on a circuit of one
				f.c.drop("refused: placement")
				return
			}
			// The session again, as the key's one holder: an ending
			// (a clear, a timeout) holds the key while it releases the
			// leases and withdraws the entity, and a reply that waited
			// behind it must not bind a new lease and install a session
			// on a call that is over.
			f.mu.Lock()
			still := f.sessions[pipeline.SessionID(key)] == s
			f.mu.Unlock()
			if !still || !fctx.Installed(key) {
				f.c.drop("dhcpv6 relay dropped: reply for no session")
				return
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			s.fctx, s.at = fctx, f.c.clock()
			defer func() { s.fctx = nil }()
			if s.adm == nil || s.link == nil || !s.link.IPv6Opened() {
				f.c.drop("dhcpv6 relay dropped: reply for a link without ipv6")
				return
			}
			serve(s.link6(), s)
		})
		if err != nil {
			f.c.drop("refused: lock")
		}
	})
}

// BindDhcpv6 is the DHCPv6 arm of the context at a Reply that binds an
// IA (dhcpv6.PPPSession): the session re-asserted with the binding, so
// the entity carries the IA_NA address and the delegated prefix, whose
// next hop is the peer's link-local (Entity), and the evidence written
// by this Commit alone, so a Commit that fails leaves no evidence of a
// binding that was never announced for a later one to write (osvbng
// #601).
func (s *lnsSession) BindDhcpv6(ev *journalv1.Dhcpv6Evidence, bind pipeline.Binding) bool {
	return s.commitWith(bind, func(sc *journalv1.SessionContext) {
		s.fill(sc)
		sc.Dhcpv6 = ev
	})
}

// NarrowDhcpv6 narrows the session to the arms it still holds after a
// Release or a Decline (ADR 0040 point 2's Reinstall): the link
// stays with whatever else is bound, and stays when the arm was its
// last (LinkHeld; rfc1661 3.7), for the peer to solicit again.
func (s *lnsSession) NarrowDhcpv6(cause journalv1.TerminateCause, what string) {
	if _, err := s.fctx.Reinstall(s.key, cause); err != nil {
		s.f.c.sample.Error("l2tp: "+what+" narrow failed", "key", s.key, "error", err)
	}
}

// PeerTerminated is the peer's Terminate-Request, which the link
// acked. Nothing ends here. The session's goodbye is the call's CDN,
// and a LAC that hears it takes the link down under the client; sent
// behind the Terminate-Ack it can reach the client first, which then
// never reads the Ack. rfc1661 4.1 gives the Opened state "tld,zrc,sta"
// and Stopping for this event, and 4.4 says of Zero-Restart-Count:
// "This action enables the FSA to pause before proceeding to the
// desired final state, allowing traffic to be processed by the peer."
// 3.7: the receiver of a Terminate-Request "MUST NOT disconnect until
// at least one Restart time has passed after sending a
// Terminate-Ack". The link's
// timer finishes the layer one Restart time later and Finished ends
// the session then, as the peer's own request (L2TP-RAD-46).
func (s *lnsSession) PeerTerminated(time.Time) {
	s.peerAsked = true
}

// Finished is This-Layer-Finished of LCP: the link is done, with the
// cause whoever closed it set. When nobody did, it is the peer's own
// request after its Terminate-Request (PeerTerminated), and Lost
// Carrier when the peer simply stopped answering. From the timer the
// ending is deferred until the session's mutex is released.
func (s *lnsSession) Finished() {
	cause := s.link.CloseCause()
	if cause == journalv1.TerminateCause_TERMINATE_CAUSE_UNSPECIFIED {
		cause = journalv1.TerminateCause_TERMINATE_CAUSE_LOST_CARRIER
		if s.peerAsked {
			cause = journalv1.TerminateCause_TERMINATE_CAUSE_USER_REQUEST
		}
	}
	if s.fctx == nil {
		s.closeCause, s.endPending = cause, true
		return
	}
	s.f.end(s, cause)
}

// end runs a session's ending on the frame path, under the key's
// serialization and the session's mutex: retire, then the one routine
// through the frame.
func (f *LNS) end(s *lnsSession, cause journalv1.TerminateCause) {
	if !f.retire(s, cause) {
		return
	}
	if err := s.fctx.Terminate(s.key, cause); err != nil {
		f.c.sample.Error("l2tp: terminate failed", "key", s.key, "error", err)
	}
}

// retire takes a session out of the table and, for one the core does
// not hold, ends its call itself: the CDN of row S25 for the cause,
// and the entity the component applied at the ICCN deleted with the
// call (ADR 0087 point 1: "A session that ends before Commit is
// deleted by the component with its call"). An installed session's CDN
// is Ending's. Reports whether the one routine must run: for an
// installed session, and for an admitted one, whose lease and
// admission it releases. Caller holds the session's mutex and runs
// the routine itself, outside the mutex when it comes from the timer.
func (f *LNS) retire(s *lnsSession, cause journalv1.TerminateCause) bool {
	f.mu.Lock()
	delete(f.sessions, s.entity)
	f.mu.Unlock()
	if !s.installed {
		f.c.endCall(s.key, cause, true)
		f.c.log.Info("l2tp: session ended", "key", s.key, "cause", cause.String(), "reason", s.link.Reason(), "installed", false)
	}
	return s.installed || s.admitted
}

// ended is the far end ending the call, or its tunnel going under it
// (rows N8, N10, R2, R5; ADR 0071 point 5): the session ends through
// the one routine with the cause the tunnel side read, and no CDN
// answers (design reading 18: the component has forgotten the call, so
// the Ending's endCall finds none). It reports whether the routine ran
// to its end, which deleted the entity, for a session the core held or
// an admission in flight alike; a link not yet admitted has nothing
// with the core and its entity is the component's to delete.
func (f *LNS) ended(key string, e callEnd) bool {
	id := pipeline.SessionID(key)
	f.mu.Lock()
	s := f.sessions[id]
	delete(f.sessions, id)
	f.mu.Unlock()
	if s != nil {
		s.mu.Lock()
		installed, admitted := s.installed, s.admitted
		s.mu.Unlock()
		if !installed {
			f.c.log.Info("l2tp: session ended", "key", key, "cause", e.cause.String(), "reason", "call ended by: "+enderNames[e.by], "installed", false)
		}
		if !installed && !admitted {
			return false
		}
	}
	if err := f.c.core.Terminate(key, e.cause); err != nil {
		f.c.log.Error("l2tp: session not ended with its call", "key", key, "error", err)
		return false
	}
	return true
}

// Ending is the goodbye of an installed session, once per ending after
// the deletions (design step 7; L2TP-116, L2TP-169): the CDN, with the
// Result Code of row S25 for the cause. No rfc3145 AVP rides it yet
// (vbng #563). A call the far end ended is no longer held, and nothing
// is sent for it.
func (f *LNS) Ending(sc *journalv1.SessionContext, cause journalv1.TerminateCause) {
	key := sc.GetSubscriberKey()
	f.mu.Lock()
	delete(f.sessions, pipeline.SessionID(key))
	f.mu.Unlock()
	f.c.endCall(key, cause, false)
	f.c.log.Info("l2tp: session ended", "key", key, "cause", cause.String(), "installed", true)
}

// LinkMTU is the peer's acknowledged MRU, the largest IP packet the
// PPP link carries and what the core derives the MSS clamp from (ADR
// 0043 point 4), read from the record as Entity's ppp_mtu is.
func (f *LNS) LinkMTU(sc *journalv1.SessionContext) uint32 {
	return sc.GetPpp().GetPeerMru()
}

// LinkHeld is true: an LNS session is the authenticated PPP link and
// stands with no address bound (rfc1661 3.7; ADR 0040's amendment of
// 2026-12-06). It ends by LCP, the call, the tunnel or the session's
// timers.
func (f *LNS) LinkHeld(*journalv1.SessionContext) bool { return true }

// Narrowed drops the in-band DHCPv6 evidence of a record whose IA_NA
// and IA_PD are gone: released, declined, expired, or taken with
// IPv6CP (releaseIPv6).
func (f *LNS) Narrowed(sc *journalv1.SessionContext) bool { return dhcpv6.TrimEvidence(sc) }

// Entity is the L2tpSession the core installs at Commit (ADR 0087
// point 1): the entity the component applied at the ICCN, under the
// same id, now with the addressing, the services, the peer's MRU as
// the PPP MTU and the LCP echo offload with both magics (L2TP-TR-8,
// L2TP-TR-21, L2TP-TR-22; TR-459 R-27, R-106, R-107: per session,
// disabled when the profile says echo-interval 0). send_sequence is
// what the ICCN required (L2TP-83, L2TP-109). Built from the record
// alone, so a restored CP re-asserts the same entity.
func (f *LNS) Entity(sc *journalv1.SessionContext, common pipeline.EntityCommon) *upv1.Entity {
	pe, ev := sc.GetPpp(), sc.GetL2Tp()
	e := &upv1.L2TpSession{
		Id:             common.ID,
		TunnelId:       ev.GetTunnelId(),
		LocalSessionId: ev.GetLocalSessionId(),
		PeerSessionId:  ev.GetPeerSessionId(),
		AcId:           common.Circuit,
		SrgId:          common.SrgID,
		PppMtu:         pe.GetPeerMru(),
		SendSequence:   ev.GetSendSequence(),
		Addressing:     common.Addressing,
		Services:       common.Services,
		LcpEchoOffload: &upv1.LcpEchoOffload{
			Enabled:         pe.GetEchoIntervalSeconds() > 0,
			IntervalSeconds: pe.GetEchoIntervalSeconds(),
			MaxMissed:       pe.GetEchoMisses(),
			TxMagic:         pe.GetLocalMagic(),
			RxMagic:         pe.GetPeerMagic(),
		},
	}
	// The IPv6 half: the peer's link-local from its identifier as the
	// next hop, of the delegated prefix too, and the link's RA from the
	// profile the record names with the bound SLAAC prefix when there
	// is one (ADR 0087 point 6: the UP sends it).
	if pe.GetIpv6CpOpened() && common.Addressing != nil {
		if peer, err := hex.DecodeString(pe.GetPeerInterfaceId()); err == nil && len(peer) == interfaceIDLen {
			ll := make(net.IP, 16)
			ll[0], ll[1] = 0xfe, 0x80
			copy(ll[8:], peer)
			common.Addressing.Ipv6NextHop = ll.String()
		}
		v := f.c.current()
		if v6 := v.profiles[pe.GetProfile()].ipv6; v6 != nil && v6.Enabled {
			e.Ipv6Ra = linkRA(v6, v.tunnelGroups[sc.GetCircuit()].ipv6Pool, sc.GetAaaAddressing(), common.Addressing.GetSlaacPrefix())
		}
	}
	return &upv1.Entity{Kind: &upv1.Entity_L2TpSession{L2TpSession: e}}
}

// linkRA is the link's RA parameters for the entity, from the
// profile's RA leaves as the pppoe frontend renders its own (ADR 0041
// amendment points 1 and 2). rfc4861 6.2.3: the M and O flags are "the
// interface's configured AdvManagedFlag and AdvOtherConfigFlag", and
// they say what the session's DHCPv6 serves (ADR 0087 point 23,
// L2TP-V6-9), the pppoe rule: O always, M exactly when the session
// has an IA_NA source, which is the subscriber profile's ipv6-pool
// (ipv6Pool), an address or a pool from AAA, or the upstream server
// of a profile that relays or proxies (ADR 0106). The bound SLAAC prefix
// is the one Prefix Information option with A=1, L=0 and the profile's
// lifetimes; a session with no SLAAC source advertises none.
func linkRA(c *ipv6Leaves, ipv6Pool bool, aaa *journalv1.AaaAddressing, slaacPrefix string) *upv1.Ipv6Ra {
	lifetime := 3 * uint32(c.RaInterval)
	if c.RouterLifetime != nil {
		lifetime = uint32(*c.RouterLifetime)
	}
	ra := &upv1.Ipv6Ra{
		MaxIntervalSeconds:    uint32(c.RaInterval),
		RouterLifetimeSeconds: lifetime,
		HopLimit:              uint32(c.HopLimit),
		Mtu:                   c.MTU,
		Managed:               ipv6Pool || c.Relaying() || aaa.GetIpv6Address() != "" || aaa.GetIpv6Pool() != "",
		Other:                 true,
		DnsServers:            append([]string(nil), c.DNSServer...),
		DnsSearch:             append([]string(nil), c.DNSSearch...),
	}
	if slaacPrefix != "" {
		ra.Prefixes = []*upv1.Ipv6RaPrefix{{Prefix: slaacPrefix, OnLink: false, Autonomous: true,
			ValidLifetimeSeconds: c.ValidLifetime, PreferredLifetimeSeconds: c.PreferredLifetime}}
		ra.MaxIntervalSeconds = dhcpv6.AdvertiseInterval(c.RaInterval, c.PreferredLifetime)
	}
	return ra
}

// tick is the frontend's timer: every session's Restart timers and
// authentication retry, and the wait of a link that is opened by its
// first frame. An ending a timer decides runs after the session's
// mutex is released: the ending takes the key lock, which a frame path
// may hold while it waits for the mutex. A session whose frame path
// holds its mutex is skipped until the next tick, as the pppoe
// frontend's timer skips one.
func (f *LNS) tick(now time.Time) {
	f.mu.Lock()
	sessions := make([]*lnsSession, 0, len(f.sessions))
	for _, s := range f.sessions {
		sessions = append(sessions, s)
	}
	f.mu.Unlock()
	for _, s := range sessions {
		if !s.mu.TryLock() {
			continue
		}
		s.at = now
		switch {
		case s.opened:
			s.link.Tick(now)
		case !now.Before(s.openBy):
			// The peer never spoke (established).
			f.c.drop("refused: no frame before the link opened")
			s.closeCause, s.endPending = journalv1.TerminateCause_TERMINATE_CAUSE_LOST_CARRIER, true
		}
		pending, cause := s.endPending, s.closeCause
		s.endPending = false
		terminate := pending && f.retire(s, cause)
		s.mu.Unlock()
		if terminate {
			if err := f.c.core.Terminate(s.key, cause); err != nil {
				f.c.sample.Error("l2tp: terminate failed", "key", s.key, "error", err)
			}
		}
	}
}

// Run drives the timer until ctx ends, once a second: finer than the
// Restart timer a profile admits (1 s minimum).
func (f *LNS) Run(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			f.tick(f.c.clock())
		}
	}
}
