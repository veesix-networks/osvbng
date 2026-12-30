// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package ppp is the PPP engine every PPP-carrying frontend uses (ADR
// 0072; context/design/l2tp.md "internal/cp/ppp"; research/pppoe.md):
// the rfc1661 automaton, LCP, PAP and CHAP as the authenticator, IPCP
// and IPv6CP with their option codecs, and the ppp-config and ppp-ipv6
// YANG groupings (module.go). It knows no transport: it takes and
// emits frames that begin at the PPP Protocol field, and what differs
// per transport arrives as Inputs when a Link is made. Everything
// subscriber-generic (the Authenticate stage, the addresses, the
// install) is the frontend's call into the pipeline, reached through
// Host; a frontend is never imported here (internal/arch).
//
// Resilience contract (rule 10): a Link is CP memory derived from the
// session-context record (RS-7). It holds nothing per member of a
// group; what a restored or promoted CP needs is State, which the
// frontend keeps on the record and hands to Restore.
package ppp

import (
	"encoding/hex"
	"net"
	"time"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// phase is the PPP link phase of rfc1661 3.2 to 3.7 as a Link walks
// it: Link Establishment (LCP), Authentication (PAP or CHAP),
// Network-Layer Protocol (IPCP and IPv6CP side by side, rfc7084
// WLL-3). Link Dead is the Link not existing and Link Termination is
// the frontend's: once LCP finishes, the frontend drops the Link and
// only its own goodbye remains.
type phase uint8

const (
	phaseEstablish phase = iota
	phaseAuthenticate
	phaseNetwork
)

// Config is the operator's PPP leaves, the ppp-config grouping as a
// frontend's profile carries it (ADR 0072 point 4), captured when the
// link is made and never re-read.
type Config struct {
	// Authentication is the leaf's identity by its bare name:
	// CHAP_THEN_PAP, CHAP_ONLY, PAP_ONLY or NONE.
	Authentication string
	// The echo offload's interval and misses (TR-459 R-27, R-28). The
	// engine generates no Echo-Request; the frontend puts these on the
	// entity for the UP.
	EchoInterval uint32
	EchoMisses   uint32
	// The Restart timer and the three counters of rfc1661 4.6.
	RestartTimer time.Duration
	MaxConfigure int
	MaxTerminate int
	MaxFailure   int
}

// Leaves is the ppp-config grouping as plain JSON decodes it from the
// running tree (defaults materialised, the identityref as a bare
// name). A frontend embeds it in the struct it decodes its own profile
// into.
type Leaves struct {
	Authentication string `json:"authentication"`
	EchoInterval   uint32 `json:"echo-interval"`
	EchoMisses     uint32 `json:"echo-misses"`
	RestartTimer   uint32 `json:"restart-timer"`
	MaxConfigure   uint32 `json:"max-configure"`
	MaxTerminate   uint32 `json:"max-terminate"`
	MaxFailure     uint32 `json:"max-failure"`
}

// Config renders the leaves as the engine takes them.
func (l Leaves) Config() Config {
	return Config{
		Authentication: l.Authentication,
		EchoInterval:   l.EchoInterval,
		EchoMisses:     l.EchoMisses,
		RestartTimer:   time.Duration(l.RestartTimer) * time.Second,
		MaxConfigure:   int(l.MaxConfigure),
		MaxTerminate:   int(l.MaxTerminate),
		MaxFailure:     int(l.MaxFailure),
	}
}

// Inputs is what differs per transport, given when a link is made (ADR
// 0072 point 3).
type Inputs struct {
	// MRUCeiling is the largest MRU either side may hold: rfc2516 sec
	// 7's 1492 or rfc4638's raised value for PPPoE. Ours is requested
	// at it and a peer's above it is Nak'd down to it.
	MRUCeiling uint16
	// Name is the Name field of our CHAP Challenge (rfc1994 4.1), the
	// operator's name for this end of the link.
	Name string
	// ReceivesCompressed is a transport whose far side of the PPP frame
	// takes rfc1662 3.2's compressed forms per packet (ADR 0079 point
	// 4). On such a link the peer's ACFC option is acknowledged (rfc1661
	// 6.6: the option says what the sender of it can receive, so the
	// Ack promises nothing of ours, and nothing we send is compressed;
	// ADR 0072 point 3), our own Configure-Request carries ACFC, since
	// we can receive such frames (6.6), until the peer Configure-Rejects
	// it, and a one octet Protocol field is read on receive whatever LCP
	// agreed (design/l2tp.md reading 10). PFC is neither requested nor
	// accepted all the same. False is PPPoE, where rfc2516 sec 7 bans
	// both and the dataplane reads the Protocol field at a fixed offset.
	ReceivesCompressed bool
	// PeerSpeaksFirst is a transport whose peer may not yet hear us
	// when it comes up (ADR 0146). On PPPoE a host whose PPP runs in its
	// kernel discards session frames from the PADS until it has
	// connected its session socket, so a Configure-Request sent with the
	// PADS is lost and the link waits one Restart time for the resend.
	// LCP's Up event (rfc1661 4.3: the lower layer is ready to carry
	// packets) is then the peer's first frame, which proves it listens,
	// or one Restart time after Open for a peer that waits for us. False
	// is a transport that is ready when it exists: Up at Open.
	PeerSpeaksFirst bool
	// Proxy is another end's record of this link, handed over with it
	// (ADR 0077 point 1), nil when there is none. AdoptLCP and
	// AdoptAuthentication are the operator's word on each half (point
	// 6): Open takes a half over when it is asked to and the record is
	// acceptable (points 7 and 8, Link.adopt) and negotiates it from
	// the start otherwise. Authentication is never adopted over an LCP
	// that was not: a renegotiated LCP voids the authentication that
	// ran under the old one (point 6).
	Proxy               *Record
	AdoptLCP            bool
	AdoptAuthentication bool
}

// IPv4 is what IPCP is opened with: our address, which the peer learns
// as its next hop (research/pppoe.md, IPCP addressing), the peer's
// address as the Address stage bound it, and the DNS servers of the
// pool or the user (rfc1877 1.1, 1.3), none when the profile has none
// (rule 8a).
type IPv4 struct {
	Local net.IP
	Peer  net.IP
	DNS   []net.IP
}

// IPv6 is what IPv6CP is opened with: our link-local, whose low 64
// bits are our Interface-Identifier (rfc5072 4.1), the identifier the
// Accept names for the peer when it names one (rfc3162 2.2, PP-107),
// and the peer's MAC, which the suggestion is formed from otherwise. A
// link whose peer has no MAC leaves it nil and the suggestion is
// random (ADR 0087 point 5).
type IPv6 struct {
	LinkLocal   net.IP
	InterfaceID []byte
	PeerMAC     net.HardwareAddr
}

// State is what a link negotiated, as the frontend keeps it on the
// session-context record and as Restore takes it back (ADR 0032 point
// 1, PP-97): both MRUs, both Magic-Numbers (ours zero when the peer
// rejected the option), the authentication protocol and its outcome
// as the session state enumerations spell them, and both
// Interface-Identifiers in hex, empty while IPv6CP has none.
type State struct {
	LocalMRU               uint16
	PeerMRU                uint16
	LocalMagic             uint32
	PeerMagic              uint32
	AuthenticationProtocol string
	AuthenticationOutcome  string
	LocalInterfaceID       string
	PeerInterfaceID        string
}

// Host is the frontend's side of a link: the wire, the counters and
// the pipeline stages the PPP phases wait on. Every method is called
// from inside Receive, Tick or one of the Link's own verbs, on the
// caller's goroutine, so the frontend's locking is the Link's.
type Host interface {
	// Send puts one PPP packet on the wire toward the peer, in the
	// frontend's encapsulation.
	Send(protocol uint16, info []byte)
	// Count increments one counter of the frontend's statistics by its
	// leaf name, Drop one reason of its drops. A reason never embeds a
	// peer's value.
	Count(leaf string)
	Drop(reason string)
	// Authenticate runs the Authenticate stage with the credential the
	// Authentication phase produced, none under NONE (rfc1661 3.5). A
	// refusal is logged by the frontend, which knows the subscriber.
	Authenticate(peerID string, cred pipeline.Credentials) error
	// Network is the Network-Layer phase entered: the frontend asks
	// the Address stage and opens the NCPs it has addresses for
	// (OpenIPCP, OpenIPv6CP), or closes the link.
	Network(now time.Time)
	// InstallIPv4 and InstallIPv6 program the family before our
	// Configure-Ack leaves (TR-459 4.5.2.2, 4.5.18 step 11) and report
	// whether it is installed; false sends nothing, so the peer's
	// retransmit tries again.
	InstallIPv4() bool
	InstallIPv6() bool
	// IPCPFinished is This-Layer-Finished of IPCP, before the link
	// decides whether another NCP carries it: an address offered and
	// never bound goes back.
	IPCPFinished()
	// IPv6Refused is the IPv6 half closed for a reason of the peer's
	// making; the link stays up for IPv4.
	IPv6Refused(reason string)
	// IPv6CPDown is This-Layer-Down of IPv6CP (rfc1661 4.4).
	IPv6CPDown()
	// IPv6 is one IPv6 datagram received with IPv6CP Opened; the
	// frontend's in-band DHCPv6 is its only reader (PP-105).
	IPv6(info []byte, now time.Time)
	// PeerTerminated is the peer's Terminate-Request, acked (rfc1661
	// 5.5): the session ends as the peer's own request.
	PeerTerminated(now time.Time)
	// Finished is This-Layer-Finished of LCP: the link is done, with
	// CloseCause and Reason saying why.
	Finished()
}

// Link is one PPP link from the moment its transport is up until LCP
// finishes: the protocol layers and the phase. Not safe for concurrent
// use; the frontend serializes a link as it serializes its session.
type Link struct {
	host Host
	cfg  Config
	in   Inputs

	at    time.Time // the instant of the frame or tick being handled
	nextI uint8     // the next Identifier of our own packets

	phase phase
	lcp   *lcp
	auth  *auth
	ipcp  *ipcp
	// ipv6cp is nil until OpenIPv6CP: while it is, the peer's IPv6CP
	// draws a Protocol-Reject (rfc1661 5.7) and the link is IPv4-only.
	ipv6cp *ipv6cp

	// The cause the next This-Layer-Finished of LCP ends the session
	// with, set by whoever asked LCP to close and unset when the peer
	// simply stopped answering, and the reason for the log.
	closeCause journalv1.TerminateCause
	reason     string

	// upAt is when LCP's Up event is due on a link whose peer speaks
	// first and has not spoken yet (Inputs.PeerSpeaksFirst); zero once
	// LCP is up, and on every other link.
	upAt time.Time

	// What Open took over from Inputs.Proxy, for Adopted.
	adoptedLCP  bool
	adoptedAuth bool
}

// New makes a link in Link Establishment with nothing sent; Open
// starts it.
func New(host Host, cfg Config, in Inputs) *Link {
	l := &Link{host: host, cfg: cfg, in: in}
	l.lcp, l.auth, l.ipcp = newLCP(l), &auth{s: l}, newIPCP(l)
	return l
}

// Restore makes a link as its record left it (RS-7: memory is derived;
// ADR 0032 point 1): LCP Opened with both MRUs and both magics, the
// authentication outcome kept so a repeated request draws the same
// code, the Network-Layer phase, IPCP Opened when the record says so
// and IPv6CP Opened with both identifiers when v6 is given. Nothing is
// renegotiated.
func Restore(host Host, cfg Config, in Inputs, st State, v4 IPv4, v4Opened bool, v6 *IPv6) *Link {
	l := New(host, cfg, in)
	l.phase = phaseNetwork
	l.lcp.a.state = stOpened
	l.lcp.localMRU, l.lcp.peerMRU = st.LocalMRU, st.PeerMRU
	l.lcp.localMagic, l.lcp.magicRejected = st.LocalMagic, st.LocalMagic == 0
	l.lcp.peerMagic = st.PeerMagic
	switch st.AuthenticationProtocol {
	case "PAP":
		l.lcp.authAgreed, l.auth.proto, l.auth.replyCode = protoPAP, protoPAP, papAck
	case "CHAP":
		l.lcp.authAgreed, l.auth.proto, l.auth.replyCode = protoCHAP, protoCHAP, chapSuccess
	}
	l.auth.outcome = st.AuthenticationOutcome
	l.ipcp.v4 = v4
	if v4Opened {
		l.ipcp.a.state = stOpened
	}
	if v6 != nil {
		peer, err := hex.DecodeString(st.PeerInterfaceID)
		if err == nil && len(peer) == ipv6cpIDLen {
			l.ipv6cp = newIPv6CP(l, *v6)
			copy(l.ipv6cp.peer[:], peer)
			l.ipv6cp.peerSet, l.ipv6cp.a.state = true, stOpened
		}
	}
	return l
}

// Open brings the link up under LCP: the transport is there, so the
// first Configure-Request leaves (rfc1661 3.4), unless the link was
// handed over with a record that is adopted. On a transport whose peer
// speaks first the link is opened and LCP waits in Starting for its
// lower layer (4.2: "a lower layer Up event is still pending"), which
// lowerUp reports.
func (l *Link) Open(now time.Time) {
	l.at = now
	if l.adopt(now) {
		return
	}
	l.lcp.a.handle(evOpen, now)
	if l.in.PeerSpeaksFirst {
		l.upAt = now.Add(l.cfg.RestartTimer)
		return
	}
	l.lcp.a.handle(evUp, now)
}

// lowerUp is LCP's Up event on a link that waited for it (ADR 0146):
// from Receive at the peer's first frame, before the frame is handled,
// so our Configure-Request leaves ahead of the answer to the peer's;
// from Tick one Restart time after Open, for a peer that sent nothing.
func (l *Link) lowerUp(now time.Time) {
	l.upAt = time.Time{}
	l.lcp.a.handle(evUp, now)
}

// adopt takes the link over from Inputs.Proxy where the operator asked
// for it and the record is acceptable (ADR 0077 point 7: ADOPT means
// adopt when acceptable), and reports whether LCP was taken, in which
// case nothing of LCP is sent and the link is past Link Establishment.
// With LCP adopted the Authentication phase is the record's when that
// was asked for too and the record holds the exchange of the protocol
// LCP agreed (point 8); otherwise it is our own, as it follows any
// This-Layer-Up of LCP: a fresh CHAP Challenge, or the Authenticate
// stage on the identity alone when LCP agreed no protocol. A record
// that carries no authentication (rfc2661 4.4.5: no Proxy Authen Type,
// the authentication phase restarts here) takes that same path.
func (l *Link) adopt(now time.Time) bool {
	p := l.in.Proxy
	if p == nil || !l.in.AdoptLCP || !l.lcp.adopt(p) {
		return false
	}
	l.adoptedLCP = true
	if l.proxyAuthentication(l.lcp.authAgreed) {
		l.adoptedAuth = true
		l.phase = phaseAuthenticate
		l.auth.adopt(p, now)
		return true
	}
	l.lcpUp()
	return true
}

// proxyAuthentication reports whether the Authentication phase of an
// adopted LCP that agreed a protocol would be the record's: asked for,
// and the record's exchange is of that protocol.
func (l *Link) proxyAuthentication(agreed uint16) bool {
	return l.in.AdoptAuthentication && agreed != 0 && l.in.Proxy.AuthenticationProtocol == agreed
}

// Adopted reports what Open did with Inputs.Proxy, for the frontend's
// evidence: whether LCP was taken from the record, and whether the
// authentication was. False is negotiated here, whether by the
// operator's word, for want of a record or because the record was not
// acceptable. An LCP that agreed no authentication has none to adopt.
func (l *Link) Adopted() (lcp, authentication bool) { return l.adoptedLCP, l.adoptedAuth }

// Receive handles one frame of the link, from its Protocol field
// (rfc1661 sec 2, 3.4 to 3.6): LCP always; PAP and CHAP in the
// Authentication phase and, for a repeated request, the Network-Layer
// phase; IPCP and IPv6CP in the Network-Layer phase only (rfc1332 sec
// 2, rfc5072 sec 3: earlier, silently discarded); IP never (the UP
// forwards it, and a punted datagram is discarded, 3.6); IPv6 to the
// frontend once IPv6CP is Opened; an unknown or malformed Protocol is
// Protocol-Rejected in LCP Opened (5.7). A one octet Protocol field is
// read on a link that receives compressed frames (split).
func (l *Link) Receive(frame []byte, now time.Time) {
	l.at = now
	if !l.upAt.IsZero() {
		l.lowerUp(now)
	}
	protocol, info, ok := split(frame, l.in.ReceivesCompressed)
	if !ok {
		l.host.Count("protocol-rejects")
		l.lcp.protocolReject(protocol, info)
		return
	}
	mru := int(l.lcp.agreedLocalMRU())
	switch protocol {
	case ProtoLCP:
		if p, ok := parseControl(info, mru); ok {
			l.lcp.receive(p, now)
		}
	case protoPAP:
		if p, ok := parseControl(info, mru); ok {
			l.auth.receivePAP(p, now)
		}
	case protoCHAP:
		if p, ok := parseControl(info, mru); ok {
			l.auth.receiveCHAP(p, now)
		}
	case protoIPCP:
		if l.phase != phaseNetwork {
			l.host.Drop("dropped: ipcp before the network phase")
			return
		}
		if p, ok := parseControl(info, mru); ok {
			l.ipcp.receive(p, now)
		}
	case protoIPV6CP:
		// rfc5072 sec 3: discarded before the Network-Layer phase; a
		// link whose IPv6 half is refused answers the peer's IPv6CP
		// with a Protocol-Reject (rfc1661 5.7, the protocol is not
		// available here) and stays IPv4-only.
		if l.phase != phaseNetwork {
			l.host.Drop("dropped: ipv6cp before the network phase")
			return
		}
		if l.ipv6cp == nil {
			l.host.Count("protocol-rejects")
			l.lcp.protocolReject(protocol, info)
			return
		}
		if p, ok := parseControl(info, mru); ok {
			l.ipv6cp.receive(p, now)
		}
	case protoIP:
		l.host.Drop("dropped: ip datagram")
	case ProtoIPv6:
		// rfc5072 sec 2: no IPv6 before IPv6CP is Opened (PP-89); the
		// datagram is discarded as rfc1661 3.6 discards a network-layer
		// packet whose NCP is not Opened.
		if !l.IPv6Opened() {
			l.host.Drop("dropped: ipv6 before ipv6cp opened")
			return
		}
		l.host.IPv6(info, now)
	default:
		l.host.Count("protocol-rejects")
		l.lcp.protocolReject(protocol, info)
	}
}

// Tick runs the link's timers: the Restart timer of every automaton
// and the authentication retry. What a timer decides reaches the
// frontend through Host as a frame's decision does.
func (l *Link) Tick(now time.Time) {
	l.at = now
	if !l.upAt.IsZero() && !now.Before(l.upAt) {
		l.lowerUp(now)
	}
	l.lcp.a.tick(now)
	l.ipcp.a.tick(now)
	if l.ipv6cp != nil {
		l.ipv6cp.a.tick(now)
	}
	l.auth.tick(now)
}

// Close asks LCP to close the link with the cause its finish will
// carry (rfc1661 4.3 Close: Terminate-Request until Terminate-Ack or
// Max-Terminate, then This-Layer-Finished, the one place the link ends
// from the automaton).
func (l *Link) Close(cause journalv1.TerminateCause, reason string, now time.Time) {
	l.closeCause, l.reason = cause, reason
	l.lcp.a.handle(evClose, now)
}

// CloseCause is the cause the link was closed with, unspecified when
// nobody closed it and the peer simply stopped answering.
func (l *Link) CloseCause() journalv1.TerminateCause { return l.closeCause }

// Reason is why the link was closed, for the frontend's log.
func (l *Link) Reason() string { return l.reason }

// OpenIPCP opens IPCP over the addresses given (rfc1332 sec 2).
func (l *Link) OpenIPCP(v4 IPv4, now time.Time) {
	l.ipcp.v4 = v4
	l.ipcp.a.handle(evOpen, now)
	l.ipcp.a.handle(evUp, now)
}

// OpenIPv6CP opens IPv6CP with our identifier (rfc5072 sec 3), from
// nothing: a layer an earlier call made is replaced.
func (l *Link) OpenIPv6CP(v6 IPv6, now time.Time) {
	l.ipv6cp = newIPv6CP(l, v6)
	l.ipv6cp.a.handle(evOpen, now)
	l.ipv6cp.a.handle(evUp, now)
}

// InNetwork reports the Network-Layer phase.
func (l *Link) InNetwork() bool { return l.phase == phaseNetwork }

// PeerMRU is the peer's acknowledged MRU, the 1500 default until it
// negotiates one (rfc1661 6.1).
func (l *Link) PeerMRU() uint16 { return l.lcp.peerMRU }

// IPv6Opened reports IPv6CP Opened.
func (l *Link) IPv6Opened() bool { return l.ipv6cp != nil && l.ipv6cp.a.opened() }

// PeerLinkLocal is fe80:: plus the peer's identifier (rfc5072 sec 5),
// nil until IPv6CP acknowledged one.
func (l *Link) PeerLinkLocal() net.IP {
	if l.ipv6cp == nil {
		return nil
	}
	return l.ipv6cp.peerLinkLocal()
}

// State is what the link has negotiated so far.
func (l *Link) State() State {
	st := State{
		LocalMRU:               l.lcp.agreedLocalMRU(),
		PeerMRU:                l.lcp.peerMRU,
		LocalMagic:             l.lcp.txMagic(),
		PeerMagic:              l.lcp.peerMagic,
		AuthenticationProtocol: l.auth.name(),
		AuthenticationOutcome:  l.auth.outcome,
	}
	if l.ipv6cp != nil {
		st.LocalInterfaceID, st.PeerInterfaceID = l.ipv6cp.localHex(), l.ipv6cp.peerHex()
	}
	return st
}

// nextID is the next Identifier for a packet we originate (rfc1661
// 5.1, 5.5, 5.6, 5.7: changed whenever the content changes or a valid
// reply was received, and for every Code-Reject and Protocol-Reject).
func (l *Link) nextID() uint8 {
	l.nextI++
	return l.nextI
}

// automaton is one rfc1661 4.1 machine over a layer with the Restart
// timer and the counters of 4.6 from the profile, the same for LCP and
// every NCP.
func (l *Link) automaton(layer layer) automaton {
	return automaton{layer: layer, restartTimer: l.cfg.RestartTimer, maxConfigure: l.cfg.MaxConfigure, maxTerminate: l.cfg.MaxTerminate, maxFailure: l.cfg.MaxFailure}
}

// send puts one packet of ours on the wire.
func (l *Link) send(protocol uint16, info []byte) { l.host.Send(protocol, info) }

// authenticate runs the Authenticate stage with the credential the
// phase produced and records the acceptance (rfc1661 3.5: advancement
// MUST NOT occur until authentication completed).
func (l *Link) authenticate(peerID string, cred pipeline.Credentials) error {
	if err := l.host.Authenticate(peerID, cred); err != nil {
		// A host that held the reply and then refused holds nothing:
		// the refusal is answered.
		l.auth.held, l.auth.outcome = false, ""
		l.host.Drop("refused: authenticate")
		return err
	}
	l.auth.outcome = "ACCEPTED"
	return nil
}

// network enters the Network-Layer phase.
func (l *Link) network(now time.Time) {
	l.phase = phaseNetwork
	l.host.Network(now)
}

// lcpUp is This-Layer-Up of LCP (rfc1661 4.4): the Authentication
// phase begins (3.5), or under NONE the Authenticate stage runs on
// the identity alone and the Network-Layer phase begins.
func (l *Link) lcpUp() {
	now := l.at
	l.phase = phaseAuthenticate
	l.auth.start(now)
	// A link whose reply was held before LCP renegotiated asks nothing
	// again (auth.held): like a held PAP or CHAP link it waits out the
	// phase's bound.
	if l.lcp.authAgreed != 0 || l.auth.held {
		return
	}
	if err := l.authenticate("", pipeline.Credentials{}); err != nil {
		l.Close(journalv1.TerminateCause_TERMINATE_CAUSE_USER_ERROR, "admission refused", now)
		return
	}
	if l.auth.held {
		return
	}
	l.network(now)
}

// lcpDown is This-Layer-Down of LCP: the link returns to Link
// Establishment (3.4: a Configure-Request received in a later phase
// renegotiates) and the NCPs are told (4.4 tld triggers Down in the
// NCP).
func (l *Link) lcpDown() {
	l.phase = phaseEstablish
	l.ipcp.a.handle(evDown, l.at)
	if l.ipv6cp != nil {
		l.ipv6cp.a.handle(evDown, l.at)
	}
}

// ncpFinished is This-Layer-Finished of an NCP: the link closes when
// the other NCP is neither open nor opening (rfc1661 3.7 note: one NCP
// closing is not by itself a reason; a link with the other family
// forwarding stays up with that family), Lost Carrier. The finishing
// layer's own state is read by its caller, since the automaton runs
// the cell's actions before its transition.
func (l *Link) ncpFinished(which string, otherActive bool) {
	if otherActive {
		l.host.Count("ncp-finished")
		return
	}
	l.host.Drop("refused: " + which + " finished")
	l.Close(journalv1.TerminateCause_TERMINATE_CAUSE_LOST_CARRIER, which+" finished", l.at)
}
