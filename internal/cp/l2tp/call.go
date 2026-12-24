// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"encoding/binary"
	"errors"
	"strconv"
	"sync"
	"time"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The calls of a tunnel: the LAC's incoming call of rfc2661 7.4.1
// (design/l2tp.md "The LAC's incoming call", rows A1 to A12), the
// LNS's incoming call of 7.4.2 ("The LNS's incoming call", rows N1 to
// N10), the answer to an OCRQ, WEN and SLI, the ids of tunnels and
// sessions and the Call Serial Number. A call we place is a LAC's and
// a call a peer places on a tunnel it opened is an LNS's; one tunnel
// never holds both.

// callState is the state of 7.4.1 or 7.4.2. Idle is not one: a call
// that is idle is not held.
type callState uint8

const (
	// wait-tunnel: the call waits for the control connection. No ICRQ
	// has left, so it has no session id and no message can name it.
	callWaitTunnel callState = iota
	// wait-reply: the ICRQ is sent.
	callWaitReply
	// The RFC's established, reached when the ICCN is sent. The owner
	// is told only when the ICCN is acknowledged (ADR 0071 point 4,
	// row A5), so until then the call is still in its exchange for the
	// record and for a restore.
	callWaitAck
	// 7.4.2's wait-connect: the peer's ICRQ is answered with our ICRP.
	callWaitConnect
	callEstablished
)

// String is the RFC's name of the state, for the Error Message of row
// S17.
func (s callState) String() string {
	switch s {
	case callWaitReply:
		return "wait-reply"
	case callWaitConnect:
		return "wait-connect"
	}
	return "established"
}

// connectedCall is a peer's call as its ICRQ and ICCN described it
// (6.6, 6.8; design reading 24), every value in clear: the channel
// unhides what arrived hidden. A string or an octet string is empty,
// and a number zero, when its AVP was absent.
type connectedCall struct {
	// The subscriber key of the session the call is (lnsKey).
	key string
	// Our Assigned Session ID, the peer's, and the Call Serial Number
	// the peer gave the call (4.4.4).
	localSessionID   uint16
	peerSessionID    uint16
	callSerialNumber uint32
	// The ICRQ's: kept as evidence, no call is refused by them.
	callingNumber string
	calledNumber  string
	subAddress    string
	// The ICCN's. 4.4.4: without an Rx Connect Speed the (Tx) Connect
	// Speed is the speed both ways.
	txConnectSpeed uint32
	rxConnectSpeed uint32
	privateGroupID string
	// Sequencing Required was present: Ns on every data message we
	// send (5.4, L2TP-109).
	sequencing bool
	// requestAVPs are the ICRQ's AVPs then the ICCN's as received, what
	// the session keeps of its call (ADR 0128): each message comes once.
	requestAVPs []byte
	// 4.4.5, the proxy LCP AVPs: each "a copy of the body" of a
	// Configure-Request "starting at the first option".
	initialReceivedConfreq []byte
	lastSentConfreq        []byte
	lastReceivedConfreq    []byte
	// 4.4.5, the proxy authentication AVPs. The type is zero when the
	// AVP was absent: "it is assumed that this peer cannot perform
	// proxy authentication" (L2TP-88).
	proxyAuthenType      uint16
	proxyAuthenName      string
	proxyAuthenChallenge []byte
	proxyAuthenID        uint16
	proxyAuthenResponse  []byte
	// proxyAuthenComplete: the type is CHAP or PAP and every AVP 4.4.5
	// says "MUST be present" for it was: the Name, the ID and the
	// Response for both ("types 1, 2, 3 and 5", "types 2, 3 and 5"),
	// the Challenge for CHAP ("Types 2 and 5"). Only then is there an
	// exchange to adopt; an empty value is still a present AVP, which
	// the values alone cannot say.
	proxyAuthenComplete bool
}

// lnsKey is the subscriber key of an LNS session: the tunnel group's
// circuit and, as the client identity, the tunnel's entity id and our
// session id (ADR 0087 point 2, ADR 0071 point 2). It is the pipeline's
// own rule for a frame that names its circuit (the circuit, a slash,
// the client identity), so the key a frontend derives from a punt of
// the session is this one, and pipeline.SessionID of it is the
// L2tpSession's entity id on both sides. Nothing in it is a member's
// own (rule 5).
func lnsKey(circuit, tunnel string, localSessionID uint16) string {
	return circuit + "/" + lnsIdentity(tunnel, localSessionID)
}

// lnsIdentity is the client identity of an LNS session.
func lnsIdentity(tunnel string, localSessionID uint16) string {
	return tunnel + "." + strconv.FormatUint(uint64(localSessionID), 10)
}

// call is one session's call on a tunnel.
type call struct {
	// The subscriber key of the session, how its owner names it.
	key   string
	state callState
	// Our Assigned Session ID, zero until the ICRQ is built; the
	// peer's, zero until its ICRP is read (4.4.4).
	local  uint16
	peer   uint16
	serial uint32
	// The owner's AVPs of the ICRQ, and the whole ICCN once the call
	// is placed.
	icrq []avp
	iccn []avp
	// The Ns the ICCN took, to know its acknowledgement.
	iccnNs uint16
	// ADR 0087 point 13: the Ns our ICRQ or ICRP took, to know its
	// acknowledgement, and from then when the wait for the peer's ICRP
	// or ICCN ends.
	askedNs  uint16
	answerBy time.Time
	// What the peer's ICRQ said of a call it placed, until its ICCN
	// completes it; nil for a call of ours.
	in *connectedCall
}

// openCall is row A1 and row C13: a session asks for a call.
func (t *tunnel) openCall(now time.Time, key string, icrq, iccn []avp) {
	if t.state == tunnelStopped {
		// The tunnel ended while the request was on its way. The
		// owner hears why the tunnel ended.
		t.host.callFailed(key, t.why)
		return
	}
	c := &call{key: key, icrq: icrq, iccn: iccn}
	t.calls[key], t.exchanging[key] = c, c
	if t.state == tunnelWaitReply {
		// Row A1: "Initiate local tunnel open", wait-tunnel. 5.0: the
		// control connection "MUST be established before an incoming
		// or outgoing call is initiated" (L2TP-95). The call waits on
		// the exchange in flight and holds up no other item
		// (L2TP-165).
		t.waiting = append(t.waiting, c)
		return
	}
	// Row C13: established, Local Open request (new call), Send
	// tunnel-open event.
	t.idleAt = time.Time{}
	t.place(now, c)
}

// place is row A4: wait-tunnel, tunnel-open, Send ICRQ, wait-reply.
func (t *tunnel) place(now time.Time, c *call) {
	if t.noSync {
		// Reading 25: an LNS whose SCCRP did not advertise sync
		// "cannot be sent our calls" (4.4.3, L2TP-46).
		t.fail(now, c, failNoSyncFraming)
		return
	}
	// 9.1: the id "SHOULD be selected in an unpredictable manner"; 5.3:
	// never 0 (L2TP-105, L2TP-191).
	local, ok := t.sessions.take(now)
	if !ok {
		t.cfg.log.Error("l2tp: no session id free", "tunnel", t.cfg.id, "session", c.key)
		t.fail(now, c, failLocal)
		return
	}
	serial, err := t.cfg.serials.take()
	if err != nil {
		t.cfg.log.Error("l2tp: no call serial number", "tunnel", t.cfg.id, "session", c.key, "error", err)
		t.sessions.release(local, now)
		t.fail(now, c, failLocal)
		return
	}
	// 6.6: Assigned Session ID and Call Serial Number "MUST be
	// present". 7.4: the LAC "indicates the call bearer type"; there
	// is no bearer behind a PPPoE access, so neither bit is set (row
	// A4). The numbers and the rest are the owner's.
	icrq := message{typ: msgICRQ, avps: append([]avp{
		avpU16(attrAssignedSessionID, local),
		avpU32(attrCallSerialNumber, serial),
		avpU32(attrBearerType, 0),
	}, c.icrq...)}
	// 6.8: (Tx) Connect Speed and Framing Type "MUST be present". The
	// speed is the owner's (reading 5); the framing is sync (reading
	// 25).
	c.iccn = append([]avp{avpU32(attrFramingType, framingSync)}, c.iccn...)
	// Both messages are encoded once here, before anything is sent, so
	// AVPs of the owner that the codec refuses fail this call alone
	// and never a message half way through its exchange.
	for _, m := range [...]message{icrq, {typ: msgICCN, avps: c.iccn}} {
		if _, err := m.marshal(header{}, t.cfg.secret); err != nil {
			t.cfg.log.Error("l2tp: call not placed", "tunnel", t.cfg.id, "session", c.key, "error", err)
			t.sessions.release(local, now)
			t.fail(now, c, failLocal)
			return
		}
	}
	c.local, c.serial, c.state = local, serial, callWaitReply
	t.byLocal[local] = c
	t.asks(c)
	// 4.4.4: the header's Session ID is 0 until the peer has assigned
	// one (L2TP-106). ADR 0070 point 2: the record this send writes
	// holds the call before the ICRQ leaves.
	if t.send(now, 0, icrq) {
		t.host.count("calls-opened", 1)
	}
}

// inExchange says the call waits for the peer's answer to a message of
// ours: the ICRP (7.4.1 wait-reply) or the ICCN (7.4.2 wait-connect).
func (c *call) inExchange() bool {
	return c.state == callWaitReply || c.state == callWaitConnect
}

// asks notes that the next message sent is the call's ICRQ or ICRP,
// whose answer the call then waits for (tunnel.awaitAnswers).
func (t *tunnel) asks(c *call) {
	c.askedNs = t.ch.state().ns
	t.unanswered = append(t.unanswered, c)
}

// stalled ends a call whose wait for the peer's answer ran out (ADR
// 0087 point 13): the peer acknowledged our ICRQ and sent no ICRP
// (7.4.1 wait-reply), or our ICRP and sent no ICCN (7.4.2
// wait-connect). Left alone the call would hold its session id and its
// place under the session limit for the life of the tunnel. Send CDN,
// Clean up, as the tables do for every other end, with the temporary
// lack of a facility: the same call can be placed again. For a call of
// ours the candidate failed as an exhausted one does (ADR 0076 point
// 6).
func (t *tunnel) stalled(now time.Time, c *call) {
	t.cfg.log.Warn("l2tp: the peer's answer never came, call cleared", "tunnel", t.cfg.id, "session", c.key, "state", c.state.String())
	t.forget(now, c)
	t.cdn(now, c.peer, c.local, resultCallStalled)
	t.host.callFailed(c.key, failStalled)
	t.emptied(now)
}

// releaseCall is the local close request of rows A3, A9, A12 and N9,
// with the result of its CDN. What stands in for the bearer line drop
// is any end from the access side; an LNS's local closes are its PPP
// engine's ends and the pipeline's causes.
func (t *tunnel) releaseCall(now time.Time, key string, r result) {
	c, ok := t.calls[key]
	if !ok {
		// The call ended first and its owner has been told.
		return
	}
	t.forget(now, c)
	// Row A3 and row S26: in wait-tunnel nothing was sent and nothing
	// is. Rows A9, A12 and N9: Send CDN, Clean up (7.4: "If the call
	// terminated before the LNS could accept it, a
	// Call-Disconnect-Notify is sent by the LAC"; "if the LNS wishes to
	// clear a call it sends a CDN and cleans up its session").
	if c.state != callWaitTunnel {
		t.cdn(now, c.peer, c.local, r)
	}
	t.emptied(now)
}

// releaseResult is row S25: result 1 "for LOST_CARRIER and
// USER_REQUEST (the subscriber's side ended it ...); 3 for every other
// cause". vbng #563 sends the rfc3145 cause beside it for an
// administrative disconnect.
func releaseResult(cause journalv1.TerminateCause) result {
	switch cause {
	case journalv1.TerminateCause_TERMINATE_CAUSE_LOST_CARRIER, journalv1.TerminateCause_TERMINATE_CAUSE_USER_REQUEST:
		return resultCallLostCarrier
	}
	return resultCallAdministrative
}

// cdn sends a Call-Disconnect-Notify. 6.12: Result Code and Assigned
// Session ID "MUST be present". 4.4.4: the header carries the peer's
// session id, 0 until known, and the AVP "the same Assigned Session
// ID first sent to the receiving peer" so it can find the session
// either way (L2TP-68, L2TP-147). The Q.931 Cause Code is not sent.
func (t *tunnel) cdn(now time.Time, peer, local uint16, r result) {
	t.send(now, peer, message{typ: msgCDN, avps: []avp{
		avpResult(r),
		avpU16(attrAssignedSessionID, local),
	}})
}

// callMessage takes a delivered message of the call management, error
// reporting and session control groups (3.2).
func (t *tunnel) callMessage(now time.Time, d delivery) {
	m := d.m
	assigned, _ := m.u16(attrAssignedSessionID)
	if m.typ == msgOCRQ {
		// Row S22: there is no bearer to dial on, so every OCRQ is
		// refused (7.5 is not implemented; L2TP-18). The CDN is
		// addressed to the session id the OCRQ assigned and names
		// none of ours, as in row S37.
		t.host.count("calls-refused", 1)
		t.cdn(now, assigned, 0, resultOutgoingCallRefused)
		return
	}
	c := t.byLocal[d.sessionID]
	if c == nil && d.sessionID == 0 && m.typ == msgCDN {
		// 4.4.4: a CDN sent before the peer had our id carries 0 in
		// the header, and its Assigned Session ID AVP, the peer's own
		// id, "MUST be used to identify the session" (L2TP-68,
		// L2TP-106).
		c = t.byPeer[assigned]
	}
	if c == nil {
		// Rows A2, N3, N4 and N8: idle, Receive ICCN, ICRP, CDN, Clean
		// up.
		if m.typ == msgCDN {
			// Nothing is held and a CDN is never answered (reading 18).
			return
		}
		if m.typ == msgICRQ && d.sessionID == 0 && t.cfg.role == journalv1.L2TpTunnelRecord_ROLE_LNS {
			// Rows N1 and N2: 4.4.4, an ICRQ's header carries Session ID
			// 0, and one that does is a new call on a tunnel a peer
			// opened (row N7, L2TP-67).
			t.icrq(now, d, assigned)
			return
		}
		// ADR 0070 point 7 goes past the row's silent clean up: "A
		// message that names a session we do not hold is answered with
		// a CDN" (row S37), so a peer learns of a session a restore
		// lost. It covers an OCRP and an OCCN, an ICRQ on a tunnel we
		// originated, where no call is a peer's to place, and one whose
		// header names a session.
		if m.typ == msgICRQ {
			t.host.count("calls-refused", 1)
		}
		t.cdn(now, assigned, 0, resultUnknownSession)
		return
	}
	if m.typ == msgICRP && c.state == callWaitReply {
		// 6.7: the ICRP's Assigned Session ID is the peer's id of the
		// call, which the CDN of row A6 is addressed with too.
		c.peer = assigned
	}
	switch {
	case m.typ == msgCDN:
		// Rows A8 and A10: Receive CDN, Clean up, malformed or not: it
		// is never answered (reading 18).
		t.cdnReceived(now, c, m)
	case d.v == verdictEnd:
		// Row A6 and rows S11 to S14: 4.1, an unrecognized mandatory
		// AVP in "a message associated with a particular session"
		// ends that session; 7.1, the same for a malformed one.
		t.reject(now, c, d.r)
	case m.typ == msgWEN:
		// 6.13 is the LAC's to send, and we send none. One received is
		// acknowledged by the channel, counted and applied to nothing
		// (reading 23, L2TP-93, L2TP-148).
		t.host.drop("wen-received")
	case m.typ == msgSLI:
		// 6.14: the options "can change at any time during the life of
		// the call". The ACCM is applied to nothing, a PPPoE access
		// having none; the AVPs go to the owner as they came (reading
		// 23, L2TP-94, L2TP-149). Before the call is established there
		// is no session to record them on.
		if c.state == callEstablished {
			t.host.callLinkInfo(c.key, m.avps)
		}
	case m.typ == msgICRP && c.state == callWaitReply:
		t.icrp(now, c)
	case m.typ == msgICCN && c.state == callWaitConnect:
		t.iccn(now, c, m)
	default:
		// Rows A7, A8 (the ICCN), A11, N7 and N10: an ICRQ, ICRP or
		// ICCN the state has no row for ends this call and leaves the
		// tunnel (reading 1). An OCRP or OCCN that names one of our
		// calls is out of sequence the same way. The CDN is row S17's,
		// sent in the silent rows too.
		t.reject(now, c, resultCallOutOfSequence(m.typ, c.state.String()))
	}
}

// icrp is rows A5 and A6: wait-reply, Receive ICRP.
func (t *tunnel) icrp(now time.Time, c *call) {
	// 5.3: 0 "MUST NOT be used as an Assigned Session ID" (L2TP-105),
	// so it is a value the AVP's type forbids (row S13).
	if c.peer == 0 {
		t.reject(now, c, resultValueOutOfRange)
		return
	}
	// vbng #563: the rfc3308 answer under dscp-unsupported joins here
	// (row S33).

	// Row A5: Send ICCN, established.
	c.state = callWaitAck
	t.byPeer[c.peer] = c
	c.iccnNs = t.ch.state().ns
	if t.send(now, c.peer, message{typ: msgICCN, avps: c.iccn}) {
		t.unacked = append(t.unacked, c)
	}
}

// icrq is rows N1 and N2: idle, Receive ICRQ, on a tunnel a peer
// opened. assigned is the ICRQ's Assigned Session ID, the peer's id of
// the call, which every answer is addressed with (4.4.4).
func (t *tunnel) icrq(now time.Time, d delivery, assigned uint16) {
	m := d.m
	local, r, acceptable := t.admitCall(now, d, assigned)
	if !acceptable {
		// Row N2: Send CDN, Clean up. Nothing of ours is held, so the
		// CDN names no session of ours, as in row S37.
		t.cfg.log.Warn("l2tp: ICRQ not acceptable", "tunnel", t.cfg.id, "result", r.code, "error", r.err, "text", r.message)
		t.host.count("calls-refused", 1)
		t.cdn(now, assigned, 0, r)
		return
	}
	// Row N1: Send ICRP, wait-connect. Reading 24: the numbers "are
	// kept on the session's evidence ...; no call is refused by them",
	// and the Physical Channel ID is ignored (4.4.4: "for logging
	// purposes only").
	calling, _ := m.value(0, attrCallingNumber)
	called, _ := m.value(0, attrCalledNumber)
	sub, _ := m.value(0, attrSubAddress)
	serial, _ := m.u32(attrCallSerialNumber)
	c := &call{
		key: lnsKey(t.cfg.circuit, t.cfg.id, local), state: callWaitConnect,
		local: local, peer: assigned, serial: serial,
		in: &connectedCall{
			localSessionID: local, peerSessionID: assigned, callSerialNumber: serial,
			callingNumber: text(calling), calledNumber: text(called), subAddress: text(sub),
		},
	}
	t.keepRequest(c.in, m.raw)
	c.in.key = c.key
	t.calls[c.key], t.byLocal[local], t.byPeer[assigned] = c, c, c
	t.exchanging[c.key] = c
	t.idleAt = time.Time{}
	t.asks(c)
	// 6.7: Assigned Session ID "MUST be present". ADR 0070 point 2: the
	// record this send writes holds the call before the ICRP leaves.
	if t.send(now, assigned, message{typ: msgICRP, avps: []avp{avpU16(attrAssignedSessionID, local)}}) {
		t.host.count("calls-accepted", 1)
	}
}

// admitCall says whether a peer's ICRQ is acceptable (row N1) and,
// when it is, takes our session id of the call; when it is not, the
// result of row N2's CDN.
func (t *tunnel) admitCall(now time.Time, d delivery, assigned uint16) (uint16, result, bool) {
	switch {
	case t.state != tunnelEstablished:
		// 5.0: the control connection "MUST be established before an
		// incoming or outgoing call is initiated" (L2TP-95). 4.4.2 has
		// the line for it.
		return 0, resultNoControlConnection, false
	case !t.host.serves():
		// Design step 3: "unless ... the group is not served".
		return 0, resultCallsNotServed, false
	case uint32(len(t.calls)) >= t.cfg.profile.sessionLimit:
		// ADR 0076 point 12: "A call refused for a limit gets the
		// rfc2661 result code for a temporary lack of resources" (row
		// S23, L2TP-39; 7.4: "No resources are available to handle
		// more sessions").
		return 0, resultSessionLimit, false
	case d.v != verdictAccept:
		// Rows S12 to S14.
		return 0, d.r, false
	case assigned == 0:
		// 5.3: 0 "MUST NOT be used as an Assigned Session ID"
		// (L2TP-105), a value the AVP's type forbids (row S13).
		return 0, resultValueOutOfRange, false
	case t.byPeer[assigned] != nil:
		// 4.4.4: the Assigned Session ID "establishes a value used to
		// multiplex and demultiplex data sent over a tunnel", which the
		// peer places "in the Session ID header field of all control and
		// data messages" of the session, so within a tunnel it names one
		// session. One that another call of the tunnel already has is a
		// value the AVP cannot take here (row S41, with the code of row
		// S13), and the ICRQ is not acceptable (row N2). It is not row N7: this ICRQ's header names
		// no session, and the call that holds the id is left as it is. A
		// retransmission of that call's own ICRQ never gets here: the
		// channel takes it as a duplicate (5.8).
		return 0, resultValueOutOfRange, false
	}
	// 9.1: the id "SHOULD be selected in an unpredictable manner"; 5.3:
	// never 0 (L2TP-105, L2TP-191). With every id in use or held back
	// after a release there is no resource for one more session now.
	local, ok := t.sessions.take(now)
	if !ok {
		return 0, resultSessionLimit, false
	}
	return local, result{}, true
}

// keepRequest adds a message's AVPs to what the call keeps of its
// request, within pipeline.RequestCap (ADR 0128), and counts a request
// cut short once, at the message that first crossed the cap.
func (t *tunnel) keepRequest(in *connectedCall, raw []byte) {
	full := len(in.requestAVPs) >= pipeline.RequestCap
	kept, cut := pipeline.KeptRequest(append(append([]byte(nil), in.requestAVPs...), raw...))
	in.requestAVPs = kept
	if cut && !full {
		t.host.count("request-truncated", 1)
	}
}

// iccn is rows N5 and N6: wait-connect, Receive ICCN, for a message
// the codec accepted. 6.8: (Tx) Connect Speed and Framing Type "MUST
// be present", which the codec holds; we advertised both framing bits,
// so no Framing Type is one we did not offer (row N6, L2TP-46).
func (t *tunnel) iccn(now time.Time, c *call, m message) {
	in := c.in
	t.keepRequest(in, m.raw)
	// 5.4: with Sequencing Required "sequence numbers MUST be present
	// at all times on the data channel" (L2TP-109). A group with a
	// member that cannot send them has no such session to offer (row
	// S24).
	if _, in.sequencing = m.value(0, attrSequencingRequired); in.sequencing && !t.host.sequences() {
		t.reject(now, c, resultSequencingUnsupported)
		return
	}
	in.txConnectSpeed, _ = m.u32(attrTxConnectSpeed)
	in.rxConnectSpeed, _ = m.u32(attrRxConnectSpeed)
	group, _ := m.value(0, attrPrivateGroupID)
	in.privateGroupID = text(group)
	in.initialReceivedConfreq, _ = m.value(0, attrInitialReceivedConfreq)
	in.lastSentConfreq, _ = m.value(0, attrLastSentConfreq)
	in.lastReceivedConfreq, _ = m.value(0, attrLastReceivedConfreq)
	in.proxyAuthenType, _ = m.u16(attrProxyAuthenType)
	name, named := m.value(0, attrProxyAuthenName)
	in.proxyAuthenName = string(name)
	var challenged, numbered, answered bool
	in.proxyAuthenChallenge, challenged = m.value(0, attrProxyAuthenChallenge)
	in.proxyAuthenID, numbered = m.u16(attrProxyAuthenID)
	in.proxyAuthenResponse, answered = m.value(0, attrProxyAuthenResponse)
	switch in.proxyAuthenType {
	case proxyAuthenCHAP:
		in.proxyAuthenComplete = named && numbered && answered && challenged
	case proxyAuthenPAP:
		in.proxyAuthenComplete = named && numbered && answered
	}
	// ADR 0087 point 1: the L2tpSession goes to every member before the
	// call is reported, since "a UP carries PPP only for a session it
	// holds". A session that cannot be placed cannot be served: the
	// facility is not there now.
	if err := t.host.applySession(*in); err != nil {
		t.cfg.log.Error("l2tp: session entity not placed, call cleared", "tunnel", t.cfg.id, "session", c.key, "error", err)
		t.reject(now, c, resultCallNotInstalled)
		return
	}
	// Row N5: Prepare for data, established. The record lists a call
	// in its exchange only (record.go): from here the placed entity is
	// what a restore knows the call by.
	c.state, c.in = callEstablished, nil
	t.host.callConnected(*in)
}

// acknowledged tells the owners of the calls whose ICCN the peer has
// acknowledged. ADR 0071 point 4: the call is established for its
// owner "after the ICCN is acknowledged" (row A5), and no sooner.
func (t *tunnel) acknowledged() {
	st := t.ch.state()
	// 5.8: every message below the oldest one still queued has been
	// acknowledged.
	oldest := st.ns - uint16(len(st.queue))
	for len(t.unacked) > 0 && !seqLE(oldest, t.unacked[0].iccnNs) {
		c := t.unacked[0]
		t.unacked = t.unacked[1:]
		// A call that ended while its ICCN was in flight is not here.
		if t.calls[c.key] != c {
			continue
		}
		c.state = callEstablished
		t.host.callEstablished(c.key, establishedCall{
			localSessionID:   c.local,
			peerSessionID:    c.peer,
			callSerialNumber: c.serial,
		})
	}
}

// cdnReceived is rows A8, A10 and N8: Receive CDN, Clean up. 6.12: "The
// peer MUST clean up any resources, and does not send back any
// indication of success or failure" (L2TP-147).
func (t *tunnel) cdnReceived(now time.Time, c *call, m message) {
	r, received := m.result()
	r.message = text([]byte(r.message))
	established := c.state == callEstablished
	t.forget(now, c)
	if established {
		// Rows R4 and R5. vbng #563 reads the rfc3145 PPP Disconnect
		// Cause AVP here; without one the cause is the Result Code's.
		t.host.callEnded(c.key, callEnd{cause: resultCause(r.code), result: r, received: received, by: endedByCDN})
	} else {
		// Row R3: the LNS refused this call. It is alive, so no dead
		// time, and the session moves to the next candidate. A peer's
		// own call in wait-connect (7.4.2: "the incoming caller could
		// not be connected") has no owner yet to hear of it.
		t.host.callFailed(c.key, failCallRefused)
	}
	t.emptied(now)
}

// resultCause is the terminate cause of a session the far end ended
// with a CDN that carries no rfc3145 AVP (design, after table R): "1
// and 7 are LOST_CARRIER, 3 is ADMIN_RESET, every other code ... is
// LOST_SERVICE".
func resultCause(code uint16) journalv1.TerminateCause {
	switch code {
	case cdnLossOfCarrier, cdnNoCarrier:
		return journalv1.TerminateCause_TERMINATE_CAUSE_LOST_CARRIER
	case cdnAdministrative:
		return journalv1.TerminateCause_TERMINATE_CAUSE_ADMIN_RESET
	}
	return journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE
}

// reject ends a call for something the peer sent: Send CDN, Clean up
// (rows A6, A7, A11, N6, N7, N10, and row A8's ICCN by reading 1).
func (t *tunnel) reject(now time.Time, c *call, r result) {
	t.cfg.log.Warn("l2tp: call ended on the peer's message", "tunnel", t.cfg.id, "session", c.key, "result", r.code, "error", r.err, "text", r.message)
	established := c.state == callEstablished
	t.forget(now, c)
	t.cdn(now, c.peer, c.local, r)
	if established {
		// Row A11: "then as A10 on the access side". The session was
		// ended by us for the far end's fault, which no Result Code of
		// theirs describes.
		t.host.callEnded(c.key, callEnd{cause: journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE, by: endedByRejection})
	} else {
		t.host.callFailed(c.key, failCallUnacceptable)
	}
	t.emptied(now)
}

// fail ends a call that was never sent and tells its owner.
func (t *tunnel) fail(now time.Time, c *call, why failure) {
	t.forget(now, c)
	t.host.callFailed(c.key, why)
	t.emptied(now)
}

// forget takes a call out of the tunnel. Its session id stays out of
// use for one retransmission cycle (design "The control channel";
// L2TP-191): the peer may still send for it.
func (t *tunnel) forget(now time.Time, c *call) {
	delete(t.calls, c.key)
	if c.local == 0 {
		return
	}
	delete(t.byLocal, c.local)
	if t.byPeer[c.peer] == c {
		delete(t.byPeer, c.peer)
	}
	t.sessions.release(c.local, now.Add(retransmissionCycle(t.cfg.profile)))
	t.host.count("calls-cleared", 1)
}

// endCalls tells every call's owner that the tunnel ended under it.
// 6.4: the sessions "are implicitly cleared (without sending any
// explicit call control messages)" (L2TP-118). The session ids go
// with the tunnel.
func (t *tunnel) endCalls(why failure, e callEnd) {
	for key, c := range t.calls {
		if c.state == callEstablished {
			t.host.callEnded(key, e)
		} else {
			t.host.callFailed(key, why)
		}
		if c.local != 0 {
			t.host.count("calls-cleared", 1)
		}
	}
	clear(t.calls)
	clear(t.byLocal)
	clear(t.byPeer)
	t.waiting, t.unacked, t.unanswered, t.answering = nil, nil, nil, nil
}

// emptied applies the idle rule to an established tunnel that holds
// no call (5.6: "After the last session is cleared, the control
// connection MAY be torn down as well (and typically is)"): closed at
// once, or after the profile's idle-timeout when it is set (ADR 0075
// point 4; row C14, row S20).
func (t *tunnel) emptied(now time.Time) {
	if t.state != tunnelEstablished || len(t.calls) > 0 {
		return
	}
	if t.cfg.profile.idleTimeout == 0 {
		t.stop(now, resultTunnelCleared, failTunnelClosed)
		return
	}
	t.idleAt = now.Add(t.cfg.profile.idleTimeout)
}

// The ids we assign carry where a card may deliver a call (ADR 0131).
// rfc2661 3.1: the Tunnel ID and Session ID of a message are the
// recipient's, so every data message we receive, as LAC and as LNS,
// has ids chosen here, and they are all that differs between two
// calls of one tunnel. A session id's top four bits are its bucket, 1
// to 15, which each user plane maps to a worker of its own; a tunnel
// id's are 0, which is how a card's rule tells a session id from a
// tunnel id at the octets the L bit moves them through.
const (
	idBucketShift = 12
	idBuckets     = 16
	idsPerBucket  = 1 << idBucketShift
	// What one tunnel can hold and how many tunnel ids there are.
	sessionIDs = (idBuckets - 1) * idsPerBucket
	tunnelIDs  = idsPerBucket - 1
)

// idAllocator gives out the Assigned Tunnel IDs of one network
// instance and local address, or the Assigned Session IDs of one
// tunnel (ADR 0069 point 4). 4.4.3 and 4.4.4: "a 2 octet non-zero
// unsigned integer"; 9.1: "SHOULD be selected in an unpredictable
// manner rather than sequentially" (L2TP-57, L2TP-65, L2TP-105,
// L2TP-191): the twelve bits below the bucket are random. An id
// released stays out of use until the instant its owner names. The
// tunnel ids are shared by tunnels on different goroutines, hence the
// lock.
type idAllocator struct {
	mu     sync.Mutex
	random func(n int) []byte
	// calls says the ids are session ids, which carry a bucket.
	calls bool
	// An id in use maps to the zero time, a released one to the end
	// of its quarantine.
	held map[uint16]time.Time
	// inUse is how many ids of each bucket are in use, so a tunnel's
	// calls are given buckets evenly (L2TP-SPREAD-2).
	inUse [idBuckets]int
}

// newIDAllocator gives tunnel ids.
func newIDAllocator(random func(n int) []byte) *idAllocator {
	return &idAllocator{random: random, held: map[uint16]time.Time{}}
}

// newSessionIDAllocator gives one tunnel's session ids.
func newSessionIDAllocator(random func(n int) []byte) *idAllocator {
	return &idAllocator{random: random, calls: true, held: map[uint16]time.Time{}}
}

// take returns a free id: random below its bucket, or when that one
// is taken the next free one after it, so a nearly full space still
// answers in one pass. A session id's bucket is the one with the
// fewest ids in use, the random value choosing among equals. False
// means every id is in use or quarantined.
func (a *idAllocator) take(now time.Time) (uint16, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	r := binary.BigEndian.Uint16(a.random(2))
	if !a.calls {
		return a.takeIn(now, 0, r)
	}
	var full [idBuckets]bool
	for range idBuckets - 1 {
		bucket := 0
		for i := range idBuckets - 1 {
			b := 1 + (int(r>>idBucketShift)+i)%(idBuckets-1)
			if !full[b] && (bucket == 0 || a.inUse[b] < a.inUse[bucket]) {
				bucket = b
			}
		}
		if id, ok := a.takeIn(now, bucket, r); ok {
			return id, true
		}
		full[bucket] = true
	}
	return 0, false
}

// takeIn takes a free id of one bucket, starting at r's low bits.
func (a *idAllocator) takeIn(now time.Time, bucket int, r uint16) (uint16, bool) {
	for i := range idsPerBucket {
		id := uint16(bucket)<<idBucketShift | (r+uint16(i))&(idsPerBucket-1)
		until, held := a.held[id]
		if id == 0 || held && (until.IsZero() || now.Before(until)) {
			continue
		}
		a.held[id] = time.Time{}
		a.inUse[bucket]++
		return id, true
	}
	return 0, false
}

// claim marks an id a restored record holds as in use.
func (a *idAllocator) claim(id uint16) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if until, held := a.held[id]; !held || !until.IsZero() {
		a.inUse[id>>idBucketShift]++
	}
	a.held[id] = time.Time{}
}

// release frees an id from the instant until.
func (a *idAllocator) release(id uint16, until time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if was, held := a.held[id]; held && was.IsZero() {
		a.inUse[id>>idBucketShift]--
	}
	a.held[id] = until
}

const (
	// callSerialKey is the journal metadata key that holds the top of
	// the reserved block of Call Serial Numbers (design "The
	// journal").
	callSerialKey = "l2tp/call-serial"
	// callSerialBlock is how many numbers one metadata write reserves.
	callSerialBlock = 1024
)

// metaStore is the journal's metadata, where the counter lives.
type metaStore interface {
	SetMeta(name string, val []byte) error
	GetMeta(name string) ([]byte, bool, error)
}

// callSerials is the one Call Serial Number counter of a CP (design
// choice 3, ADR 0081 point 3). 4.4.4 asks for "a unique serial number
// ... progressively increasing"; several tunnels reach the same LNS,
// so the counter is not a tunnel's. It is taken by every tunnel's
// goroutine, hence the lock.
type callSerials struct {
	mu   sync.Mutex
	meta metaStore
	// The next number, and the first one not yet reserved. They are
	// equal when the block is used up, and before the first take.
	next   uint32
	top    uint32
	loaded bool
}

func newCallSerials(meta metaStore) *callSerials {
	return &callSerials{meta: meta}
}

// take returns the next number. "When the block is used up, [it]
// writes the key forward by one block (1024) before giving out a
// number from it. A restart or a takeover starts at the stored top":
// what a dead leader reserved and did not use is skipped, so the
// sequence only rises. The 32 bits wrap, which 4.4.4's "a significant
// period of time" allows.
func (s *callSerials) take() (uint32, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.loaded {
		val, ok, err := s.meta.GetMeta(callSerialKey)
		if err != nil {
			return 0, err
		}
		if ok {
			if len(val) != 4 {
				return 0, errors.New("l2tp: the call serial counter in the journal is not 4 octets")
			}
			s.top = binary.BigEndian.Uint32(val)
		}
		s.next, s.loaded = s.top, true
	}
	if s.next == s.top {
		top := s.top + callSerialBlock
		if err := s.meta.SetMeta(callSerialKey, binary.BigEndian.AppendUint32(nil, top)); err != nil {
			return 0, err
		}
		s.top = top
	}
	n := s.next
	s.next++
	return n, nil
}
