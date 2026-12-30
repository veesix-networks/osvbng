// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pppoe

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/ppp"
)

// The IPv6 minimum link MTU (rfc8200 sec 5): a PPP link supporting
// IPv6 MUST allow an Information field at least this large (rfc5072
// sec 2, PP-90).
const ipv6MinMTU = 1280

// The octets of an IPv6CP Interface-Identifier (rfc5072 4.1), as the
// record's hex is read back for the entity's next hop.
const interfaceIDLen = 8

// pppSession is one PPPoE session from the PADS until its ending: the
// discovery evidence, the PPP link and the admission as far as it got.
// It is the link's ppp.Host: the PPPoE header on every send, rfc2516's
// policy as the link's inputs and the pipeline stages the PPP phases
// wait on (ADR 0072). Derived state (RS-7): the session-context record is the
// truth once the session is installed, and a session this table does
// not know is rebuilt from the record (rebuild in frontend.go).
// Guarded by mu; the frame path holds it under the key's serialization
// and the timer takes it alone, so an ending is never run under it
// (the pipeline's key lock would then be taken in both orders).
type pppSession struct {
	mu sync.Mutex
	fe *Frontend

	key  string
	acID string
	// line is where the peer is reached when no frame of its is being
	// answered: the circuit and the tags its PADR came with.
	line pipeline.Line
	// group is the resilience group the link was placed in at its
	// PADR (ADR 0065 point 3), fixed for the session's life: the
	// frontend's memory of it until the core's record holds it, what a
	// frame of the link is placed by and what a timer's packet is
	// injected through. "" for a circuit in no group.
	group string
	mac   net.HardwareAddr
	macS  string
	id    uint16
	d     delivery
	trig  pipeline.Trigger
	fctx  *pipeline.FrameContext // the frame being handled, nil between frames
	at    time.Time              // the instant of the frame or tick being handled

	// Discovery evidence (rfc2516 App A; rfc4679 3.3.1, 3.3.2).
	serviceName string
	hostUniq    []byte
	circuitID   string
	remoteID    string
	// discoveryTags are the PADR's tags as received, what the session
	// keeps of its request (ADR 0128): the access node says them once.
	discoveryTags []byte
	cookie        []byte
	maxPayload    uint16 // the PPP-Max-Payload echoed, zero when not (rfc4638 sec 4)
	lastPADS      []byte

	// The PPP link: LCP, the authentication, IPCP and IPv6CP (ADR
	// 0072).
	link *ppp.Link
	// Why the IPv6 half is refused (the profile serves no IPv6, the
	// port is in no group, a member lacks the capability, the peer's
	// MRU is below 1280): IPv6CP is then never opened on the link, the
	// peer's draws a Protocol-Reject (rfc1661 5.7) and the session is
	// IPv4-only, the reason counted once.
	ipv6Refused string

	// The admission as far as it got: admitted after the Authenticate
	// stage, installed once the core holds the session (the first
	// Commit that put its context on record, Frontend.commit, whether
	// or not its Apply was refused, or the handoff's: a session
	// handing off is installed with neither NCP); which NCPs the entity
	// was committed with (PP-106: the first NCP installs, the second
	// re-asserts).
	adm         *pipeline.Admission
	admitted    bool
	installed   bool
	v4Installed bool
	v6Installed bool
	// An ending the timer decided and its cause, run once the mutex is
	// released.
	endPending bool
	closeCause journalv1.TerminateCause
	// How the link ended, for the goodbye: the peer's PADT, the peer's
	// Terminate-Request we acked, or LCP's own Terminate-Requests sent
	// to their end (a Terminate-Ack or Max-Terminate).
	padtReceived    bool
	termReqReceived bool
	pppDone         bool
}

// inputs is rfc2516's policy as the link takes it (ADR 0072 point 3):
// the MRU ceiling, the cap of sec 7 raised by rfc4638 5.1 to min(tag,
// max-payload) only when the tag was echoed above 1492 (the interface
// MTU minus 8 term is the verifier's, which refuses a max-payload
// above it, verifyMaxPayload), and the AC-Name as the CHAP Name
// (research/pppoe.md, AC-Name).
func (s *pppSession) inputs() ppp.Inputs {
	// A host may not hear a session frame that follows the PADS at once
	// (ADR 0146), so LCP comes up at its first frame.
	in := ppp.Inputs{MRUCeiling: pppoeMRU, Name: s.d.acName, PeerSpeaksFirst: true}
	if s.maxPayload > pppoeMRU {
		in.MRUCeiling = min(s.maxPayload, s.d.maxPayload)
	}
	return in
}

// Send injects one PPP packet of the session toward the peer: through
// the frame's own UP while a frame is being handled, else by line and
// client MAC toward the circuit's active member (ADR 0029), which
// is what a timer-driven retransmit has, and what a frame that did not
// come from the session has: a server's reply redirected from the core
// side (ADR 0106 point 3), whose own arrival is an uplink.
func (s *pppSession) Send(protocol uint16, info []byte) {
	payload := BuildSession(s.id, protocol, info)
	var err error
	if s.fctx != nil && s.fctx.Trigger().Circuit.GetCoreInterface() == "" {
		err = s.fctx.ReplyAs(cpriv1.Protocol_PROTOCOL_PPPOE_SESSION, payload, s.macS)
	} else {
		err = s.fe.core.Inject(s.line, s.group, s.macS, cpriv1.Protocol_PROTOCOL_PPPOE_SESSION, payload)
	}
	if err != nil {
		s.fe.count("inject-failures")
		s.fe.sample.Error("pppoe inject failed", "key", s.key, "err", err)
	}
}

// evidence is what discovery and the Authentication phase said about
// the peer, for the username the policy builds (osvbng-aaa).
func (s *pppSession) evidence(peerID string) pipeline.Evidence {
	return pipeline.Evidence{CircuitID: s.circuitID, RemoteID: s.remoteID, PeerID: peerID}
}

// Count and Drop are the link's counters, the frontend's own.
func (s *pppSession) Count(leaf string)  { s.fe.count(leaf) }
func (s *pppSession) Drop(reason string) { s.fe.drop(reason) }

// Authenticate runs the Authenticate stage with the credential the
// link's Authentication phase produced (none under NONE). A refusal
// names its reason; the link answers the peer and closes.
func (s *pppSession) Authenticate(peerID string, cred pipeline.Credentials) error {
	adm, err := s.fctx.Admit(s.key, s.macS, s.evidence(peerID), cred)
	if err != nil {
		attrs := []any{"key", s.key}
		if cred.Protocol != "" {
			attrs = append(attrs, "peer_id", peerID)
		}
		s.fe.sample.Warn("pppoe admission refused", append(attrs, "err", err)...)
		return err
	}
	s.adm, s.admitted = adm, true
	if len(adm.Tunnels) > 0 {
		return s.handOff()
	}
	return nil
}

// handOff is the branch an admission with tunnel sets takes in place
// of the Address stage and the NCPs (ADR 0071 point 3, L2TP-RAD-34):
// the reply to the peer's authentication is held (ADR 0077 point 2),
// first, so the record the core commits reads the accepted outcome,
// and the session goes to the pipeline's handoff with the link's
// record for the provider (a ppp.Record by value). From here the
// session is handing off, which is the link holding its reply: it
// starts no NCP, ignores a repeated request and runs no authentication
// timer, and its fate arrives as HandedOff or Ending.
//
// A refusal (no provider for the answer's tunnel types, or a circuit
// the provider does not serve) is returned, so the link answers the
// peer as it answers a reject (rfc2868 3.1, L2TP-RAD-4); the core has
// ended the admission. A session the core could not install was not
// handed off and cannot be retried by the peer, whose repeated request
// a held link ignores: the link closes with a Terminate-Request and no
// verdict (L2TP-RAD-39: the credentials were not wrong), Lost Service
// as the Address stage's refusal after an accepted credential is
// (Network).
func (s *pppSession) handOff() error {
	s.link.HoldReply()
	err := s.fctx.HandOff(s.adm, s.link.Record(), s.fill)
	switch {
	case errors.Is(err, pipeline.ErrHandoffRefused):
		s.adm, s.admitted = nil, false
		s.fe.drop("refused: handoff")
		return err
	case err != nil:
		s.fe.count("install-failures")
		s.fe.sample.Error("pppoe session install failed", "key", s.key, "err", err)
		// The core may hold the session all the same (the record is
		// written before the entity is applied, RS-2), and then its
		// ending is the routine's and the goodbye Ending's, once.
		s.installed = s.fctx.Installed(s.key)
		s.link.Close(journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE, "handoff install: "+err.Error(), s.at)
		return nil
	}
	s.installed = true
	s.fe.count("sessions-installed")
	if s.fe.log.Enabled(context.Background(), slog.LevelDebug) {
		s.fe.log.Debug("pppoe session installed", "key", s.key, "handoff", "opened", "session_id", s.id, "first", true)
	}
	return nil
}

// Network is the Network-Layer phase entered: IPCP over the address the
// Address stage offers with zero instants (a PPP lease is held for
// the session's life and released only by the terminate routine,
// research/pppoe.md IPCP addressing), and IPv6CP beside it when the
// link serves IPv6 (PP-106; rfc7084 WLL-3 keeps the two independent).
// A pool the profile does not name refuses the session here (rule
// 8a), after the peer was told its credential was accepted, which is
// why the link closes with Terminate-Request rather than silence; an
// IPv4 pool missing on a profile that serves IPv6 leaves the session
// IPv6-only instead.
func (s *pppSession) Network(now time.Time) {
	req := pipeline.AddressRequest{Key: s.key, Circuit: s.acID, ClientIdentity: s.macS, SubscriberProfile: s.trig.SubscriberProfile,
		Address: s.adm.IPv4Address, Pool: s.adm.IPv4Pool, Netmask: s.adm.IPv4Netmask, DNS: s.adm.DNS}
	req.Addressing6(s.adm.AuthResult)
	v6 := s.ipv6Eligible()
	bind, err := s.fctx.Allocator().Offer(req, nil, time.Time{})
	switch {
	case err == nil:
		s.link.OpenIPCP(s.ipv4(bind), now)
	case v6:
		s.fe.drop("ipv4 refused: address")
		if s.fe.log.Enabled(context.Background(), slog.LevelDebug) {
			s.fe.log.Debug("pppoe session is ipv6-only, no ipv4 address", "key", s.key, "err", err)
		}
	default:
		s.fe.drop("refused: address")
		s.fe.sample.Warn("pppoe address refused", "key", s.key, "err", err)
		s.link.Close(journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE, "address stage: "+err.Error(), now)
		return
	}
	if v6 {
		s.openIPv6(req, now)
	}
}

// ipv4 is what IPCP negotiates with: our IP-Address, the circuit's
// unnumbered address the peer learns as its next hop (research/
// pppoe.md, IPCP addressing), and the binding the Address stage holds
// for the session with the pool's or the user's DNS servers.
func (s *pppSession) ipv4(bind pipeline.Binding) ppp.IPv4 {
	return ppp.IPv4{Local: s.d.local, Peer: bind.Address, DNS: bind.DNS}
}

// ipv6Eligible reports whether the link serves IPv6, recording the
// refusal otherwise: the profile's ipv6 enabled, the circuit's port in
// a resilience group (our identifier is the group's virtual MAC EUI-64,
// ADR 0041 amendment point 4), every member of the group advertising
// ipv6 forwarding and the ND offload (ADR 0040 point 11, rule 10), the
// peer's MRU at least 1280 (PP-90). The peer's IPv6CP then draws a
// Protocol-Reject (frontend.go sessionFrame).
func (s *pppSession) ipv6Eligible() bool {
	d := &s.d.ipv6
	switch {
	case !d.enabled:
		s.ipv6Refused = "profile " + s.d.profile + " serves no ipv6"
	case d.linkLocal == nil:
		s.ipv6Refused = "port " + s.d.port + " is in no resilience group"
	case s.link.PeerMRU() < ipv6MinMTU:
		s.ipv6Refused = fmt.Sprintf("peer mru %d below %d", s.link.PeerMRU(), ipv6MinMTU)
	default:
		// The associated members only, as the PADI gate (ADR 0040
		// point 11 as amended 2026-11-10): a member away was logged
		// and counted at the PADI, and it gets the session, both
		// halves, from its full sync when it returns.
		for _, up := range s.fctx.Members() {
			caps, ok := s.fctx.Capabilities(up)
			if !ok {
				continue
			}
			if !caps.GetIpv6() || !caps.GetNdOffload() {
				s.ipv6Refused = "ipv6 or nd offload not advertised by " + up
				break
			}
		}
	}
	if s.ipv6Refused != "" {
		// The drop's reason names no profile, port, peer value or UP
		// (the list stays the code's size); the log line carries them.
		s.fe.drop("refused ipv6: " + s.ipv6Reason())
		s.fe.sample.Warn("pppoe ipv6 half refused", "key", s.key, "reason", s.ipv6Refused)
		return false
	}
	return true
}

// ipv6Reason is the drop reason behind ipv6Refused: the same text with
// the deployment's names and values left out.
func (s *pppSession) ipv6Reason() string {
	switch {
	case !s.d.ipv6.enabled:
		return "profile serves no ipv6"
	case s.d.ipv6.linkLocal == nil:
		return "port is in no resilience group"
	case s.link.PeerMRU() < ipv6MinMTU:
		return "peer mru below 1280"
	}
	return "ipv6 or nd offload not advertised by a member"
}

// openIPv6 offers the SLAAC prefix, to be bound at the Configure-Ack
// (PP-99; a profile with no SLAAC source advertises no prefix, which is
// not a refusal, rfc7084 WAA-7), and opens IPv6CP (rfc5072 sec 3).
func (s *pppSession) openIPv6(req pipeline.AddressRequest, now time.Time) {
	if _, err := s.fctx.Allocator().OfferSLAAC(req, now.Add(s.d.ipv6.v6.OfferTimeout)); err != nil {
		s.ipv6Refused = "slaac: " + err.Error()
		s.fe.drop("refused ipv6: slaac")
		s.fe.sample.Warn("pppoe slaac prefix refused", "key", s.key, "err", err)
		return
	}
	s.link.OpenIPv6CP(ppp.IPv6{LinkLocal: s.d.ipv6.linkLocal, InterfaceID: s.adm.InterfaceID, PeerMAC: s.mac}, now)
}

// InstallIPv4 and InstallIPv6 are stage 6 for a family before the
// link's Configure-Ack leaves, once: a family already installed is not
// committed again by the peer's repeated request.
func (s *pppSession) InstallIPv4() bool { return s.v4Installed || s.fe.installV4(s) }
func (s *pppSession) InstallIPv6() bool { return s.v6Installed || s.fe.installV6(s) }

// IPCPFinished is IPCP finished without the network layer (the peer
// closed it, or never answered within Max-Configure): the address
// offered for IPCP with no release instant goes back to the pool when
// IPCP never opened (an IPv6-only peer).
func (s *pppSession) IPCPFinished() {
	if !s.v4Installed && s.fctx != nil {
		s.fctx.Allocator().ReleaseArm(s.key, pipeline.ArmIPv4)
	}
}

// IPv6Refused is the link's IPv6 half closed by what the peer sent.
func (s *pppSession) IPv6Refused(reason string) {
	s.fe.drop("refused ipv6: " + reason)
	s.fe.sample.Warn("pppoe ipv6 half refused", "key", s.key, "reason", reason)
}

// IPv6CPDown, IPv6 and Finished are the link's layer events the
// frontend acts on (frontend.go, dhcpv6.go).
func (s *pppSession) IPv6CPDown()                     { s.fe.ipv6Down(s) }
func (s *pppSession) IPv6(info []byte, now time.Time) { s.fe.ipv6Datagram(s, info, now) }
func (s *pppSession) Finished()                       { s.fe.lcpFinished(s) }

// PeerTerminated is the peer's Terminate-Request, which the link
// acked: the session ends through the one routine as the peer's own
// request, the PADT following one Restart time later from the closing
// set (rfc1661 3.7, rfc2516 5.5).
func (s *pppSession) PeerTerminated(now time.Time) {
	s.termReqReceived = true
	s.fe.end(s, journalv1.TerminateCause_TERMINATE_CAUSE_USER_REQUEST, now)
}

// fill is the pppoe module's arm of the session context (osvbng-pppoe,
// journal PppoeEvidence): what a restored CP needs to answer the peer
// and rebuild the entity without renegotiating (ADR 0032 point 1),
// the IPv6CP identifiers included (PP-97). The DHCPv6 arm is not
// written here: the Reply that binds an IA sets it in its own Commit
// (BindDhcpv6), the record keeps it from there and Narrowed drops it
// when the binding holds no DHCPv6 arm, so the session keeps no copy
// that could outlive the binding (vbng #601).
func (s *pppSession) fill(sc *journalv1.SessionContext) {
	sc.AccessProtocol = "PPPOE"
	st := s.link.State()
	pe := &journalv1.PppoeEvidence{
		Profile:                s.d.profile,
		SessionId:              uint32(s.id),
		ServiceName:            s.serviceName,
		HostUniq:               hex.EncodeToString(s.hostUniq),
		AgentCircuitId:         s.circuitID,
		AgentRemoteId:          s.remoteID,
		DiscoveryTags:          s.discoveryTags,
		LocalMru:               uint32(st.LocalMRU),
		PeerMru:                uint32(st.PeerMRU),
		LocalMagic:             st.LocalMagic,
		PeerMagic:              st.PeerMagic,
		AuthenticationProtocol: st.AuthenticationProtocol,
		AuthenticationOutcome:  st.AuthenticationOutcome,
		IpcpOpened:             s.v4Installed,
		EchoIntervalSeconds:    s.d.ppp.EchoInterval,
		EchoMisses:             s.d.ppp.EchoMisses,
	}
	// v6Installed is set under an IPv6CP the link holds, so both
	// identifiers are there.
	if s.v6Installed {
		pe.Ipv6CpOpened = true
		pe.LocalInterfaceId, pe.PeerInterfaceId = st.LocalInterfaceID, st.PeerInterfaceID
	}
	sc.Evidence = &journalv1.SessionContext_Pppoe{Pppoe: pe}
}

// linkRA is the PPP link's RA parameters for the entity (ADR 0041
// amendment points 1 and 2; PP-98, PP-102, PP-103): the profile's RA
// leaves as the access reconciler renders a circuit's, O always, M
// exactly when the session has an IA_NA source (the subscriber
// profile's ipv6-pool, Framed-IPv6-Address or Stateful-IPv6-Address-
// Pool) or its DHCPv6 is relayed or proxied, since the upstream is
// then the source and what the provider named is not read (ADR 0106
// point 6), and the bound SLAAC prefix as the one Prefix Information
// option with A=1, L=0 and the profile's lifetimes.
func linkRA(d *ipv6Delivery, aaa *journalv1.AaaAddressing, slaacPrefix string) *upv1.Ipv6Ra {
	lifetime := uint32(3 * d.raInterval)
	if d.routerLifetime != 0 {
		lifetime = uint32(d.routerLifetime)
	}
	ra := &upv1.Ipv6Ra{
		MaxIntervalSeconds:    uint32(d.raInterval),
		RouterLifetimeSeconds: lifetime,
		HopLimit:              uint32(d.hopLimit),
		Mtu:                   d.mtu,
		Managed:               d.ipv6Pool || d.relay.Relaying() || aaa.GetIpv6Address() != "" || aaa.GetIpv6Pool() != "",
		Other:                 true,
		DnsServers:            append([]string(nil), d.dnsServers...),
		DnsSearch:             append([]string(nil), d.dnsSearch...),
	}
	if slaacPrefix != "" {
		ra.Prefixes = []*upv1.Ipv6RaPrefix{{Prefix: slaacPrefix, OnLink: false, Autonomous: true,
			ValidLifetimeSeconds: d.v6.Valid, PreferredLifetimeSeconds: d.v6.Preferred}}
		ra.MaxIntervalSeconds = dhcpv6.AdvertiseInterval(d.raInterval, d.v6.Preferred)
	}
	return ra
}
