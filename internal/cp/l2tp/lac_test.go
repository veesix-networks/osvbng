// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/ppp"
)

const (
	lnsA = "198.51.100.1"
	lnsB = "198.51.100.2"

	lostCarrier = journalv1.TerminateCause_TERMINATE_CAUSE_LOST_CARRIER
	adminReset  = journalv1.TerminateCause_TERMINATE_CAUSE_ADMIN_RESET
	userRequest = journalv1.TerminateCause_TERMINATE_CAUSE_USER_REQUEST
)

// twoLNS is the world with a second LNS behind the first in the
// circuit's set, and an idle-timeout so an empty tunnel can be looked
// at.
func twoLNS() world {
	w := valid()
	w.tunnelProfile += `, "idle-timeout": 300, "max-retransmissions-not-established": 2`
	w.sets = `{"config": {"name": "lns-a", "server-endpoint": "` + lnsA + `", "preference": 1}}, {"config": {"name": "lns-b", "server-endpoint": "` + lnsB + `", "preference": 2}}`
	return w
}

// heardOf is the first message of a type an LNS heard since the last
// take, with what came before it left out.
func heardOf(t *testing.T, l *lnsScript, typ messageType) wire {
	t.Helper()
	for _, h := range l.take() {
		if h.w.m.typ == typ {
			return h.w
		}
	}
	t.Fatalf("the LNS at %s heard no %s", l.address, typ)
	return wire{}
}

// L2TP-RAD-32, L2TP-95, L2TP-TR-15 (ADR 0071 points 3 and 4; design
// "A LAC session, step by step", steps 4 to 7; rows C1, C6, C13, A1,
// A4, A5): a handed-off session finds no tunnel of its key and opens
// one, whose entity is applied before the SCCRQ leaves and changed in
// place when the SCCRP is read; the call runs ICRQ, ICRP, ICCN; when
// the ICCN is acknowledged the session's record gains its l2tp
// evidence, the session's entity is applied again with its bridge
// member and the frontend is told. A second session of the same key
// joins the tunnel (L2TP-RAD-14 to L2TP-RAD-16, ADR 0076 point 3).
func TestOpenFindsOrOpensTheTunnelAndRunsTheCall(t *testing.T) {
	st := newStation(t, twoLNS(), lnsB)
	a := st.lns[lnsA]
	key := st.handOff(firstMAC)
	ev := st.established(key)

	if got := a.kinds(); got != "SCCRQ SCCCN ICRQ ICCN" {
		t.Fatalf("the LNS heard %q", got)
	}
	ids := st.plane.tunnelIDs()
	if len(ids) != 1 || ids[0] != ev.GetTunnelId() {
		t.Fatalf("tunnels %v, the evidence names %q", ids, ev.GetTunnelId())
	}
	// The applies in order: the session with no member (TR-459 6.4),
	// the tunnel with no peer id, the tunnel with the peer's id and
	// port, the session with its member.
	var order []string
	for _, ap := range st.plane.history() {
		switch {
		case ap.entity.GetL2TpTunnel() != nil:
			order = append(order, "tunnel peer="+map[bool]string{true: "known", false: "unknown"}[ap.entity.GetL2TpTunnel().GetPeerTunnelId() != 0])
		case ap.entity.GetPppoeSession() != nil:
			order = append(order, "session member="+map[bool]string{true: "yes", false: "no"}[ap.entity.GetPppoeSession().GetL2Tp() != nil])
		}
	}
	if got := strings.Join(order, ", "); got != "session member=no, tunnel peer=unknown, tunnel peer=known, session member=yes" {
		t.Fatalf("applied %s", got)
	}
	member := st.plane.session(key).GetL2Tp()
	if member.GetTunnelId() != ev.GetTunnelId() || member.GetLocalSessionId() == 0 || member.GetLocalSessionId() != ev.GetLocalSessionId() || member.GetPeerSessionId() != ev.GetPeerSessionId() ||
		a.lacSessionOf(ev.GetTunnelId(), uint16(member.GetPeerSessionId())) != uint16(member.GetLocalSessionId()) {
		t.Fatalf("member %+v, evidence %+v", member, ev)
	}
	if st.fe.handedOff() != 1 {
		t.Fatalf("the frontend was told of %d handoffs", st.fe.handedOff())
	}

	second := st.handOff("02:00:00:00:00:02")
	ev2 := st.established(second)
	if ev2.GetTunnelId() != ev.GetTunnelId() || ev2.GetLocalSessionId() == ev.GetLocalSessionId() || ev2.GetCallSerialNumber() <= ev.GetCallSerialNumber() {
		t.Fatalf("second session %+v beside %+v", ev2, ev)
	}
	if got := a.kinds(); got != "ICRQ ICCN" {
		t.Fatalf("the second session cost the LNS %q", got)
	}
	if st.counter("tunnels-opened") != 1 || st.counter("calls-opened") != 2 || st.held(ev.GetTunnelId()).t.snapshot().sessions != 2 {
		t.Fatalf("opened %d tunnels and %d calls", st.counter("tunnels-opened"), st.counter("calls-opened"))
	}
	if b := st.lns[lnsB].kinds(); b != "" {
		t.Fatalf("the second LNS of the set heard %q", b)
	}
}

// L2TP-95 (ADR 0071 point 4; ADR 0077 point 2): no bridge member is
// applied and the frontend is not told until the LNS has acknowledged
// the ICCN. An LNS that takes the ICRQ and answers nothing leaves the
// session installed with no member and no evidence.
func TestTheBridgeMemberFollowsTheAcknowledgedIccn(t *testing.T) {
	st := newStation(t, twoLNS())
	st.lns[lnsA].holds = true
	key := st.handOff(firstMAC)
	st.eventually("the ICRQ reaches the LNS", func() bool { return strings.Contains(st.lns[lnsA].kinds(), "ICRQ") })
	st.settled()
	if s := st.plane.session(key); s == nil || s.GetL2Tp() != nil || st.evidence(key) != nil || st.fe.handedOff() != 0 {
		t.Fatalf("before the ICCN is acknowledged: session %+v, evidence %+v, told %d", s, st.evidence(key), st.fe.handedOff())
	}
}

// L2TP-116, L2TP-169, L2TP-RAD-48 (ADR 0071 point 5; rows A12 and
// S25; design step 9): a session that ends from the access side
// releases its handoff and the provider sends the CDN, result 1 for
// the subscriber's own end, with the Assigned Session ID first sent;
// the tunnel, empty with an idle-timeout, stays. The LNS's own CDN
// would not be answered: nothing but the CDN is sent.
func TestReleaseSendsACdn(t *testing.T) {
	st := newStation(t, twoLNS())
	a := st.lns[lnsA]
	key := st.handOff(firstMAC)
	ev := st.established(key)
	a.take()
	if err := st.pipe.Terminate(key, userRequest); err != nil {
		t.Fatal(err)
	}
	st.eventually("the CDN reaches the LNS", func() bool { return a.waiting() > 0 })
	st.settled()
	cdn := heardOf(t, a, msgCDN)
	wantResult(t, cdn, resultCallLostCarrier)
	wantU16(t, cdn, attrAssignedSessionID, uint16(ev.GetLocalSessionId()))
	if cdn.h.sessionID != uint16(ev.GetPeerSessionId()) {
		t.Fatalf("the CDN's header names session %d, the LNS assigned %d", cdn.h.sessionID, ev.GetPeerSessionId())
	}
	if st.plane.session(key) != nil || st.sessions() != 0 || st.held(ev.GetTunnelId()).t.snapshot().sessions != 0 {
		t.Fatal("the released session is still held")
	}
	if st.held(ev.GetTunnelId()).t.snapshot().state != tunnelEstablished {
		t.Fatal("the empty tunnel did not wait for its idle-timeout")
	}
	// The frontend heard the ending once, with the access side's cause.
	st.endedWith(key, userRequest)
}

// L2TP-RAD-48, the same rule by its other name in the mapping: the
// routine reaches Release and the provider sends the CDN, result 3
// for a cause that is not the subscriber's own (row S25), and an
// empty tunnel with no idle-timeout is closed with a StopCCN at once
// (design step 9; rfc2661 5.6).
func TestReleaseSendsTheCdn(t *testing.T) {
	w := twoLNS()
	w.tunnelProfile = strings.Replace(w.tunnelProfile, `, "idle-timeout": 300`, "", 1)
	st := newStation(t, w)
	a := st.lns[lnsA]
	key := st.handOff(firstMAC)
	ev := st.established(key)
	a.take()
	if err := st.pipe.Terminate(key, adminReset); err != nil {
		t.Fatal(err)
	}
	st.eventually("the StopCCN reaches the LNS", func() bool { return a.waiting() == 2 })
	heard := a.take()
	wantResult(t, heard[0].w, resultCallAdministrative)
	if heard[1].w.m.typ != msgStopCCN {
		t.Fatalf("after the CDN the LNS heard %s", heard[1].w.m.typ)
	}
	wantResult(t, heard[1].w, resultTunnelCleared)
	// The tunnel is kept for the retention and then removed with its
	// entity (rfc2661 5.7; design choice 1).
	if st.plane.tunnel(ev.GetTunnelId()) == nil {
		t.Fatal("the tunnel's entity went before the retention ended")
	}
	st.gone(ev.GetTunnelId())
}

// link is a PPP record as the engine keeps one for a PAP or a CHAP
// link: three Configure-Requests from their Code octet and the
// credential.
func link(protocol uint16) ppp.Record {
	r := ppp.Record{
		FirstReceived: []byte{1, 1, 0, 8, 1, 4, 0x05, 0xd4},
		LastSent:      []byte{1, 7, 0, 12, 3, 4, 0xc0, 0x23, 5, 6, 1, 2},
		LastReceived:  []byte{1, 2, 0, 4},
	}
	switch protocol {
	case pppPAP:
		r.AuthenticationProtocol, r.Name, r.Identifier, r.Response = pppPAP, "alice", 9, []byte("pw")
	case pppCHAP:
		r.AuthenticationProtocol, r.Name, r.Identifier = pppCHAP, "alice", 0x21
		r.Challenge, r.Response = []byte("0123456789abcdef"), []byte("fedcba9876543210")
	}
	return r
}

// placed hands a session off on a station whose LNS answers and
// returns the ICRQ and the ICCN the LNS heard for it.
func placed(t *testing.T, st *station, mac string) (icrq, iccn wire) {
	t.Helper()
	a := st.lns[lnsA]
	a.take()
	st.established(st.handOff(mac))
	for _, h := range a.take() {
		switch h.w.m.typ {
		case msgICRQ:
			icrq = h.w
		case msgICCN:
			iccn = h.w
		}
	}
	if icrq.m.typ != msgICRQ || iccn.m.typ != msgICCN {
		t.Fatal("the LNS did not hear the call")
	}
	return icrq, iccn
}

// present lists which of the attributes a message carries.
func present(w wire, attrs ...attr) []attr {
	var out []attr
	for _, a := range attrs {
		if _, ok := w.m.value(0, a); ok {
			out = append(out, a)
		}
	}
	return out
}

var proxyAuthen = []attr{attrProxyAuthenType, attrProxyAuthenName, attrProxyAuthenChallenge, attrProxyAuthenID, attrProxyAuthenResponse}
var proxyLCP = []attr{attrInitialReceivedConfreq, attrLastSentConfreq, attrLastReceivedConfreq}

// numbered is the world whose tunnel profile sets the three number
// formats and whose set names a Private Group ID.
func numbered() world {
	w := twoLNS()
	w.tunnelProfile += `, "calling-number-format": "$mac-address$", "called-number-format": "$circuit-id$.$svlan$.$cvlan$", "sub-address-format": "$remote-id$/$peer-id$"`
	w.sets = `{"config": {"name": "lns-a", "server-endpoint": "` + lnsA + `", "private-group-id": "vpn-blue"}}`
	return w
}

// L2TP-141, L2TP-166 (rfc2661 6.6, 4.4.4; rows A1 and A4; design
// choice 3; ADR 0075 point 5): the ICRQ carries our session id, a
// Call Serial Number from the CP's one counter, which rises from call
// to call, and the three numbers from their formats. Its header
// carries session id zero, the LNS having assigned none (L2TP-106).
func TestIcrqCarriesTheSessionIdTheSerialNumberAndTheNumbers(t *testing.T) {
	st := newStation(t, numbered())
	icrq, _ := placed(t, st, firstMAC)
	ev := st.evidence(keyOf(firstMAC))
	wantU16(t, icrq, attrAssignedSessionID, uint16(ev.GetLocalSessionId()))
	wantU32(t, icrq, attrCallSerialNumber, ev.GetCallSerialNumber())
	if icrq.h.sessionID != 0 || ev.GetLocalSessionId() == 0 {
		t.Fatalf("the ICRQ's header names session %d and assigns %d", icrq.h.sessionID, ev.GetLocalSessionId())
	}
	for a, want := range map[attr]string{attrCallingNumber: firstMAC, attrCalledNumber: "olt-1/1/2.100.7", attrSubAddress: "cpe-01/alice"} {
		if got := string(icrq.value(a)); got != want {
			t.Errorf("%s %q, want %q", avpSpecs[a].name, got, want)
		}
	}
	next, _ := placed(t, st, "02:00:00:00:00:02")
	if next.u32(attrCallSerialNumber) != ev.GetCallSerialNumber()+1 {
		t.Fatalf("serial numbers %d then %d", ev.GetCallSerialNumber(), next.u32(attrCallSerialNumber))
	}
}

// L2TP-76 to L2TP-78 (rfc2661 4.4.4; ADR 0075 points 4 and 5): each
// number is its format over what the username-format expands over,
// and is kept on the session's evidence; an unset leaf sends no AVP,
// and so does a format with nothing to say for this session.
func TestNumberFormatsExpandOverTheEvidenceAndUnsetSendsNoAvp(t *testing.T) {
	st := newStation(t, numbered())
	placed(t, st, firstMAC)
	var kept *journalv1.L2TpEvidence
	st.pipe.EachRecord(pipeline.SubscribersPath, func(r pipeline.Record) { kept = r.Context.GetL2Tp() })
	if kept.GetCallingNumber() != firstMAC || kept.GetCalledNumber() != "olt-1/1/2.100.7" || kept.GetSubAddress() != "cpe-01/alice" {
		t.Fatalf("evidence %+v", kept)
	}

	w := twoLNS()
	w.tunnelProfile += `, "called-number-format": "$hostname$"`
	st = newStation(t, w)
	icrq, _ := placed(t, st, firstMAC)
	if got := present(icrq, attrCallingNumber, attrCalledNumber, attrSubAddress); len(got) != 0 {
		t.Fatalf("an ICRQ with no number to send carries %v", got)
	}
}

// L2TP-79, L2TP-80, L2TP-AL-7 (rfc2661 4.4.5, 6.8; design reading 5;
// ADR 0078 point 3): Tx and Rx Connect Speed of the ICCN are the
// tunnel profile's leaves, and the session's evidence keeps both.
// This is the profile's half of the row. The tag's half, the actual
// data rates of the PPPoE vendor tag ahead of the leaves, waits for
// the pppoe codec to keep them (vbng #563).
func TestConnectSpeedsComeFromTheTagElseTheProfile(t *testing.T) {
	st := newStation(t, twoLNS())
	_, iccn := placed(t, st, firstMAC)
	wantU32(t, iccn, attrTxConnectSpeed, 100_000_000)
	wantU32(t, iccn, attrRxConnectSpeed, 20_000_000)
	var kept *journalv1.L2TpEvidence
	st.pipe.EachRecord(pipeline.SubscribersPath, func(r pipeline.Record) { kept = r.Context.GetL2Tp() })
	if kept.GetTxConnectSpeed() != 100_000_000 || kept.GetRxConnectSpeed() != 20_000_000 {
		t.Fatalf("evidence %+v", kept)
	}
}

// L2TP-81 (rfc2661 4.4.4: "for logging purposes only"; rule 5): the
// value would be a node-local handle, so no ICRQ carries it.
func TestTheIcrqCarriesNoPhysicalChannelId(t *testing.T) {
	st := newStation(t, numbered())
	st.link = link(pppCHAP)
	icrq, iccn := placed(t, st, firstMAC)
	for _, w := range []wire{icrq, iccn} {
		if _, ok := w.m.value(0, attrPhysicalChannelID); ok {
			t.Errorf("the %s carries a Physical Channel ID", w.m.typ)
		}
	}
}

// L2TP-72 (rfc2661 4.4.4, 7.4; row A4): there is no bearer behind a
// PPPoE access, so the Bearer Type of a handed-off session's ICRQ has
// neither the analog nor the digital bit.
func TestTheIcrqsBearerTypeHasNeitherBit(t *testing.T) {
	st := newStation(t, twoLNS())
	icrq, _ := placed(t, st, firstMAC)
	wantU32(t, icrq, attrBearerType, 0)
}

// L2TP-143 (rfc2661 6.8, 4.4.5; row A5; ADR 0077 points 4 and 5): the
// ICCN of a CHAP session carries both connect speeds, Framing Type
// sync, the three proxy LCP AVPs, the five proxy authentication AVPs
// from the link's record and the set's Private Group ID, and never
// Sequencing Required (ADR 0069 point 6).
func TestIccnCarriesConnectSpeedFramingTypeAndTheProxyAvps(t *testing.T) {
	st := newStation(t, numbered())
	st.link = link(pppCHAP)
	_, iccn := placed(t, st, firstMAC)
	wantU32(t, iccn, attrTxConnectSpeed, 100_000_000)
	wantU32(t, iccn, attrFramingType, framingSync)
	if got := present(iccn, proxyLCP...); len(got) != 3 {
		t.Fatalf("proxy LCP AVPs %v", got)
	}
	wantU16(t, iccn, attrProxyAuthenType, proxyAuthenCHAP)
	wantU16(t, iccn, attrProxyAuthenID, 0x21)
	if string(iccn.value(attrProxyAuthenName)) != "alice" || string(iccn.value(attrProxyAuthenChallenge)) != "0123456789abcdef" || string(iccn.value(attrProxyAuthenResponse)) != "fedcba9876543210" {
		t.Fatalf("proxy authentication %q %q %q", iccn.value(attrProxyAuthenName), iccn.value(attrProxyAuthenChallenge), iccn.value(attrProxyAuthenResponse))
	}
	if string(iccn.value(attrPrivateGroupID)) != "vpn-blue" {
		t.Fatalf("Private Group ID %q", iccn.value(attrPrivateGroupID))
	}
	if _, ok := iccn.m.value(0, attrSequencingRequired); ok {
		t.Fatal("the ICCN asks for sequencing")
	}
}

// L2TP-87 to L2TP-91 (rfc2661 4.4.5): the Type follows what LCP
// agreed, 2 for CHAP and 3 for PAP, and each type carries the AVPs
// 4.4.5 requires of it: the Name and the Response for both, the
// Challenge for CHAP alone, the ID with a zero high octet.
func TestProxyAuthenTypeFollowsTheLinksAuthentication(t *testing.T) {
	w := twoLNS()
	w.tunnelProfile += `, "proxy-authentication-cleartext": true`
	st := newStation(t, w)
	st.link = link(pppPAP)
	_, iccn := placed(t, st, firstMAC)
	wantU16(t, iccn, attrProxyAuthenType, proxyAuthenPAP)
	wantU16(t, iccn, attrProxyAuthenID, 9)
	if got := present(iccn, proxyAuthen...); !slices.Equal(got, []attr{attrProxyAuthenType, attrProxyAuthenName, attrProxyAuthenID, attrProxyAuthenResponse}) {
		t.Fatalf("a PAP session's proxy authentication AVPs %v", got)
	}
	if string(iccn.value(attrProxyAuthenResponse)) != "pw" {
		t.Fatalf("response %q", iccn.value(attrProxyAuthenResponse))
	}
	st.link = link(pppCHAP)
	_, iccn = placed(t, st, "02:00:00:00:00:02")
	wantU16(t, iccn, attrProxyAuthenType, proxyAuthenCHAP)
	if got := present(iccn, proxyAuthen...); len(got) != 5 {
		t.Fatalf("a CHAP session's proxy authentication AVPs %v", got)
	}
}

// The same rule by its other name in the mapping (L2TP-89 to
// L2TP-91): every value is the record's.
func TestProxyAuthenticationAvpsPerTypeComeFromTheRecord(t *testing.T) {
	TestProxyAuthenTypeFollowsTheLinksAuthentication(t)
}

// Design choice 4, L2TP-RAD-44 (rfc2809 4.1.2.3: with authentication
// at the tunnel server only, forwarding "MUST NOT be employed"): a
// session admitted on a circuit with authentication NONE is handed
// off with proxy LCP and no proxy authentication AVP, whatever
// send-proxy-authentication says.
func TestACircuitWithAuthenticationNoneSendsNoProxyAuthentication(t *testing.T) {
	st := newStation(t, twoLNS())
	st.link = link(0)
	_, iccn := placed(t, st, firstMAC)
	if got := present(iccn, proxyAuthen...); len(got) != 0 {
		t.Fatalf("a NONE circuit's ICCN carries %v", got)
	}
	if got := present(iccn, proxyLCP...); len(got) != 3 {
		t.Fatalf("a NONE circuit's ICCN carries proxy LCP %v", got)
	}
}

func TestANoneCircuitIsHandedOffWithNoProxyAuthentication(t *testing.T) {
	TestACircuitWithAuthenticationNoneSendsNoProxyAuthentication(t)
}

// L2TP-RAD-45 (ADR 0077 point 4): send-proxy-authentication false
// sends none of the five; proxy LCP still goes.
func TestSendProxyAuthenticationFalseSendsNoProxyAuthenticationAvp(t *testing.T) {
	w := twoLNS()
	w.tunnelProfile += `, "send-proxy-authentication": false`
	st := newStation(t, w)
	st.link = link(pppCHAP)
	_, iccn := placed(t, st, firstMAC)
	if got := present(iccn, proxyAuthen...); len(got) != 0 {
		t.Fatalf("proxy authentication AVPs %v", got)
	}
	if got := present(iccn, proxyLCP...); len(got) != 3 {
		t.Fatalf("proxy LCP AVPs %v", got)
	}
}

// L2TP-RAD-42 (ADR 0077 point 4): the three Configure-Requests go by
// send-proxy-lcp.
func TestIccnCarriesTheProxyLcpAvpsUnderSendProxyLcp(t *testing.T) {
	w := twoLNS()
	w.tunnelProfile += `, "send-proxy-lcp": false`
	st := newStation(t, w)
	st.link = link(pppCHAP)
	_, iccn := placed(t, st, firstMAC)
	if got := present(iccn, proxyLCP...); len(got) != 0 {
		t.Fatalf("proxy LCP AVPs %v", got)
	}
	if got := present(iccn, proxyAuthen...); len(got) != 5 {
		t.Fatalf("proxy authentication AVPs %v", got)
	}
}

// L2TP-LCP-3 (ADR 0077 point 4): with both leaves false the ICCN
// carries no proxy AVP at all.
func TestIccnCarriesNoProxyAvpWhenBothSendLeavesAreFalse(t *testing.T) {
	w := twoLNS()
	w.tunnelProfile += `, "send-proxy-lcp": false, "send-proxy-authentication": false`
	st := newStation(t, w)
	st.link = link(pppCHAP)
	_, iccn := placed(t, st, firstMAC)
	if got := present(iccn, append(proxyLCP, proxyAuthen...)...); len(got) != 0 {
		t.Fatalf("proxy AVPs %v", got)
	}
	// The subscriber's proxy-lcp and proxy-authentication say so.
	var kept *journalv1.L2TpEvidence
	st.pipe.EachRecord(pipeline.SubscribersPath, func(r pipeline.Record) { kept = r.Context.GetL2Tp() })
	if kept.GetProxyLcp() != journalv1.L2TpEvidence_PROXY_NOT_SENT || kept.GetProxyAuthentication() != journalv1.L2TpEvidence_PROXY_NOT_SENT {
		t.Fatalf("evidence says lcp %v, authentication %v", kept.GetProxyLcp(), kept.GetProxyAuthentication())
	}
}

// L2TP-84 to L2TP-86 (rfc2661 4.4.5: "a copy of the body of the ...
// CONFREQ ..., starting at the first option within the body of the
// LCP message"): each AVP is the record's packet without its Code,
// Identifier and Length. A request with no option is an AVP with no
// value; a link that never saw one has no AVP.
func TestProxyLcpAvpsStartAtTheFirstOption(t *testing.T) {
	st := newStation(t, twoLNS())
	st.link = link(pppCHAP)
	_, iccn := placed(t, st, firstMAC)
	for a, want := range map[attr][]byte{
		attrInitialReceivedConfreq: {1, 4, 0x05, 0xd4},
		attrLastSentConfreq:        {3, 4, 0xc0, 0x23, 5, 6, 1, 2},
		attrLastReceivedConfreq:    {},
	} {
		got, ok := iccn.m.value(0, a)
		if !ok || string(got) != string(want) {
			t.Errorf("%s %x (present %t), want %x", avpSpecs[a].name, got, ok, want)
		}
	}
	st.link = ppp.Record{LastSent: []byte{1, 7, 0, 4}}
	_, iccn = placed(t, st, "02:00:00:00:00:02")
	if got := present(iccn, proxyLCP...); !slices.Equal(got, []attr{attrLastSentConfreq}) {
		t.Fatalf("a link with one request sent %v", got)
	}
}

// secret is the world whose one LNS entry holds a tunnel secret, with
// the profile's leaves a case adds.
func secret(leaves string) world {
	w := twoLNS()
	w.tunnelProfile += leaves
	w.sets = `{"config": {"name": "lns-a", "server-endpoint": "` + lnsA + `", "secret": "s3cret"}}`
	return w
}

// hiddenICCN is a session's ICCN as the LNS read it and which of its
// AVPs arrived with the H bit (the codec says so of each it unhid).
func hiddenICCN(t *testing.T, st *station, mac string) (wire, map[attr]bool) {
	t.Helper()
	hidden := map[attr]bool{}
	_, iccn := placed(t, st, mac)
	for _, a := range iccn.m.avps {
		hidden[a.typ] = a.hide
	}
	return iccn, hidden
}

// L2TP-92 (ADR 0077 point 5; rfc2661 4.4.5: "In the case of cleartext
// passwords, AVP hiding is recommended"): a PAP session's Response is
// the password. On a tunnel with no secret nothing can hide it, so no
// proxy authentication AVP is sent and the LNS authenticates the
// subscriber itself; proxy LCP still goes. The same holds on a tunnel
// with a secret whose profile hides nothing. The leaf allows it; a
// CHAP session is sent either way.
func TestAPapPasswordIsNeverSentInClearUnlessTheLeafAllows(t *testing.T) {
	for name, c := range map[string]struct {
		w    world
		want int
	}{
		"no secret":                             {twoLNS(), 0},
		"a secret and avp-hiding NONE":          {secret(`, "avp-hiding": "NONE"`), 0},
		"no secret and the cleartext leaf":      {func() world { w := twoLNS(); w.tunnelProfile += `, "proxy-authentication-cleartext": true`; return w }(), 4},
		"a secret, NONE and the cleartext leaf": {secret(`, "avp-hiding": "NONE", "proxy-authentication-cleartext": true`), 4},
		"a secret that hides":                   {secret(""), 4},
	} {
		st := newStation(t, c.w)
		st.lns[lnsA].secret = []byte("s3cret")
		if !strings.Contains(c.w.sets, "secret") {
			st.lns[lnsA].secret = nil
		}
		st.link = link(pppPAP)
		_, iccn := placed(t, st, firstMAC)
		if got := present(iccn, proxyAuthen...); len(got) != c.want {
			t.Errorf("%s: proxy authentication AVPs %v, want %d", name, got, c.want)
		}
		if got := present(iccn, proxyLCP...); len(got) != 3 {
			t.Errorf("%s: proxy LCP AVPs %v", name, got)
		}
		st.link = link(pppCHAP)
		_, iccn = placed(t, st, "02:00:00:00:00:02")
		if got := present(iccn, proxyAuthen...); len(got) != 5 {
			t.Errorf("%s: a CHAP session's proxy authentication AVPs %v", name, got)
		}
		st.stop()
	}
}

// L2TP-92, design reading 11 (rfc2661 4.3): on a tunnel with a secret
// the five proxy authentication AVPs go hidden, behind one Random
// Vector, and nothing else of the ICCN does. The tunnel was opened
// with the Challenge its secret asks for and is authenticated.
func TestTheProxyAuthenticationAvpsAreHiddenWhenTheTunnelHasASecret(t *testing.T) {
	st := newStation(t, secret(""))
	st.lns[lnsA].secret = []byte("s3cret")
	st.link = link(pppPAP)
	iccn, hidden := hiddenICCN(t, st, firstMAC)
	for _, a := range iccn.m.avps {
		if want := slices.Contains(proxyAuthen, a.typ); hidden[a.typ] != want {
			t.Errorf("%s hidden %t, want %t", avpSpecs[a.typ].name, hidden[a.typ], want)
		}
	}
	if string(iccn.value(attrProxyAuthenResponse)) != "pw" {
		t.Fatalf("the LNS unhid %q", iccn.value(attrProxyAuthenResponse))
	}
	ev := st.evidence(keyOf(firstMAC))
	if !st.held(ev.GetTunnelId()).t.snapshot().authenticated {
		t.Fatal("a tunnel with a secret is not authenticated")
	}
}

// Design reading 11: avp-hiding NONE hides nothing, on a tunnel with
// a secret too.
func TestAvpHidingNoneHidesNothing(t *testing.T) {
	st := newStation(t, secret(`, "avp-hiding": "NONE"`))
	st.lns[lnsA].secret = []byte("s3cret")
	st.link = link(pppCHAP)
	iccn, hidden := hiddenICCN(t, st, firstMAC)
	if got := present(iccn, proxyAuthen...); len(got) != 5 {
		t.Fatalf("proxy authentication AVPs %v", got)
	}
	for a, h := range hidden {
		if h {
			t.Errorf("%s is hidden", avpSpecs[a].name)
		}
	}
}

// L2TP-24, L2TP-25 (rfc2661 4.1; the note's choice): every AVP of the
// ICRQ and the ICCN a LAC sends is one of rfc2661 4.4 and carries the
// M bit 4.4 gives it. No AVP of another RFC is sent by this build
// (the access line, DS, LCP option and disconnect cause AVPs join with
// vbng #563, M clear), so none is sent with M set.
func TestNoAvpFromAnotherRfcIsSentWithMSet(t *testing.T) {
	st := newStation(t, numbered())
	st.link = link(pppCHAP)
	icrq, iccn := placed(t, st, firstMAC)
	for _, w := range []wire{icrq, iccn} {
		for _, a := range w.m.avps {
			spec, known := avpSpecs[a.typ]
			if a.vendor != 0 || !known {
				t.Errorf("the %s carries vendor %d attribute %d, which rfc2661 4.4 does not define", w.m.typ, a.vendor, a.typ)
				continue
			}
			if a.m != spec.m {
				t.Errorf("the %s carries %s with M %t, 4.4 says %t", w.m.typ, spec.name, a.m, spec.m)
			}
		}
	}
}

// L2TP-82, L2TP-RAD-13 (rfc2661 4.4.5; ADR 0074 point 7), the sending
// half: the set's Private Group ID goes to the LNS in the ICCN and is
// kept on the session's evidence; a set that names none sends no AVP.
// The LNS's half, a received one handed to the frontend with the call,
// is TestAPeersIcrqAndIccnAreReadIntoTheCall.
func TestPrivateGroupIdIsSentFromTheSetAndKeptByTheLns(t *testing.T) {
	st := newStation(t, numbered())
	_, iccn := placed(t, st, firstMAC)
	if string(iccn.value(attrPrivateGroupID)) != "vpn-blue" {
		t.Fatalf("Private Group ID %q", iccn.value(attrPrivateGroupID))
	}
	var kept *journalv1.L2TpEvidence
	st.pipe.EachRecord(pipeline.SubscribersPath, func(r pipeline.Record) { kept = r.Context.GetL2Tp() })
	if kept.GetPrivateGroupId() != "vpn-blue" {
		t.Fatalf("evidence %+v", kept)
	}
	st = newStation(t, twoLNS())
	_, iccn = placed(t, st, firstMAC)
	if _, ok := iccn.m.value(0, attrPrivateGroupID); ok {
		t.Fatal("a set with no Private Group ID sent the AVP")
	}
}

func TestPrivateGroupIdOfTheSetIsSentAsTheAvp(t *testing.T) {
	TestPrivateGroupIdIsSentFromTheSetAndKeptByTheLns(t)
}

// ADR 0074 point 10 (L2TP-RAD-7, 13, 18, 22): a LAC session's record
// carries its tunnel as AAA names it, for its accounting records: we
// are the client end under the Host Name we sent, the LNS the server
// end, the connection the Call Serial Number of the ICRQ, the Private
// Group ID the set's.
func TestALacSessionsRecordCarriesItsTunnelForAccounting(t *testing.T) {
	st := newStation(t, numbered())
	placed(t, st, firstMAC)
	var sc *journalv1.SessionContext
	st.pipe.EachRecord(pipeline.SubscribersPath, func(r pipeline.Record) { sc = r.Context })
	tun := sc.GetTunnel()
	if tun.GetType() != 3 || tun.GetMedium() != 1 || tun.GetServerEndpoint() != lnsA || tun.GetClientEndpoint() == "" || tun.GetClientAuthId() != "osvbng-lac" ||
		tun.GetPrivateGroupId() != "vpn-blue" || tun.GetConnection() != strconv.FormatUint(uint64(sc.GetL2Tp().GetCallSerialNumber()), 10) {
		t.Fatalf("the tunnel attributes %+v", tun)
	}
}

// L2TP-RAD-18 (ADR 0074 point 7, ADR 0076 point 3): the set's client
// name replaces the profile's Host Name in the SCCRQ of its tunnel
// and is a member of the tunnel key, so a session whose set names
// none opens a tunnel of its own to the same LNS, under the profile's
// name.
func TestClientAuthIdReplacesTheHostName(t *testing.T) {
	w := twoLNS()
	w.sets = `{"config": {"name": "lns-a", "server-endpoint": "` + lnsA + `", "client-name": "wholesale-lac"}}`
	st := newStation(t, w)
	a := st.lns[lnsA]
	ev := st.established(st.handOff(firstMAC))
	if got := string(heardOf(t, a, msgSCCRQ).value(attrHostName)); got != "wholesale-lac" {
		t.Fatalf("Host Name %q", got)
	}
	if got := st.held(ev.GetTunnelId()).state()["local-host-name"]; got != "wholesale-lac" {
		t.Fatalf("local-host-name %v", got)
	}
	// A session whose set names the same LNS and no client name.
	h := &staged{key: "k-plain", circuit: "ac-1", group: "srg-1", sets: []pipeline.TunnelSet{{Type: 3, ServerEndpoint: lnsA}}}
	st.c.Open(h)
	st.eventually("the second session is established", func() bool { return h.wasEstablished() == 1 })
	if got := string(heardOf(t, a, msgSCCRQ).value(attrHostName)); got != "osvbng-lac" {
		t.Fatalf("the second tunnel's Host Name %q", got)
	}
	if ids := st.plane.tunnelIDs(); len(ids) != 2 || h.established[0].GetTunnelId() == ev.GetTunnelId() {
		t.Fatalf("tunnels %v", ids)
	}
}

// L2TP-RAD-9 (ADR 0074 points 3 and 11): an endpoint that is not an
// address literal is left out and counted, and the session goes to
// the sets that are usable; a session none of whose sets is usable
// fails.
func TestAnFqdnEndpointIsDroppedAndCounted(t *testing.T) {
	st := newStation(t, twoLNS())
	st.c.post(func() {
		st.c.opened(&staged{key: "k-fqdn", circuit: "ac-1", group: "srg-1", sets: []pipeline.TunnelSet{
			{Type: 3, ServerEndpoint: "lns.example.net"}, {Type: 3, ServerEndpoint: lnsA}}})
	})
	st.eventually("the usable set is tried", func() bool { return strings.Contains(st.lns[lnsA].kinds(), "SCCRQ") })
	if st.dropped(dropEndpoint) != 1 {
		t.Fatalf("%d sets counted as dropped", st.dropped(dropEndpoint))
	}
	h := &staged{key: "k-none", circuit: "ac-1", group: "srg-1", sets: []pipeline.TunnelSet{{Type: 3, ServerEndpoint: "lns.example.net"}}}
	st.c.post(func() { st.c.opened(h) })
	st.eventually("the session with no usable set ends", func() bool { return h.wasEnded() == 1 })
	if st.dropped(dropEndpoint) != 2 || st.counter("handoffs-failed") != 1 {
		t.Fatalf("dropped %d, failed %d", st.dropped(dropEndpoint), st.counter("handoffs-failed"))
	}
}

// The same row's other test: a dotted-decimal IPv4 address and an
// IPv6 literal are both endpoints a tunnel is opened to, each from
// the group's local address of its family (ADR 0069 point 3).
func TestServerEndpointIsADottedDecimalOrAnIpv6Literal(t *testing.T) {
	w := twoLNS()
	w.sets = `{"config": {"name": "lns-6", "server-endpoint": "2001:db8:ffff::1", "preference": 1}}, {"config": {"name": "lns-a", "server-endpoint": "` + lnsA + `", "preference": 2}}`
	st := newStation(t, w, "2001:db8:ffff::1")
	st.lns["2001:db8:ffff::1"].refuses = true
	ev := st.established(st.handOff(firstMAC))
	six, four := st.plane.tunnelIDs()[0], ev.GetTunnelId()
	if e := st.plane.tunnel(six); e.GetLocalIp() != "2001:db8::1" || e.GetPeerIp() != "2001:db8:ffff::1" {
		t.Fatalf("the IPv6 tunnel %+v", e)
	}
	if e := st.plane.tunnel(four); e.GetLocalIp() != "192.0.2.1" || e.GetPeerIp() != lnsA {
		t.Fatalf("the IPv4 tunnel %+v", e)
	}
}

// staged is a Handoff a case builds by hand, for the provider's
// branches a real session cannot be steered into.
type staged struct {
	key, circuit, group string
	sets                []pipeline.TunnelSet
	link                any
	mac                 string
	establishErr        error
	endErr              error
	mu                  sync.Mutex
	ended               []journalv1.TerminateCause
	established         []*journalv1.L2TpEvidence
}

func (s *staged) Key() string                   { return s.key }
func (s *staged) Circuit() string               { return s.circuit }
func (s *staged) ResilienceGroup() string       { return s.group }
func (s *staged) Tunnels() []pipeline.TunnelSet { return s.sets }
func (s *staged) Link() any                     { return s.link }
func (s *staged) Evidence() pipeline.Evidence   { return pipeline.Evidence{} }
func (s *staged) ClientMAC() string             { return s.mac }
func (s *staged) Vlans() (uint32, uint32)       { return 0, 0 }
func (s *staged) lock() func() {
	s.mu.Lock()
	return s.mu.Unlock
}
func (s *staged) Established(fill func(*journalv1.SessionContext)) error {
	defer s.lock()()
	if s.establishErr != nil {
		return s.establishErr
	}
	sc := &journalv1.SessionContext{}
	fill(sc)
	s.established = append(s.established, sc.GetL2Tp())
	return nil
}
func (s *staged) Ended(cause journalv1.TerminateCause) error {
	defer s.lock()()
	s.ended = append(s.ended, cause)
	return s.endErr
}
func (s *staged) wasEnded() int {
	defer s.lock()()
	return len(s.ended)
}
func (s *staged) wasEstablished() int {
	defer s.lock()()
	return len(s.established)
}
