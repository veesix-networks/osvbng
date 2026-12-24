// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"bytes"
	"encoding/binary"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The peer's messages of the call tables, with what section 6
// requires in each.
var (
	// 6.6: Assigned Session ID, Call Serial Number.
	icrqAVPs = []avp{avpU16(attrAssignedSessionID, 0x7abc), avpU32(attrCallSerialNumber, 9)}
	// 6.8: (Tx) Connect Speed, Framing Type (sync is 1).
	iccnAVPs = []avp{avpU32(attrTxConnectSpeed, 64000), avpU32(attrFramingType, 0x1)}
)

// cdnAVPs is a CDN as the peer sends it (6.12).
func cdnAVPs(r result, assigned uint16) []avp {
	return []avp{avpResult(r), avpU16(attrAssignedSessionID, assigned)}
}

// The 7.4.1 table, every row.
func TestEveryCellOfTheLacIncomingCallTable(t *testing.T) {
	const (
		idle = iota
		waitTunnel
		waitReply
		established
	)
	outOfSequence := func(msg, state string) result {
		return result{code: 2, hasErr: true, err: 6, message: msg + " in state " + state}
	}
	unknown := result{code: 2, hasErr: true, err: 5}
	userRequest := journalv1.TerminateCause_TERMINATE_CAUSE_USER_REQUEST
	cases := []struct {
		row   string
		state int
		// event is given our session id of the call, or one we do not
		// hold in the idle rows.
		event  func(b *bed, id uint16)
		sends  messageType
		result result
		// What the call's owner hears, and whether the call is still
		// held afterwards.
		failed failure
		ended  bool
		held   bool
	}{
		{row: "A1 idle, Ready to indicate incoming conn.: Initiate local tunnel open, wait-tunnel", state: idle,
			event: func(b *bed, _ uint16) { b.call("s") }, held: true},
		{row: "A2 idle, Receive ICCN: Clean up", state: idle,
			event: func(b *bed, id uint16) { b.peer(id, msgICCN, iccnAVPs...) }, sends: msgCDN, result: unknown},
		{row: "A2 idle, Receive ICRP: Clean up", state: idle,
			event: func(b *bed, id uint16) { b.peer(id, msgICRP, avpU16(attrAssignedSessionID, 0x7001)) }, sends: msgCDN, result: unknown},
		{row: "A2 idle, Receive CDN: Clean up", state: idle,
			event: func(b *bed, id uint16) { b.peer(id, msgCDN, cdnAVPs(result{code: 3}, 0x7001)...) }},
		{row: "A3 wait-tunnel, local close request: Clean up", state: waitTunnel,
			event: func(b *bed, _ uint16) { b.do(item{kind: itemRelease, key: "s", cause: userRequest}) }},
		{row: "A4 wait-tunnel, tunnel-open: Send ICRQ, wait-reply", state: waitTunnel,
			event: func(b *bed, _ uint16) { b.peer(0, msgSCCRP, sccrpAVPs()...) }, held: true},
		{row: "A5 wait-reply, Receive ICRP acceptable: Send ICCN, established", state: waitReply,
			event: func(b *bed, id uint16) { b.peer(id, msgICRP, avpU16(attrAssignedSessionID, 0x7001)) }, sends: msgICCN, held: true},
		{row: "A6 wait-reply, Receive ICRP not acceptable: Send CDN, Clean up", state: waitReply,
			event: func(b *bed, id uint16) { b.peer(id, msgICRP, avpU16(attrAssignedSessionID, 0)) },
			sends: msgCDN, result: result{code: 2, hasErr: true, err: 3}, failed: failCallUnacceptable},
		{row: "A7 wait-reply, Receive ICRQ: Send CDN, Clean up", state: waitReply,
			event: func(b *bed, id uint16) { b.peer(id, msgICRQ, icrqAVPs...) },
			sends: msgCDN, result: outOfSequence("ICRQ", "wait-reply"), failed: failCallUnacceptable},
		{row: "A8 wait-reply, Receive CDN: Clean up", state: waitReply,
			event:  func(b *bed, id uint16) { b.peer(id, msgCDN, cdnAVPs(result{code: 4}, 0x7001)...) },
			failed: failCallRefused},
		{row: "A8 wait-reply, Receive ICCN: Clean up", state: waitReply,
			event: func(b *bed, id uint16) { b.peer(id, msgICCN, iccnAVPs...) },
			sends: msgCDN, result: outOfSequence("ICCN", "wait-reply"), failed: failCallUnacceptable},
		{row: "A9 wait-reply, Local close request: Send CDN, Clean up", state: waitReply,
			event: func(b *bed, _ uint16) { b.do(item{kind: itemRelease, key: "s", cause: userRequest}) },
			sends: msgCDN, result: result{code: 1}},
		{row: "A10 established, Receive CDN: Clean up", state: established,
			event: func(b *bed, id uint16) { b.peer(id, msgCDN, cdnAVPs(result{code: 3}, 0x7001)...) }, ended: true},
		{row: "A11 established, Receive ICRQ: Send CDN, Clean up", state: established,
			event: func(b *bed, id uint16) { b.peer(id, msgICRQ, icrqAVPs...) },
			sends: msgCDN, result: outOfSequence("ICRQ", "established"), ended: true},
		{row: "A11 established, Receive ICRP: Send CDN, Clean up", state: established,
			event: func(b *bed, id uint16) { b.peer(id, msgICRP, avpU16(attrAssignedSessionID, 0x7001)) },
			sends: msgCDN, result: outOfSequence("ICRP", "established"), ended: true},
		{row: "A11 established, Receive ICCN: Send CDN, Clean up", state: established,
			event: func(b *bed, id uint16) { b.peer(id, msgICCN, iccnAVPs...) },
			sends: msgCDN, result: outOfSequence("ICCN", "established"), ended: true},
		{row: "A12 established, local close request: Send CDN, Clean up", state: established,
			event: func(b *bed, _ uint16) { b.do(item{kind: itemRelease, key: "s", cause: userRequest}) },
			sends: msgCDN, result: result{code: 1}},
	}
	for _, tc := range cases {
		t.Run(tc.row, func(t *testing.T) {
			b := newBed(t)
			id := uint16(0x4444)
			switch tc.state {
			case idle:
				b.open()
				b.take()
				if strings.HasPrefix(tc.row, "A2") {
					// The receive rows need a control connection.
					b.peer(0, msgSCCRP, sccrpAVPs()...)
					b.take()
				}
			case waitTunnel:
				b.open()
				b.call("s")
				b.take()
			case waitReply:
				b.establish()
				b.call("s")
				b.one(msgICRQ)
				id = b.local("s")
			case established:
				b.establish()
				b.connect("s", 0x7001)
				id = b.local("s")
			}
			tc.event(b, id)
			got := b.take()
			switch {
			case strings.HasPrefix(tc.row, "A4"):
				if names(got) != "[SCCCN ICRQ]" || b.tun.calls["s"].state != callWaitReply {
					t.Errorf("the tunnel-open event sent %s", names(got))
				}
			case tc.sends == 0 && len(got) != 0:
				t.Errorf("transmitted %s, want nothing", names(got))
			case tc.sends != 0 && (len(got) != 1 || got[0].m.typ != tc.sends):
				t.Errorf("transmitted %s, want one %s", names(got), tc.sends)
			case tc.sends == msgCDN:
				wantResult(t, got[0], tc.result)
			}
			if why := b.failed["s"]; why != tc.failed {
				t.Errorf("the call failed with %d, want %d", why, tc.failed)
			}
			if _, ended := b.down["s"]; ended != tc.ended {
				t.Errorf("the call ended: %t, want %t", ended, tc.ended)
			}
			if _, held := b.tun.calls["s"]; held != tc.held {
				t.Errorf("the call is held: %t, want %t", held, tc.held)
			}
			// Reading 1: whatever happened to the call, the tunnel
			// stands.
			if b.tun.state == tunnelStopped {
				t.Error("the tunnel was cleared")
			}
		})
	}
}

// L2TP-150, reading 1, row S17: a call-level message out of sequence
// ends that call with a CDN and leaves the tunnel and its other
// calls.
func TestACallMessageOutOfSequenceEndsTheCallOnly(t *testing.T) {
	b := newBed(t)
	b.establish()
	b.connect("a", 0x7001)
	b.connect("b", 0x7002)
	a := b.local("a")
	b.peer(a, msgICCN, iccnAVPs...)
	w := b.one(msgCDN)
	wantResult(t, w, result{code: 2, hasErr: true, err: 6, message: "ICCN in state established"})
	if w.h.sessionID != 0x7001 {
		t.Errorf("the CDN's session id is %#x, want the peer's", w.h.sessionID)
	}
	wantU16(t, w, attrAssignedSessionID, a)
	b.state(tunnelEstablished)
	if b.down["a"] != (callEnd{cause: lostService, by: endedByRejection}) {
		t.Errorf("a ended with %+v", b.down["a"])
	}
	if _, ended := b.down["b"]; ended || b.tun.calls["b"].state != callEstablished {
		t.Error("the other call was touched")
	}
	// An OCRP or an OCCN that names one of our calls is out of
	// sequence the same way.
	b.peer(b.local("b"), msgOCCN, iccnAVPs...)
	wantResult(t, b.one(msgCDN), result{code: 2, hasErr: true, err: 6, message: "OCCN in state established"})
	if b.counts["calls-cleared"] != 2 {
		t.Errorf("calls-cleared %d, want 2", b.counts["calls-cleared"])
	}
}

// Rows S11 to S14 in a call message: the call ends with the codec's
// result, the tunnel stands (4.1, 7.1).
func TestAnInvalidCallMessageEndsTheCall(t *testing.T) {
	b := newBed(t)
	b.establish()
	b.call("a")
	b.take()
	// An ICRP with an unknown AVP that has M set; its Assigned Session
	// ID is still read to address the CDN.
	b.peer(b.local("a"), msgICRP, avpU16(attrAssignedSessionID, 0x7001), avp{typ: 200, m: true, value: []byte{1}})
	w := b.one(msgCDN)
	wantResult(t, w, result{code: 2, hasErr: true, err: 8, message: "vendor 0 attribute 200"})
	if w.h.sessionID != 0x7001 {
		t.Errorf("the CDN's session id is %#x, want the ICRP's", w.h.sessionID)
	}
	if b.failed["a"] != failCallUnacceptable {
		t.Errorf("the call failed with %d", b.failed["a"])
	}
	b.state(tunnelEstablished)
}

// L2TP-18 and row S22: 7.5 is not implemented and an OCRQ still gets
// its answer. An OCRP and an OCCN name a session we do not hold (row
// S37), as does an ICRQ on a tunnel we originated.
func TestAnOcrqIsAnsweredWithACdn(t *testing.T) {
	b := newBed(t)
	b.establish()
	b.connect("a", 0x7001)
	// 6.9: what an OCRQ must carry.
	b.peer(0, msgOCRQ,
		avpU16(attrAssignedSessionID, 0x7abc), avpU32(attrCallSerialNumber, 1),
		avpU32(attrMinimumBPS, 56000), avpU32(attrMaximumBPS, 64000),
		avpU32(attrBearerType, 0x1), avpU32(attrFramingType, 0x1),
		avpOctets(attrCalledNumber, []byte("5551212")))
	w := b.one(msgCDN)
	// 4.4.2, CDN result 5: "Call failed due to lack of appropriate
	// facilities being available (permanent condition)".
	wantResult(t, w, result{code: 5})
	wantU16(t, w, attrAssignedSessionID, 0)
	if w.h.sessionID != 0x7abc {
		t.Errorf("the CDN's session id is %#x, want the OCRQ's Assigned Session ID", w.h.sessionID)
	}
	for _, m := range []struct {
		typ  messageType
		avps []avp
		// Whether the message assigns a session id the CDN can be
		// addressed with.
		assigned uint16
	}{
		{msgOCRP, []avp{avpU16(attrAssignedSessionID, 0x7abd)}, 0x7abd},
		{msgOCCN, iccnAVPs, 0},
		{msgICRQ, icrqAVPs, 0x7abc},
		{msgWEN, []avp{avpOctets(attrCallErrors, make([]byte, 26))}, 0},
		{msgSLI, []avp{avpOctets(attrACCM, make([]byte, 10))}, 0},
	} {
		b.peer(0x5555, m.typ, m.avps...)
		w := b.one(msgCDN)
		wantResult(t, w, result{code: 2, hasErr: true, err: 5})
		wantU16(t, w, attrAssignedSessionID, 0)
		if w.h.sessionID != m.assigned {
			t.Errorf("the CDN for the %s has session id %#x, want %#x", m.typ, w.h.sessionID, m.assigned)
		}
	}
	if b.counts["calls-refused"] != 2 {
		t.Errorf("calls-refused %d, want the OCRQ and the ICRQ", b.counts["calls-refused"])
	}
	b.state(tunnelEstablished)
	if b.tun.calls["a"].state != callEstablished {
		t.Error("the tunnel's own call was touched")
	}
}

// L2TP-95: 5.0, the control connection "MUST be established before an
// incoming or outgoing call is initiated".
func TestNoCallIsOpenedBeforeTheTunnelIsEstablished(t *testing.T) {
	b := newBed(t)
	b.open()
	b.take()
	b.call("a")
	b.call("b")
	b.advance(3 * time.Second)
	for _, w := range b.take() {
		if w.m.typ != msgSCCRQ {
			t.Errorf("a %s left before the tunnel was established", w.m.typ)
		}
	}
	b.peer(0, msgSCCRP, sccrpAVPs()...)
	// The SCCCN first, then the calls in the order they arrived. The
	// window lets the second ICRQ leave once the peer acknowledges.
	b.ack()
	got := b.take()
	if names(got) != "[SCCCN ICRQ ICRQ]" {
		t.Fatalf("transmitted %s", names(got))
	}
	first, _ := got[1].m.u16(attrAssignedSessionID)
	if first != b.local("a") {
		t.Error("the calls did not leave in the order they arrived")
	}
	if b.counts["calls-opened"] != 2 {
		t.Errorf("calls-opened %d, want 2", b.counts["calls-opened"])
	}
}

// L2TP-165: 7.3, "messages related to multiple calls are not
// serialized and blocked".
func TestACallThatWaitsDoesNotBlockAnotherOnTheSameTunnel(t *testing.T) {
	b := newBed(t)
	b.establish()
	// The LNS sits on the first call's ICRQ.
	b.call("slow")
	b.ack()
	b.connect("fast", 0x7002)
	if _, ok := b.up["slow"]; ok || b.tun.calls["slow"].state != callWaitReply {
		t.Fatal("the first call did not wait")
	}
	b.peer(b.local("slow"), msgICRP, avpU16(attrAssignedSessionID, 0x7001))
	b.ack()
	if _, ok := b.up["slow"]; !ok {
		t.Error("the first call did not establish once answered")
	}
	// A call that waits for the tunnel holds up nothing either.
	b = newBed(t)
	b.open()
	b.call("waiting")
	b.do(item{kind: itemClear, reply: make(chan int, 1)})
	b.state(tunnelStopped)
}

// Row A4 and 6.6: the ICRQ, and ADR 0070 point 2: the record holds
// the call before the ICRQ leaves.
func TestTheIcrqCarriesWhatTheCallOwnsAndTheOwnersAvps(t *testing.T) {
	b := newBed(t)
	b.establish()
	b.log = nil
	b.do(item{kind: itemOpen, key: "a", icrq: []avp{avpOctets(attrCallingNumber, []byte("0c:00:00:00:00:01"))}, iccn: speed})
	b.before("record state=ESTABLISHED ns=3 nr=1 queue=1 calls=1", "transmit ICRQ")
	w := b.one(msgICRQ)
	// 4.4.4: the session id is 0 in the header until the peer assigns
	// one (L2TP-106).
	if w.h.tunnelID != lnsTunnelID || w.h.sessionID != 0 {
		t.Errorf("the ICRQ's header is %+v", w.h)
	}
	// The random source's next two octets.
	wantU16(t, w, attrAssignedSessionID, 0x1b0c)
	wantU32(t, w, attrCallSerialNumber, 0)
	wantU32(t, w, attrBearerType, 0)
	if got, _ := w.m.value(0, attrCallingNumber); string(got) != "0c:00:00:00:00:01" {
		t.Errorf("the owner's Calling Number is %q", got)
	}
	c := b.records[len(b.records)-1].GetCalls()[0]
	if c.GetKey() != "a" || c.GetLocalSessionId() != 0x1b0c || c.GetPeerSessionId() != 0 || !c.GetIcrqSent() || c.GetCallSerialNumber() != 0 {
		t.Errorf("the record's call is %v", c)
	}
	if s := b.tun.snapshot(); s.sessions != 1 {
		t.Errorf("sessions %d, want 1", s.sessions)
	}
}

// Row A5: the ICCN of 6.8, and "established" for the owner only when
// it is acknowledged (ADR 0071 point 4).
func TestACallIsEstablishedOnlyWhenItsIccnIsAcknowledged(t *testing.T) {
	b := newBed(t)
	b.establish()
	b.do(item{kind: itemOpen, key: "a", iccn: []avp{
		avpU32(attrTxConnectSpeed, 1_000_000_000),
		avpU32(attrRxConnectSpeed, 500_000_000),
	}})
	b.take()
	b.peer(b.local("a"), msgICRP, avpU16(attrAssignedSessionID, 0x7001))
	w := b.one(msgICCN)
	if w.h.sessionID != 0x7001 {
		t.Errorf("the ICCN's session id is %#x, want the peer's", w.h.sessionID)
	}
	// 4.4.4 Framing Type: S is 1 (reading 25).
	wantU32(t, w, attrFramingType, 0x1)
	wantU32(t, w, attrTxConnectSpeed, 1_000_000_000)
	wantU32(t, w, attrRxConnectSpeed, 500_000_000)
	if len(b.up) != 0 {
		t.Fatal("the call was reported established before the ICCN was acknowledged")
	}
	// Until then it is still in its exchange for the record.
	if c := b.records[len(b.records)-1].GetCalls(); len(c) != 1 || c[0].GetPeerSessionId() != 0x7001 {
		t.Errorf("the record's calls are %v", c)
	}
	// Something that acknowledges nothing new changes nothing.
	b.do(item{kind: itemDatagram, b: header{tunnelID: b.tun.localID, ns: b.peerNs, nr: b.peerNr - 1}.marshal(nil), port: lnsPort})
	if len(b.up) != 0 {
		t.Fatal("an old acknowledgement established the call")
	}
	b.ack()
	if b.up["a"] != (establishedCall{localSessionID: 0x1b0c, peerSessionID: 0x7001, callSerialNumber: 0}) {
		t.Errorf("established with %+v", b.up["a"])
	}
	// An established call lives on its session's context, not here.
	b.call("b")
	if c := b.records[len(b.records)-1].GetCalls(); len(c) != 1 || c[0].GetKey() != "b" {
		t.Errorf("the record's calls are %v", c)
	}
}

// L2TP-46, reading 25: 4.4.4, Framing Type with the S bit, the one
// framing a PPPoE access has.
func TestTheIccnsFramingTypeIsSync(t *testing.T) {
	b := newBed(t)
	b.establish()
	b.call("a")
	b.peer(b.local("a"), msgICRP, avpU16(attrAssignedSessionID, 0x7001))
	got := b.take()
	wantU32(t, got[len(got)-1], attrFramingType, 0x1)
}

// A call that ends while its ICCN is in flight is never reported
// established.
func TestACallThatEndsBeforeItsIccnIsAcknowledgedIsNotEstablished(t *testing.T) {
	t.Run("released", func(t *testing.T) {
		b := newBed(t)
		b.establish()
		b.call("a")
		b.peer(b.local("a"), msgICRP, avpU16(attrAssignedSessionID, 0x7001))
		b.take()
		b.do(item{kind: itemRelease, key: "a", cause: journalv1.TerminateCause_TERMINATE_CAUSE_LOST_CARRIER})
		w := b.one(msgCDN)
		if w.h.sessionID != 0x7001 {
			t.Errorf("the CDN's session id is %#x", w.h.sessionID)
		}
		b.ack()
		if len(b.up) != 0 || len(b.failed) != 0 || len(b.down) != 0 {
			t.Errorf("a released call was reported: up %v failed %v down %v", b.up, b.failed, b.down)
		}
	})
	t.Run("refused by the LNS after its ICRP", func(t *testing.T) {
		b := newBed(t)
		b.establish()
		b.call("a")
		id := b.local("a")
		b.peer(id, msgICRP, avpU16(attrAssignedSessionID, 0x7001))
		b.take()
		// The CDN left the LNS before our ICCN reached it.
		b.peerBehind(id, msgCDN, cdnAVPs(result{code: 4}, 0x7001)...)
		b.none()
		if len(b.up) != 0 || b.failed["a"] != failCallRefused {
			t.Errorf("up %v, failed %v", b.up, b.failed)
		}
		b.ack()
		if len(b.up) != 0 {
			t.Error("a call that had ended was reported established")
		}
	})
	t.Run("ended by the message that acknowledges the ICCN", func(t *testing.T) {
		b := newBed(t)
		b.establish()
		b.call("a")
		id := b.local("a")
		b.peer(id, msgICRP, avpU16(attrAssignedSessionID, 0x7001))
		b.peer(id, msgCDN, cdnAVPs(result{code: 3}, 0x7001)...)
		// The owner hears both, in order.
		b.before("established a", "ended a")
		if len(b.failed) != 0 {
			t.Errorf("failed %v", b.failed)
		}
	})
	t.Run("out of sequence", func(t *testing.T) {
		b := newBed(t)
		b.establish()
		b.call("a")
		id := b.local("a")
		b.peer(id, msgICRP, avpU16(attrAssignedSessionID, 0x7001))
		b.take()
		b.peerBehind(id, msgICRP, avpU16(attrAssignedSessionID, 0x7001))
		wantResult(t, b.one(msgCDN), result{code: 2, hasErr: true, err: 6, message: "ICRP in state established"})
		if b.failed["a"] != failCallUnacceptable {
			t.Errorf("failed %v", b.failed)
		}
	})
}

// L2TP-106: 5.3, "Where a Session ID has not yet been assigned by the
// peer, the Session ID field MUST be sent as 0 ...; where the Tunnel
// ID has not yet been assigned by the peer, the Tunnel ID MUST be
// sent as 0".
func idsAreZeroUntilAssigned(t *testing.T) {
	b := newBed(t)
	b.open()
	if h := b.one(msgSCCRQ).h; h.tunnelID != 0 || h.sessionID != 0 {
		t.Errorf("the SCCRQ's header is %+v", h)
	}
	b.peer(0, msgSCCRP, sccrpAVPs()...)
	if h := b.one(msgSCCCN).h; h.tunnelID != lnsTunnelID || h.sessionID != 0 {
		t.Errorf("the SCCCN's header is %+v", h)
	}
	b.call("a")
	if h := b.one(msgICRQ).h; h.tunnelID != lnsTunnelID || h.sessionID != 0 {
		t.Errorf("the ICRQ's header is %+v", h)
	}
	b.ack()
	b.do(item{kind: itemRelease, key: "a"})
	if h := b.one(msgCDN).h; h.sessionID != 0 {
		t.Errorf("a CDN before the ICRP has session id %d", h.sessionID)
	}
}

func TestMessagesBeforeThePeersIdIsLearnedCarryZero(t *testing.T) { idsAreZeroUntilAssigned(t) }

func TestIdsAreSentAsZeroUntilThePeerAssignsThem(t *testing.T) { idsAreZeroUntilAssigned(t) }

// L2TP-60, L2TP-68: 4.4.4, in the CDN "the same Assigned Session ID
// first sent to the receiving peer is used", before the peer's id is
// known and after. The StopCCN's half is stopCCNCarriesOurID.
func TestStopCcnAndCdnCarryTheAssignedIdFirstSent(t *testing.T) {
	stopCCNCarriesOurID(t)
	b := newBed(t)
	b.establish()
	b.call("a")
	first := b.one(msgICRQ).u16(attrAssignedSessionID)
	b.do(item{kind: itemRelease, key: "a"})
	wantU16(t, b.one(msgCDN), attrAssignedSessionID, first)

	b.call("b")
	first = b.one(msgICRQ).u16(attrAssignedSessionID)
	b.peer(first, msgICRP, avpU16(attrAssignedSessionID, 0x7002))
	b.ack()
	b.take()
	b.do(item{kind: itemRelease, key: "b"})
	w := b.one(msgCDN)
	wantU16(t, w, attrAssignedSessionID, first)
	if w.h.sessionID != 0x7002 {
		t.Errorf("the CDN's session id is %#x, want the peer's", w.h.sessionID)
	}
}

// L2TP-68, L2TP-106: a CDN the peer sent with session id 0 is matched
// by its Assigned Session ID AVP, which is the peer's own id.
func cdnWithSessionIDZero(t *testing.T) {
	b := newBed(t)
	b.establish()
	b.connect("a", 0x7001)
	b.connect("b", 0x7002)
	b.peer(0, msgCDN, cdnAVPs(result{code: 1}, 0x7002)...)
	b.none()
	if _, ended := b.down["b"]; !ended || len(b.down) != 1 {
		t.Errorf("ended %v, want b alone", b.down)
	}
	// One that names no call of ours is cleaned up in silence (row A2).
	b.peer(0, msgCDN, cdnAVPs(result{code: 1}, 0x7999)...)
	b.none()
	if len(b.down) != 1 {
		t.Errorf("ended %v", b.down)
	}
}

func TestACdnWithSessionIdZeroIsMatchedByItsAssignedSessionId(t *testing.T) { cdnWithSessionIDZero(t) }

func TestASessionIdZeroMessageIsMatchedByAssignedSessionId(t *testing.T) { cdnWithSessionIDZero(t) }

// L2TP-147, row S25: 6.12's Result Code and Assigned Session ID, the
// code by the terminate cause; no Q.931 Cause Code.
func TestACdnCarriesAResultCodeAndTheAssignedSessionId(t *testing.T) {
	for cause, code := range map[journalv1.TerminateCause]uint16{
		journalv1.TerminateCause_TERMINATE_CAUSE_LOST_CARRIER:    1,
		journalv1.TerminateCause_TERMINATE_CAUSE_USER_REQUEST:    1,
		journalv1.TerminateCause_TERMINATE_CAUSE_ADMIN_RESET:     3,
		journalv1.TerminateCause_TERMINATE_CAUSE_SESSION_TIMEOUT: 3,
		journalv1.TerminateCause_TERMINATE_CAUSE_IDLE_TIMEOUT:    3,
		journalv1.TerminateCause_TERMINATE_CAUSE_NAS_REQUEST:     3,
		journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE:    3,
		journalv1.TerminateCause_TERMINATE_CAUSE_USER_ERROR:      3,
	} {
		b := newBed(t)
		b.establish()
		b.connect("a", 0x7001)
		id := b.local("a")
		b.do(item{kind: itemRelease, key: "a", cause: cause})
		w := b.one(msgCDN)
		wantResult(t, w, result{code: code})
		wantU16(t, w, attrAssignedSessionID, id)
		if len(w.m.avps) != 2 {
			t.Errorf("the CDN carries %d AVPs, want two", len(w.m.avps))
		}
		if len(b.down) != 0 || len(b.failed) != 0 {
			t.Error("a release was reported back to its owner")
		}
	}
	// A release of a call that is not held does nothing.
	b := newBed(t)
	b.establish()
	b.do(item{kind: itemRelease, key: "nobody"})
	b.none()
}

// L2TP-147, rows A10 and R4: 6.12, "The peer MUST clean up any
// resources, and does not send back any indication of success or
// failure". The terminate cause is read from the Result Code (design,
// after table R).
func TestAReceivedCdnIsCleanedUpWithNoReply(t *testing.T) {
	lostCarrier := journalv1.TerminateCause_TERMINATE_CAUSE_LOST_CARRIER
	for _, tc := range []struct {
		sent  result
		cause journalv1.TerminateCause
		shown result
	}{
		{result{code: 1}, lostCarrier, result{code: 1}},
		{result{code: 7}, lostCarrier, result{code: 7}},
		{result{code: 3}, journalv1.TerminateCause_TERMINATE_CAUSE_ADMIN_RESET, result{code: 3}},
		{result{code: 2, hasErr: true, err: 4, message: "no room"}, lostService, result{code: 2, hasErr: true, err: 4, message: "no room"}},
		{result{code: 11, hasErr: true, err: 0, message: "bad\xfftext"}, lostService, result{code: 11, hasErr: true, message: "bad�text"}},
	} {
		b := newBed(t)
		b.establish()
		b.connect("a", 0x7001)
		b.peer(b.local("a"), msgCDN, cdnAVPs(tc.sent, 0x7001)...)
		b.none()
		b.advance(zlbDelay)
		if b.zlbs() != 1 || len(b.take()) != 0 {
			t.Error("the CDN was not acknowledged with a ZLB alone")
		}
		if got := b.down["a"]; got != (callEnd{cause: tc.cause, result: tc.shown, received: true, by: endedByCDN}) {
			t.Errorf("result %+v ended the session with %+v", tc.sent, got)
		}
		if _, held := b.tun.calls["a"]; held {
			t.Error("the call is still held")
		}
	}
	// A CDN that is itself malformed still ends the call and is not
	// answered (reading 18).
	b := newBed(t)
	b.establish()
	b.connect("a", 0x7001)
	b.peer(b.local("a"), msgCDN, avpU16(attrAssignedSessionID, 0x7001))
	b.none()
	if b.down["a"] != (callEnd{cause: lostService, by: endedByCDN}) {
		t.Errorf("a malformed CDN ended the session with %+v", b.down["a"])
	}
}

// An established call that ends without its owner releasing it is
// reported with what ended it, and the owner's log line says that: the
// peer's CDN and the peer's StopCCN are the far end's, with the Result
// Code; the operator's clear, a lost tunnel, a message of the peer's we
// answered with a CDN or a StopCCN, and a failure of our own are not.
// Before this every one of them read "ended by the far end" with
// LOST_SERVICE.
func TestTheEndOfAnEstablishedCallSaysWhatEndedIt(t *testing.T) {
	farEnd := []any{"result_received", true, "result", uint16(2), "error", uint16(4), "text", "no room"}
	for _, tc := range []struct {
		name   string
		event  func(*bed)
		by     ender
		line   string
		named  string
		result []any
	}{
		{"the peer's CDN", func(b *bed) {
			b.peer(b.local("a"), msgCDN, cdnAVPs(result{code: 2, hasErr: true, err: 4, message: "no room"}, 0x7001)...)
		}, endedByCDN, "l2tp: call ended by the far end", "CDN", farEnd},
		{"the peer's StopCCN", func(b *bed) {
			b.peer(0, msgStopCCN, avpU16(attrAssignedTunnelID, lnsTunnelID), avpResult(result{code: 2, hasErr: true, err: 4, message: "no room"}))
		}, endedByStopCCN, "l2tp: call ended by the far end", "StopCCN", farEnd},
		{"the operator's clear", func(b *bed) { b.do(item{kind: itemClear, reply: make(chan int, 1)}) },
			endedByClear, "l2tp: call ended", "tunnel cleared by the operator", nil},
		{"retransmission exhausted", func(b *bed) { b.advance(60*time.Second + 47*time.Second) },
			endedByExhaustion, "l2tp: call ended", "tunnel lost, retransmission exhausted", nil},
		{"a call message we answer with a CDN", func(b *bed) { b.peer(b.local("a"), msgICCN, iccnAVPs...) },
			endedByRejection, "l2tp: call ended", "our CDN for a message that was not acceptable", nil},
		{"a tunnel message we answer with a StopCCN", func(b *bed) { b.peer(0, msgSCCCN) },
			endedByTunnelClose, "l2tp: call ended", "tunnel closed from our side", nil},
		{"a record that cannot be written", func(b *bed) {
			b.appendErr = errors.New("journal closed")
			b.peer(0, msgHello)
			b.advance(zlbDelay)
		}, endedByFailure, "l2tp: call ended", "local failure", nil},
	} {
		b := newBed(t)
		b.establish()
		b.connect("a", 0x7001)
		tc.event(b)
		e, ended := b.down["a"]
		if !ended || e.by != tc.by {
			t.Errorf("%s: ended %t by %d, want %d", tc.name, ended, e.by, tc.by)
			continue
		}
		// The order is held: cause first, the far end's result after
		// it, and "by" last, since the suites match the line's text.
		msg, how := e.line("call")
		want := append(append([]any{"cause", e.cause.String()}, tc.result...), "by", tc.named)
		if msg != tc.line || !slices.Equal(how, want) {
			t.Errorf("%s: the line reads %q %v, want %q %v", tc.name, msg, how, tc.line, want)
		}
	}
}

// tests/45 counts the CP's lines that hold, in a row,
// "msg":"l2tp: session ended by the far end","key":"..." and
// "cause":"...","result_received":true,"result":0, for a session an
// LNS's CDN ended. The line as the JSON handler writes it keeps that
// text for both roles: key and tunnel, the cause, the four attributes
// of the peer's result with nothing between them, and "by" at the end.
func TestTheFarEndsLineKeepsItsAttributesInTheOrderTheSuitesMatch(t *testing.T) {
	e := callEnd{cause: lostService, received: true, by: endedByCDN}
	for what, key := range map[string]string{"session": "ac-lac/02:00:00:00:00:02", "call": "tg-1/l2tp-1/7"} {
		var out bytes.Buffer
		msg, how := e.line(what)
		slog.New(slog.NewJSONHandler(&out, nil)).Info(msg, append([]any{"key", key, "tunnel", "l2tp-1"}, how...)...)
		want := `"msg":"l2tp: ` + what + ` ended by the far end","key":"` + key + `","tunnel":"l2tp-1",` +
			`"cause":"TERMINATE_CAUSE_LOST_SERVICE","result_received":true,"result":0,"error":0,"text":"","by":"CDN"}`
		if !strings.Contains(out.String(), want) {
			t.Errorf("the line reads %s, want it to hold %s", out.String(), want)
		}
	}
}

// L2TP-93, L2TP-148: 6.13 is the LAC's to send and no access of ours
// has a WAN error to report.
func lacSendsNoWEN(t *testing.T) {
	b := newBed(t)
	b.cfg.profile.helloInterval = 120 * time.Second
	b.open()
	b.call("a")
	b.peer(0, msgSCCRP, sccrpAVPs()...)
	b.peer(b.local("a"), msgICRP, avpU16(attrAssignedSessionID, 0x7001))
	b.ack()
	b.advance(120 * time.Second)
	b.ack()
	b.do(item{kind: itemRelease, key: "a"})
	b.ack()
	for range 3 {
		b.advance(100 * time.Second)
		b.ack()
	}
	// Everything a session's life and its tunnel's sent, and no WEN.
	got := names(b.take())
	if got != "[SCCRQ SCCCN ICRQ ICCN HELLO CDN StopCCN]" {
		t.Errorf("a session's life sent %s", got)
	}
}

func TestTheLacSendsNoWen(t *testing.T) { lacSendsNoWEN(t) }

func TestALacSendsNoWen(t *testing.T) { lacSendsNoWEN(t) }

// L2TP-93, L2TP-148, reading 23.
func TestAReceivedWenIsAcknowledgedAndCounted(t *testing.T) {
	b := newBed(t)
	b.establish()
	b.connect("a", 0x7001)
	// 4.4.6 Call Errors: a reserved field and six counters, 26 octets.
	b.peer(b.local("a"), msgWEN, avpOctets(attrCallErrors, make([]byte, 26)))
	b.none()
	b.advance(zlbDelay)
	if b.zlbs() != 1 || b.drops["wen-received"] != 1 {
		t.Errorf("ZLBs %d, counted %v", b.zlbs(), b.drops)
	}
	if b.tun.calls["a"].state != callEstablished || len(b.down) != 0 {
		t.Error("the WEN was applied to the call")
	}
}

// L2TP-94, L2TP-149, reading 23: 6.14, the options "can change at any
// time during the life of the call".
func setLinkInfo(t *testing.T) {
	b := newBed(t)
	b.establish()
	b.connect("a", 0x7001)
	// 4.4.6 ACCM: 2 reserved octets, the send and the receive ACCM. An
	// AVP of another RFC rides along untouched.
	accm := []byte{0, 0, 0, 0, 0, 0, 0xff, 0xff, 0xff, 0xff}
	for range 2 {
		b.peer(b.local("a"), msgSLI, avpOctets(attrACCM, accm), avp{typ: 49, value: []byte{1, 2}})
		b.none()
	}
	got := b.info["a"]
	if len(got) != 2 || got[0].typ != attrACCM || !slices.Equal(got[0].value, accm) || got[1].typ != 49 {
		t.Errorf("the owner was handed %+v", got)
	}
	if b.tun.calls["a"].state != callEstablished || len(b.down) != 0 {
		t.Error("the Set-Link-Info changed the call")
	}
	// Before the call is established there is nothing to record it on.
	b.call("b")
	b.peer(b.local("b"), msgSLI, avpOctets(attrACCM, accm))
	if _, ok := b.info["b"]; ok || b.tun.calls["b"].state != callWaitReply {
		t.Error("a Set-Link-Info was recorded on a call in its exchange")
	}
}

func TestASetLinkInfoIsRecordedAndAppliedToNothing(t *testing.T) { setLinkInfo(t) }

func TestASetLinkInfoIsAcceptedAndRecordedOnAnEstablishedCall(t *testing.T) { setLinkInfo(t) }

// L2TP-46, reading 25: an LNS whose SCCRP does not advertise sync
// framing is sent no call, and the tunnel is left to its idle rule.
func TestAnLnsWithoutSyncFramingIsNotSentTheCall(t *testing.T) {
	b := newBed(t)
	b.cfg.profile.helloInterval = time.Hour
	b.open()
	b.call("a")
	b.take()
	// Framing Capabilities with the A bit alone.
	b.peer(0, msgSCCRP, avpU16(attrProtocolVersion, 0x0100), avpU32(attrFramingCapabilities, 0x2),
		avpOctets(attrHostName, []byte("lns.example")), avpU16(attrAssignedTunnelID, lnsTunnelID))
	b.one(msgSCCCN)
	b.state(tunnelEstablished)
	if b.failed["a"] != failNoSyncFraming {
		t.Errorf("the waiting call failed with %d", b.failed["a"])
	}
	b.call("b")
	b.none()
	if b.failed["b"] != failNoSyncFraming {
		t.Errorf("a later call failed with %d", b.failed["b"])
	}
	b.ack()
	b.advance(300 * time.Second)
	got := b.take()
	if len(got) == 0 || got[len(got)-1].m.typ != msgStopCCN {
		t.Errorf("after the idle-timeout the tunnel sent %s", names(got))
	}
}

// What can stop a call before its ICRQ: no session id, no serial
// number, AVPs of the owner the codec refuses. The owner is told and
// nothing is sent.
func TestACallThatCannotBePlacedFailsAlone(t *testing.T) {
	bad := []avp{avpOctets(attrProxyAuthenID, []byte{1})}
	for name, arrange := range map[string]func(b *bed) item{
		"no session id": func(b *bed) item {
			for id := 1; id <= 0xffff; id++ {
				b.tun.sessions.claim(uint16(id))
			}
			return item{kind: itemOpen, key: "a", iccn: speed}
		},
		"no serial number": func(b *bed) item {
			b.metaErr = errors.New("journal closed")
			b.tun.cfg.serials = newCallSerials(b)
			return item{kind: itemOpen, key: "a", iccn: speed}
		},
		"an ICRQ AVP out of its lengths": func(b *bed) item {
			return item{kind: itemOpen, key: "a", icrq: bad, iccn: speed}
		},
		"an ICCN AVP out of its lengths": func(b *bed) item {
			return item{kind: itemOpen, key: "a", iccn: bad}
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBed(t)
			b.establish()
			b.connect("other", 0x7009)
			b.do(arrange(b))
			b.none()
			if b.failed["a"] != failLocal || b.counts["calls-opened"] != 1 || b.counts["calls-cleared"] != 0 {
				t.Errorf("failed %v, counters %v", b.failed, b.counts)
			}
			b.state(tunnelEstablished)
			inUse := 0
			for _, until := range b.tun.sessions.held {
				if until.IsZero() {
					inUse++
				}
			}
			if name != "no session id" && inUse != 1 {
				t.Errorf("%d session ids in use, want the other call's alone", inUse)
			}
		})
	}
}

// L2TP-57, L2TP-65, L2TP-105, L2TP-191, on tunnel ids; L2TP-SPREAD-1:
// a tunnel id's top four bits are 0.
func idsAreRandomNonZeroAndQuarantined(t *testing.T) {
	now := time.Unix(3_000_000, 0)
	var next []uint16
	a := newIDAllocator(func(n int) []byte {
		if n != 2 {
			t.Fatalf("%d random octets asked for an id", n)
		}
		v := next[0]
		next = next[1:]
		return binary.BigEndian.AppendUint16(nil, v)
	})
	take := func(random uint16) uint16 {
		t.Helper()
		next = []uint16{random}
		id, ok := a.take(now)
		if !ok {
			t.Fatal("no id")
		}
		return id
	}
	// 9.1: unpredictable, so the id is what the random source says,
	// below the four bits a tunnel id keeps at 0.
	if got := take(0xbeef); got != 0x0eef {
		t.Errorf("took %#x, want the random value's low twelve bits", got)
	}
	// 5.3: never 0.
	if got := take(0); got != 1 {
		t.Errorf("a random 0 gave %#x, want a non-zero id", got)
	}
	// Unique: an id in use is not given again, and the search wraps
	// past 0.
	if got := take(0xbeef); got != 0x0ef0 {
		t.Errorf("an id in use gave %#x, want the next free one", got)
	}
	a.claim(0x0fff)
	if got := take(0x0fff); got != 2 {
		t.Errorf("the search past 0x0fff gave %#x, want 2", got)
	}
	// Quarantined: a released id is out of use until the instant
	// named, and free from it.
	a.release(0x0eef, now.Add(47*time.Second))
	if got := take(0xbeef); got != 0x0ef1 {
		t.Errorf("a quarantined id gave %#x", got)
	}
	now = now.Add(47 * time.Second)
	if got := take(0xbeef); got != 0x0eef {
		t.Errorf("after its quarantine the id gave %#x", got)
	}
	// Every id in use or quarantined: none to give.
	for id := 1; id <= tunnelIDs; id++ {
		a.claim(uint16(id))
	}
	next = []uint16{7}
	if _, ok := a.take(now); ok {
		t.Error("an id was taken from a full space")
	}
}

// L2TP-SPREAD-1, L2TP-SPREAD-2: a session id's top four bits are a
// bucket, 1 to 15, a tunnel's calls fill the buckets evenly whatever
// order they come and go in, the bits below are the random value
// (9.1), and a tunnel holds 61,440 calls and no more.
func TestSessionIdsCarryABucketGivenEvenly(t *testing.T) {
	now := time.Unix(3_000_000, 0)
	var seed uint16 = 0x9e37
	a := newSessionIDAllocator(func(int) []byte {
		seed = seed*25173 + 13849
		return binary.BigEndian.AppendUint16(nil, seed)
	})
	count := func(ids []uint16) (n [idBuckets]int) {
		for _, id := range ids {
			n[id>>idBucketShift]++
		}
		return n
	}
	var ids []uint16
	seen := map[uint16]bool{}
	for range 15 * 200 {
		id, ok := a.take(now)
		if !ok || seen[id] {
			t.Fatalf("took %#x, %v: want a new id", id, ok)
		}
		seen[id] = true
		ids = append(ids, id)
	}
	if n := count(ids); n[0] != 0 {
		t.Fatalf("%d session ids with no bucket", n[0])
	} else {
		for b := 1; b < idBuckets; b++ {
			if n[b] != 200 {
				t.Errorf("bucket %d holds %d of 3000 calls, want 200", b, n[b])
			}
		}
	}
	// The calls of four buckets leave: the next 800 go where they were.
	var kept []uint16
	for _, id := range ids {
		if b := id >> idBucketShift; b >= 3 && b <= 6 {
			a.release(id, now.Add(time.Hour))
			continue
		}
		kept = append(kept, id)
	}
	for range 800 {
		id, _ := a.take(now)
		kept = append(kept, id)
	}
	for b, n := range count(kept) {
		if b > 0 && n != 200 {
			t.Errorf("after 800 calls left and came, bucket %d holds %d, want 200", b, n)
		}
	}
	// The twelve bits below the bucket are the random value's.
	one := newSessionIDAllocator(func(int) []byte { return []byte{0x3a, 0xbc} })
	if id, _ := one.take(now); id&0x0fff != 0x0abc || id>>idBucketShift == 0 {
		t.Errorf("took %#x, want the random low bits under a bucket", id)
	}
	// A full tunnel: every bucket's 4096 ids, and then none.
	full := newSessionIDAllocator(func(int) []byte { return []byte{0, 0} })
	for i := range sessionIDs {
		if _, ok := full.take(now); !ok {
			t.Fatalf("no id for call %d of %d", i+1, sessionIDs)
		}
	}
	if id, ok := full.take(now); ok {
		t.Errorf("took %#x from a full tunnel", id)
	}
}

func TestAllocatedIdsAreRandomNonZeroAndQuarantined(t *testing.T) {
	idsAreRandomNonZeroAndQuarantined(t)
}

func TestAssignedIdsAreRandomAndNeverZero(t *testing.T) { idsAreRandomNonZeroAndQuarantined(t) }

// L2TP-191 on a tunnel: the session id of a call that ended is not
// given to another for one retransmission cycle, 47 s at the
// defaults, and a message for it meanwhile finds no session.
func TestAReleasedIdIsQuarantined(t *testing.T) {
	idsAreRandomNonZeroAndQuarantined(t)
	b := newBed(t)
	b.establish()
	b.connect("a", 0x7001)
	id := b.local("a")
	b.do(item{kind: itemRelease, key: "a"})
	b.ack()
	b.take()
	if until := b.tun.sessions.held[id]; !until.Equal(b.clock.Add(47 * time.Second)) {
		t.Errorf("the session id is held until %s, want one cycle", until)
	}
	b.peer(id, msgICCN, iccnAVPs...)
	wantResult(t, b.one(msgCDN), result{code: 2, hasErr: true, err: 5})
	// A broken peer that gives two calls the same id of its own does
	// not make one call's end forget the other.
	b.connect("x", 0x7005)
	b.connect("y", 0x7005)
	b.do(item{kind: itemRelease, key: "x"})
	if b.tun.byPeer[0x7005] != b.tun.calls["y"] {
		t.Error("the other call's peer id was forgotten")
	}
}

// L2TP-69, design choice 3: one counter per CP, reserved from the
// journal's metadata a block of 1024 at a time, so the numbers rise
// across tunnels and across a restart or a takeover.
func serialsOnlyRise(t *testing.T) {
	b := newBed(t)
	b.establish()
	second := newBed(t)
	second.cfg.id = "l2tp-tunnel-2"
	second.cfg.serials = b.cfg.serials
	second.establish()
	var got []uint32
	for i, on := range []*bed{b, second, b, second} {
		key := string(rune('a' + i))
		on.call(key)
		got = append(got, on.one(msgICRQ).u32(attrCallSerialNumber))
	}
	if !slices.Equal(got, []uint32{0, 1, 2, 3}) {
		t.Errorf("two tunnels gave %v, want one rising sequence", got)
	}
	if top := binary.BigEndian.Uint32(b.meta[callSerialKey]); top != 1024 {
		t.Errorf("the stored top is %d, want one block", top)
	}
	// A new leader starts at the stored top: what the dead one
	// reserved and did not use is skipped.
	after := newCallSerials(b)
	if n, err := after.take(); err != nil || n != 1024 {
		t.Errorf("after a restart the first number is %d (%v), want 1024", n, err)
	}
	if top := binary.BigEndian.Uint32(b.meta[callSerialKey]); top != 2048 {
		t.Errorf("the stored top is %d, want two blocks", top)
	}
	// The key moves once per block, before a number of the new block
	// is given out.
	for want := uint32(1025); want < 2048; want++ {
		if n, _ := after.take(); n != want {
			t.Fatalf("took %d, want %d", n, want)
		}
	}
	if top := binary.BigEndian.Uint32(b.meta[callSerialKey]); top != 2048 {
		t.Errorf("the key moved inside a block: %d", top)
	}
	if n, _ := after.take(); n != 2048 || binary.BigEndian.Uint32(b.meta[callSerialKey]) != 3072 {
		t.Errorf("the next block starts at %d with the top at %d", n, binary.BigEndian.Uint32(b.meta[callSerialKey]))
	}
	// 4.4.4 asks for "a significant period of time": the 32 bits wrap.
	b.meta[callSerialKey] = []byte{0xff, 0xff, 0xff, 0xff}
	wrap := newCallSerials(b)
	if n, _ := wrap.take(); n != 0xffffffff {
		t.Errorf("took %d, want the last number", n)
	}
	if n, _ := wrap.take(); n != 0 {
		t.Errorf("took %d, want the wrap to 0", n)
	}

	// A counter that cannot be read or written gives no number, and
	// gives one again when the journal answers.
	b.metaErr = errors.New("journal closed")
	broken := newCallSerials(b)
	if _, err := broken.take(); err == nil {
		t.Error("a number without a readable counter")
	}
	b.metaErr = nil
	b.meta[callSerialKey] = []byte{1, 2, 3}
	if _, err := broken.take(); err == nil {
		t.Error("a number from a counter that is not 4 octets")
	}
	delete(b.meta, callSerialKey)
	failing := &failingSet{bed: b}
	unwritten := newCallSerials(failing)
	if _, err := unwritten.take(); err == nil {
		t.Error("a number from a block that was not reserved")
	}
	failing.ok = true
	if n, err := unwritten.take(); err != nil || n != 0 {
		t.Errorf("took %d (%v) once the journal answered, want 0", n, err)
	}
}

// failingSet is a metadata store whose writes fail until ok.
type failingSet struct {
	*bed
	ok bool
}

func (f *failingSet) SetMeta(name string, val []byte) error {
	if !f.ok {
		return errors.New("journal closed")
	}
	return f.bed.SetMeta(name, val)
}

func TestCallSerialNumbersRiseAcrossTunnelsAndRestarts(t *testing.T) { serialsOnlyRise(t) }

func TestCallSerialNumbersOnlyRiseAcrossTunnelsAndRestarts(t *testing.T) { serialsOnlyRise(t) }

// ADR 0128: a call keeps its ICRQ's and ICCN's AVPs as they arrived,
// one after the other, up to the cap, and a call that went past it is
// counted once however many messages were cut.
func TestACallKeepsItsRequestAvpsWithinTheCap(t *testing.T) {
	b := newBed(t)
	b.open()
	in := &connectedCall{}
	icrq, iccn := bytes.Repeat([]byte{1}, 600), bytes.Repeat([]byte{2}, 600)
	b.tun.keepRequest(in, icrq)
	if !bytes.Equal(in.requestAVPs, icrq) || b.counts["request-truncated"] != 0 {
		t.Fatalf("after the ICRQ: %d bytes, counted %d", len(in.requestAVPs), b.counts["request-truncated"])
	}
	b.tun.keepRequest(in, iccn)
	if len(in.requestAVPs) != pipeline.RequestCap || !bytes.Equal(in.requestAVPs[:600], icrq) || !bytes.Equal(in.requestAVPs[600:], iccn[:pipeline.RequestCap-600]) ||
		b.counts["request-truncated"] != 1 {
		t.Fatalf("after the ICCN: %d bytes, counted %d", len(in.requestAVPs), b.counts["request-truncated"])
	}
	b.tun.keepRequest(in, iccn)
	if len(in.requestAVPs) != pipeline.RequestCap || b.counts["request-truncated"] != 1 {
		t.Fatalf("a call already at the cap: %d bytes, counted %d", len(in.requestAVPs), b.counts["request-truncated"])
	}
}
