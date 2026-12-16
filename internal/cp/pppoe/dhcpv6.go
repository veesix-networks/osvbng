// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pppoe

import (
	"time"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// DHCPv6 in-band over the PPP link (rfc5072 Appendix A; research/
// pppoe.md PP-105; design/pppoe-and-radius.md "In-band DHCPv6"): the
// UP punts a session frame of protocol 0x0057 whose datagram is UDP to
// port 547 (every other IPv6 datagram is the UP's) and the frontend
// hands it to the step 6 engine's in-band server, which every frontend
// that carries PPP shares (dhcpv6.ServePPP; ADR 0040 point 1: the
// engine is frontend-neutral). What is this frontend's is below: the
// session's facts for the server, and its Commit and its narrow.

// ipv6Datagram handles one punted IPv6 datagram of an installed or
// admitted session, which the link hands over with IPv6CP Opened only
// (rfc5072 sec 2, PP-89). Caller holds the key's serialization and the
// session's mutex.
func (f *Frontend) ipv6Datagram(s *pppSession, info []byte, now time.Time) {
	adm := s.admission()
	if adm == nil { // covskip: an Opened IPv6CP implies the install, whose admission the core holds (session.go admit, frontend.go rebuild)
		f.drop("dhcpv6 dropped: session has no admission")
		return
	}
	f.engine6.ServePPP(now, info, f.link6(s, adm), s)
}

// SetTransactions gives the frontend the PPP relay's records (ADR 0106
// point 4), shared with every other frontend that carries PPP. Without
// them a profile under RELAY or PROXY forwards nothing and counts it.
// Set before the first frame.
func (f *Frontend) SetTransactions(tx *dhcpv6.Transactions) { f.engine6.Tx = tx }

// link6 is the session's facts for the in-band server and the relay
// (dhcpv6.PPPLink): its key and binding, the peer's link-local, the
// profile's delivery, and under RELAY and PROXY the circuit's gateway,
// the PPPoE client's MAC (rfc6939 5: the link-layer source of the
// frame the message came in) and the two formats rendered with the
// session's own values (ADR 0106 point 2). Caller holds the session's
// mutex with s.fctx set.
func (f *Frontend) link6(s *pppSession, adm *pipeline.Admission) dhcpv6.PPPLink {
	v6 := s.d.ipv6
	l := dhcpv6.PPPLink{
		Log: f.log, Sample: f.sample,
		Key: s.key, Circuit: s.acID, SubscriberProfile: s.trig.SubscriberProfile, Profile: s.d.profile,
		Peer: s.link.PeerLinkLocal(), Delivery: v6.v6,
		Admission: adm, Allocator: s.fctx.Allocator(),
	}
	if v6.relay.Relaying() {
		vars := dhcpv6.RelayVars{Circuit: s.acID, Port: s.d.port, MAC: s.macS, SVLAN: adm.OuterVlan, CVLAN: adm.InnerVlan}
		l.Mode, l.Access = v6.relay.Mode, f.AccessProtocol()
		l.RelayGateway, l.NetworkInstance = v6.gateway6, v6.instance
		l.ClientMAC = s.mac
		l.RemoteID, l.SubscriberID = dhcpv6.RenderRelay(v6.relay.RemoteID, vars), dhcpv6.RenderRelay(v6.relay.SubscriberID, vars)
		l.Route = s.fctx.Route
	}
	return l
}

// TakeReply takes a server's Relay-reply redirected from the core side
// when it answers a message this frontend relayed from one of its
// sessions (pipeline.ReplyTaker; ADR 0106 points 3 and 4): the session
// by the record's key, under the key's serialization and the session's
// mutex, then the PPP relay's server-to-client rules with the session's
// facts. A reply for a session this table does not hold (it ended, or
// the CP restarted between the forward and the reply) is dropped and
// counted: a session is rebuilt by a frame of its own, which carries
// its circuit, and the client's retransmission is one.
func (f *Frontend) TakeReply(fctx *pipeline.FrameContext) bool {
	return f.engine6.UpstreamPPP(f.now(), fctx.Payload(), f.AccessProtocol(), func(key string, serve func(dhcpv6.PPPLink, dhcpv6.PPPSession)) {
		err := fctx.Serialize(key, func() {
			// Stage 2b for a reply from the core side: the session's own
			// group, whose active member the reply leaves through.
			if !f.placeSession(fctx, key) {
				return
			}
			f.mu.Lock()
			s := f.sessions[key]
			f.mu.Unlock()
			if s == nil {
				f.drop("dhcpv6 relay dropped: reply for no session")
				return
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			s.fctx, s.at = fctx, f.now()
			defer func() { s.fctx = nil }()
			adm := s.admission()
			if adm == nil || !s.link.IPv6Opened() {
				f.drop("dhcpv6 relay dropped: reply for a link without ipv6")
				return
			}
			serve(f.link6(s, adm), s)
		})
		if err != nil {
			f.drop("refused: lock")
		}
	})
}

// BindDhcpv6 is the DHCPv6 arm of the context beside the pppoe arm at
// a Reply that binds an IA (dhcpv6.PPPSession): the session committed
// with the binding and the evidence written by this Commit alone, so a
// Commit that fails leaves no evidence of a binding that was never
// announced for a later one to write (vbng #601).
func (s *pppSession) BindDhcpv6(ev *journalv1.Dhcpv6Evidence, bind pipeline.Binding) bool {
	fill := func(sc *journalv1.SessionContext) {
		s.fill(sc)
		sc.Dhcpv6 = ev
	}
	if err := s.fctx.Commit(s.adm, bind, fill); err != nil {
		// RS-2: nothing is announced that the journal does not hold;
		// the arms are bound but not installed, the client
		// retransmits.
		s.fe.count("install-failures")
		s.fe.sample.Error("pppoe session re-assert failed", "key", s.key, "err", err)
		return false
	}
	s.installed = true
	return true
}

// NarrowDhcpv6 narrows the session after a Release or a Decline (ADR
// 0040 point 2's Reinstall): the link and its other arms stay, and the
// link stays when the arm was its last (LinkHeld; rfc1661 3.7), for
// the peer to solicit again.
func (s *pppSession) NarrowDhcpv6(cause journalv1.TerminateCause, what string) {
	if _, err := s.fctx.Reinstall(s.key, cause); err != nil {
		s.fe.sample.Error(what+" narrow failed", "key", s.key, "err", err)
	}
}

// admission is the session's Admission: the one the Authenticate stage
// produced, or the installed session's captured decisions after a
// rebuild (FrameContext.Admitted), nil for a session the core does not
// know.
func (s *pppSession) admission() *pipeline.Admission {
	if s.adm != nil {
		return s.adm
	}
	if a, ok := s.fctx.Admitted(s.key); ok {
		s.adm = a
	}
	return s.adm
}
