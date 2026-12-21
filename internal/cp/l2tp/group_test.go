// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"bytes"
	"context"
	"errors"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The component as a tunnel group's LNS, end to end on the station: a
// peer that is a LAC opens tunnels and places calls, and a recording
// frontend stands where the Frontend of the L2TP access protocol will
// (lnsFrontend). The LAC's side of the wire is written from rfc2661's
// numbers: an SCCRQ of 6.1 with tunnel id zero and Ns zero, the SCCCN
// of 6.3 with 4.4.3's Challenge Response, the ICRQ of 6.6 and the ICCN
// of 6.8, each with the Ns and Nr of 5.8.

// lnsCapabilities is what a member that can hold a tunnel group
// advertises, beside what a LAC's needs.
func lnsCapabilities() *upv1.Capabilities {
	caps := lacCapabilities()
	caps.AccessTechnologies = append(caps.AccessTechnologies, upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2TP_LNS)
	return caps
}

// ended is one call the frontend was told the far end ended.
type ended struct {
	key string
	e   callEnd
}

// recorder is the frontend as the tunnel side sees it: it keeps what
// it is told and answers ended with what a case sets.
type recorder struct {
	mu   sync.Mutex
	up   []lnsCall
	down []ended
	// held: the pipeline held a session for the call that ended.
	held bool
}

func (r *recorder) established(call lnsCall) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.up = append(r.up, call)
}

func (r *recorder) ended(key string, e callEnd) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.down = append(r.down, ended{key, e})
	return r.held
}

func (r *recorder) resumed() {}

func (r *recorder) calls() []lnsCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.up)
}

func (r *recorder) ends() []ended {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.down)
}

// lacPeer is one tunnel of a LAC, driven by its case: it sends what it
// is told, with the sequence numbers of 5.8, and keeps what the
// component sends it.
type lacPeer struct {
	st      *station
	address string
	secret  []byte
	// Its Assigned Tunnel ID, and ours once the SCCRP is read.
	id, ours uint16
	// deaf acknowledges no retransmission: a LAC that has gone.
	deaf bool

	mu sync.Mutex
	// The entity id of the tunnel the component made for it.
	tunnel string
	ns, nr uint16
	heard  []wire
}

// lac registers a LAC's tunnel at an address with its Assigned Tunnel
// ID.
func (st *station) lac(address string, id uint16) *lacPeer {
	l := &lacPeer{st: st, address: address, id: id}
	st.mu.Lock()
	st.lacs = append(st.lacs, l)
	st.mu.Unlock()
	return l
}

// hear takes what the component injected for the LAC's tunnel. A
// retransmission is not taken twice and is acknowledged (5.8: "receipt
// of duplicate messages MUST be acknowledged"), unless the LAC is
// deaf.
func (l *lacPeer) hear(tunnel string, raw []byte) {
	h, body, _ := parseHeader(raw)
	l.mu.Lock()
	if l.tunnel == "" {
		l.tunnel = tunnel
	}
	// Another tunnel a case opened with the same id from another port
	// is not this one.
	if tunnel != l.tunnel || len(body) == 0 {
		l.mu.Unlock()
		return
	}
	if h.ns != l.nr {
		zlb, deaf := header{tunnelID: l.ours, ns: l.ns, nr: l.nr}.marshal(nil), l.deaf
		l.mu.Unlock()
		if !deaf {
			l.st.deliver(tunnel, zlb)
		}
		return
	}
	l.nr++
	m, _, _ := parseMessage(body, l.secret)
	l.heard = append(l.heard, wire{h: h, m: m})
	l.mu.Unlock()
}

// request is the LAC's SCCRQ (6.1) with tunnel id zero and Ns zero,
// with what 6.1 requires and the case's own AVPs after it.
func (l *lacPeer) request(more ...avp) []byte {
	l.st.t.Helper()
	raw, err := message{typ: msgSCCRQ, avps: append([]avp{
		avpU16(attrProtocolVersion, 0x0100),
		avpOctets(attrHostName, []byte("lac.example")),
		avpU32(attrFramingCapabilities, 0x3),
		avpU16(attrAssignedTunnelID, l.id),
	}, more...)}.marshal(header{}, l.secret)
	if err != nil {
		l.st.t.Fatal(err)
	}
	return raw
}

// sccrq sends the SCCRQ as a member redirects it for tg-1.
func (l *lacPeer) sccrq(more ...avp) {
	l.st.t.Helper()
	raw := l.request(more...)
	l.mu.Lock()
	l.ns = 1
	l.mu.Unlock()
	l.st.zero("tg-1", l.address, lnsPort, raw)
}

// send is one message on the tunnel, addressed with our Assigned
// Tunnel ID, as the serving member redirects it.
func (l *lacPeer) send(session uint16, typ messageType, avps ...avp) {
	l.st.t.Helper()
	l.mu.Lock()
	raw, err := message{typ: typ, avps: avps}.marshal(header{tunnelID: l.ours, sessionID: session, ns: l.ns, nr: l.nr}, l.secret)
	l.ns++
	tunnel := l.tunnel
	l.mu.Unlock()
	if err != nil {
		l.st.t.Fatal(err)
	}
	l.st.deliver(tunnel, raw)
}

// ack is the LAC's ZLB for everything it has taken.
func (l *lacPeer) ack() {
	l.mu.Lock()
	raw, tunnel := header{tunnelID: l.ours, ns: l.ns, nr: l.nr}.marshal(nil), l.tunnel
	l.mu.Unlock()
	l.st.deliver(tunnel, raw)
}

// next waits for a message of a type and returns it, with what came
// before it left out.
func (l *lacPeer) next(typ messageType) wire {
	l.st.t.Helper()
	var w wire
	l.st.eventually("the LAC hears a "+typ.String(), func() bool {
		l.mu.Lock()
		defer l.mu.Unlock()
		for i, h := range l.heard {
			if h.m.typ == typ {
				w, l.heard = h, l.heard[i+1:]
				return true
			}
		}
		return false
	})
	return w
}

// heardNone says the LAC has heard nothing since its last next.
func (l *lacPeer) heardNone() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.heard) == 0
}

// open brings the tunnel up: SCCRQ, our SCCRP, the SCCCN with the
// Challenge Response when we challenged. It returns the SCCRP.
func (l *lacPeer) open(more ...avp) wire {
	l.st.t.Helper()
	l.sccrq(more...)
	sccrp := l.next(msgSCCRP)
	l.ours = sccrp.u16(attrAssignedTunnelID)
	var avps []avp
	if challenge := sccrp.value(attrChallenge); challenge != nil {
		avps = append(avps, avpOctets(attrChallengeResponse, challengeResponse(msgSCCCN, l.secret, challenge)))
	}
	l.send(0, msgSCCCN, avps...)
	l.st.eventually("the tunnel is established", func() bool { return l.st.held(l.tunnel).t.snapshot().state == tunnelEstablished })
	return sccrp
}

// ring is the LAC's ICRQ and returns our session id from the ICRP.
func (l *lacPeer) ring(session uint16) uint16 {
	l.st.t.Helper()
	l.send(0, msgICRQ, lacICRQ(session)...)
	return l.next(msgICRP).u16(attrAssignedSessionID)
}

// call places a call and returns it as the frontend was handed it.
func (l *lacPeer) call(session uint16, iccn ...avp) lnsCall {
	l.st.t.Helper()
	local := l.ring(session)
	l.send(local, msgICCN, lacICCN(iccn...)...)
	key := lnsKey("tg-1", l.tunnel, local)
	var call lnsCall
	l.st.eventually("the frontend is handed "+key, func() bool {
		for _, c := range l.st.rec.calls() {
			if c.key == key {
				call = c
				return true
			}
		}
		return false
	})
	return call
}

// cdn is the LAC ending a call (6.12).
func (l *lacPeer) cdn(call lnsCall, code uint16) {
	l.send(call.localSessionID, msgCDN, cdnAVPs(result{code: code}, call.peerSessionID)...)
}

// lacA is the address the LACs of these cases send from, within
// tg-1's one peer prefix.
const lacA = "198.51.100.77"

// newGroupStation is a station whose members can hold a tunnel group,
// with a recording frontend attached unless the case wants none.
func newGroupStation(t *testing.T, w world, served bool) *station {
	t.Helper()
	return startStation(t, w, func(st *station) {
		st.plane.caps = map[string]*upv1.Capabilities{"up1": lnsCapabilities(), "up2": lnsCapabilities()}
		if served {
			st.rec = &recorder{}
		}
	})
}

// session is the L2tpSession held under a call's entity id.
func (p *plane) l2tpSession(id string) *upv1.L2TpSession {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.held[[2]string{"l2tp_session", id}].GetL2TpSession()
}

// endedOf waits until the frontend is told a call ended and returns
// how.
func (st *station) endedOf(key string) callEnd {
	st.t.Helper()
	var e callEnd
	st.eventually(key+" is reported ended", func() bool {
		for _, d := range st.rec.ends() {
			if d.key == key {
				e = d.e
				return true
			}
		}
		return false
	})
	return e
}

// L2TP-96, L2TP-97, L2TP-101, L2TP-TR-12 (rfc2661 5.0, 5.1, 5.2.1;
// rows C2, C10, C15, N1 and N5; ADR 0076 point 12; ADR 0080 point 1;
// ADR 0087 points 1 and 7): a peer within a tunnel group's prefix
// opens a tunnel and places calls on it, a second SCCRQ with another
// Assigned Tunnel ID is a second tunnel, a retransmission of the first
// is the first tunnel's duplicate, and one past the profile's tunnel
// limit is refused with row S2's StopCCN from a tunnel that lives for
// one retention. Each established call has its L2tpSession on the
// members before the frontend is handed it, with no address and the
// echo offload off.
func TestAPeersSecondTunnelAndFurtherSessionsAreAccepted(t *testing.T) {
	w := twoLNS()
	w.tunnelProfile += `, "tunnel-limit": 2, "df-bit": true`
	st := newGroupStation(t, w, true)
	a := st.lac(lacA, 0x5001)
	sccrp := a.open()
	if string(sccrp.value(attrHostName)) != "osvbng-lac" || sccrp.h.tunnelID != 0x5001 {
		t.Fatalf("the SCCRP: Host Name %q to tunnel %#x", sccrp.value(attrHostName), sccrp.h.tunnelID)
	}
	e := st.plane.tunnel(a.tunnel)
	if e.GetSrgId() != "srg-1" || e.GetVrfId() != "" || e.GetLocalIp() != "192.0.2.1" || e.GetPeerIp() != lacA ||
		e.GetLocalTunnelId() != uint32(a.ours) || e.GetPeerTunnelId() != 0x5001 || e.GetPeerPort() != lnsPort || !e.GetDfBit() {
		t.Fatalf("the tunnel's entity %+v", e)
	}
	ht := st.held(a.tunnel)
	if ht.cfg.role != journalv1.L2TpTunnelRecord_ROLE_LNS || ht.cfg.circuit != "tg-1" || ht.l2tpProfile != "lns" {
		t.Fatalf("the tunnel %+v", ht.cfg)
	}

	first, second := a.call(0x7001), a.call(0x7002)
	if first.key == second.key || first.localSessionID == second.localSessionID {
		t.Fatalf("two calls of one key or id: %s and %s", first.key, second.key)
	}
	key := "tg-1/" + a.tunnel + "." + itoa(uint64(first.localSessionID))
	want := lnsCall{
		connectedCall: connectedCall{key: key, localSessionID: first.localSessionID, peerSessionID: 0x7001, callSerialNumber: 4242, txConnectSpeed: 100_000_000},
		entity:        pipeline.SessionID(key),
		tunnel:        a.tunnel, localTunnelID: a.ours, peerTunnelID: 0x5001,
		localAddress: netip.MustParseAddr("192.0.2.1"), peerAddress: netip.MustParseAddr(lacA), peerHostName: "lac.example",
		circuit: "tg-1", resilienceGroup: "srg-1", networkInstance: "default",
		tunnelProfile: "tp", l2tpProfile: "lns", hostName: "osvbng-lac",
	}
	if len(first.requestAVPs) == 0 {
		t.Fatal("the call kept none of its request (ADR 0128)")
	}
	first.requestAVPs = nil
	if !reflect.DeepEqual(first, want) {
		t.Fatalf("the call\n%+v\nwant\n%+v", first, want)
	}
	s := st.plane.l2tpSession(first.entity)
	if s.GetTunnelId() != a.tunnel || s.GetLocalSessionId() != uint32(first.localSessionID) || s.GetPeerSessionId() != 0x7001 ||
		s.GetAcId() != "tg-1" || s.GetSrgId() != "srg-1" || s.GetAddressing() != nil || s.GetServices() != nil || s.GetLcpEchoOffload() != nil ||
		s.GetSendSequence() || s.GetPppMtu() != 0 || s.GetIpv6Ra() != nil {
		t.Fatalf("the session's entity %+v", s)
	}
	if st.counter("tunnels-accepted") != 1 || st.counter("calls-accepted") != 2 || st.counter("tunnels-opened") != 0 {
		t.Fatalf("accepted %d tunnels and %d calls", st.counter("tunnels-accepted"), st.counter("calls-accepted"))
	}

	// A retransmitted SCCRQ is the tunnel's duplicate: acknowledged,
	// and no tunnel opened for it (rows C2 and C12).
	st.zero("tg-1", lacA, lnsPort, a.request())
	st.eventually("the duplicate is counted", func() bool { return st.held(a.tunnel).t.snapshot().channel.duplicates == 1 })
	if len(st.plane.tunnelIDs()) != 1 || st.held(a.tunnel).t.snapshot().state != tunnelEstablished {
		t.Fatal("a retransmitted SCCRQ opened a tunnel or closed its own")
	}
	// The same from another port is another peer's.
	st.zero("tg-1", lacA, lnsPort+1, a.request())
	st.eventually("the same id from another port opens a tunnel", func() bool { return len(st.plane.tunnelIDs()) == 2 })

	// Past the limit of two: row S2.
	c := st.lac(lacA, 0x5003)
	c.sccrq()
	stop := c.next(msgStopCCN)
	wantResult(t, stop, resultTunnelLimit)
	if stop.h.tunnelID != 0x5003 || st.counter("tunnels-refused") != 1 || st.counter("tunnels-accepted") != 2 {
		t.Fatalf("the StopCCN is to tunnel %#x; refused %d, accepted %d", stop.h.tunnelID, st.counter("tunnels-refused"), st.counter("tunnels-accepted"))
	}
	// The same SCCRQ again is the refusing tunnel's duplicate.
	st.zero("tg-1", lacA, lnsPort, c.request())
	st.eventually("the refused SCCRQ's retransmission is a duplicate", func() bool { return st.held(c.tunnel).t.snapshot().channel.duplicates == 1 })
	if st.counter("tunnels-refused") != 1 {
		t.Fatal("a retransmitted SCCRQ was refused twice")
	}
	c.ack()
	st.gone(c.tunnel)
	if st.dropped(dropUnmatched) != 0 || len(st.deadPeers()) != 0 {
		t.Fatalf("unmatched %d, dead peers %v", st.dropped(dropUnmatched), st.deadPeers())
	}
}

// Row C8 (rfc2661 4.4.3, 7.2.1; L2TP-51, L2TP-52, L2TP-161): a peer's
// own SCCRQ meets a tunnel of ours to it that still waits for its
// SCCRP. Where ours wins (the peer's value is higher, or its SCCRQ
// carries none) our tunnel stands and the peer's SCCRQ is the loser's,
// which its sender discards: nothing is opened for it and nothing is
// answered. On equal values "both sides MUST discard their tunnels":
// ours is discarded silently and the peer's SCCRQ is dropped. Where
// ours loses it is discarded silently, its waiting session moves on
// with no dead time, and the peer's SCCRQ is taken as in idle. An
// SCCRQ from an address we have no tunnel to collides with nothing.
func TestAPeersSccrqCollidesWithOurTunnelToIt(t *testing.T) {
	collide := func(t *testing.T) (*station, string, []byte) {
		st := startStation(t, twoLNS(), func(st *station) {
			st.plane.caps = map[string]*upv1.Capabilities{"up1": lnsCapabilities(), "up2": lnsCapabilities()}
		}, lnsB)
		tunnel := waitingOn(t, st)
		return st, tunnel, st.held(tunnel).t.tieBreaker
	}
	higher := bytes.Repeat([]byte{0xff}, 8)
	lower := make([]byte, 8)

	st, tunnel, ours := collide(t)
	// From another address, with any value: a tunnel of its own.
	st.lac(lnsB, 0x7770).sccrq(avpOctets(attrTieBreaker, lower))
	st.eventually("the other peer's tunnel is taken", func() bool { return st.counter("tunnels-accepted") == 1 })
	peer := st.lac(lnsA, 0x7777)
	st.zero("tg-1", lnsA, lnsPort, peer.request())
	st.zero("tg-1", lnsA, lnsPort, peer.request(avpOctets(attrTieBreaker, higher)))
	st.settled()
	if st.held(tunnel).t.snapshot().state != tunnelWaitReply || st.dropped(dropTieBreaker) != 2 || st.counter("tunnels-accepted") != 1 {
		t.Fatalf("our tunnel is in state %d after two SCCRQs it won against; dropped %d", st.held(tunnel).t.snapshot().state, st.dropped(dropTieBreaker))
	}
	st.zero("tg-1", lnsA, lnsPort, peer.request(avpOctets(attrTieBreaker, ours)))
	ev := st.established(keyOf(firstMAC))
	st.gone(tunnel)
	if st.plane.tunnel(ev.GetTunnelId()).GetPeerIp() != lnsB || st.dropped(dropTieBreaker) != 3 || st.counter("tunnels-accepted") != 1 || len(st.deadPeers()) != 0 {
		t.Fatalf("after a tie: dropped %d, accepted %d, dead %v", st.dropped(dropTieBreaker), st.counter("tunnels-accepted"), st.deadPeers())
	}

	st, tunnel, _ = collide(t)
	peer = st.lac(lnsA, 0x7777)
	peer.sccrq(avpOctets(attrTieBreaker, lower))
	sccrp := peer.next(msgSCCRP)
	if sccrp.h.tunnelID != 0x7777 || st.held(peer.tunnel).t.snapshot().state != tunnelWaitConn {
		t.Fatalf("the winner's SCCRQ was answered to tunnel %#x", sccrp.h.tunnelID)
	}
	ev = st.established(keyOf(firstMAC))
	st.gone(tunnel)
	if st.plane.tunnel(ev.GetTunnelId()).GetPeerIp() != lnsB || st.dropped(dropTieBreaker) != 0 || len(st.deadPeers()) != 0 {
		t.Fatal("the session of the discarded tunnel did not move on, or the peer was marked dead")
	}
}

// Design reading 2, ADR 0080 point 1, ADR 0073 point 5 and ADR 0069
// point 3: an SCCRQ no tunnel can be made for is dropped and counted
// by its reason, and nothing is answered, since nothing can leave
// without an entity on the members: a source no peer entry holds, a
// member that lacks a capability, a group with no local address of the
// peer's family, a circuit whose profiles the tree does not hold, no
// tunnel id free, and an SCCRQ whose Ns is not zero (rfc2661 5.8).
func TestAnSccrqNoTunnelCanBeMadeForIsDropped(t *testing.T) {
	st := newGroupStation(t, twoLNS(), true)
	inside := st.lac("198.51.100.9", 0x5001)
	for _, c := range []struct {
		name   string
		send   func()
		reason string
	}{
		{"a source in no peer entry", func() { st.zero("tg-1", "203.0.113.9", lnsPort, inside.request()) }, dropNoPeer},
		{"an Ns that is not zero", func() {
			raw, _ := message{typ: msgSCCRQ, avps: sccrqAVPs()}.marshal(header{ns: 1}, nil)
			st.zero("tg-1", "198.51.100.9", lnsPort, raw)
		}, dropUnmatched},
		{"a member without the LNS technology", func() {
			st.plane.mu.Lock()
			st.plane.caps["up2"] = lacCapabilities()
			st.plane.mu.Unlock()
			st.zero("tg-1", "198.51.100.9", lnsPort, inside.request())
			st.plane.mu.Lock()
			st.plane.caps["up2"] = lnsCapabilities()
			st.plane.mu.Unlock()
		}, dropSCCRQ},
		{"no tunnel id free", func() {
			st.provider(func() {
				ids := st.c.allocator("default", netip.MustParseAddr("192.0.2.1"))
				for id := 1; id <= 0xffff; id++ {
					ids.claim(uint16(id))
				}
			})
			st.zero("tg-1", "198.51.100.9", lnsPort, inside.request())
		}, dropSCCRQ},
	} {
		before := st.dropped(c.reason)
		c.send()
		if st.dropped(c.reason) != before+1 {
			t.Errorf("%s: %s counted %d, was %d", c.name, c.reason, st.dropped(c.reason), before)
		}
	}
	// A stored tree that predates a verifier rule is started on as
	// stored: the view then lacks what the commit would have held.
	st.provider(func() {
		group := st.c.current().tunnelGroups["tg-1"]
		peer := netip.MustParseAddr("198.51.100.9")
		v := *st.c.current()
		v.profiles = map[string]l2tpProfile{}
		if err := st.c.acceptSCCRQ(&v, group, groupPeer{}, peer, lnsPort, inside.request(), 0x5001); err == nil || err.Error() != "circuit tg-1 names no l2tp profile with a tunnel profile" {
			t.Errorf("a circuit with no profile: %v", err)
		}
		v = *st.c.current()
		v.localAddresses = map[localAddressKey]netip.Addr{}
		if err := st.c.acceptSCCRQ(&v, group, groupPeer{}, peer, lnsPort, inside.request(), 0x5001); err == nil ||
			err.Error() != "resilience group srg-1 has no local address of 198.51.100.9's family in network instance default (ADR 0069 point 3)" {
			t.Errorf("a group with no local address: %v", err)
		}
	})
	st.settled()
	if len(st.plane.tunnelIDs()) != 0 || st.counter("tunnels-accepted") != 0 || liveRecords(t, st) != 0 || !inside.heardNone() {
		t.Fatal("a dropped SCCRQ was answered, placed or recorded")
	}
}

// L2TP-TR-8, L2TP-TR-4 (design reading 12 and "The contract", "What
// a UP is refused for, by name"; rule 10): a tunnel group is refused
// by name on a member, the backup included, that does not advertise
// the LNS technology, the L2TP transport or the peer's family, or a
// bit its tunnel profile asks for. Data sequencing is not asked of a
// tunnel group: it is held per call (row S24).
//
// The name stands from the design's mapping row of L2TP-TR-8, and it
// is still what the case proves: "An LNS needs the echo offload"
// (reading 12), and a user plane says it has the offload for an L2TP
// session by advertising L2TP_LNS at all (ADR 0087 point 12), so the
// member without the offload is the member without the technology.
// The Hello's lcp_echo_offload is PPPoE's answer and is not read: a
// member that has the technology and not that bit holds the group.
func TestAnLnsTunnelGroupIsRefusedOnAMemberWithoutTheEchoOffload(t *testing.T) {
	st := newGroupStation(t, twoLNS(), true)
	v := st.c.current()
	plain := v.tunnelProfiles["tp"]
	limited := plain
	limited.controlRate, limited.controlBurst = 10, 20
	for _, c := range []struct {
		want    string
		change  func(*upv1.Capabilities)
		profile tunnelProfile
	}{
		{"", func(c *upv1.Capabilities) { c.LcpEchoOffload = false }, plain},
		{"user plane up2 of resilience group srg-1 does not advertise ACCESS_TECHNOLOGY_L2TP_LNS",
			func(c *upv1.Capabilities) { c.AccessTechnologies = lacCapabilities().AccessTechnologies }, plain},
		{"user plane up2 of resilience group srg-1 does not advertise TRANSPORT_L2TP",
			func(c *upv1.Capabilities) { c.Transports = nil }, plain},
		{"user plane up2 of resilience group srg-1 lacks l2tp_control_rate_limit and tunnel profile tp sets a control-rate",
			func(c *upv1.Capabilities) { c.L2TpControlRateLimit = false }, limited},
		{"", func(c *upv1.Capabilities) { c.L2TpDataSequencing = false }, plain},
	} {
		caps := lnsCapabilities()
		c.change(caps)
		st.plane.mu.Lock()
		st.plane.caps["up2"] = caps
		st.plane.mu.Unlock()
		err := st.c.refuse(v, "srg-1", journalv1.L2TpTunnelRecord_ROLE_LNS, c.profile, netip.MustParseAddr(lacA))
		if (c.want == "") != (err == nil) || err != nil && err.Error() != c.want {
			t.Errorf("refusal %v, want %q", err, c.want)
		}
	}
	// End to end: the backup does not terminate L2TP sessions, so it
	// offloads no echo of one, and the SCCRQ is dropped.
	caps := lacCapabilities()
	st.plane.mu.Lock()
	st.plane.caps["up2"] = caps
	st.plane.mu.Unlock()
	st.lac(lacA, 0x5001).sccrq()
	if st.dropped(dropSCCRQ) != 1 || len(st.plane.tunnelIDs()) != 0 {
		t.Fatalf("an SCCRQ on a group a member cannot hold: dropped %d", st.dropped(dropSCCRQ))
	}
}

// L2TP-98, L2TP-99, L2TP-156 (rfc2661 5.1.1; ADR 0075 points 7 and 8;
// rows S1 and S5): a peer entry's host-name and secret are the
// tunnel's. The SCCRQ's Host Name must be the entry's, a peer that
// holds the secret is challenged in the SCCRP and its SCCCN's response
// required, and the AVPs it hides are read with that secret.
func TestAPeerEntrysHostNameAndSecretHoldItsTunnels(t *testing.T) {
	w := twoLNS()
	w.tgPeers = `{"config": {"prefix": "198.51.100.0/24", "host-name": "lac.example", "secret": "s3cret"}}`
	st := newGroupStation(t, w, true)
	other := st.lac(lacA, 0x5001)
	other.secret = []byte("s3cret")
	raw, err := message{typ: msgSCCRQ, avps: append(sccrqAVPs()[:1], avpOctets(attrHostName, []byte("another.example")), avpU32(attrFramingCapabilities, 0x3), avpU16(attrAssignedTunnelID, 0x5001))}.marshal(header{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	other.ns = 1
	st.zero("tg-1", lacA, lnsPort, raw)
	wantResult(t, other.next(msgStopCCN), resultHostNameRefused)

	a := st.lac(lacA, 0x5002)
	a.secret = []byte("s3cret")
	sccrp := a.open(avpOctets(attrChallenge, []byte("the LAC's challenge")))
	if !bytes.Equal(sccrp.value(attrChallengeResponse), response(2, "s3cret", []byte("the LAC's challenge"))) || len(sccrp.value(attrChallenge)) != 16 {
		t.Fatalf("the SCCRP's Challenge Response %x and Challenge %x", sccrp.value(attrChallengeResponse), sccrp.value(attrChallenge))
	}
	if !st.held(a.tunnel).t.snapshot().authenticated {
		t.Fatal("the tunnel is not authenticated")
	}
	name := avpOctets(attrProxyAuthenName, []byte("alice"))
	name.hide = true
	if call := a.call(0x7001, avpU16(attrProxyAuthenType, proxyAuthenPAP), name); call.proxyAuthenName != "alice" || call.proxyAuthenType != proxyAuthenPAP {
		t.Fatalf("the hidden Proxy Authen Name arrived as %q", call.proxyAuthenName)
	}

	// A wrong response in the SCCCN: row S5, and no dead time for a
	// peer that is no LNS of ours.
	b := st.lac(lacA, 0x5003)
	b.secret = []byte("s3cret")
	b.sccrq()
	b.ours = b.next(msgSCCRP).u16(attrAssignedTunnelID)
	b.send(0, msgSCCCN, avpOctets(attrChallengeResponse, make([]byte, 16)))
	wantResult(t, b.next(msgStopCCN), resultAuthenticationFailed)
	st.settled()
	if st.counter("authentication-failures") != 1 || len(st.deadPeers()) != 0 {
		t.Fatalf("authentication failures %d, dead peers %v", st.counter("authentication-failures"), st.deadPeers())
	}
}

// L2TP-83, L2TP-109, L2TP-110 (rfc2661 5.4; ADR 0069 point 6; design
// choice 2; row S24): the L2tpSession sends Ns when the ICCN carried
// Sequencing Required and not otherwise. With a member of the group
// that does not advertise l2tp_data_sequencing such an ICCN is
// answered with a CDN, result 5, and nothing is placed; a member that
// is away is the fault the group absorbs.
func TestAnIccnWithSequencingRequiredSetsSendSequence(t *testing.T) {
	st := newGroupStation(t, twoLNS(), true)
	a := st.lac(lacA, 0x5001)
	a.open()
	plain, sequenced := a.call(0x7001), a.call(0x7002, avpOctets(attrSequencingRequired, nil))
	if plain.sequencing || st.plane.l2tpSession(plain.entity).GetSendSequence() {
		t.Fatal("a session whose ICCN did not ask sends Ns")
	}
	if !sequenced.sequencing || !st.plane.l2tpSession(sequenced.entity).GetSendSequence() {
		t.Fatal("Sequencing Required did not set send_sequence")
	}

	caps := lnsCapabilities()
	caps.L2TpDataSequencing = false
	st.plane.mu.Lock()
	st.plane.caps["up2"] = caps
	st.plane.mu.Unlock()
	local := a.ring(0x7003)
	a.send(local, msgICCN, lacICCN(avpOctets(attrSequencingRequired, nil))...)
	cdn := a.next(msgCDN)
	wantResult(t, cdn, resultSequencingUnsupported)
	if cdn.h.sessionID != 0x7003 || st.plane.l2tpSession(pipeline.SessionID(lnsKey("tg-1", a.tunnel, local))) != nil || len(st.rec.calls()) != 2 {
		t.Fatalf("the CDN is to session %#x; %d calls handed over", cdn.h.sessionID, len(st.rec.calls()))
	}
	st.plane.mu.Lock()
	st.plane.away["up2"] = true
	st.plane.mu.Unlock()
	if !a.call(0x7004, avpOctets(attrSequencingRequired, nil)).sequencing {
		t.Fatal("a member that is away refused the session")
	}
}

// ADR 0087 point 1, ADR 0071 point 5 (rows N8, N9, R5, S25; design,
// after table R): the seam with the frontend. The far end's CDN is
// reported with the cause its Result Code reads as, and the session's
// entity is deleted by the component only when the frontend says the
// pipeline held no session. The frontend's own end sends the CDN of
// row S25 and deletes the entity only when it says no session holds
// it; a second end, or one after the far end's, does nothing.
func TestTheFrontendIsToldOfAPeersCallsAndEndsThem(t *testing.T) {
	st := newGroupStation(t, twoLNS(), true)
	a := st.lac(lacA, 0x5001)
	a.open()
	unheld, held, ours, early := a.call(0x7001), a.call(0x7002), a.call(0x7003), a.call(0x7004)

	a.cdn(unheld, cdnLossOfCarrier)
	if e := st.endedOf(unheld.key); e.cause != lostCarrier || !e.received || e.result.code != cdnLossOfCarrier {
		t.Fatalf("the far end's CDN was reported as %+v", e)
	}
	st.eventually("the unheld session's entity is deleted", func() bool { return st.plane.l2tpSession(unheld.entity) == nil })

	st.rec.mu.Lock()
	st.rec.held = true
	st.rec.mu.Unlock()
	a.cdn(held, cdnAdministrative)
	if e := st.endedOf(held.key); e.cause != adminReset {
		t.Fatalf("the far end's CDN was reported as %+v", e)
	}
	st.settled()
	if st.plane.l2tpSession(held.entity) == nil {
		t.Fatal("the component deleted an entity the pipeline holds")
	}

	// Ended from our side after Commit: the pipeline deletes the
	// entity, the component only clears the call.
	st.c.endCall(ours.key, userRequest, false)
	cdn := a.next(msgCDN)
	wantResult(t, cdn, resultCallLostCarrier)
	wantU16(t, cdn, attrAssignedSessionID, ours.localSessionID)
	st.settled()
	if cdn.h.sessionID != 0x7003 || st.plane.l2tpSession(ours.entity) == nil {
		t.Fatalf("the CDN is to session %#x, or the entity went with it", cdn.h.sessionID)
	}
	// Ended before Commit: the entity is the component's to delete.
	st.c.endCall(early.key, adminReset, true)
	wantResult(t, a.next(msgCDN), resultCallAdministrative)
	st.eventually("the early session's entity is deleted", func() bool { return st.plane.l2tpSession(early.entity) == nil })
	// Again, and for calls the far end ended: nothing.
	st.c.endCall(early.key, adminReset, true)
	st.c.endCall(unheld.key, adminReset, true)
	st.settled()
	if !a.heardNone() || len(st.rec.ends()) != 2 || st.held(a.tunnel).t.snapshot().sessions != 0 {
		t.Fatalf("after every end: ends %d, sessions %d", len(st.rec.ends()), st.held(a.tunnel).t.snapshot().sessions)
	}
	// An entity that cannot be deleted is logged and the call is
	// cleared all the same.
	last := a.call(0x7005)
	st.plane.mu.Lock()
	st.plane.applyErr = errors.New("the user plane refuses")
	st.plane.mu.Unlock()
	st.c.endCall(last.key, adminReset, true)
	wantResult(t, a.next(msgCDN), resultCallAdministrative)
}

// Rows C14, C16 and R2 with the frontend (rfc2661 6.4, L2TP-118; ADR
// 0075 point 13): the clear action works on a tunnel a peer opened,
// one StopCCN and no CDN; every established call is reported ended
// with Lost Service, its entity deleted before the tunnel's, and a
// call the frontend ends at the same moment is not reported twice.
func TestClearingATunnelAPeerOpenedEndsItsCalls(t *testing.T) {
	st := newGroupStation(t, twoLNS(), true)
	a := st.lac(lacA, 0x5001)
	a.open()
	first, second := a.call(0x7001), a.call(0x7002)
	// The frontend's own end of the second is queued behind the clear.
	var out map[string]any
	var err error
	st.provider(func() {
		out, err = st.c.ClearAction().Invoke(context.Background(), config.ActionCall{Principal: "operator",
			Path: config.MustParsePath("/subscriber-management/l2tp/tunnels/tunnel[id=" + a.tunnel + "]/clear")})
		st.c.lnsRelease(second.key, adminReset, true)
	})
	if err != nil || out["sessions-ended"] != uint32(2) {
		t.Fatalf("the clear answered %v, %v", out, err)
	}
	wantResult(t, a.next(msgStopCCN), resultTunnelCleared)
	// The far end did nothing: the frontend is told the operator's
	// clear ended the call, which is what its log line then says.
	if e := st.endedOf(first.key); e != (callEnd{cause: lostService, by: endedByClear}) {
		t.Fatalf("the cleared call was reported as %+v", e)
	}
	a.ack()
	st.gone(a.tunnel)
	if len(st.rec.ends()) != 1 || !a.heardNone() {
		t.Fatalf("%d calls reported ended", len(st.rec.ends()))
	}
	var order []string
	for _, ap := range st.plane.history() {
		if ap.entity == nil {
			order = append(order, ap.typ)
		}
	}
	if strings.Join(order, " ") != "l2tp_session l2tp_session l2tp_tunnel" {
		t.Fatalf("deleted in the order %v", order)
	}
}

// Design step 3 and row N2: with no frontend for the L2TP access
// protocol a tunnel group still answers an SCCRQ, and refuses every
// ICRQ with a CDN, result 5.
func TestAnIcrqIsRefusedWhenNoFrontendServesTheGroup(t *testing.T) {
	st := newGroupStation(t, twoLNS(), false)
	a := st.lac(lacA, 0x5001)
	a.open()
	a.send(0, msgICRQ, lacICRQ(0x7001)...)
	cdn := a.next(msgCDN)
	wantResult(t, cdn, resultCallsNotServed)
	if cdn.h.sessionID != 0x7001 || st.counter("calls-refused") != 1 || st.counter("calls-accepted") != 0 {
		t.Fatalf("the CDN is to session %#x; refused %d", cdn.h.sessionID, st.counter("calls-refused"))
	}
}

// ADR 0075 point 13, ADR 0076 point 6 (design "The tree"): the state
// tree shows a tunnel a peer opened with its role, its circuit and
// 7.2.1's state by name, and counts the tunnels and calls accepted. A
// tunnel whose SCCRP is never acknowledged is cleared by exhaustion
// and marks no peer dead: the peer is no LNS of ours.
func TestTheStateTreeShowsATunnelAPeerOpened(t *testing.T) {
	st := newGroupStation(t, twoLNS(), true)
	a, waiting := st.lac(lacA, 0x5001), st.lac(lacA, 0x5002)
	waiting.deaf = true
	a.open()
	a.call(0x7001)
	waiting.sccrq()
	waiting.next(msgSCCRP)
	st.settled()
	if err := st.comp.AddProviders(st.c.StateProvider()); err != nil {
		t.Fatal(err)
	}
	waitConverged(t, st.comp)
	tree, err := st.comp.State(context.Background(), nil, []config.Path{l2tpRoot})
	if err != nil {
		t.Fatal(err)
	}
	root := "/subscriber-management/l2tp/"
	tunnel := root + "tunnels/tunnel[id=" + a.tunnel + "]/state/"
	for _, leaf := range [][2]string{
		{root + "statistics/state/counters/tunnels-accepted", "2"},
		{root + "statistics/state/counters/calls-accepted", "1"},
		{tunnel + "role", "LNS"},
		{tunnel + "circuit", "tg-1"},
		{tunnel + "state", "ESTABLISHED"},
		{tunnel + "sessions", "1"},
		{tunnel + "network-instance", "default"},
		{tunnel + "resilience-group", "srg-1"},
		{tunnel + "tunnel-profile", "tp"},
		{tunnel + "peer-address", lacA},
		{tunnel + "peer-tunnel-id", itoa(0x5001)},
		{tunnel + "peer-port", "40001"},
		{tunnel + "peer-host-name", "lac.example"},
		{tunnel + "local-host-name", "osvbng-lac"},
		{tunnel + "local-tunnel-id", itoa(uint64(a.ours))},
		{tunnel + "assignment-id", "<absent>"},
		{tunnel + "authenticated", "false"},
		{root + "tunnels/tunnel[id=" + waiting.tunnel + "]/state/state", "WAIT_CTL_CONN"},
	} {
		if got := leafOf(tree, leaf[0]); got != leaf[1] {
			t.Errorf("%s = %q, want %q", leaf[0], got, leaf[1])
		}
	}
	st.gone(waiting.tunnel)
	if st.counter("retransmissions-exhausted") != 1 || len(st.deadPeers()) != 0 {
		t.Fatalf("exhausted %d, dead peers %v", st.counter("retransmissions-exhausted"), st.deadPeers())
	}
}

// ADR 0070 point 5, ADR 0084 point 5, ADR 0087 point 1 (rows S34 and
// S35): a new leader resumes an established tunnel a peer opened from
// its record, with the secret of the peer entry its circuit and peer
// address match, and with the calls whose L2tpSessions are placed. A
// call the record still lists was in its exchange: it is withdrawn
// with a CDN, result 4, and an entity placed for it deleted. The
// established calls are handed to the frontend when the component
// runs; one it says no session holds is withdrawn with a CDN, result
// 4, and its entity deleted, and one it holds goes on as before.
func TestATakeoverResumesATunnelAPeerOpenedAndItsCalls(t *testing.T) {
	w := twoLNS()
	w.tgPeers = `{"config": {"prefix": "198.51.100.0/24", "secret": "s3cret"}}`
	st := newGroupStation(t, w, true)
	a := st.lac(lacA, 0x5001)
	a.secret = []byte("s3cret")
	a.open()
	kept, orphan := a.call(0x7001, avpOctets(attrSequencingRequired, nil)), a.call(0x7002)
	ringing := a.ring(0x7003)
	a.ack()
	st.settled()
	// The old leader died after it placed the ringing call's session
	// and before it recorded the ICCN.
	half := pipeline.SessionID(lnsKey("tg-1", a.tunnel, ringing))
	if _, err := st.plane.Apply([]*upv1.Entity{{Kind: &upv1.Entity_L2TpSession{L2TpSession: &upv1.L2TpSession{
		Id: half, TunnelId: a.tunnel, LocalSessionId: uint32(ringing), PeerSessionId: 0x7003}}}}, nil); err != nil {
		t.Fatal(err)
	}
	st.rec = &recorder{}
	st.takeover()

	a.next(msgHello)
	a.ack()
	cdn := a.next(msgCDN)
	a.ack()
	wantResult(t, cdn, resultCallWithdrawn)
	if cdn.h.sessionID != 0x7003 || st.plane.l2tpSession(half) != nil {
		t.Fatalf("the withdrawn call's CDN is to session %#x, or its entity stays", cdn.h.sessionID)
	}
	st.eventually("the frontend is handed the two calls", func() bool { return len(st.rec.calls()) == 2 })
	for _, got := range st.rec.calls() {
		want := kept
		if got.key == orphan.key {
			want = orphan
		}
		if !got.restored || got.key != want.key || got.entity != want.entity || got.localSessionID != want.localSessionID || got.peerSessionID != want.peerSessionID ||
			got.sequencing != want.sequencing || got.tunnel != a.tunnel || got.peerTunnelID != 0x5001 || got.localTunnelID != a.ours || got.peerHostName != "lac.example" ||
			got.circuit != "tg-1" || got.l2tpProfile != "lns" || got.tunnelProfile != "tp" || got.hostName != "osvbng-lac" || got.txConnectSpeed != 0 {
			t.Errorf("the restored call\n%+v\nof\n%+v", got, want)
		}
	}
	ht := st.held(a.tunnel)
	if ht.cfg.role != journalv1.L2TpTunnelRecord_ROLE_LNS || ht.cfg.circuit != "tg-1" || string(ht.cfg.secret) != "s3cret" || ht.t.snapshot().sessions != 2 {
		t.Fatalf("the resumed tunnel %+v with %d sessions", ht.cfg, ht.t.snapshot().sessions)
	}
	if st.counter("tunnels-restored") != 1 {
		t.Fatalf("tunnels-restored %d", st.counter("tunnels-restored"))
	}

	// No session holds the orphan: ADR 0087 point 1.
	st.c.endCall(orphan.key, lostService, true)
	wantResult(t, a.next(msgCDN), resultCallWithdrawn)
	a.ack()
	st.eventually("the orphan's entity is deleted", func() bool { return st.plane.l2tpSession(orphan.entity) == nil })
	// The kept call lives on: the LAC's CDN ends it, a new call joins
	// the tunnel, and a hidden AVP is read with the entry's secret.
	a.cdn(kept, cdnLossOfCarrier)
	if e := st.endedOf(kept.key); e.cause != lostCarrier {
		t.Fatalf("the kept call ended with %+v", e)
	}
	name := avpOctets(attrProxyAuthenName, []byte("alice"))
	name.hide = true
	if call := a.call(0x7004, name); call.proxyAuthenName != "alice" || call.restored {
		t.Fatalf("a call after the takeover: %+v", call)
	}
}

// ADR 0070 point 5 (row S34), ADR 0087 point 1: what a restore cannot
// resume of a tunnel group's. A tunnel in wait-ctl-conn is withdrawn
// with a StopCCN, result 1, through the entity the old leader placed;
// a session placed for it goes first. With no frontend attached, an
// established call a restore finds has nothing to serve it and is
// withdrawn with its entity. A tunnel whose peer address no entry
// holds any more resumes with no secret.
func TestATakeoverWithdrawsWhatItCannotResumeOfATunnelGroup(t *testing.T) {
	st := newGroupStation(t, twoLNS(), true)
	a, waiting := st.lac(lacA, 0x5001), st.lac(lacA, 0x5002)
	a.open()
	call := a.call(0x7001)
	waiting.sccrq()
	waiting.ours = waiting.next(msgSCCRP).u16(attrAssignedTunnelID)
	// The ICCN's acknowledgement leaves, and with it the record that no
	// longer lists the call as in its exchange.
	st.advance(zlbDelay)
	st.settled()
	if _, err := st.plane.Apply([]*upv1.Entity{{Kind: &upv1.Entity_L2TpSession{L2TpSession: &upv1.L2TpSession{Id: "sess-stray", TunnelId: waiting.tunnel, LocalSessionId: 9}}}}, nil); err != nil {
		t.Fatal(err)
	}
	// The operator moves the group to another peer, with a secret: the
	// key holds a slash, which a path's text form cannot carry.
	w := twoLNS()
	w.tgPeers = `{"config": {"prefix": "203.0.113.0/24", "secret": "s3cret"}}`
	if err := commit(t, st.ds, w.doc()); err != nil {
		t.Fatal(err)
	}
	old := append(config.MustParsePath("/access/circuits/circuit[id=tg-1]/handover/peers"), config.Elem{Name: "peer", Keys: map[string]string{"prefix": "198.51.100.0/24"}})
	if _, err := st.ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.Delete(old)
	}); err != nil {
		t.Fatal(err)
	}
	st.rec = nil
	st.takeover()

	// The frontend is gone: the established call is withdrawn.
	a.next(msgHello)
	a.ack()
	wantResult(t, a.next(msgCDN), resultCallWithdrawn)
	st.eventually("the unserved call's entity is deleted", func() bool { return st.plane.l2tpSession(call.entity) == nil })
	if got := st.held(a.tunnel).cfg.secret; len(got) != 0 {
		t.Fatalf("a tunnel no entry holds resumed with a secret: %q", got)
	}
	// The tunnel in its exchange: the StopCCN behind its SCCRP.
	st.eventually("the tunnel in its exchange is stopped", func() bool { return st.held(waiting.tunnel).t.snapshot().state == tunnelStopped })
	if st.plane.l2tpSession("sess-stray") != nil {
		t.Fatal("the session of a withdrawn tunnel stays")
	}
	waiting.ack()
	stop := waiting.next(msgStopCCN)
	wantResult(t, stop, resultTunnelWithdrawn)
	if stop.h.tunnelID != 0x5002 {
		t.Fatalf("the StopCCN is to tunnel %#x", stop.h.tunnelID)
	}
	waiting.ack()
	st.gone(waiting.tunnel)
}

// ADR 0070 point 5 (Component.Restore and resume): a record of a
// tunnel group's whose circuit is no longer one is removed like one
// without its profile, and a record in its retention is finished with
// nothing sent. A session placed for a tunnel that does not resume, or
// that no record names, is deleted before the tunnel's entity.
func TestARestoreRemovesTheSessionsOfATunnelItDoesNotResume(t *testing.T) {
	w := twoLNS()
	w.tgPeers = `{"config": {"prefix": "198.51.100.0/24", "host-name": "lac.wanted"}}`
	st := newGroupStation(t, w, true)
	refused := st.lac(lacA, 0x5001)
	refused.sccrq()
	refused.next(msgStopCCN)
	st.settled()
	st.stop()
	for _, id := range []string{"l2tp-gone-circuit", "l2tp-no-record", refused.tunnel} {
		entities := []*upv1.Entity{{Kind: &upv1.Entity_L2TpSession{L2TpSession: &upv1.L2TpSession{Id: "sess-of-" + id, TunnelId: id, LocalSessionId: 7}}}}
		if id != refused.tunnel {
			entities = append(entities, &upv1.Entity{Kind: &upv1.Entity_L2TpTunnel{L2TpTunnel: &upv1.L2TpTunnel{Id: id}}})
		}
		if _, err := st.plane.Apply(entities, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.j.Append(&journalv1.Record{Kind: journalv1.Kind_KIND_L2TP_TUNNEL, Key: "l2tp-gone-circuit", Body: &journalv1.Record_L2TpTunnel{L2TpTunnel: &journalv1.L2TpTunnelRecord{
		Id: "l2tp-gone-circuit", Role: journalv1.L2TpTunnelRecord_ROLE_LNS, Circuit: "tg-gone", TunnelProfile: "tp",
		LocalAddress: "192.0.2.1", PeerAddress: lacA, State: journalv1.L2TpTunnelRecord_STATE_ESTABLISHED}}}); err != nil {
		t.Fatal(err)
	}
	mark := len(st.plane.history())
	st.life(st.now().Add(5 * time.Second))
	st.gone(refused.tunnel)
	var order []string
	for _, ap := range st.plane.history()[mark:] {
		if ap.entity == nil {
			order = append(order, ap.typ+" "+ap.id)
		}
	}
	slices.Sort(order[:3])
	slices.Sort(order[3:5])
	want := []string{
		"l2tp_session sess-of-" + refused.tunnel, "l2tp_session sess-of-l2tp-gone-circuit", "l2tp_session sess-of-l2tp-no-record",
		"l2tp_tunnel l2tp-gone-circuit", "l2tp_tunnel l2tp-no-record", "l2tp_tunnel " + refused.tunnel,
	}
	if !slices.Equal(order, want) {
		t.Fatalf("deleted\n%v\nwant\n%v", order, want)
	}
	if liveRecords(t, st) != 0 || !refused.heardNone() || len(st.rec.calls()) != 0 {
		t.Fatalf("%d record(s) left, %d calls handed over", liveRecords(t, st), len(st.rec.calls()))
	}
}
