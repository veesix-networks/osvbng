// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"crypto/md5"
	"encoding/binary"
	"log/slog"
	"net"
	"testing"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/pppoe"
)

// The real pppoe frontend against the real provider: a PPPoE client
// built here octet by octet, the frontend, the pipeline, the l2tp
// component and an LNS from the codec. Neither package imports the
// other (ADR 0071 Consequences; internal/arch); a test of this
// package may use both, as module_test.go does for the frontend's
// module, and it is the one place the LNS's side can be built from
// the codec.

// The PPPoE and PPP numbers the client speaks (rfc2516 section 5 and
// Appendix A; rfc1661 5 and 6; rfc1994 4).
const (
	padi, pado, padr, pads, padt = 0x09, 0x07, 0x19, 0x65, 0xa7
	tagServiceName, tagACCookie  = 0x0101, 0x0104
	lcp                          = 0xc021
	confReq, confAck             = 1, 2
	optMRU, optMagic             = 1, 5
	chapChallenge, chapResponse  = 1, 2
	chapSuccess                  = 3
)

// subscriber is a PPPoE client on ac-1.
type subscriber struct {
	t   *testing.T
	st  *station
	mac net.HardwareAddr
	id  uint16
}

// send punts one client frame as the UP does: the Ethernet frame with
// its tag, straight off the wire.
func (s *subscriber) send(protocol cpriv1.Protocol, payload []byte) {
	et, dst := uint16(0x8863), net.HardwareAddr{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	if protocol == cpriv1.Protocol_PROTOCOL_PPPOE_SESSION {
		et, dst = 0x8864, net.HardwareAddr{2, 0, 0, 0, 0, 0xac}
	}
	frame := append(append(append([]byte{}, dst...), s.mac...), 0x81, 0x00, 0x00, 100, byte(et>>8), byte(et))
	s.st.pipe.HandlePunt("up1", &cpriv1.UpFrame{Protocol: protocol, Payload: append(frame, payload...),
		Circuit: &cpriv1.CircuitRef{AcId: "ac-1", Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0", OuterVlan: 100}}}})
}

// ppp sends one PPP control packet in the session.
func (s *subscriber) ppp(protocol uint16, code, id uint8, data []byte) {
	info := append([]byte{code, id, 0, 0}, data...)
	binary.BigEndian.PutUint16(info[2:], uint16(len(info)))
	s.send(cpriv1.Protocol_PROTOCOL_PPPOE_SESSION, pppoe.BuildSession(s.id, protocol, info))
}

// answer is one frame the access concentrator sent the client: a
// discovery frame, or a session frame's PPP protocol and control
// packet.
type answer struct {
	fr       *pppoe.Frame
	protocol uint16
	code, id uint8
	data     []byte
}

// next waits for the next frame injected toward the client.
func (s *subscriber) next(what string) answer {
	s.t.Helper()
	var frame *cpriv1.CpFrame
	s.st.eventually(what, func() bool {
		s.st.mu.Lock()
		defer s.st.mu.Unlock()
		if len(s.st.access) == 0 {
			return false
		}
		frame, s.st.access = s.st.access[0], s.st.access[1:]
		return true
	})
	et := uint16(0x8863)
	if frame.GetProtocol() == cpriv1.Protocol_PROTOCOL_PPPOE_SESSION {
		et = 0x8864
	}
	wire := append(append(append([]byte{}, s.mac...), 2, 0, 0, 0, 0, 0xac), 0x81, 0x00, 0x00, 100, byte(et>>8), byte(et))
	fr, err := pppoe.Parse(append(wire, frame.GetPayload()...))
	if err != nil {
		s.t.Fatalf("%s: the frontend injected a frame that does not parse: %v", what, err)
	}
	a := answer{fr: fr}
	if !fr.Discovery {
		a.protocol = binary.BigEndian.Uint16(fr.Payload)
		a.code, a.id, a.data = fr.Payload[2], fr.Payload[3], fr.Payload[6:]
	}
	return a
}

// connect runs discovery, LCP and the authentication the profile
// asks for, up to the client's credential, and returns what a LAC
// forwards of it: the AC's last Configure-Request and the client's as
// option lists, the Challenge and the Response.
func (s *subscriber) connect() (acRequest, ownRequest, challenge, response []byte) {
	s.t.Helper()
	s.send(cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY, pppoe.BuildDiscovery(padi, 0, []pppoe.Tag{{Type: tagServiceName}}))
	offer := s.next("the PADO")
	if offer.fr.Code != pado {
		s.t.Fatalf("the PADI was answered with code %#x", offer.fr.Code)
	}
	cookie, _ := offer.fr.Tag(tagACCookie)
	s.send(cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY, pppoe.BuildDiscovery(padr, 0, []pppoe.Tag{{Type: tagServiceName}, {Type: tagACCookie, Value: cookie}}))
	confirm := s.next("the PADS")
	if confirm.fr.Code != pads || confirm.fr.SessionID == 0 {
		s.t.Fatalf("the PADR was answered with code %#x", confirm.fr.Code)
	}
	s.id = confirm.fr.SessionID
	// The host speaks first on PPPoE (ADR 0146): its Configure-Request
	// draws the AC's own, then the Configure-Ack.
	ownRequest = []byte{optMRU, 4, 0x05, 0xd4, optMagic, 6, 1, 2, 3, 4}
	s.ppp(lcp, confReq, 1, ownRequest)
	request := s.next("the AC's Configure-Request")
	if request.protocol != lcp || request.code != confReq {
		s.t.Fatalf("our Configure-Request drew protocol %#x code %d first", request.protocol, request.code)
	}
	acRequest = request.data
	if ack := s.next("the AC's Configure-Ack"); ack.protocol != lcp || ack.code != confAck {
		s.t.Fatalf("our Configure-Request was answered with protocol %#x code %d", ack.protocol, ack.code)
	}
	s.ppp(lcp, confAck, request.id, request.data)
	// The profile's default authentication is CHAP with MD5 (rfc1994
	// 4.1): the Response is MD5 over the Identifier, the secret and
	// the Challenge Value, then the Name.
	ch := s.next("the Challenge")
	if ch.protocol != pppCHAP || ch.code != chapChallenge {
		s.t.Fatalf("after LCP the AC sent protocol %#x code %d", ch.protocol, ch.code)
	}
	challenge = ch.data[1 : 1+int(ch.data[0])]
	sum := md5.Sum(append(append([]byte{ch.id}, "pw"...), challenge...))
	response = sum[:]
	s.ppp(pppCHAP, chapResponse, ch.id, append(append([]byte{16}, response...), "alice"...))
	return acRequest, ownRequest, challenge, response
}

// ADR 0071 points 3 to 5, ADR 0077 points 1 to 4 (design "A LAC
// session, step by step", all nine steps; L2TP-RAD-32, L2TP-RAD-34,
// L2TP-TR-15, L2TP-RAD-48): a PPPoE subscriber on a circuit whose LAC
// binding names a tunnel set runs discovery, LCP and CHAP with the
// pppoe frontend, which hands the session off and holds the Success.
// The provider opens the tunnel and the call; the ICCN carries the
// link's own Configure-Requests from their first option and the CHAP
// name, Challenge, Identifier and Response the client gave. When the
// LNS has acknowledged the ICCN the PppoeSession is applied again with
// its bridge member and only then does the client get its Success. A
// CDN from the LNS ends a session with a Terminate-Request and a PADT;
// the client's own PADT ends one with a CDN.
func TestAPppoeSubscriberIsHandedOffToAnLns(t *testing.T) {
	st := newStationOf(t, twoLNS(), func(st *station) pipeline.Frontend { return pppoe.New(slog.Default(), st.ds, st.pipe) })
	// The pppoe frontend serves a circuit only with an unnumbered
	// interface, whether or not its sessions end up terminated here.
	if err := commit(t, st.ds, `{
	  "network-instances": {"network-instance": [{"config": {"name": "default"}, "interfaces": {"interface": [{"config": {"id": "ci-lo0", "type": "LOOPBACK", "ipv4-address": ["10.1.1.1/24"]}}]}}]},
	  "access": {"circuits": {"circuit": [{"config": {"id": "ac-1", "unnumbered-interface": "ci-lo0"}}]}}}`); err != nil {
		t.Fatal(err)
	}
	a := st.lns[lnsA]
	one := &subscriber{t: t, st: st, mac: net.HardwareAddr{2, 0, 0, 0, 0, 1}}
	acRequest, ownRequest, challenge, response := one.connect()
	success := one.next("the held Success")
	if success.protocol != pppCHAP || success.code != chapSuccess {
		t.Fatalf("the client got protocol %#x code %d", success.protocol, success.code)
	}
	key := keyOf(firstMAC)
	ev := st.established(key)
	// The Success left after the member was applied: the entity the
	// user plane holds when the client is told carries the bridge.
	member := st.plane.session(key).GetL2Tp()
	if member.GetTunnelId() != ev.GetTunnelId() || member.GetLocalSessionId() != ev.GetLocalSessionId() || member.GetPeerSessionId() != ev.GetPeerSessionId() {
		t.Fatalf("member %+v, evidence %+v", member, ev)
	}
	if s := st.plane.session(key); s.GetAddressing() != nil || s.GetLcpEchoOffload() != nil || s.GetPppoeSessionId() != uint32(one.id) {
		t.Fatalf("the handed-off session %+v", s)
	}
	var iccn wire
	for _, h := range a.take() {
		if h.w.m.typ == msgICCN {
			iccn = h.w
		}
	}
	for attribute, want := range map[attr][]byte{
		attrInitialReceivedConfreq: ownRequest,
		attrLastReceivedConfreq:    ownRequest,
		attrLastSentConfreq:        acRequest,
		attrProxyAuthenName:        []byte("alice"),
		attrProxyAuthenChallenge:   challenge,
		attrProxyAuthenResponse:    response,
	} {
		if got := iccn.value(attribute); string(got) != string(want) {
			t.Errorf("%s %x, want %x", avpSpecs[attribute].name, got, want)
		}
	}
	wantU16(t, iccn, attrProxyAuthenType, proxyAuthenCHAP)

	// The LNS ends the call: the client gets one Terminate-Request
	// (rfc1661 5.5, code 5; rfc2809 4.1.2.2, L2TP-RAD-39) and the PADT.
	st.cdn(a, ev, cdnAdministrative)
	if term := one.next("the Terminate-Request"); term.protocol != lcp || term.code != 5 {
		t.Fatalf("after the LNS's CDN the client first got protocol %#x code %d", term.protocol, term.code)
	}
	if bye := one.next("the PADT"); !bye.fr.Discovery || bye.fr.Code != padt || bye.fr.SessionID != one.id {
		t.Fatalf("after the LNS's CDN the client got %+v", bye.fr)
	}
	st.eventually("the session is gone", func() bool { return st.plane.session(key) == nil })

	// A second subscriber ends its own session: the LNS gets the CDN.
	two := &subscriber{t: t, st: st, mac: net.HardwareAddr{2, 0, 0, 0, 0, 2}}
	two.connect()
	if s := two.next("the second Success"); s.code != chapSuccess {
		t.Fatalf("the second client got code %d", s.code)
	}
	ev2 := st.established(keyOf(secondMAC))
	a.take()
	two.send(cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY, pppoe.BuildDiscovery(padt, two.id, nil))
	st.eventually("the CDN reaches the LNS", func() bool { return a.waiting() == 1 })
	cdn := heardOf(t, a, msgCDN)
	wantResult(t, cdn, resultCallLostCarrier)
	wantU16(t, cdn, attrAssignedSessionID, uint16(ev2.GetLocalSessionId()))
	st.eventually("the second session is gone", func() bool { return st.plane.session(keyOf(secondMAC)) == nil })
}
