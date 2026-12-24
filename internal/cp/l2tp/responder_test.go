// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"bytes"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
)

// A tunnel a peer opens on a tunnel group, driven by hand on the bed:
// the receiver's rows of 7.2.1, tunnel authentication as the
// responder, the LNS's table of 7.4.2 and what a restore does with
// such a tunnel. The peer is the bed's LAC (tunnel_test.go).

// L2TP-156 (rfc2661 7.2.1 row C3; design reading 2, rows S1 to S3, S7
// and S11 to S14): an SCCRQ that reaches the CP and fails a CP-side
// test is answered with a StopCCN from a tunnel that lives for one
// retention. The tests run in design step 1's order: the Host Name the
// peer entry requires, the tunnel limit, the Protocol Version, then
// tunnel authentication and the AVP rules. Row S15 is no SCCRQ: a
// tunnel is made for an SCCRQ and for nothing else.
func TestAnSccrqThatFailsACpSideTestIsAnsweredWithAStopCcn(t *testing.T) {
	version := avpU16(attrProtocolVersion, 0x0200)
	other := func(more ...avp) []avp { return append(sccrqAVPs()[1:], more...) }
	unknown := avp{typ: 999, m: true}
	challenge := avpOctets(attrChallenge, []byte("challenge"))
	for _, c := range []struct {
		name     string
		hostName string
		over     bool
		avps     []avp
		want     result
		// The StopCCN's header: the peer's Assigned Tunnel ID, zero when
		// its SCCRQ gave none.
		peerID  uint16
		authens uint64
	}{
		{name: "S1 another Host Name than the peer entry requires", hostName: "lac.wanted", avps: sccrqAVPs(), want: resultHostNameRefused, peerID: lnsTunnelID},
		{name: "S1 before the limit and the version", hostName: "lac.wanted", over: true, avps: other(version), want: resultHostNameRefused, peerID: lnsTunnelID},
		{name: "S1 no Host Name at all", hostName: "lac.wanted", avps: append(sccrqAVPs()[:1], sccrqAVPs()[2:]...), want: resultHostNameRefused, peerID: lnsTunnelID},
		{name: "S2 over the tunnel limit", over: true, avps: sccrqAVPs(), want: resultTunnelLimit, peerID: lnsTunnelID},
		{name: "S2 before the version", over: true, avps: other(version), want: resultTunnelLimit, peerID: lnsTunnelID},
		{name: "S3 Protocol Version 2.0", avps: other(version), want: resultVersionUnsupported, peerID: lnsTunnelID},
		{name: "S3 before a Challenge and no secret", avps: other(version, challenge), want: resultVersionUnsupported, peerID: lnsTunnelID},
		{name: "S7 a Challenge and no secret", avps: sccrqAVPs(challenge), want: resultNoSecret, peerID: lnsTunnelID, authens: 1},
		{name: "S7 before a malformed AVP", avps: sccrqAVPs(challenge, unknown), want: resultNoSecret, peerID: lnsTunnelID, authens: 1},
		{name: "S11 an unknown mandatory AVP", avps: sccrqAVPs(unknown), want: general(generalUnknownMandatoryAvp, "vendor 0 attribute 999"), peerID: lnsTunnelID},
		{name: "S13 a Receive Window Size of zero", avps: sccrqAVPs(avpU16(attrReceiveWindowSize, 0)), want: resultValueOutOfRange, peerID: lnsTunnelID},
		{name: "S13 an Assigned Tunnel ID of zero", avps: append(sccrqAVPs()[:3], avpU16(attrAssignedTunnelID, 0)), want: resultValueOutOfRange},
		{name: "S14 no Framing Capabilities", avps: append(sccrqAVPs()[:2], sccrqAVPs()[3]), want: general(generalVendorSpecific, "missing Framing Capabilities"), peerID: lnsTunnelID},
		{name: "S14 no Protocol Version", avps: other(), want: general(generalVendorSpecific, "missing Protocol Version"), peerID: lnsTunnelID},
		{name: "S14 no Assigned Tunnel ID", avps: sccrqAVPs()[:3], want: general(generalVendorSpecific, "missing Assigned Tunnel ID")},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newGroupBed(t)
			b.cfg.serverName = c.hostName
			b.request(c.over, c.avps...)
			w := b.one(msgStopCCN)
			wantResult(t, w, c.want)
			// 4.4.3, L2TP-60: the StopCCN carries our Assigned Tunnel ID
			// and is addressed with the peer's.
			wantU16(t, w, attrAssignedTunnelID, 0x0102)
			if w.h.tunnelID != c.peerID || w.h.ns != 0 || w.h.nr != 1 {
				t.Errorf("the StopCCN's header %+v, want tunnel %d, Ns 0, Nr 1", w.h, c.peerID)
			}
			b.state(tunnelStopped)
			if b.counts["tunnels-refused"] != 1 || b.counts["tunnels-accepted"] != 0 || b.counts["authentication-failures"] != c.authens {
				t.Errorf("counters %v", b.counts)
			}
			// ADR 0070 point 2 and ADR 0073 point 5: the record, the
			// entity with the peer's id and port, then the StopCCN.
			b.before("record state=WAIT_CTL_CONN", "apply peer=")
			b.before("apply peer=", "transmit StopCCN")
			if f := b.facts[0]; f.peerTunnelID != c.peerID || f.peerPort != lnsPort || f.localTunnelID != 0x0102 {
				t.Errorf("the entity was applied with %+v", f)
			}
			if !slices.Equal(b.ended, []failure{failTunnelRefused}) && !slices.Equal(b.ended, []failure{failAuthentication}) {
				t.Errorf("the tunnel ended %v", b.ended)
			}
			// Row C3, L2TP-128: kept for the retention of choice 1, then
			// gone with its record and its entity.
			b.ack()
			b.advance(46 * time.Second)
			if len(b.removed) != 0 {
				t.Fatal("the refusing tunnel went before its retention ended")
			}
			b.advance(time.Second)
			if len(b.removed) != 1 || len(b.deleted) != 1 || !b.tun.gone {
				t.Errorf("after the retention: entity deleted %d, record deleted %d", len(b.removed), len(b.deleted))
			}
		})
	}
}

// L2TP-134, L2TP-135, L2TP-136 (rfc2661 6.1 to 6.3; row C2): the three
// messages of the control connection carry what section 6 requires of
// each, in both roles: our SCCRQ and SCCCN on a tunnel we open, our
// SCCRP on one a peer opens, with the Host Name of the tunnel profile
// and our Assigned Tunnel ID, addressed with the peer's.
func TestSccrqSccrpAndScccnCarryTheirRequiredAvps(t *testing.T) {
	b := newBed(t)
	b.open()
	sccrq := b.one(msgSCCRQ)
	if got := present(sccrq, attrProtocolVersion, attrHostName, attrFramingCapabilities, attrAssignedTunnelID); len(got) != 4 {
		t.Errorf("the SCCRQ carries %v of 6.1's four", got)
	}
	b.peer(0, msgSCCRP, sccrpAVPs()...)
	if scccn := b.one(msgSCCCN); len(scccn.m.avps) != 0 || scccn.h.tunnelID != lnsTunnelID {
		t.Errorf("the SCCCN carries %d AVPs to tunnel %d, want the Message Type alone", len(scccn.m.avps), scccn.h.tunnelID)
	}

	b = newGroupBed(t)
	b.request(false, sccrqAVPs(avpU16(attrReceiveWindowSize, 8), avpOctets(attrVendorName, []byte("a LAC")))...)
	w := b.one(msgSCCRP)
	if w.h.tunnelID != lnsTunnelID || w.h.sessionID != 0 || w.h.ns != 0 || w.h.nr != 1 {
		t.Errorf("the SCCRP's header %+v, want the peer's tunnel id, Ns 0 and Nr 1", w.h)
	}
	wantU16(t, w, attrProtocolVersion, 0x0100)
	wantU32(t, w, attrFramingCapabilities, 0x3)
	wantU16(t, w, attrAssignedTunnelID, 0x0102)
	wantU32(t, w, attrBearerCapabilities, 0)
	wantU16(t, w, attrReceiveWindowSize, 4)
	wantU16(t, w, attrFirmwareRevision, 1*256+4)
	if string(w.value(attrHostName)) != "lns.example" || string(w.value(attrVendorName)) != vendorName {
		t.Errorf("Host Name %q and Vendor Name %q", w.value(attrHostName), w.value(attrVendorName))
	}
	if got := present(w, attrChallenge, attrChallengeResponse, attrTieBreaker); len(got) != 0 {
		t.Errorf("an SCCRP of a tunnel with no secret carries %v", got)
	}
	for _, a := range w.m.avps {
		// 4.4.3: the M bit of the Firmware Revision and the Vendor Name
		// "MUST be set to 0", of the others to 1.
		if want := a.typ != attrFirmwareRevision && a.typ != attrVendorName; a.m != want || a.hide {
			t.Errorf("%s has M %t and H %t", avpSpecs[a.typ].name, a.m, a.hide)
		}
	}
	b.state(tunnelWaitConn)
	// Row C2 and ADR 0070 point 2: the record, the entity with the
	// peer's id and port, then the SCCRP, whose record holds the new Nr.
	b.before("record state=WAIT_CTL_CONN ns=0 nr=0", "apply peer=8738 port=40001")
	b.before("apply peer=8738 port=40001", "record state=WAIT_CTL_CONN ns=1 nr=1 queue=1")
	b.before("record state=WAIT_CTL_CONN ns=1 nr=1 queue=1", "transmit SCCRP")
	if rec := b.records[0]; rec.GetRole() != journalv1.L2TpTunnelRecord_ROLE_LNS || rec.GetCircuit() != "tg-1" || rec.GetPeerTunnelId() != lnsTunnelID || rec.GetPeerPort() != lnsPort {
		t.Errorf("the first record %v", rec)
	}
	s := b.tun.snapshot()
	if s.peerReceiveWindow != 8 || s.peerHostName != "lac.example" || s.peerVendorName != "a LAC" || s.peerTunnelID != lnsTunnelID || s.peerPort != lnsPort {
		t.Errorf("snapshot %+v", s)
	}
	if b.counts["tunnels-accepted"] != 1 || b.counts["tunnels-opened"] != 0 {
		t.Errorf("counters %v", b.counts)
	}
	// Row C10: the SCCCN establishes; the record holds it before the
	// ZLB that acknowledges the SCCCN leaves, and a Hello follows the
	// profile's interval.
	b.peer(0, msgSCCCN)
	b.state(tunnelEstablished)
	b.advance(zlbDelay)
	b.before("record state=ESTABLISHED ns=1 nr=2", "transmit ZLB")
	if s := b.tun.snapshot(); s.authenticated || s.establishedAt.IsZero() {
		t.Errorf("snapshot %+v", s)
	}
	b.take()
	b.advance(60 * time.Second)
	b.one(msgHello)

	// 4.4.3: without a Receive Window Size "the peer must assume a
	// Window Size of 4".
	b = newGroupBed(t)
	b.request(false, sccrqAVPs()...)
	if got := b.tun.snapshot().peerReceiveWindow; got != 4 {
		t.Errorf("the assumed window is %d", got)
	}
}

// L2TP-97 names the table's test by this name.
func TestControlConnectionStateTable(t *testing.T) { TestEveryCellOfTheControlConnectionTable(t) }

// L2TP-98, L2TP-62, L2TP-63 (rfc2661 5.1.1, 4.4.3; ADR 0075 point 7;
// design "The control channel"): a Challenge received in an SCCRQ is
// answered in the SCCRP, with the SCCRP's type as the CHAP ID, and a
// tunnel group's entry with a secret always challenges in its SCCRP
// and requires the response in the SCCCN, with the SCCCN's type as the
// ID. "A responder whose peer holds the secret and does not challenge
// (xl2tpd's default) still answers the peer's SCCRQ and still
// challenges it." As the initiator, the SCCRP's Challenge is answered
// in the SCCCN.
func TestAChallengeIsAnsweredInTheFollowingSccrpOrScccn(t *testing.T) {
	theirs := []byte("the peer's challenge")
	for name, challenged := range map[string]bool{"the peer challenges": true, "the peer does not challenge": false} {
		t.Run(name, func(t *testing.T) {
			b := newGroupBed(t)
			b.cfg.secret = []byte("s3cret")
			avps := sccrqAVPs()
			if challenged {
				avps = append(avps, avpOctets(attrChallenge, theirs))
			}
			b.request(false, avps...)
			w := b.one(msgSCCRP)
			got, answered := w.m.value(0, attrChallengeResponse)
			if answered != challenged || challenged && !bytes.Equal(got, response(2, "s3cret", theirs)) {
				t.Errorf("Challenge Response %x (present %t)", got, answered)
			}
			ours := w.value(attrChallenge)
			if len(ours) != 16 || ours[0] != 3 {
				t.Fatalf("our Challenge %v, want 16 random octets", ours)
			}
			b.peer(0, msgSCCCN, avpOctets(attrChallengeResponse, response(3, "s3cret", ours)))
			b.state(tunnelEstablished)
			if !b.tun.snapshot().authenticated || len(b.take()) != 0 {
				t.Error("the tunnel is not authenticated, or something answered the SCCCN")
			}
		})
	}
	// As the initiator (row C6).
	b := newBed(t)
	b.cfg.secret = []byte("s3cret")
	b.open()
	ours := b.one(msgSCCRQ).value(attrChallenge)
	b.peer(0, msgSCCRP, sccrpAVPs(avpOctets(attrChallengeResponse, response(2, "s3cret", ours)), avpOctets(attrChallenge, theirs))...)
	if got := b.one(msgSCCCN).value(attrChallengeResponse); !bytes.Equal(got, response(3, "s3cret", theirs)) {
		t.Errorf("the SCCCN's Challenge Response %x", got)
	}
}

// L2TP-99, L2TP-158, L2TP-163 (rfc2661 5.1.1, 7.2.1 row C11; rows S5
// and S6): "If the expected response and response received from a
// peer does not match, establishment of the tunnel MUST be
// disallowed": a Challenge Response that is absent or wrong, in the
// SCCCN as the responder or in the SCCRP as the initiator, is answered
// with a StopCCN, result 4.
func TestAWrongChallengeResponseRefusesTheTunnel(t *testing.T) {
	for name, scccn := range map[string][]avp{
		"absent in the SCCCN": nil,
		"wrong in the SCCCN":  {avpOctets(attrChallengeResponse, response(3, "another", []byte("x")))},
		// The response to an SCCRP's challenge is not one to ours.
		"computed for an SCCRP": {avpOctets(attrChallengeResponse, response(2, "s3cret", []byte{3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18}))},
	} {
		t.Run(name, func(t *testing.T) {
			b := newGroupBed(t)
			b.cfg.secret = []byte("s3cret")
			b.request(false, sccrqAVPs()...)
			b.take()
			b.peer(0, msgSCCCN, scccn...)
			wantResult(t, b.one(msgStopCCN), resultAuthenticationFailed)
			b.state(tunnelStopped)
			if b.counts["tunnels-refused"] != 1 || b.counts["authentication-failures"] != 1 || !slices.Equal(b.ended, []failure{failAuthentication}) {
				t.Errorf("counters %v, ended %v", b.counts, b.ended)
			}
		})
	}
	b := newBed(t)
	b.cfg.secret = []byte("s3cret")
	b.open()
	b.take()
	b.peer(0, msgSCCRP, sccrpAVPs(avpOctets(attrChallengeResponse, response(2, "another", []byte("x"))))...)
	wantResult(t, b.one(msgStopCCN), resultAuthenticationFailed)
	b.state(tunnelStopped)
}

// L2TP-62, L2TP-63 (rfc2661 5.1.1; ADR 0075 point 7; row S7): with no
// secret no Challenge is sent and a peer's is refused, in its SCCRQ as
// the responder and in its SCCRP as the initiator.
func TestAPeersChallengeIsRefusedWithoutASecret(t *testing.T) {
	b := newGroupBed(t)
	b.request(false, sccrqAVPs(avpOctets(attrChallenge, []byte("challenge")))...)
	wantResult(t, b.one(msgStopCCN), resultNoSecret)
	b.state(tunnelStopped)

	b = newBed(t)
	b.open()
	if b.one(msgSCCRQ).value(attrChallenge) != nil {
		t.Error("a Challenge without a secret")
	}
	b.peer(0, msgSCCRP, sccrpAVPs(avpOctets(attrChallenge, []byte("challenge")))...)
	wantResult(t, b.one(msgStopCCN), resultNoSecret)
	b.state(tunnelStopped)
}

// ADR 0070 point 2 (design "The control channel", an as-built
// choice): a peer's SCCRQ whose tunnel cannot be recorded or placed is
// not answered, since nothing may leave without the record and
// nothing can without the entity; an SCCRP the journal refuses does
// not leave either. With every tunnel id in use no tunnel is made.
func TestAnSccrqIsNotAnsweredWithoutItsRecordAndItsEntity(t *testing.T) {
	for _, c := range []struct {
		name  string
		fault func(*bed)
	}{
		{"the record", func(b *bed) { b.appendErr = errors.New("journal closed") }},
		{"the entity", func(b *bed) { b.applyErr = errors.New("the user plane refuses") }},
		{"the SCCRP's own write", func(b *bed) { b.cfg.journal = &failAfter{bed: b, left: 1} }},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newGroupBed(t)
			c.fault(b)
			b.request(false, sccrqAVPs()...)
			b.none()
			if !b.tun.gone || !slices.Equal(b.ended, []failure{failLocal}) || len(b.removed) != 1 || b.counts["tunnels-accepted"] != 0 {
				t.Errorf("gone %t, ended %v, entity deleted %d, counters %v", b.tun.gone, b.ended, len(b.removed), b.counts)
			}
		})
	}
	b := newGroupBed(t)
	for id := 1; id <= 0xffff; id++ {
		b.cfg.ids.claim(uint16(id))
	}
	if _, ok := acceptTunnel(b.cfg, b, b.clock, nil, lnsTunnelID, lnsPort, false); ok {
		t.Error("a tunnel was made with every id in use")
	}
}

// L2TP-116, L2TP-169 (rfc2661 5.6; ADR 0075 point 4; row C14): the
// idle rule is the same for a tunnel a peer opened, and it is 5.6's:
// "After the last session is cleared, the control connection MAY be
// torn down". A tunnel that has had no session yet is not closed when
// it establishes, whatever idle-timeout says: its peer opened it to
// place a call. When its last call clears it is closed at once with
// the leaf unset, and after the timeout with it set, unless a call
// arrives first.
func TestATunnelAPeerOpenedIsClosedWhenItsLastCallClears(t *testing.T) {
	b := newGroupBed(t)
	b.cfg.profile.idleTimeout = 0
	b.answer()
	b.advance(30 * time.Second)
	b.none()
	b.state(tunnelEstablished)
	key := b.pickUp(0x7001)
	b.peer(b.tun.calls[key].local, msgCDN, cdnAVPs(result{code: cdnLossOfCarrier}, 0x7001)...)
	wantResult(t, b.one(msgStopCCN), resultTunnelCleared)
	b.state(tunnelStopped)

	b = newGroupBed(t)
	// No Hello in the way: the bed's peer acknowledges only when told.
	b.cfg.profile.helloInterval = time.Hour
	b.answer()
	key = b.pickUp(0x7001)
	b.peer(b.tun.calls[key].local, msgCDN, cdnAVPs(result{code: cdnLossOfCarrier}, 0x7001)...)
	b.none()
	b.advance(200 * time.Second)
	b.take()
	b.pickUp(0x7002)
	b.advance(200 * time.Second)
	b.state(tunnelEstablished)
	for _, w := range b.take() {
		if w.m.typ == msgStopCCN {
			t.Fatal("the idle-timeout ran on under a new call")
		}
	}
}

// L2TP-SEC-2 (rfc3193 3.1; rfc2661 5.7; row C14, choice 1): a tunnel
// we close is closed with a StopCCN and its state kept for the
// retransmission cycle after it, whichever end opened it.
func TestClosingATunnelSendsAStopCcnAndKeepsStateForTheCycle(t *testing.T) {
	for _, c := range []struct {
		name string
		up   func(t *testing.T) *bed
	}{
		{"a tunnel we opened", func(t *testing.T) *bed { b := newBed(t); b.establish(); return b }},
		{"a tunnel a peer opened", func(t *testing.T) *bed { b := newGroupBed(t); b.answer(); return b }},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := c.up(t)
			b.do(item{kind: itemClear, reply: make(chan int, 1)})
			w := b.one(msgStopCCN)
			wantResult(t, w, resultTunnelCleared)
			wantU16(t, w, attrAssignedTunnelID, 0x0102)
			b.state(tunnelStopped)
			b.ack()
			b.advance(46 * time.Second)
			if b.tun.gone || len(b.deleted) != 0 {
				t.Fatal("the state went before the cycle ended")
			}
			b.advance(time.Second)
			if !b.tun.gone || len(b.deleted) != 1 || len(b.removed) != 1 {
				t.Errorf("after the cycle: gone %t, record deleted %d, entity deleted %d", b.tun.gone, len(b.deleted), len(b.removed))
			}
		})
	}
}

// ADR 0070 point 5 (row S34): a tunnel a restore finds in wait-ctl-conn
// is withdrawn, and "One StopCCN ... is sent when the record holds the
// peer's id": behind the SCCRP the record's queue holds, from a tunnel
// kept for the retention. A record that holds no id of the peer's
// sends nothing and is deleted at once.
func TestATunnelInWaitCtlConnIsWithdrawnWithAStopCcnAtARestore(t *testing.T) {
	old := newGroupBed(t)
	old.request(false, sccrqAVPs()...)
	b := newGroupBed(t)
	b.tun = restoreTunnel(b.cfg, b, old.records[len(old.records)-1], nil, b.clock)
	if b.tun == nil {
		t.Fatal("the record was finished with nothing sent")
	}
	b.state(tunnelWaitConn)
	b.drain()
	b.state(tunnelStopped)
	// The SCCRP is retransmitted from the record's queue; the peer's
	// acknowledgement lets the StopCCN leave behind it.
	if w := b.one(msgSCCRP); w.h.ns != 0 || w.h.tunnelID != lnsTunnelID {
		t.Errorf("the SCCRP left with %+v", w.h)
	}
	b.peerNs = 1
	b.ack()
	b.advance(zlbDelay)
	w := b.one(msgStopCCN)
	wantResult(t, w, resultTunnelWithdrawn)
	wantU16(t, w, attrAssignedTunnelID, 0x0102)
	if w.h.tunnelID != lnsTunnelID || w.h.ns != 1 {
		t.Errorf("the StopCCN's header %+v", w.h)
	}
	if !slices.Equal(b.ended, []failure{failWithdrawn}) || len(b.removed) != 0 {
		t.Errorf("ended %v, entity deleted %d", b.ended, len(b.removed))
	}
	b.ack()
	b.advance(47 * time.Second)
	if len(b.removed) != 1 || len(b.deleted) != 1 {
		t.Errorf("after the retention: entity deleted %d, record deleted %d", len(b.removed), len(b.deleted))
	}

	// The record of an SCCRQ that gave no Assigned Tunnel ID, as it was
	// first written.
	old = newGroupBed(t)
	old.request(false, sccrqAVPs()[:3]...)
	b = newGroupBed(t)
	if got := restoreTunnel(b.cfg, b, old.records[0], nil, b.clock); got != nil {
		t.Fatal("a record with no id of the peer's kept a tunnel")
	}
	if len(b.sent) != 0 || len(b.removed) != 1 || len(b.deleted) != 1 {
		t.Errorf("sent %d, entity deleted %d, record deleted %d", len(b.sent), len(b.removed), len(b.deleted))
	}
}

// The 7.4.2 table (L2TP-101, L2TP-168, L2TP-174 to L2TP-177; design
// "The LNS's incoming call", rows N1 to N10), every cell. Row N9 in
// wait-connect has no event here: a call has no owner before its ICCN
// is accepted, so nothing of ours can ask to close it.
func TestEveryCellOfTheLnsIncomingCallTable(t *testing.T) {
	const peer = 0x7001
	unknown := avp{typ: 999, m: true}
	cases := []struct {
		row string
		// The call's state before the event: none, wait-connect or
		// established.
		ringing, connected bool
		event              func(b *bed, local uint16)
		sends              messageType
		result             result
		// The header Session ID of what is sent, and whether a CDN's
		// Assigned Session ID AVP is our id of the call or zero.
		to   uint16
		ours bool
		// What becomes of the call: held in this state, or gone; and
		// whether its owner hears it ended.
		state callState
		held  bool
		ended bool
	}{
		{row: "N1 idle, Receive ICRQ acceptable: Send ICRP, wait-connect",
			event: func(b *bed, _ uint16) { b.peer(0, msgICRQ, lacICRQ(peer)...) }, sends: msgICRP, to: peer, state: callWaitConnect, held: true},
		{row: "N2 idle, Receive ICRQ not acceptable: Send CDN, Clean up",
			event: func(b *bed, _ uint16) { b.peer(0, msgICRQ, lacICRQ(peer, unknown)...) },
			sends: msgCDN, result: general(generalUnknownMandatoryAvp, "vendor 0 attribute 999"), to: peer},
		{row: "N3 idle, Receive ICRP: Send CDN, Clean up",
			event: func(b *bed, _ uint16) { b.peer(0x4444, msgICRP, avpU16(attrAssignedSessionID, peer)) },
			sends: msgCDN, result: resultUnknownSession, to: peer},
		{row: "N4 idle, Receive ICCN: Clean up, and the CDN of row S37",
			event: func(b *bed, _ uint16) { b.peer(0x4444, msgICCN, lacICCN()...) },
			sends: msgCDN, result: resultUnknownSession},
		{row: "N5 wait-connect, Receive ICCN acceptable: Prepare for data, established", ringing: true,
			event: func(b *bed, local uint16) { b.peer(local, msgICCN, lacICCN()...) }, state: callEstablished, held: true},
		{row: "N6 wait-connect, Receive ICCN not acceptable: Send CDN, Clean up", ringing: true,
			event: func(b *bed, local uint16) { b.peer(local, msgICCN, lacICCN(unknown)...) },
			sends: msgCDN, result: general(generalUnknownMandatoryAvp, "vendor 0 attribute 999"), to: peer, ours: true},
		{row: "N7 wait-connect, Receive ICRQ: Send CDN, Clean up", ringing: true,
			event: func(b *bed, local uint16) { b.peer(local, msgICRQ, lacICRQ(0x7009)...) },
			sends: msgCDN, result: general(generalVendorSpecific, "ICRQ in state wait-connect"), to: peer, ours: true},
		{row: "N7 wait-connect, Receive ICRP: Send CDN, Clean up", ringing: true,
			event: func(b *bed, local uint16) { b.peer(local, msgICRP, avpU16(attrAssignedSessionID, peer)) },
			sends: msgCDN, result: general(generalVendorSpecific, "ICRP in state wait-connect"), to: peer, ours: true},
		{row: "N8 idle, Receive CDN: Clean up",
			event: func(b *bed, _ uint16) { b.peer(0x4444, msgCDN, cdnAVPs(result{code: cdnLossOfCarrier}, peer)...) }},
		{row: "N8 wait-connect, Receive CDN: Clean up", ringing: true,
			event: func(b *bed, local uint16) { b.peer(local, msgCDN, cdnAVPs(result{code: cdnLossOfCarrier}, peer)...) }},
		{row: "N8 established, Receive CDN: Clean up", ringing: true, connected: true,
			event: func(b *bed, local uint16) { b.peer(local, msgCDN, cdnAVPs(result{code: cdnLossOfCarrier}, peer)...) }, ended: true},
		{row: "N9 established, Local Close request: Send CDN, Clean up", ringing: true, connected: true,
			event: func(b *bed, local uint16) {
				b.do(item{kind: itemRelease, key: lnsKey("tg-1", b.cfg.id, local), cause: userRequest})
			}, sends: msgCDN, result: resultCallLostCarrier, to: peer, ours: true},
		{row: "N10 established, Receive ICRQ: Send CDN, Clean up", ringing: true, connected: true,
			event: func(b *bed, local uint16) { b.peer(local, msgICRQ, lacICRQ(0x7009)...) },
			sends: msgCDN, result: general(generalVendorSpecific, "ICRQ in state established"), to: peer, ours: true, ended: true},
		{row: "N10 established, Receive ICRP: Send CDN, Clean up", ringing: true, connected: true,
			event: func(b *bed, local uint16) { b.peer(local, msgICRP, avpU16(attrAssignedSessionID, peer)) },
			sends: msgCDN, result: general(generalVendorSpecific, "ICRP in state established"), to: peer, ours: true, ended: true},
		{row: "N10 established, Receive ICCN: Send CDN, Clean up", ringing: true, connected: true,
			event: func(b *bed, local uint16) { b.peer(local, msgICCN, lacICCN()...) },
			sends: msgCDN, result: general(generalVendorSpecific, "ICCN in state established"), to: peer, ours: true, ended: true},
	}
	for _, tc := range cases {
		t.Run(tc.row, func(t *testing.T) {
			b := newGroupBed(t)
			b.answer()
			var local uint16
			if tc.ringing {
				local = b.ring(peer)
			}
			if tc.connected {
				b.peer(local, msgICCN, lacICCN()...)
			}
			b.take()
			tc.event(b, local)
			got := b.take()
			switch {
			case tc.sends == 0 && len(got) != 0:
				t.Fatalf("transmitted %s, want nothing", names(got))
			case tc.sends != 0 && (len(got) != 1 || got[0].m.typ != tc.sends):
				t.Fatalf("transmitted %s, want one %s", names(got), tc.sends)
			case tc.sends == msgICRP:
				local = got[0].u16(attrAssignedSessionID)
				fallthrough
			case tc.sends == msgCDN:
				if got[0].h.sessionID != tc.to {
					t.Errorf("the %s's header names session %d, want %d", tc.sends, got[0].h.sessionID, tc.to)
				}
			}
			if tc.sends == msgCDN {
				wantResult(t, got[0], tc.result)
				// 4.4.4: the CDN carries our id of the session, zero
				// when we hold none (row S37).
				assigned := uint16(0)
				if tc.ours {
					assigned = local
				}
				wantU16(t, got[0], attrAssignedSessionID, assigned)
			}
			key := lnsKey("tg-1", b.cfg.id, local)
			c, held := b.tun.calls[key]
			if held != tc.held || held && c.state != tc.state {
				t.Errorf("the call is held: %t, in state %d; want %t and %d", held, c.state, tc.held, tc.state)
			}
			if _, ended := b.down[key]; ended != tc.ended {
				t.Errorf("the call's owner heard it ended: %t, want %t", ended, tc.ended)
			}
			// Reading 1: a call message ends its call and never the
			// tunnel. The idle-timeout keeps the emptied tunnel.
			b.state(tunnelEstablished)
		})
	}
}

// L2TP-142 (rfc2661 6.7; row N1; ADR 0070 point 2): the ICRP carries
// the Message Type and our Assigned Session ID and nothing else, is
// addressed with the peer's session id, and the record holds the call
// before it leaves. Our id is random and never zero.
func TestIcrpCarriesTheAssignedSessionId(t *testing.T) {
	b := newGroupBed(t)
	b.answer()
	b.log = nil
	b.peer(0, msgICRQ, lacICRQ(0x7001)...)
	w := b.one(msgICRP)
	if len(w.m.avps) != 1 || w.m.avps[0].typ != attrAssignedSessionID || !w.m.avps[0].m || w.m.avps[0].hide {
		t.Fatalf("the ICRP carries %+v", w.m.avps)
	}
	// The bed's random source counts on from the tunnel id, and the
	// first call of a tunnel is in bucket 1 (ADR 0131).
	if local := w.u16(attrAssignedSessionID); local != 0x1304 || w.h.sessionID != 0x7001 || w.h.tunnelID != lnsTunnelID {
		t.Errorf("our session id %#x in an ICRP to session %#x of tunnel %#x", local, w.h.sessionID, w.h.tunnelID)
	}
	b.before("record state=ESTABLISHED ns=2 nr=3 queue=1 calls=1", "transmit ICRP")
	rec := b.records[len(b.records)-1].GetCalls()[0]
	if rec.GetKey() != "tg-1/l2tp-tunnel-1.4868" || rec.GetLocalSessionId() != 0x1304 || rec.GetPeerSessionId() != 0x7001 || rec.GetCallSerialNumber() != 4242 {
		t.Errorf("the record's call %v", rec)
	}
	if b.counts["calls-accepted"] != 1 || b.counts["calls-opened"] != 0 || b.tun.snapshot().sessions != 1 {
		t.Errorf("counters %v, sessions %d", b.counts, b.tun.snapshot().sessions)
	}
}

// L2TP-168 (rfc2661 7.4; ADR 0076 point 12; rows N2 and S23): an ICRQ
// on a tunnel at the profile's session limit is answered with a CDN,
// result 4, and so is one when no session id is free. The other
// refusals of row N2: a tunnel that is not established yet (4.4.2's
// general error 1), no frontend for the access protocol (result 5),
// a malformed ICRQ and an Assigned Session ID of zero (rows S13 and
// S14). Each CDN is addressed with the ICRQ's Assigned Session ID and
// names no session of ours, and nothing is held for the call.
func TestAnIcrqOverTheSessionLimitIsAnsweredWithACdn(t *testing.T) {
	full := func(b *bed) { b.ring(0x7001) }
	nothing := func(*bed) {}
	for _, c := range []struct {
		name   string
		before func(b *bed)
		icrq   []avp
		want   result
		to     uint16
	}{
		{"S23 the session limit", full, lacICRQ(0x7002), resultSessionLimit, 0x7002},
		{"S23 before a malformed ICRQ", full, lacICRQ(0x7002)[:1], resultSessionLimit, 0x7002},
		{"no session id is free", func(b *bed) {
			for id := 1; id <= 0xffff; id++ {
				b.tun.sessions.claim(uint16(id))
			}
		}, lacICRQ(0x7002), resultSessionLimit, 0x7002},
		{"no frontend", func(b *bed) { b.unserved = true }, lacICRQ(0x7002), resultCallsNotServed, 0x7002},
		{"no frontend, before the limit", func(b *bed) { b.ring(0x7001); b.unserved = true }, lacICRQ(0x7002), resultCallsNotServed, 0x7002},
		{"S14 no Call Serial Number", nothing, lacICRQ(0x7002)[:1], general(generalVendorSpecific, "missing Call Serial Number"), 0x7002},
		{"S13 an Assigned Session ID of 0", nothing, lacICRQ(0), resultValueOutOfRange, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newGroupBed(t)
			b.cfg.profile.sessionLimit = 1
			b.answer()
			c.before(b)
			held, refused := len(b.tun.calls), b.counts["calls-refused"]
			b.peer(0, msgICRQ, c.icrq...)
			w := b.one(msgCDN)
			wantResult(t, w, c.want)
			wantU16(t, w, attrAssignedSessionID, 0)
			if w.h.sessionID != c.to || len(b.tun.calls) != held || b.counts["calls-refused"] != refused+1 {
				t.Errorf("the CDN is to session %d; %d calls held, %d refused", w.h.sessionID, len(b.tun.calls), b.counts["calls-refused"])
			}
			b.state(tunnelEstablished)
		})
	}
	// rfc2661 5.0 (L2TP-95): no call before the control connection is
	// established.
	b := newGroupBed(t)
	b.request(false, sccrqAVPs()...)
	b.take()
	b.peer(0, msgICRQ, lacICRQ(0x7002)...)
	wantResult(t, b.one(msgCDN), general(generalNoControlConnection, ""))
	b.state(tunnelWaitConn)
}

// L2TP-83, L2TP-109 (rfc2661 5.4; design choice 2; rows N5, N6 and
// S24): an ICCN with Sequencing Required on a group with a member
// that cannot send Ns is answered with a CDN, result 5, and the call
// is gone with nothing placed; with every member able the call
// connects and says so.
func TestSequencingRequiredWithoutTheCapabilityIsAnsweredWithACdn(t *testing.T) {
	b := newGroupBed(t)
	b.unsequenced = true
	b.answer()
	local := b.ring(0x7001)
	b.log = nil
	b.peer(local, msgICCN, lacICCN(avpOctets(attrSequencingRequired, nil))...)
	w := b.one(msgCDN)
	wantResult(t, w, resultSequencingUnsupported)
	wantU16(t, w, attrAssignedSessionID, local)
	if w.h.sessionID != 0x7001 || len(b.tun.calls) != 0 || len(b.connected) != 0 || slices.Contains(b.log, "apply session "+lnsKey("tg-1", b.cfg.id, local)) {
		t.Errorf("the CDN is to session %d; calls %d, connected %d", w.h.sessionID, len(b.tun.calls), len(b.connected))
	}
	// The same group without the AVP has nothing to refuse.
	if key := b.pickUp(0x7002); b.connected[key].sequencing {
		t.Error("a call without Sequencing Required asks for Ns")
	}

	b = newGroupBed(t)
	b.answer()
	if key := b.pickUp(0x7001, avpOctets(attrSequencingRequired, nil)); !b.connected[key].sequencing {
		t.Error("Sequencing Required was not kept")
	}
}

// ADR 0087 point 1 (rows N5 and N6): the L2tpSession is placed when
// the ICCN is accepted and before the call is reported; an ICCN whose
// session cannot be placed is answered with a CDN, result 4, and the
// call is gone and never reported.
func TestTheSessionIsPlacedBeforeTheCallIsReported(t *testing.T) {
	b := newGroupBed(t)
	b.answer()
	key := b.pickUp(0x7001)
	b.before("apply session "+key, "connected "+key)
	b.none()

	b.sessionErr = errors.New("the user plane refuses")
	local := b.ring(0x7002)
	b.peer(local, msgICCN, lacICCN()...)
	w := b.one(msgCDN)
	wantResult(t, w, resultCallNotInstalled)
	if w.h.sessionID != 0x7002 || len(b.connected) != 1 || len(b.tun.calls) != 1 {
		t.Errorf("the CDN is to session %d; connected %d, calls %d", w.h.sessionID, len(b.connected), len(b.tun.calls))
	}
}

// L2TP-76 to L2TP-80, L2TP-87, L2TP-143 (rfc2661 4.4.4, 4.4.5, 6.6,
// 6.8; design reading 24): what a peer's ICRQ and ICCN carry reaches
// the call's owner in clear, the proxy authentication AVPs that
// arrived hidden included; an AVP that was absent is the zero value.
// The Physical Channel ID is ignored.
func TestAPeersIcrqAndIccnAreReadIntoTheCall(t *testing.T) {
	b := newGroupBed(t)
	b.cfg.secret = []byte("s3cret")
	b.answer()
	local := b.ring(0x7001, avpOctets(attrCallingNumber, []byte("0123")), avpOctets(attrCalledNumber, []byte("4567")),
		avpOctets(attrSubAddress, []byte("89")), avpU32(attrPhysicalChannelID, 7))
	hidden := func(a avp) avp { a.hide = true; return a }
	b.peer(local, msgICCN, lacICCN(avpU32(attrRxConnectSpeed, 20_000_000), avpOctets(attrPrivateGroupID, []byte("vpn-7")),
		avpOctets(attrInitialReceivedConfreq, []byte{1, 4, 5, 0xd4}), avpOctets(attrLastSentConfreq, []byte{3, 4, 0xc0, 0x23}),
		avpOctets(attrLastReceivedConfreq, []byte{1, 4, 5, 0xd4}),
		hidden(avpU16(attrProxyAuthenType, proxyAuthenCHAP)), hidden(avpOctets(attrProxyAuthenName, []byte("alice"))),
		hidden(avpOctets(attrProxyAuthenChallenge, []byte("challenge"))), hidden(avpU16(attrProxyAuthenID, 9)),
		hidden(avpOctets(attrProxyAuthenResponse, []byte("0123456789abcdef"))))...)
	key := lnsKey("tg-1", b.cfg.id, local)
	got := b.connected[key]
	want := connectedCall{
		key: key, localSessionID: local, peerSessionID: 0x7001, callSerialNumber: 4242,
		callingNumber: "0123", calledNumber: "4567", subAddress: "89",
		txConnectSpeed: 100_000_000, rxConnectSpeed: 20_000_000, privateGroupID: "vpn-7",
		initialReceivedConfreq: []byte{1, 4, 5, 0xd4}, lastSentConfreq: []byte{3, 4, 0xc0, 0x23}, lastReceivedConfreq: []byte{1, 4, 5, 0xd4},
		proxyAuthenType: proxyAuthenCHAP, proxyAuthenName: "alice", proxyAuthenChallenge: []byte("challenge"), proxyAuthenID: 9,
		proxyAuthenResponse: []byte("0123456789abcdef"), proxyAuthenComplete: true,
	}
	// ADR 0128: the ICRQ's AVPs and then the ICCN's, as they arrived.
	if !bytes.Contains(got.requestAVPs, []byte("0123")) || bytes.Index(got.requestAVPs, []byte("0123")) > bytes.Index(got.requestAVPs, []byte("vpn-7")) {
		t.Errorf("the call's request %x", got.requestAVPs)
	}
	got.requestAVPs = nil
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the call\n%+v\nwant\n%+v", got, want)
	}
	// The minimal ICRQ and ICCN.
	key = b.pickUp(0x7002)
	minimal := b.connected[key]
	if len(minimal.requestAVPs) == 0 {
		t.Error("the minimal call kept none of its request")
	}
	minimal.requestAVPs = nil
	if got, want := minimal, (connectedCall{key: key, localSessionID: b.tun.calls[key].local, peerSessionID: 0x7002, callSerialNumber: 4242, txConnectSpeed: 100_000_000}); !reflect.DeepEqual(got, want) {
		t.Errorf("the minimal call\n%+v\nwant\n%+v", got, want)
	}
}

// Rows N9 and S25, and ADR 0087 point 1 with row S35: a call ended
// from our side is cleared with a CDN whose Result Code is 1 when the
// subscriber's side went away and 3 for every other cause; a call a
// restore found that no session holds is withdrawn with result 4.
// Nothing is reported back for it, and a second end of the same call
// does nothing.
func TestAPeersCallEndedFromOurSideIsClearedWithACdn(t *testing.T) {
	for name, c := range map[string]struct {
		it   item
		want result
	}{
		"USER_REQUEST": {item{kind: itemRelease, cause: userRequest}, resultCallLostCarrier},
		"LOST_CARRIER": {item{kind: itemRelease, cause: lostCarrier}, resultCallLostCarrier},
		"ADMIN_RESET":  {item{kind: itemRelease, cause: adminReset}, resultCallAdministrative},
		"withdrawn":    {item{kind: itemRelease, withdrawn: true}, resultCallWithdrawn},
	} {
		t.Run(name, func(t *testing.T) {
			b := newGroupBed(t)
			b.answer()
			key := b.pickUp(0x7001)
			local := b.tun.calls[key].local
			c.it.key = key
			b.do(c.it)
			w := b.one(msgCDN)
			wantResult(t, w, c.want)
			wantU16(t, w, attrAssignedSessionID, local)
			if w.h.sessionID != 0x7001 || len(b.tun.calls) != 0 || len(b.down) != 0 || len(b.failed) != 0 {
				t.Errorf("the CDN is to session %d; calls %d, ended %v, failed %v", w.h.sessionID, len(b.tun.calls), b.down, b.failed)
			}
			b.do(c.it)
			b.none()
		})
	}
	b := newGroupBed(t)
	b.answer()
	key := b.pickUp(0x7001)
	if !b.tun.withdraw(key) {
		t.Fatal("the tunnel took no withdrawal")
	}
	b.drain()
	wantResult(t, b.one(msgCDN), resultCallWithdrawn)
}

// Rows C14, C16 and R2 on a tunnel a peer opened (rfc2661 6.4,
// L2TP-118): a StopCCN, a clear and exhaustion end every established
// call with LOST_SERVICE and no CDN, and a call still in wait-connect
// has nobody to tell.
func TestATunnelAPeerOpenedEndsItsCallsWithIt(t *testing.T) {
	for name, end := range map[string]func(b *bed){
		"a StopCCN":  func(b *bed) { b.peer(0, msgStopCCN, stopCCN(stopShuttingDown)...) },
		"the clear":  func(b *bed) { b.do(item{kind: itemClear, reply: make(chan int, 1)}) },
		"exhaustion": func(b *bed) { b.advance(200 * time.Second) },
	} {
		t.Run(name, func(t *testing.T) {
			b := newGroupBed(t)
			b.answer()
			key := b.pickUp(0x7001)
			b.ring(0x7002)
			b.take()
			end(b)
			for _, w := range b.take() {
				if w.m.typ == msgCDN {
					t.Error("a CDN was sent for a call its tunnel took with it")
				}
			}
			if got, ended := b.down[key]; !ended || got.cause != lostService || len(b.down) != 1 || len(b.tun.calls) != 0 {
				t.Errorf("ended %v, calls %d", b.down, len(b.tun.calls))
			}
		})
	}
}
