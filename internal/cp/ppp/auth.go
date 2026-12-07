// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ppp

import (
	"time"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The Authentication phase (rfc1661 3.5): PAP (rfc1334 sec 2) or CHAP
// with MD5 (rfc1994), whichever LCP agreed, as the authenticator only.
// The credential goes to the Authenticate stage's provider through the
// core's credentials arm, which verifies it against its own store
// (the local user's password, RADIUS at step 4); this layer only
// frames the exchange and answers the peer. A failed credential is
// answered with Nak or Failure and the link closes (rfc1334 2.2.2,
// rfc1994 4.2 SHOULD terminate); a repeated request or Response after
// the phase completed draws the same reply code (rfc1334 2.2.1 note,
// rfc1994 4.1 note), which v0 dropped (research/pppoe.md, defect 14).

const (
	papRequest = 1 // rfc1334 2.2.1
	papAck     = 2 // 2.2.2
	papNak     = 3 // 2.2.2

	chapChallenge = 1 // rfc1994 4.1
	chapResponse  = 2 // 4.1
	chapSuccess   = 3 // 4.2
	chapFailure   = 4 // 4.2

	// The Challenge Value we send: 16 octets, unique and unpredictable
	// (rfc1994 2.3).
	challengeLen = 16
)

type auth struct {
	s *Link // the link this layer belongs to
	// protoPAP, protoCHAP or zero under NONE, from what LCP agreed.
	proto uint16
	// The current Challenge (rfc1994 4.1: both change on every send)
	// and the retry on the Restart timer up to Max-Configure sends
	// (research/pppoe.md: the same two leaves as LCP; rfc1661 3.5 note:
	// never failed on silence alone, retransmitted first).
	challengeID uint8
	challenge   []byte
	sends       int
	nextAt      time.Time
	// PAP has no authenticator-side retransmit (the peer repeats its
	// request, rfc1334 2.2.1), so the phase is bounded by the same
	// time instead (rfc1661 4.5: a higher-level timeout).
	deadline time.Time
	// The outcome once the provider answered: ACCEPTED or REFUSED, and
	// the reply code and Identifier it was answered with, repeated for
	// a repeated request (rfc1334 2.2.1 note, rfc1994 4.1 note).
	outcome   string
	replyCode uint8
	// The credential the Authenticate stage was asked with, for the
	// link's Record (ADR 0077 point 1): the Peer-ID or Name, the PAP
	// Password or CHAP Response Value, and the Identifier of the
	// request that caused the reply (rfc1334 2.2.2, rfc1994 4.2), which
	// a held reply is sent with.
	peerName string
	response []byte
	replyID  uint8
	// held is the host's HoldReply: the credential was accepted and
	// the reply is kept back, so the phase neither answers nor
	// advances. It outlives a renegotiation of LCP (rfc1661 3.4): the
	// host gave the link's record away, so a second Authentication
	// phase asks the host nothing, answers nothing and ends on the
	// phase's own bound (tick), the link closing.
	held bool
}

// HoldReply is the host accepting the credential while keeping the
// link from advancing on it, called from inside Host.Authenticate
// before it returns nil: the Authenticate-Ack or Success is not sent,
// the Network-Layer phase is not entered (rfc1661 3.5: advancement
// only after authentication, which the host has not let the peer see
// complete), a repeated request or Response is ignored and the phase's
// timer does not run (ADR 0077 point 2). The outcome reads ACCEPTED
// from here, for the record the host writes before it returns. The
// link stays so until the host sends the reply (SendHeldReply) or
// closes the link, which sends a Terminate-Request and neither
// verdict. Under NONE there is no reply and only the advance is held.
func (l *Link) HoldReply() {
	l.auth.held, l.auth.outcome = true, "ACCEPTED"
}

// SendHeldReply sends the Authenticate-Ack or Success HoldReply kept
// back, with the Identifier of the request that caused it (rfc1334
// 2.2.2, rfc1994 4.2); nothing under NONE or on a link that holds
// none. The link does not advance: what follows the reply is the
// host's, which held it because the network layer is not this link's
// to run.
func (l *Link) SendHeldReply() {
	if a := l.auth; a.held && a.proto != 0 {
		a.reply(a.replyID)
	}
}

// reply answers the peer with the code the provider's answer chose.
// rfc1334 2.2.2: the Message is human readable and MUST NOT affect
// operation, so the Ack and Nak carry a zero Msg-Length; rfc1994 4.2:
// the Success and Failure Message is optional and is left out.
func (a *auth) reply(id uint8) {
	p := packet{code: a.replyCode, id: id}
	if a.proto == protoPAP {
		p.data = []byte{0}
	}
	a.s.send(a.proto, p.encode())
}

// name is the protocol as the pppoe-session-state enumeration spells
// it.
func (a *auth) name() string {
	switch a.proto {
	case protoPAP:
		return "PAP"
	case protoCHAP:
		return "CHAP"
	}
	return "NONE"
}

// start enters the phase after LCP opened: a CHAP Challenge leaves at
// once (rfc1994 4.1: the authenticator MUST transmit a Challenge),
// PAP waits for the peer's Authenticate-Request (rfc1334 2.2.1).
func (a *auth) start(now time.Time) {
	a.proto = a.s.lcp.authAgreed
	a.outcome = ""
	a.sends = 0
	a.deadline = now.Add(a.s.cfg.RestartTimer * time.Duration(a.s.cfg.MaxConfigure))
	if a.proto == protoCHAP {
		a.sendChallenge(now)
	}
}

// adopt runs the phase on the exchange another end already had with
// the peer (ADR 0077 point 8): the record's name, challenge, identifier
// and response go to the Authenticate stage as the subscriber's
// credentials, as if the peer had just sent them, and no packet is
// exchanged; the peer has its verdict from the end that asked it, or
// gets it when it repeats its request, which is answered from here on
// as after any completed phase (rfc1334 2.2.1 note, rfc1994 4.1 note).
// Accepted, the Network-Layer phase begins. Refused, the link closes
// as for any failed authentication, and LCP is not renegotiated for a
// second attempt: the peer would answer with the same credentials.
func (a *auth) adopt(p *Record, now time.Time) {
	a.proto, a.outcome = p.AuthenticationProtocol, ""
	a.peerName, a.response, a.replyID = p.Name, p.Response, p.Identifier
	a.replyCode = papAck
	cred := pipeline.Credentials{Protocol: "PAP", Password: string(p.Response)}
	if a.proto == protoCHAP {
		// rfc2661 4.4.5: the Proxy Authen ID is the Identifier the
		// Challenge carried, which the Response was computed over
		// (rfc1994 4.1).
		a.challengeID, a.challenge = p.Identifier, p.Challenge
		a.replyCode = chapSuccess
		cred = pipeline.Credentials{Protocol: "CHAP", ChapID: p.Identifier, ChapChallenge: p.Challenge, ChapResponse: p.Response}
	}
	if err := a.s.authenticate(p.Name, cred); err != nil {
		a.outcome = "REFUSED"
	}
	if a.held {
		return
	}
	a.finish(now)
}

// sendChallenge sends a fresh Challenge: a new Identifier and a new
// random Value every time (rfc1994 4.1), the frontend's name for this
// end as the Name (rfc1994 4.1 Name; for PPPoE the AC-Name,
// research/pppoe.md).
func (a *auth) sendChallenge(now time.Time) {
	a.challengeID = a.s.nextID()
	a.challenge = randomBytes(challengeLen)
	a.sends++
	a.nextAt = now.Add(a.s.cfg.RestartTimer)
	data := append([]byte{challengeLen}, a.challenge...)
	data = append(data, a.s.in.Name...)
	a.s.send(protoCHAP, packet{code: chapChallenge, id: a.challengeID, data: data}.encode())
}

// tick retries the Challenge on the Restart timer and gives the
// phase up after Max-Configure sends or the PAP bound, closing the
// link (rfc1661 3.5 note: proceed to Link Termination only after a
// number of attempts has been exceeded).
func (a *auth) tick(now time.Time) {
	if a.s.phase != phaseAuthenticate || a.outcome != "" {
		return
	}
	if a.proto == protoCHAP {
		if now.Before(a.nextAt) {
			return
		}
		if a.sends < a.s.cfg.MaxConfigure {
			a.sendChallenge(now)
			return
		}
	} else if now.Before(a.deadline) {
		return
	}
	a.s.host.Drop("refused: authentication timed out")
	a.s.Close(journalv1.TerminateCause_TERMINATE_CAUSE_LOST_CARRIER, "no authentication response", now)
}

// receivePAP handles a PAP packet (rfc1334 2.2): only an
// Authenticate-Request is the peer's to send; it is answered in the
// Authentication phase, repeated with the same code after it, and
// silently discarded in any other phase (2.2.1 note).
func (a *auth) receivePAP(p packet, now time.Time) {
	s := a.s
	if p.code != papRequest || a.proto != protoPAP || !a.inPhase() {
		return
	}
	// Peer-ID-Length, Peer-ID, Passwd-Length, Password (2.2.1).
	if len(p.data) < 1 {
		return
	}
	n := int(p.data[0])
	if len(p.data) < 1+n+1 {
		return
	}
	peerID := string(p.data[1 : 1+n])
	m := int(p.data[1+n])
	if len(p.data) < 2+n+m {
		return
	}
	password := string(p.data[2+n : 2+n+m])
	if a.held {
		// 2.2.1: the peer repeats its request until a reply arrives;
		// while the reply is held the repeat is ignored (ADR 0077 point
		// 2) and the reply stays that of the request that caused it.
		return
	}
	if a.outcome == "" {
		a.replyCode = papAck
		a.peerName, a.response, a.replyID = peerID, []byte(password), p.id
		if err := s.authenticate(peerID, pipeline.Credentials{Protocol: "PAP", Password: password}); err != nil {
			a.outcome, a.replyCode = "REFUSED", papNak
		}
		if a.held {
			return
		}
	}
	// 2.2.2: the Identifier copied from the request.
	a.reply(p.id)
	a.finish(now)
}

// receiveCHAP handles a CHAP packet (rfc1994 4.1, 4.2): only a
// Response is the peer's to send; one whose Identifier is not the
// current Challenge's is invalid and discarded; one in any phase but
// Authentication and Network is discarded; a repeated Response with
// the current Identifier draws the same code.
func (a *auth) receiveCHAP(p packet, now time.Time) {
	s := a.s
	// A Response repeated while the reply is held is ignored as a PAP
	// request is (ADR 0077 point 2).
	if p.code != chapResponse || a.proto != protoCHAP || !a.inPhase() || p.id != a.challengeID || a.held {
		return
	}
	// Value-Size, Value, Name (4.1).
	if len(p.data) < 1 {
		return
	}
	n := int(p.data[0])
	if len(p.data) < 1+n {
		return
	}
	value := p.data[1 : 1+n]
	peerID := string(p.data[1+n:])
	if a.outcome == "" {
		a.replyCode = chapSuccess
		a.peerName, a.response, a.replyID = peerID, append([]byte(nil), value...), p.id
		cred := pipeline.Credentials{Protocol: "CHAP", ChapID: a.challengeID, ChapChallenge: a.challenge, ChapResponse: value}
		if err := s.authenticate(peerID, cred); err != nil {
			a.outcome, a.replyCode = "REFUSED", chapFailure
		}
		if a.held {
			return
		}
	}
	// 4.2: the Identifier copied from the Response.
	a.reply(p.id)
	a.finish(now)
}

// inPhase reports whether an authentication packet is answerable:
// during the Authentication phase, and during the Network-Layer phase
// for the repeated request the peer sends when the reply was lost.
func (a *auth) inPhase() bool {
	return a.s.phase == phaseAuthenticate || a.s.phase == phaseNetwork
}

// finish moves the link on after the first answer: accepted, the
// Network-Layer phase (rfc1661 3.5); refused, Link Termination, which
// the LCP Terminate-Request also signals when the Nak or Failure was
// lost (rfc1334 2.2.1 note, rfc1994 4.1 note). A repeated answer in
// the Network-Layer phase changes nothing.
func (a *auth) finish(now time.Time) {
	if a.s.phase != phaseAuthenticate {
		return
	}
	if a.outcome == "ACCEPTED" {
		a.s.network(now)
		return
	}
	a.s.Close(journalv1.TerminateCause_TERMINATE_CAUSE_USER_ERROR, "authentication refused", now)
}
