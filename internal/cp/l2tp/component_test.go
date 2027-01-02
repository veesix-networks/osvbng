// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"context"
	"errors"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

const secondMAC = "02:00:00:00:00:02"

// deadPeersOf is the dead list as the state tree shows it.
func (st *station) deadPeers() []deadPeer {
	st.c.mu.Lock()
	defer st.c.mu.Unlock()
	return st.c.sel.deadPeers(st.now())
}

// L2TP-RAD-39, L2TP-RAD-40 (ADR 0076 points 1 and 6; rows A8 and R3;
// design reading 19 and step 8): a CDN that answers our ICRQ moves
// that session to the next LNS of its set. The LNS that refused is
// alive: it does not enter its dead time, its tunnel stays, and the
// next session is offered to it again.
func TestACdnForOurIcrqMovesOnlyThatSessionToTheNextLns(t *testing.T) {
	st := newStation(t, twoLNS(), lnsB)
	a, b := st.lns[lnsA], st.lns[lnsB]
	a.refuses = true
	ev := st.established(st.handOff(firstMAC))
	if st.plane.tunnel(ev.GetTunnelId()).GetPeerIp() != lnsB {
		t.Fatalf("the refused session is on %s", st.plane.tunnel(ev.GetTunnelId()).GetPeerIp())
	}
	if got := a.kinds(); got != "SCCRQ SCCCN ICRQ" {
		t.Fatalf("the refusing LNS heard %q", got)
	}
	if got := b.kinds(); got != "SCCRQ SCCCN ICRQ ICCN" {
		t.Fatalf("the next LNS heard %q", got)
	}
	if dead := st.deadPeers(); len(dead) != 0 || st.counter("peers-marked-dead") != 0 {
		t.Fatalf("a refused call marked %+v dead", dead)
	}
	a.refuses = false
	ev2 := st.established(st.handOff(secondMAC))
	if st.plane.tunnel(ev2.GetTunnelId()).GetPeerIp() != lnsA {
		t.Fatal("the next session was not offered to the LNS that refused one call")
	}
	if got := a.kinds(); got != "ICRQ ICCN" {
		t.Fatalf("the LNS that refused one call heard %q for the next", got)
	}
}

// L2TP-127, L2TP-RAD-39 (rfc2661 5.8; ADR 0076 point 11; row S18;
// design step 9): retransmission exhausted on an established tunnel
// clears the tunnel and every session on it through the one routine,
// with Lost Service and with nothing sent; the peer enters its dead
// time and the sessions are not moved to another LNS.
func TestRetransmissionExhaustedClearsTheTunnelAndEverySessionOnIt(t *testing.T) {
	st := newStation(t, twoLNS(), lnsB)
	a := st.lns[lnsA]
	first, second := st.handOff(firstMAC), st.handOff(secondMAC)
	ev := st.established(first)
	st.established(second)
	a.take()
	a.mu.Lock()
	a.silent = true
	a.mu.Unlock()
	// The Hello after hello-interval is never acknowledged (5.5).
	st.until("both sessions end", func() bool { return len(st.fe.ended()) == 2 })
	st.endedWith(first, lostService)
	st.endedWith(second, lostService)
	st.gone(ev.GetTunnelId())
	dead := st.deadPeers()
	if len(dead) != 1 || dead[0].address.String() != lnsA || dead[0].reason != deadRetransmissionExhausted || st.counter("peers-marked-dead") != 1 {
		t.Fatalf("dead peers %+v", dead)
	}
	if st.counter("retransmissions-exhausted") != 1 || st.plane.session(first) != nil || st.plane.session(second) != nil {
		t.Fatalf("exhausted %d times", st.counter("retransmissions-exhausted"))
	}
	if got := st.lns[lnsB].kinds(); got != "" {
		t.Fatalf("the sessions of a lost tunnel were moved: the other LNS heard %q", got)
	}
}

// ADR 0076 points 5 to 7, L2TP-127 (design step 8; row S18): an LNS
// that answers nothing costs one establishment cycle of
// max-retransmissions-not-established, enters its dead time, and the
// session goes to the next of the set. A later session skips the dead
// peer without a message to it. When every candidate is dead the one
// whose dead time ends soonest is tried once (point 7).
func TestADeadLnsIsSkippedForTheNextOfTheSet(t *testing.T) {
	st := newStation(t, twoLNS(), lnsB)
	a, b := st.lns[lnsA], st.lns[lnsB]
	a.silent = true
	began := st.now()
	key := st.handOff(firstMAC)
	st.until("the session reaches the next LNS", func() bool { return st.evidence(key) != nil })
	// 1 s doubling, two retransmissions, the interval after the second:
	// 7 s (ADR 0076 point 5, ADR 0081 point 1).
	// The rig moves the clock a second at a time and a tunnel may see
	// two steps as one, so the bound above is loose.
	if waited := st.now().Sub(began); waited < 7*time.Second || waited > 15*time.Second {
		t.Fatalf("the dead LNS cost %v", waited)
	}
	dead := st.deadPeers()
	if len(dead) != 1 || dead[0].instance != "default" || dead[0].address.String() != lnsA || dead[0].reason != deadRetransmissionExhausted || dead[0].secondsLeft == 0 || dead[0].secondsLeft > 60 {
		t.Fatalf("dead peers %+v", dead)
	}
	before := st.sentOn()
	st.established(st.handOff(secondMAC))
	after := st.sentOn()
	if before != after || b.kinds() != "SCCRQ SCCCN ICRQ ICCN ICRQ ICCN" {
		t.Fatalf("a session after the dead time began sent on %d tunnels, was %d", after, before)
	}
	// Both dead: a staged session whose set is the dead LNS alone is
	// given it as the last resort, and the LNS, alive again, takes it.
	a.mu.Lock()
	a.silent = false
	a.mu.Unlock()
	h := &staged{key: "k-last", circuit: "ac-1", group: "srg-1", sets: []pipeline.TunnelSet{{Type: 3, ServerEndpoint: lnsA}}}
	st.c.Open(h)
	st.eventually("the last resort is established", func() bool { return h.wasEstablished() == 1 })
}

// Rows C16 and R1 (ADR 0076 point 6; design step 8): a StopCCN that
// answers our SCCRQ puts the LNS in its dead time and moves the
// waiting session to the next candidate.
func TestAStopCcnDuringTheExchangeMovesTheSessionAndMarksThePeerDead(t *testing.T) {
	st := newStation(t, twoLNS(), lnsB)
	st.lns[lnsA].stops = true
	ev := st.established(st.handOff(firstMAC))
	if st.plane.tunnel(ev.GetTunnelId()).GetPeerIp() != lnsB {
		t.Fatal("the session did not move to the next LNS")
	}
	dead := st.deadPeers()
	if len(dead) != 1 || dead[0].reason != deadStoppedDuringEstablishment {
		t.Fatalf("dead peers %+v", dead)
	}
}

// ADR 0076 point 6: dead-time 0 is no dead time at all.
func TestADeadTimeOfZeroMarksNoPeer(t *testing.T) {
	w := twoLNS()
	w.tunnelProfile += `, "dead-time": 0`
	st := newStation(t, w, lnsB)
	st.lns[lnsA].stops = true
	st.established(st.handOff(firstMAC))
	if dead := st.deadPeers(); len(dead) != 0 || st.counter("peers-marked-dead") != 0 {
		t.Fatalf("dead peers %+v", dead)
	}
}

// ADR 0076 points 9 and 10, L2TP-RAD-39 (design step 8): when every
// LNS of the session's set has failed the provider reports it and the
// routine ends the session with Lost Service: the frontend's Ending
// is what sends the Terminate-Request with no verdict and the PADT,
// the entity is deleted and nothing is left with the provider.
func TestAnExhaustedSetEndsTheSessionThroughTheRoutine(t *testing.T) {
	w := valid()
	st := newStation(t, w)
	st.lns[lnsA].refuses = true
	key := st.handOff(firstMAC)
	st.endedWith(key, lostService)
	st.settled()
	if st.plane.session(key) != nil || st.sessions() != 0 || st.counter("handoffs-failed") != 1 || st.fe.handedOff() != 0 {
		t.Fatalf("failed %d, told %d", st.counter("handoffs-failed"), st.fe.handedOff())
	}
}

// L2TP-RAD-47 (rows A10 and R4; design reading 18 and the paragraph
// after table R; ADR 0071 point 5): a CDN from the LNS ends the
// session through the routine with the cause its Result Code gives
// (1 and 7 Lost Carrier, 3 Admin Reset, every other Lost Service),
// and is acknowledged and never answered with a CDN.
func TestACdnFromTheLnsEndsTheSessionAndIsNotAnswered(t *testing.T) {
	st := newStation(t, twoLNS())
	a := st.lns[lnsA]
	for i, c := range []struct {
		code  uint16
		cause journalv1.TerminateCause
	}{
		{cdnLossOfCarrier, lostCarrier},
		{cdnAdministrative, adminReset},
		{cdnNoCarrier, lostCarrier},
		{cdnGeneralError, lostService},
	} {
		key := st.handOff("02:00:00:00:01:0" + string(rune('0'+i)))
		ev := st.established(key)
		a.take()
		st.cdn(a, ev, c.code)
		st.endedWith(key, c.cause)
		st.advance(zlbDelay)
		st.settled()
		if got := a.kinds(); got != "" {
			t.Fatalf("result %d: the CDN was answered with %q", c.code, got)
		}
		if st.plane.session(key) != nil || st.sessions() != 0 {
			t.Fatalf("result %d: the session is still held", c.code)
		}
	}
	if st.counter("calls-cleared") != 4 {
		t.Fatalf("calls cleared %d", st.counter("calls-cleared"))
	}
}

// L2TP-118 (rfc2661 6.4; rows C16 and R2; ADR 0071 point 5): a
// StopCCN on an established tunnel ends every session on it through
// the routine with Lost Service and no CDN; the LNS does not enter
// its dead time; the tunnel's entity goes after the retention, and
// after every session that named it.
func TestAStopCcnFromTheLnsEndsEverySessionOfTheTunnel(t *testing.T) {
	st := newStation(t, twoLNS())
	a := st.lns[lnsA]
	first, second := st.handOff(firstMAC), st.handOff(secondMAC)
	ev := st.established(first)
	st.established(second)
	a.take()
	st.stopCCN(a, ev.GetTunnelId())
	st.endedWith(first, lostService)
	st.endedWith(second, lostService)
	st.settled()
	if got := a.kinds(); got != "" {
		t.Fatalf("the StopCCN was answered with %q", got)
	}
	if len(st.deadPeers()) != 0 {
		t.Fatal("a StopCCN on an established tunnel marked the peer dead")
	}
	if st.held(ev.GetTunnelId()).t.snapshot().state != tunnelStopped || st.plane.tunnel(ev.GetTunnelId()) == nil {
		t.Fatal("the tunnel was not kept for the retention")
	}
	st.gone(ev.GetTunnelId())
	// The deletions in order: both sessions before their tunnel.
	var deleted []string
	for _, ap := range st.plane.history() {
		if ap.entity == nil {
			deleted = append(deleted, ap.typ)
		}
	}
	if got := strings.Join(deleted, " "); got != "pppoe_session pppoe_session l2tp_tunnel" {
		t.Fatalf("deleted %s", got)
	}
}

// L2TP-TR-10, L2TP-TR-11 (ADR 0071 point 1; design "internal/cp/
// l2tp"): a PROTOCOL_L2TP frame is the component's and goes to the
// tunnel its arrival names; any other protocol is not taken. A frame
// from a UP with no association, one with no L2TP arrival, one for a
// tunnel the CP does not hold and one for a tunnel whose goroutine has
// ended are dropped and counted by reason, never answered.
func TestAControlArrivalIsDispatchedToItsTunnel(t *testing.T) {
	st := newStation(t, twoLNS())
	a := st.lns[lnsA]
	ev := st.established(st.handOff(firstMAC))
	tunnel := ev.GetTunnelId()
	if st.c.HandleFrame("up1", &cpriv1.UpFrame{Protocol: cpriv1.Protocol_PROTOCOL_PPPOE_SESSION}) {
		t.Fatal("the component took a subscriber's frame")
	}
	// A Hello from the LNS reaches the tunnel, which counts it.
	st.deliver(tunnel, a.say(t, tunnel, 0, msgHello))
	st.eventually("the Hello is counted", func() bool { return st.counter("hellos-received") == 1 })
	// A datagram too short to hold a header reaches the tunnel too, and
	// is the tunnel's drop (design reading 21).
	st.deliver(tunnel, []byte{0xc8, 0x02})
	st.eventually("the short datagram is counted", func() bool { return st.dropped(string(dropShort)) == 1 })

	hello := a.say(t, tunnel, 0, msgHello)
	st.plane.mu.Lock()
	st.plane.away["up2"] = true
	st.plane.mu.Unlock()
	arrival := &cpriv1.CircuitRef{Arrival: &cpriv1.CircuitRef_L2Tp{L2Tp: &cpriv1.L2TpArrival{TunnelId: tunnel}}}
	for reason, frame := range map[string]struct {
		up string
		f  *cpriv1.UpFrame
	}{
		dropNotAssociated: {"up2", &cpriv1.UpFrame{Protocol: cpriv1.Protocol_PROTOCOL_L2TP, Payload: hello, Circuit: arrival}},
		dropNoArrival:     {"up1", &cpriv1.UpFrame{Protocol: cpriv1.Protocol_PROTOCOL_L2TP, Payload: hello, Circuit: &cpriv1.CircuitRef{AcId: "ac-1"}}},
		dropUnknownTunnel: {"up1", &cpriv1.UpFrame{Protocol: cpriv1.Protocol_PROTOCOL_L2TP, Payload: hello,
			Circuit: &cpriv1.CircuitRef{Arrival: &cpriv1.CircuitRef_L2Tp{L2Tp: &cpriv1.L2TpArrival{TunnelId: "l2tp-none"}}}}},
	} {
		if !st.c.HandleFrame(frame.up, frame.f) {
			t.Errorf("%s: the component did not take a PROTOCOL_L2TP frame", reason)
		}
		if st.dropped(reason) != 1 {
			t.Errorf("%s counted %d", reason, st.dropped(reason))
		}
	}
	st.settled()
	if st.counter("hellos-received") != 1 {
		t.Fatalf("a dropped frame reached the tunnel: %d hellos", st.counter("hellos-received"))
	}
	// A tunnel whose goroutine has ended takes nothing more.
	st.held(tunnel).t.halt()
	st.deliver(tunnel, hello)
	if st.dropped(dropUnknownTunnel) != 2 {
		t.Fatalf("a frame for a tunnel that is gone counted %d", st.dropped(dropUnknownTunnel))
	}
}

// waitingOn opens a tunnel to an LNS that answers nothing and returns
// its entity id once the SCCRQ has left: a tunnel in wait-ctl-reply
// with one session waiting on it.
func waitingOn(t *testing.T, st *station) string {
	t.Helper()
	st.lns[lnsA].silent = true
	st.handOff(firstMAC)
	st.eventually("the SCCRQ leaves", func() bool { return st.sentOn() == 1 })
	return st.plane.tunnelIDs()[0]
}

// sentOn is how many tunnels a control message was injected for.
func (st *station) sentOn() int {
	st.mu.Lock()
	defer st.mu.Unlock()
	return len(st.frames)
}

// L2TP-60, L2TP-106, L2TP-TR-12 (rfc2661 4.4.3; design reading 3; ADR
// 0080 point 1): a StopCCN whose header carries tunnel id zero is
// matched to its tunnel by the circuit's instance, the peer's address
// and port and the Assigned Tunnel ID inside, and ends that tunnel.
// One that matches no tunnel by any of them is dropped and counted.
func TestAStopCcnWithTunnelIdZeroIsMatchedByPeerAndAssignedTunnelId(t *testing.T) {
	st := newStation(t, twoLNS(), lnsB)
	a := st.lns[lnsA]
	key := st.handOff(firstMAC)
	ev := st.established(key)
	tunnel := ev.GetTunnelId()
	stop := func(assigned uint16) []byte {
		return a.unassigned(t, tunnel, msgStopCCN, avpU16(attrAssignedTunnelID, assigned), avpResult(result{code: stopShuttingDown}))
	}
	for name, c := range map[string]struct {
		circuit, peer string
		port          uint32
		raw           []byte
		reason        string
	}{
		"another Assigned Tunnel ID": {"tg-1", lnsA, lnsPort, stop(a.idOf(tunnel) + 1), dropUnmatched},
		"another address":            {"tg-1", lnsB, lnsPort, stop(a.idOf(tunnel)), dropUnmatched},
		"another port":               {"tg-1", lnsA, lnsPort + 1, stop(a.idOf(tunnel)), dropUnmatched},
		"no address":                 {"tg-1", "", lnsPort, stop(a.idOf(tunnel)), dropUnmatched},
		"a ZLB":                      {"tg-1", lnsA, lnsPort, header{}.marshal(nil), dropUnmatched},
		"a circuit that is no group": {"ac-1", lnsA, lnsPort, stop(a.idOf(tunnel)), dropUnknownCircuit},
		"a malformed header":         {"tg-1", lnsA, lnsPort, []byte{0xc8}, string(dropShort)},
	} {
		before := st.dropped(c.reason)
		st.zero(c.circuit, c.peer, c.port, c.raw)
		if st.dropped(c.reason) != before+1 {
			t.Errorf("%s: %s counted %d, was %d", name, c.reason, st.dropped(c.reason), before)
		}
	}
	st.settled()
	if st.held(tunnel).t.snapshot().state != tunnelEstablished || len(st.fe.ended()) != 0 {
		t.Fatal("a StopCCN that matched no tunnel ended one")
	}
	st.zero("tg-1", lnsA, lnsPort, stop(a.idOf(tunnel)))
	st.endedWith(key, lostService)
	if st.held(tunnel).t.snapshot().state != tunnelStopped {
		t.Fatal("the matched StopCCN did not stop its tunnel")
	}
}

// L2TP-TR-12 (ADR 0080 point 1): both messages that arrive with tunnel
// id zero are matched by the peer's address and port and the Assigned
// Tunnel ID inside, the StopCCN above and a retransmitted SCCRQ, which
// finds the tunnel it opened.
func TestATunnelIdZeroArrivalIsMatchedByPeerAndAssignedTunnelId(t *testing.T) {
	t.Run("a StopCCN", TestAStopCcnWithTunnelIdZeroIsMatchedByPeerAndAssignedTunnelId)
	t.Run("an SCCRQ", TestAPeersSecondTunnelAndFurtherSessionsAreAccepted)
}

// L2TP-SEC-7 (rfc3193 4.2; the note's choice): an SCCRP from another
// address is not accepted. The UP holds the tunnel's peer address,
// which the entity carries from its first apply, and redirects
// nothing for the tunnel from another, so what the component can see
// of such an SCCRP is the one that arrives without the tunnel's
// entity: a message with our Assigned Tunnel ID in its header from an
// address that is not the tunnel's peer, which no arrival names our
// tunnel for. It is dropped and counted, and the tunnel still waits.
func TestSccrpFromAnotherAddressIsNotAccepted(t *testing.T) {
	st := newStation(t, twoLNS())
	tunnel := waitingOn(t, st)
	if e := st.plane.tunnel(tunnel); e.GetPeerIp() != lnsA || e.GetPeerTunnelId() != 0 || e.GetPeerPort() != 0 {
		t.Fatalf("the entity the UP checks the source against: %+v", e)
	}
	sccrp, err := message{typ: msgSCCRP, avps: sccrpAVPs()}.marshal(header{tunnelID: uint16(st.plane.tunnel(tunnel).GetLocalTunnelId())}, nil)
	if err != nil {
		t.Fatal(err)
	}
	st.zero("tg-1", "203.0.113.9", 1701, sccrp)
	st.settled()
	if st.dropped(dropUnmatched) != 1 || st.held(tunnel).t.snapshot().state != tunnelWaitReply || st.plane.tunnel(tunnel).GetPeerTunnelId() != 0 {
		t.Fatalf("an SCCRP from another address: dropped %d, state %d", st.dropped(dropUnmatched), st.held(tunnel).t.snapshot().state)
	}
}

// L2TP-13, L2TP-14, L2TP-58, L2TP-66, L2TP-184, L2TP-TR-1 (ADR 0069
// point 4, ADR 0073 point 1; design "Resilience contract"): the
// tunnel's entity carries its group, the Vrf id of its instance, both
// addresses and our tunnel id from its first apply, with the peer's
// id and port zero; when the SCCRP is read the same entity is applied
// again with both, a change in place and never a delete and an add
// (rule 12). The session's bridge member carries both session ids.
func TestEntitiesCarryBothIdsAndThePeersIdChangesInPlace(t *testing.T) {
	w := twoLNS()
	w.tunnelProfile += `, "df-bit": true, "data-checksum": false, "control-rate": 50, "control-burst": 100`
	st := newStation(t, w)
	a := st.lns[lnsA]
	key := st.handOff(firstMAC)
	ev := st.established(key)
	var versions []*upv1.L2TpTunnel
	for _, ap := range st.plane.history() {
		if ap.typ == "l2tp_tunnel" {
			if ap.entity == nil {
				t.Fatal("the tunnel's entity was deleted on the way")
			}
			versions = append(versions, ap.entity.GetL2TpTunnel())
		}
	}
	if len(versions) != 2 {
		t.Fatalf("the tunnel was applied %d times", len(versions))
	}
	first, second := versions[0], versions[1]
	if first.GetId() != ev.GetTunnelId() || first.GetSrgId() != "srg-1" || first.GetVrfId() != "" || first.GetLocalIp() != "192.0.2.1" || first.GetPeerIp() != lnsA ||
		first.GetLocalTunnelId() == 0 || first.GetPeerTunnelId() != 0 || first.GetPeerPort() != 0 || !first.GetDfBit() || first.GetDataChecksum() ||
		first.GetControlRate() != 50 || first.GetControlBurst() != 100 || first.ControlDscp != nil {
		t.Fatalf("first apply %+v", first)
	}
	if second.GetPeerTunnelId() != uint32(a.idOf(ev.GetTunnelId())) || second.GetPeerPort() != lnsPort {
		t.Fatalf("second apply %+v", second)
	}
	second.PeerTunnelId, second.PeerPort = 0, 0
	if first.String() != second.String() {
		t.Fatalf("the second apply changed more than the peer's id and port:\n%v\n%v", first, second)
	}
	member := st.plane.session(key).GetL2Tp()
	if member.GetLocalSessionId() == 0 || member.GetPeerSessionId() == 0 || st.plane.session(key).GetSrgId() != "srg-1" {
		t.Fatalf("member %+v", member)
	}
	// An instance that is not the default one is named by its name.
	if vrfOf(st.c.current(), "wholesale") != "wholesale" {
		t.Fatal("a tunnel in a VRF does not name it")
	}
}

func TestTunnelAndSessionEntitiesCarryTheirGroup(t *testing.T) {
	TestEntitiesCarryBothIdsAndThePeersIdChangesInPlace(t)
}

// L2TP-13, L2TP-14, L2TP-58, L2TP-66, L2TP-106 (rfc2661 3.1, 4.4.3,
// 4.4.4): the SCCRQ's header carries tunnel id zero and every message
// after the SCCRP the LNS's Assigned Tunnel ID; the ICRQ's carries
// session id zero and the ICCN and the CDN the LNS's Assigned Session
// ID.
func TestEveryMessageCarriesThePeersAssignedIds(t *testing.T) {
	st := newStation(t, twoLNS())
	a := st.lns[lnsA]
	key := st.handOff(firstMAC)
	ev := st.established(key)
	if err := st.pipe.Terminate(key, userRequest); err != nil {
		t.Fatal(err)
	}
	st.eventually("the CDN reaches the LNS", func() bool { return a.waiting() == 5 })
	lnsTunnel, lnsSession := a.idOf(ev.GetTunnelId()), uint16(ev.GetPeerSessionId())
	for _, h := range a.take() {
		wantTunnel, wantSession := lnsTunnel, uint16(0)
		switch h.w.m.typ {
		case msgSCCRQ:
			wantTunnel = 0
		case msgICCN, msgCDN:
			wantSession = lnsSession
		}
		if h.w.h.tunnelID != wantTunnel || h.w.h.sessionID != wantSession {
			t.Errorf("the %s's header names tunnel %d and session %d, want %d and %d", h.w.m.typ, h.w.h.tunnelID, h.w.h.sessionID, wantTunnel, wantSession)
		}
	}
}

// L2TP-TR-4, L2TP-TR-6, L2TP-DS-13 (design "The contract", "What a UP
// is refused for, by name"; rule 10): a tunnel is refused by name
// before anything is written or placed when a member of its group,
// the backup included, lacks what it needs: the LAC technology, the
// L2TP transport, the endpoint's family, the marking bit for a profile
// with a DSCP, the rate limit bit for one with a control rate. The
// session then fails as its candidates do. A member with no
// association is skipped and counted.
func TestATunnelIsRefusedByNameOnAMemberWithoutTheCapability(t *testing.T) {
	st := newStation(t, twoLNS())
	v := st.c.current()
	plain := v.tunnelProfiles["tp"]
	marked, limited := plain, plain
	dscp := uint8(46)
	marked.sessionDSCP = &dscp
	limited.controlRate, limited.controlBurst = 10, 20
	four, six := netip.MustParseAddr(lnsA), netip.MustParseAddr("2001:db8:ffff::1")
	for want, c := range map[string]struct {
		change  func(*upv1.Capabilities)
		profile tunnelProfile
		peer    netip.Addr
	}{
		"user plane up2 of resilience group srg-1 does not advertise ACCESS_TECHNOLOGY_L2TP_LAC": {
			func(c *upv1.Capabilities) {
				c.AccessTechnologies = []upv1.AccessTechnology{upv1.AccessTechnology_ACCESS_TECHNOLOGY_PPPOE}
			}, plain, four},
		"user plane up2 of resilience group srg-1 does not list IPv6 in l2tp_underlay_families": {
			func(c *upv1.Capabilities) { c.L2TpUnderlayFamilies = []upv1.IpFamily{upv1.IpFamily_IP_FAMILY_IPV4} }, plain, six},
		"user plane up2 of resilience group srg-1 does not list IPv4 in l2tp_underlay_families": {
			func(c *upv1.Capabilities) { c.L2TpUnderlayFamilies = []upv1.IpFamily{upv1.IpFamily_IP_FAMILY_IPV6} }, plain, four},
		"user plane up2 of resilience group srg-1 lacks l2tp_dscp_marking and tunnel profile tp sets a DSCP": {
			func(c *upv1.Capabilities) { c.L2TpDscpMarking = false }, marked, four},
		"user plane up2 of resilience group srg-1 lacks l2tp_control_rate_limit and tunnel profile tp sets a control-rate": {
			func(c *upv1.Capabilities) { c.L2TpControlRateLimit = false }, limited, four},
		// The same members with nothing asked of the two bits, and with
		// no L2TP transport: a LAC's tunnel rides no circuit, so it asks
		// for none (ADR 0087 point 12).
		"": {func(c *upv1.Capabilities) {
			c.L2TpControlRateLimit, c.L2TpDscpMarking = false, false
			c.Transports = nil
		}, plain, four},
	} {
		caps := lacCapabilities()
		c.change(caps)
		st.plane.mu.Lock()
		st.plane.caps["up2"] = caps
		st.plane.mu.Unlock()
		err := st.c.refuse(v, "srg-1", journalv1.L2TpTunnelRecord_ROLE_LAC, c.profile, c.peer)
		if (want == "") != (err == nil) || err != nil && err.Error() != want {
			t.Errorf("refusal %v, want %q", err, want)
		}
	}
	// End to end: the backup lacks the LAC technology; the session
	// fails with nothing of a tunnel written, placed or sent.
	st.plane.mu.Lock()
	st.plane.caps["up2"] = &upv1.Capabilities{AccessTechnologies: []upv1.AccessTechnology{upv1.AccessTechnology_ACCESS_TECHNOLOGY_PPPOE}}
	st.plane.mu.Unlock()
	key := st.handOff(firstMAC)
	st.endedWith(key, lostService)
	st.settled()
	if len(st.plane.tunnelIDs()) != 0 || st.lns[lnsA].kinds() != "" || st.counter("handoffs-failed") != 1 || st.counter("tunnels-opened") != 0 {
		t.Fatal("a refused tunnel was placed or sent on")
	}
	if written := liveRecords(t, st); written != 0 {
		t.Fatalf("a refused tunnel wrote %d record(s)", written)
	}
	// The member away instead: the group absorbs it.
	st.plane.mu.Lock()
	st.plane.away["up2"] = true
	st.plane.mu.Unlock()
	st.established(st.handOff(secondMAC))
	if st.dropped(dropMemberAbsent) != 1 {
		t.Fatalf("a member absent counted %d", st.dropped(dropMemberAbsent))
	}
}

// L2TP-111, L2TP-112 (rfc2661 5.4; design choice 2 and "The
// contract"): a LAC's member without l2tp_data_sequencing "cannot
// follow the LNS, so a LAC binding on such a member is refused at
// placement".
func TestALacBindingOnAMemberWithoutDataSequencingIsRefused(t *testing.T) {
	st := newStation(t, twoLNS())
	caps := lacCapabilities()
	caps.L2TpDataSequencing = false
	st.plane.mu.Lock()
	st.plane.caps["up1"] = caps
	st.plane.mu.Unlock()
	err := st.c.refuse(st.c.current(), "srg-1", journalv1.L2TpTunnelRecord_ROLE_LAC, st.c.current().tunnelProfiles["tp"], netip.MustParseAddr(lnsA))
	if err == nil || err.Error() != "user plane up1 of resilience group srg-1 lacks l2tp_data_sequencing, which a LAC needs to follow its LNS" {
		t.Fatalf("refusal %v", err)
	}
	key := st.handOff(firstMAC)
	st.endedWith(key, lostService)
	if len(st.plane.tunnelIDs()) != 0 {
		t.Fatal("the tunnel was placed")
	}
}

// ADR 0069 point 3 (design step 5): the tunnel's source is the
// group's local address in the binding's instance of the endpoint's
// family; a group with none there, and a Tunnel-Client-Endpoint that
// names another address, are refusals; one that names the group's
// address is not. With every tunnel id of the local address in use no
// tunnel is opened either.
func TestATunnelIsOpenedFromTheGroupsLocalAddressOrRefused(t *testing.T) {
	st := newStation(t, twoLNS())
	for name, h := range map[string]*staged{
		"a group with no local address": {key: "k-1", circuit: "ac-1", group: "srg-2", sets: []pipeline.TunnelSet{{Type: 3, ServerEndpoint: lnsA}}},
		"another client endpoint":       {key: "k-2", circuit: "ac-1", group: "srg-1", sets: []pipeline.TunnelSet{{Type: 3, ServerEndpoint: lnsA, ClientEndpoint: "192.0.2.99"}}},
		"a client endpoint no address":  {key: "k-3", circuit: "ac-1", group: "srg-1", sets: []pipeline.TunnelSet{{Type: 3, ServerEndpoint: lnsA, ClientEndpoint: "lac.example"}}},
	} {
		st.c.Open(h)
		st.eventually(name+" ends", func() bool { return h.wasEnded() == 1 })
		if h.ended[0] != lostService || len(st.plane.tunnelIDs()) != 0 {
			t.Fatalf("%s: ended %v with %d tunnels", name, h.ended, len(st.plane.tunnelIDs()))
		}
	}
	st.provider(func() {
		ids := st.c.allocator("default", netip.MustParseAddr("192.0.2.1"))
		for id := 1; id < 1<<16; id++ {
			ids.claim(uint16(id))
		}
	})
	full := &staged{key: "k-4", circuit: "ac-1", group: "srg-1", sets: []pipeline.TunnelSet{{Type: 3, ServerEndpoint: lnsA}}}
	st.c.Open(full)
	st.eventually("a session with no tunnel id free ends", func() bool { return full.wasEnded() == 1 })
	st.provider(func() { st.c.ids = map[peerKey]*idAllocator{} })
	ok := &staged{key: "k-5", circuit: "ac-1", group: "srg-1", sets: []pipeline.TunnelSet{{Type: 3, ServerEndpoint: lnsA, ClientEndpoint: "192.0.2.1"}}}
	st.c.Open(ok)
	st.eventually("the group's own address as the client endpoint is established", func() bool { return ok.wasEstablished() == 1 })
	if st.counter("handoffs-failed") != 4 {
		t.Fatalf("handoffs failed %d", st.counter("handoffs-failed"))
	}
}

// What a handoff that cannot start does (pipeline.HandoffProvider: "a
// handoff it cannot even start is an Ended with the cause it
// chooses"): a circuit whose binding left the tree after Serves was
// asked, and a profile with no tx-connect-speed (rfc2661 6.8: the AVP
// "MUST be present"), which only a tree older than the verifier's
// rule can hold. A frontend that hands over no PPP record sends no
// proxy AVP.
func TestAHandoffThatCannotStartIsEnded(t *testing.T) {
	st := newStation(t, twoLNS())
	noBinding := &staged{key: "k-1", circuit: "tg-1", group: "srg-1", sets: []pipeline.TunnelSet{{Type: 3, ServerEndpoint: lnsA}}}
	st.c.Open(noBinding)
	st.eventually("a circuit with no binding ends", func() bool { return noBinding.wasEnded() == 1 })

	// A link that is no ppp.Record.
	a := st.lns[lnsA]
	plain := &staged{key: "k-2", circuit: "ac-1", group: "srg-1", link: "not a record", sets: []pipeline.TunnelSet{{Type: 3, ServerEndpoint: lnsA}}}
	st.c.Open(plain)
	st.eventually("a session with no record is established", func() bool { return plain.wasEstablished() == 1 })
	for _, h := range a.take() {
		if h.w.m.typ == msgICCN {
			if got := present(h.w, append(proxyLCP, proxyAuthen...)...); len(got) != 0 {
				t.Fatalf("proxy AVPs %v", got)
			}
		}
	}

	st.c.vmu.Lock()
	view := *st.c.view
	view.tunnelProfiles = map[string]tunnelProfile{"tp": {name: "tp"}}
	st.c.view = &view
	st.c.vmu.Unlock()
	noSpeed := &staged{key: "k-3", circuit: "ac-1", group: "srg-1", sets: []pipeline.TunnelSet{{Type: 3, ServerEndpoint: lnsA}}}
	st.c.Open(noSpeed)
	st.eventually("a profile with no speed ends", func() bool { return noSpeed.wasEnded() == 1 })
	if st.counter("handoffs-failed") != 2 || noBinding.ended[0] != lostService {
		t.Fatalf("handoffs failed %d", st.counter("handoffs-failed"))
	}
}

// ADR 0076 point 4 (rows C13 and C1): a tunnel at its session limit
// is full and a second of the same key is opened, up to the profile's
// tunnel limit per peer; past it that LNS cannot take this session,
// which goes to the next of its set, and the LNS is not marked dead.
func TestTheLimitsOpenASecondTunnelThenMoveTheSessionOn(t *testing.T) {
	w := twoLNS()
	w.tunnelProfile += `, "session-limit": 1, "tunnel-limit": 2`
	st := newStation(t, w, lnsB)
	var tunnels []string
	for _, mac := range []string{firstMAC, secondMAC, "02:00:00:00:00:03"} {
		ev := st.established(st.handOff(mac))
		tunnels = append(tunnels, st.plane.tunnel(ev.GetTunnelId()).GetPeerIp()+" "+ev.GetTunnelId())
	}
	if !strings.HasPrefix(tunnels[0], lnsA) || !strings.HasPrefix(tunnels[1], lnsA) || tunnels[0] == tunnels[1] || !strings.HasPrefix(tunnels[2], lnsB) {
		t.Fatalf("sessions on %v", tunnels)
	}
	if len(st.deadPeers()) != 0 || st.counter("tunnels-opened") != 3 {
		t.Fatalf("opened %d tunnels", st.counter("tunnels-opened"))
	}
}

// A tunnel that has already left service when it is handed a call
// never tried the LNS for that session, so the session is placed on
// the same candidate again and not moved on (lac.go, callFailed and
// place): once for a tunnel whose goroutine has ended and whose word
// of it has not arrived, once for a tunnel closed from our side the
// instant before the call reached it. The session of a one-LNS set is
// established both times, on a new tunnel.
func TestATunnelThatWasAlreadyGoneIsNoFailedCandidate(t *testing.T) {
	w := twoLNS()
	w.sets = `{"config": {"name": "lns-a", "server-endpoint": "` + lnsA + `"}}`
	st := newStation(t, w)
	ev := st.established(st.handOff(firstMAC))
	// The goroutine ends with no word (a halt says nothing).
	st.held(ev.GetTunnelId()).t.halt()
	second := &staged{key: "k-2", circuit: "ac-1", group: "srg-1", sets: []pipeline.TunnelSet{{Type: 3, ServerEndpoint: lnsA}}}
	st.c.Open(second)
	st.eventually("the session is established on a new tunnel", func() bool { return second.wasEstablished() == 1 })
	fresh := second.established[0].GetTunnelId()
	if fresh == ev.GetTunnelId() {
		t.Fatal("the session is on the tunnel that was gone")
	}
	// Our own close reaches the tunnel just ahead of a new call: the
	// tunnel says it ended, then that the call failed.
	st.c.Release(second.key, userRequest)
	st.settled()
	third := &staged{key: "k-3", circuit: "ac-1", group: "srg-1", sets: []pipeline.TunnelSet{{Type: 3, ServerEndpoint: lnsA}}}
	st.provider(func() {
		st.c.byKey[st.held(fresh).key][0].t.clear()
		st.c.opened(third)
	})
	st.eventually("the session is established on a third tunnel", func() bool { return third.wasEstablished() == 1 })
	if third.established[0].GetTunnelId() == fresh || third.wasEnded() != 0 || len(st.deadPeers()) != 0 {
		t.Fatal("the session was failed or left on the closed tunnel")
	}
}

// A tunnel closed from our side while a call waits on it is a failed
// candidate (design step 8 treats a StopCCN during the exchange so;
// row C14 in wait-ctl-reply): the session moves to the next LNS and no
// peer is marked dead.
func TestAClearedTunnelMovesItsWaitingSessionOn(t *testing.T) {
	st := newStation(t, twoLNS(), lnsB)
	tunnel := waitingOn(t, st)
	if n, ok := st.held(tunnel).t.clear(); !ok || n != 1 {
		t.Fatalf("clear ended %d sessions, held %t", n, ok)
	}
	ev := st.established(keyOf(firstMAC))
	if st.plane.tunnel(ev.GetTunnelId()).GetPeerIp() != lnsB || len(st.deadPeers()) != 0 {
		t.Fatal("the waiting session did not move on")
	}
}

// What the provider does with a session the access side no longer
// holds when the LNS acknowledges its ICCN (lac.go, callEstablished):
// the call is cleared with a CDN, result 3, and the session is ended
// through the routine, which refuses one that is over. A second
// handoff of a key the provider still holds clears the first's call.
// A tunnel's word of a call the provider no longer holds changes
// nothing.
func TestACallWithNoSessionBehindItIsCleared(t *testing.T) {
	st := newStation(t, twoLNS())
	a := st.lns[lnsA]
	h := &staged{key: "k-1", circuit: "ac-1", group: "srg-1", sets: []pipeline.TunnelSet{{Type: 3, ServerEndpoint: lnsA}},
		establishErr: errors.New("handoff: the session is over"), endErr: errors.New("handoff: the session is over")}
	st.c.Open(h)
	st.eventually("the call is cleared", func() bool { return a.waiting() == 5 })
	st.settled()
	heard := a.take()
	wantResult(t, heard[4].w, resultCallAdministrative)
	if h.wasEnded() != 1 || h.ended[0] != lostService || st.sessions() != 0 {
		t.Fatalf("ended %v, %d sessions held", h.ended, st.sessions())
	}

	first := &staged{key: "k-2", circuit: "ac-1", group: "srg-1", sets: []pipeline.TunnelSet{{Type: 3, ServerEndpoint: lnsA}}}
	st.c.Open(first)
	st.eventually("the first is established", func() bool { return first.wasEstablished() == 1 })
	a.take()
	again := &staged{key: "k-2", circuit: "ac-1", group: "srg-1", sets: []pipeline.TunnelSet{{Type: 3, ServerEndpoint: lnsA}}}
	st.c.Open(again)
	st.eventually("the second is established", func() bool { return again.wasEstablished() == 1 })
	st.settled()
	if got := a.kinds(); got != "CDN ICRQ ICCN" {
		t.Fatalf("a second handoff of the same key cost the LNS %q", got)
	}
	st.provider(func() {
		ht := st.c.sessions["k-2"].tunnel
		st.c.callEstablished("k-none#1", establishedCall{})
		st.c.callFailed(ht, "k-none#1", failCallRefused)
		st.c.callEnded("k-none#1", callEnd{})
		st.c.released("k-none", userRequest)
	})
	if st.sessions() != 1 || first.wasEnded() != 0 || again.wasEnded() != 0 {
		t.Fatal("a word of a call that is not held changed a session")
	}
}

// ADR 0071 point 6 (design "The control channel"; rfc2661 5.8): a
// control message the pipeline cannot inject is counted and the
// channel's retransmission delivers it when the inject works again.
func TestAFailedInjectIsCountedAndRetransmitted(t *testing.T) {
	st := newStation(t, twoLNS())
	st.mu.Lock()
	st.injectErr = errors.New("no member to send through")
	st.mu.Unlock()
	key := st.handOff(firstMAC)
	st.eventually("the failed inject is counted", func() bool { return st.counter("inject-failures") >= 1 })
	if st.lns[lnsA].waiting() != 0 {
		t.Fatal("the LNS heard a message that was not injected")
	}
	st.mu.Lock()
	st.injectErr = nil
	st.mu.Unlock()
	st.until("the retransmission establishes the session", func() bool { return st.evidence(key) != nil })
	if st.counter("retransmissions") == 0 {
		t.Fatal("no retransmission was counted")
	}
}

// waitConverged waits for the config component to hold the running
// generation, after which its state assembly answers.
func waitConverged(t *testing.T, comp *config.Component) {
	t.Helper()
	_, gen := comp.Datastore().Running()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		behind := false
		for _, s := range comp.Statuses() {
			behind = behind || s.Generation != gen
		}
		if !behind {
			return
		}
	}
	t.Fatal("the config component never converged")
}

// leafOf is a leaf of a state tree as text.
func leafOf(tree *config.Tree, p string) string {
	n, err := tree.Get(config.MustParsePath(p))
	if err != nil {
		return "<absent>"
	}
	return n.Lexical()
}

// ADR 0075 point 13, ADR 0044 point 7 (design "The tree"): the state
// tree holds the component's counters and drops, a tunnel with what
// it was made with and what it learned, a dead peer with its reason
// and time left, and the l2tp block of a handed-off subscriber, each
// by the names and enumerations the module defines. No secret is in
// it (ADR 0074 point 6, L2TP-RAD-21).
func TestTheStateTreeShowsTunnelsSubscribersCountersAndDeadPeers(t *testing.T) {
	w := numbered()
	w.sets = `{"config": {"name": "lns-a", "server-endpoint": "` + lnsA + `", "preference": 1, "secret": "s3cret", "assignment-id": "grp-7", "private-group-id": "vpn-blue"}},
	  {"config": {"name": "lns-b", "server-endpoint": "` + lnsB + `", "preference": 0}}`
	st := newStation(t, w, lnsB)
	st.lns[lnsA].secret = []byte("s3cret")
	st.lns[lnsB].stops = true
	key := st.handOff(firstMAC)
	ev := st.established(key)
	st.zero("ac-1", lnsA, 1701, nil)
	// A second subscriber whose call the LNS has not answered: handed
	// off, with no l2tp block yet.
	st.lns[lnsA].mu.Lock()
	st.lns[lnsA].holds = true
	st.lns[lnsA].mu.Unlock()
	waiting := st.handOff(secondMAC)
	st.eventually("the second call is placed", func() bool { return st.counter("calls-opened") == 2 })
	st.settled()
	if err := st.comp.AddProviders(st.pipe.StateProvider(), NewStateProvider(st.pipe), st.c.StateProvider()); err != nil {
		t.Fatal(err)
	}
	waitConverged(t, st.comp)
	tree, err := st.comp.State(context.Background(), nil, []config.Path{l2tpRoot, pipeline.SubscribersPath})
	if err != nil {
		t.Fatal(err)
	}
	rowsAreTheTree(t, st.comp, pipeline.SessionID(key), pipeline.SessionID("ac-1/"+secondMAC))
	root := "/subscriber-management/l2tp/"
	tunnel := root + "tunnels/tunnel[id=" + ev.GetTunnelId() + "]/state/"
	dead := root + "dead-peers/dead-peer[network-instance=default][address=" + lnsB + "]/state/"
	sub := "/subscriber-management/subscribers/subscriber[id=" + pipeline.SessionID(key) + "]/state/l2tp/"
	lnsID := st.lns[lnsA].idOf(ev.GetTunnelId())
	for p, want := range map[string]string{
		root + "statistics/state/counters/tunnels-opened":                                                       "2",
		root + "statistics/state/counters/calls-opened":                                                         "2",
		"/subscriber-management/subscribers/subscriber[id=" + pipeline.SessionID(waiting) + "]/state/l2tp/role": "<absent>",
		root + "statistics/state/counters/peers-marked-dead":                                                    "1",
		root + "statistics/state/counters/tunnels-cleared":                                                      "1",
		root + "statistics/state/counters/handoffs-failed":                                                      "<absent>",
		root + "drops/drop[reason=" + dropUnknownCircuit + "]/state/count":                                      "1",
		tunnel + "id":                        ev.GetTunnelId(),
		tunnel + "role":                      "LAC",
		tunnel + "network-instance":          "default",
		tunnel + "resilience-group":          "srg-1",
		tunnel + "circuit":                   "<absent>",
		tunnel + "tunnel-profile":            "tp",
		tunnel + "local-address":             "192.0.2.1",
		tunnel + "peer-address":              lnsA,
		tunnel + "peer-port":                 "40001",
		tunnel + "peer-tunnel-id":            itoa(uint64(lnsID)),
		tunnel + "assignment-id":             "grp-7",
		tunnel + "local-host-name":           "osvbng-lac",
		tunnel + "peer-host-name":            "lns.example",
		tunnel + "peer-vendor-name":          "<absent>",
		tunnel + "peer-receive-window":       "4",
		tunnel + "authenticated":             "true",
		tunnel + "state":                     "ESTABLISHED",
		tunnel + "sessions":                  "2",
		tunnel + "resynchronised":            "false",
		tunnel + "counters/control-sent":     "5",
		tunnel + "counters/control-received": "2",
		tunnel + "counters/hellos-sent":      "0",
		dead + "reason":                      "STOPPED_DURING_ESTABLISHMENT",
		dead + "seconds-left":                "60",
		dead + "network-instance":            "default",
		sub + "role":                         "LAC",
		sub + "tunnel":                       ev.GetTunnelId(),
		sub + "local-session-id":             itoa(uint64(ev.GetLocalSessionId())),
		sub + "peer-session-id":              itoa(uint64(ev.GetPeerSessionId())),
		sub + "call-serial-number":           itoa(uint64(ev.GetCallSerialNumber())),
		sub + "calling-number":               firstMAC,
		sub + "called-number":                "olt-1/1/2.100.7",
		sub + "sub-address":                  "cpe-01/alice",
		sub + "tx-connect-speed":             "100000000",
		sub + "rx-connect-speed":             "20000000",
		sub + "private-group-id":             "vpn-blue",
		sub + "proxy-lcp":                    "SENT",
		// The rig's link ran no authentication (choice 4).
		sub + "proxy-authentication": "NOT_SENT",
	} {
		if got := leafOf(tree, p); got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
	if got := leafOf(tree, tunnel+"established-at"); got != itoa(uint64(st.now().UnixNano())) {
		t.Errorf("established-at %s, the clock reads %d", got, st.now().UnixNano())
	}
	// The stopped tunnel to the other LNS is the table's idle, with no
	// peer learned.
	for _, id := range st.plane.tunnelIDs() {
		if id != ev.GetTunnelId() {
			other := root + "tunnels/tunnel[id=" + id + "]/state/"
			if leafOf(tree, other+"state") != "IDLE" || leafOf(tree, other+"peer-tunnel-id") != "<absent>" || leafOf(tree, other+"established-at") != "<absent>" {
				t.Errorf("the stopped tunnel reads state %s", leafOf(tree, other+"state"))
			}
		}
	}
	// L2TP-RAD-21: the secret is in no state leaf and in no record.
	// (The set entry's own leaf is the operator's configuration, a
	// osvbng:sensitive leaf the frontends mask; what the component adds
	// to the tree is the lists below.)
	if err := tree.Leaves(config.Path{}, func(p config.Path, n *config.Node) {
		if own := strings.HasPrefix(p.String(), root+"tunnels/") || strings.HasPrefix(p.String(), "/subscriber-management/subscribers/"); own && strings.Contains(n.Lexical(), "s3cret") {
			t.Errorf("the state leaf %s holds the tunnel secret", p)
		}
	}); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []journalv1.Kind{journalv1.Kind_KIND_L2TP_TUNNEL, journalv1.Kind_KIND_SESSION_CONTEXT} {
		if err := st.j.Replay(kind, func(rec *journalv1.Record) error {
			if strings.Contains(rec.String(), "s3cret") {
				t.Errorf("a %v record holds the tunnel secret", kind)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	// A session with no Rx speed and no numbers shows neither.
	if got := (evidenceProvider{}).Prefix().String(); got != pipeline.SubscribersPath.String() {
		t.Fatalf("the block provider answers for %s", got)
	}
}

func TestTunnelPasswordIsNeverLoggedInStateOrJournaled(t *testing.T) {
	TestTheStateTreeShowsTunnelsSubscribersCountersAndDeadPeers(t)
}

func itoa(n uint64) string { return strconv.FormatUint(n, 10) }

// L2TP-159, L2TP-164 (ADR 0075 point 13; row C14 and row S19): the
// tunnel's clear action sends one StopCCN, result 1, and no CDN,
// answers with the sessions the tunnel held, and each of them ends
// through the routine with Lost Service. A tunnel the CP does not
// hold, and one that has gone, are NotFound.
func TestClearEndsEverySessionOfTheTunnelThroughTheRoutine(t *testing.T) {
	st := newStation(t, twoLNS())
	a := st.lns[lnsA]
	first, second := st.handOff(firstMAC), st.handOff(secondMAC)
	ev := st.established(first)
	st.established(second)
	a.take()
	action := st.c.ClearAction()
	if err := st.comp.AddActions(action); err != nil {
		t.Fatal(err)
	}
	call := func(id string) (map[string]any, error) {
		return action.Invoke(context.Background(), config.ActionCall{Principal: "operator",
			Path: config.MustParsePath("/subscriber-management/l2tp/tunnels/tunnel[id=" + id + "]/clear")})
	}
	out, err := call(ev.GetTunnelId())
	if err != nil || out["sessions-ended"] != uint32(2) {
		t.Fatalf("clear answered %v, %v", out, err)
	}
	st.endedWith(first, lostService)
	st.endedWith(second, lostService)
	st.eventually("the StopCCN reaches the LNS", func() bool { return a.waiting() == 1 })
	stop := heardOf(t, a, msgStopCCN)
	wantResult(t, stop, resultTunnelCleared)
	if _, err := call("l2tp-none"); status.Code(err) != codes.NotFound {
		t.Fatalf("an unknown tunnel: %v", err)
	}
	st.held(ev.GetTunnelId()).t.halt()
	if _, err := call(ev.GetTunnelId()); status.Code(err) != codes.NotFound {
		t.Fatalf("a tunnel that is gone: %v", err)
	}
}

// ADR 0075 points 6, 10 and 11: the sets the component names for the
// pipeline and for the LOCAL identity are the configured ones: the
// circuit's binding's, nil for a circuit that is no LAC and for a
// binding that names none, and a LOCAL user's, nil for a user that
// names none. Tunnel-Type 3 is the provider's (rfc2868 3.1), and only
// a circuit with a binding is served.
func TestTheConfiguredSetsAreNamedForACircuitAndALocalUser(t *testing.T) {
	w := twoLNS()
	w.users = `{"config": {"username": "alice", "tunnel-set": "lns-pair"}}, {"config": {"username": "bob"}}`
	st := newStation(t, w)
	if st.c.TunnelType() != 3 || !st.c.Serves("ac-1") || st.c.Serves("tg-1") {
		t.Fatal("the provider serves the wrong circuits")
	}
	if got := st.c.CircuitTunnels("ac-1"); len(got) != 2 || got[0].ServerEndpoint != lnsA || got[1].ServerEndpoint != lnsB {
		t.Fatalf("the circuit's sets %+v", got)
	}
	if got := st.c.UserTunnels("alice"); len(got) != 2 || got[0].Type != 3 {
		t.Fatalf("the user's sets %+v", got)
	}
	if st.c.CircuitTunnels("tg-1") != nil || st.c.UserTunnels("bob") != nil || st.c.UserTunnels("carol") != nil {
		t.Fatal("a set was named where none is configured")
	}
}

// An entity deletion the association server refuses is logged; the
// tunnel is gone all the same (entity.go, unplace).
func TestAnEntityThatCannotBeDeletedIsLogged(t *testing.T) {
	st := newStation(t, twoLNS())
	st.plane.mu.Lock()
	st.plane.applyErr = errors.New("journal closed")
	st.plane.mu.Unlock()
	st.c.unplace("l2tp-none")
	if len(st.plane.history()) != 0 {
		t.Fatal("a refused deletion was applied")
	}
}
