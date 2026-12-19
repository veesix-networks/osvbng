// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"context"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// What a peer that has proved nothing can make the CP hold, and for how
// long (ADR 0087 points 13 and 14): an exchange the peer acknowledged
// and never answered, the tunnels of a tunnel group that never
// established, an Assigned Session ID used twice, and a refusing
// tunnel against the peer's tunnel-limit.

// ADR 0087 point 13 (rfc2661 5.8, 7.2.1): a tunnel whose SCCRQ or SCCRP
// the peer acknowledged, and whose SCCRP or SCCCN never comes, is
// cleared one full retransmission cycle of the exchange after that
// acknowledgement (7 s at max-retransmissions-not-established 2), with
// a StopCCN, Result Code 1, and kept for the retention. Until the
// acknowledgement the channel is the bound, and acknowledging again
// does not extend the wait.
func TestATunnelWhosePeerAcknowledgesAndNeverAnswersIsClearedWithAStopCcn(t *testing.T) {
	for _, c := range []struct {
		name string
		bed  func(*testing.T) *bed
		open func(*bed)
		in   tunnelState
	}{
		{"wait-ctl-reply: our SCCRQ acknowledged, no SCCRP", newBed, func(b *bed) { b.open(); b.call("waiting") }, tunnelWaitReply},
		{"wait-ctl-conn: our SCCRP acknowledged, no SCCCN", newGroupBed, func(b *bed) { b.request(false, sccrqAVPs()...) }, tunnelWaitConn},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := c.bed(t)
			b.cfg.profile.maxRetransmissionsNotEstablished = 2
			c.open(b)
			// One retransmission: the message is the channel's to give up
			// on, and no wait of the tunnel's own runs beside it.
			b.advance(2 * time.Second)
			if !b.tun.exchangeUntil.IsZero() {
				t.Fatal("the wait for the answer began before the message was acknowledged")
			}
			b.ack()
			b.take()
			b.advance(3 * time.Second)
			b.ack()
			b.advance(4*time.Second - time.Millisecond)
			b.none()
			b.state(c.in)
			b.advance(time.Millisecond)
			stop := b.one(msgStopCCN)
			wantResult(t, stop, result{code: 1})
			wantU16(t, stop, attrAssignedTunnelID, b.tun.localID)
			b.state(tunnelStopped)
			if !slices.Equal(b.ended, []failure{failStalled}) || b.counts["retransmissions-exhausted"] != 0 || b.counts["tunnels-cleared"] != 1 {
				t.Errorf("the tunnel ended %v; counters %v", b.ended, b.counts)
			}
			if c.in == tunnelWaitReply && b.failed["waiting"] != failStalled {
				t.Errorf("the call waiting on the tunnel failed with %d", b.failed["waiting"])
			}
			// 5.7: the retention of any tunnel we close.
			b.ack()
			b.advance(47*time.Second - time.Millisecond)
			if b.tun.gone {
				t.Fatal("the tunnel was removed before its retention ended")
			}
			b.advance(time.Millisecond)
			if !b.tun.gone || len(b.removed) != 1 || len(b.deleted) != 1 {
				t.Errorf("gone %t, entity deletions %d, record deletions %d", b.tun.gone, len(b.removed), len(b.deleted))
			}
		})
	}
}

// ADR 0087 point 13: the goroutine of a tunnel whose peer acknowledged
// its SCCRQ or its SCCRP and then fell silent has a deadline to sleep
// to. Without one its timer is armed in the past for ever. The clock
// jumps a minute at every reading, so every wait is over before it
// starts and the readings count the loop's turns: a tunnel that ends
// does so within a few, one that spins reaches any number.
func TestTheGoroutineOfATunnelWhosePeerFellSilentNeverSpins(t *testing.T) {
	sccrq, err := message{typ: msgSCCRQ, avps: sccrqAVPs()}.marshal(header{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		bed  func(*testing.T) *bed
		make func(*bed) (*tunnel, bool)
		// The Ns of the peer's acknowledgement.
		ns uint16
	}{
		{"wait-ctl-reply", newBed, func(b *bed) (*tunnel, bool) { return newTunnel(b.cfg, b, b.clock) }, 0},
		{"wait-ctl-conn", newGroupBed, func(b *bed) (*tunnel, bool) {
			return acceptTunnel(b.cfg, b, b.clock, sccrq, lnsTunnelID, lnsPort, false)
		}, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := c.bed(t)
			b.step, b.limit, b.spun = time.Minute, 10_000, make(chan struct{})
			tun, ok := c.make(b)
			if !ok {
				t.Fatal("no tunnel id")
			}
			b.tun = tun
			// Behind the item that sends our SCCRQ or SCCRP: the peer's ZLB
			// for it, and nothing ever after.
			if !tun.deliver(header{tunnelID: tun.localID, ns: c.ns, nr: 1}.marshal(nil), lnsPort) {
				t.Fatal("the acknowledgement was not queued")
			}
			go tun.run()
			select {
			case <-tun.done:
			case <-b.spun:
				tun.halt()
				t.Fatalf("the goroutine read the clock %d times with nothing due: it spins", b.limit)
			}
			if !slices.Equal(b.ended, []failure{failStalled}) || len(b.removed) != 1 {
				t.Errorf("the tunnel ended %v and deleted its entity %d times", b.ended, len(b.removed))
			}
			stops := 0
			for _, w := range b.sent {
				if !w.zlb && w.m.typ == msgStopCCN {
					stops++
					wantResult(t, w, result{code: 1})
				}
			}
			if stops == 0 {
				t.Error("no StopCCN was sent")
			}
		})
	}
}

// ADR 0087 point 13 (rfc2661 7.4.1 wait-reply): a call of ours whose
// ICRQ the LNS acknowledged, and whose ICRP never comes, is cleared one
// cycle after that acknowledgement with a CDN, Result Code 4, and its
// owner hears the failure. The tunnel and its other calls stand. A call
// that was answered, or released, meanwhile is left alone.
func TestACallOfOursWhoseIcrqIsAcknowledgedAndNeverAnsweredIsClearedWithACdn(t *testing.T) {
	b := newBed(t)
	b.cfg.profile.maxRetransmissionsNotEstablished = 2
	b.establish()
	// The peer acknowledges all it was sent, and then what the window
	// let out behind it.
	acks := func() { b.ack(); b.ack() }
	b.call("stalled")
	local := b.local("stalled")
	// Unacknowledged, the ICRQ is the channel's: one retransmission.
	b.advance(time.Second)
	acks()
	// Answered by the datagram that acknowledges its ICRQ.
	b.call("answered")
	b.peer(b.local("answered"), msgICRP, avpU16(attrAssignedSessionID, 0x7002))
	acks()
	// Released before its ICRQ is acknowledged, and after.
	b.call("released")
	b.do(item{kind: itemRelease, key: "released", cause: userRequest})
	acks()
	b.advance(time.Second)
	b.call("left")
	acks()
	b.do(item{kind: itemRelease, key: "left", cause: userRequest})
	acks()
	b.take()

	b.advance(6*time.Second - time.Millisecond)
	b.none()
	b.advance(time.Millisecond)
	cdn := b.one(msgCDN)
	wantResult(t, cdn, result{code: 4})
	wantU16(t, cdn, attrAssignedSessionID, local)
	if cdn.h.sessionID != 0 {
		t.Errorf("the CDN's header names session %d; the peer assigned none", cdn.h.sessionID)
	}
	b.state(tunnelEstablished)
	if b.failed["stalled"] != failStalled || len(b.tun.calls) != 1 || b.up["answered"].peerSessionID != 0x7002 {
		t.Errorf("stalled failed with %d; the tunnel holds %d calls", b.failed["stalled"], len(b.tun.calls))
	}
	b.ack()
	b.advance(10 * time.Second)
	b.none()
	if len(b.failed) != 1 || len(b.tun.answering) != 0 || len(b.tun.unanswered) != 0 {
		t.Errorf("failed %v; %d calls still listed as waiting for an answer", b.failed, len(b.tun.answering)+len(b.tun.unanswered))
	}
}

// ADR 0087 point 13 (rfc2661 7.4.2 wait-connect): a peer's call whose
// ICRP the peer acknowledged, and whose ICCN never comes, is cleared one
// cycle after that acknowledgement with a CDN, Result Code 4, and gives
// back its place under the session limit.
func TestAPeersCallWhoseIcrpIsAcknowledgedAndNeverAnsweredIsClearedWithACdn(t *testing.T) {
	b := newGroupBed(t)
	b.cfg.profile.maxRetransmissionsNotEstablished = 2
	b.cfg.profile.sessionLimit = 1
	b.answer()
	local := b.ring(0x7001)
	b.advance(2 * time.Second)
	b.ack()
	b.take()
	b.peer(0, msgICRQ, lacICRQ(0x7002)...)
	wantResult(t, b.one(msgCDN), resultSessionLimit)
	b.ack()

	b.advance(7*time.Second - time.Millisecond)
	b.none()
	b.advance(time.Millisecond)
	cdn := b.one(msgCDN)
	wantResult(t, cdn, result{code: 4})
	wantU16(t, cdn, attrAssignedSessionID, local)
	if cdn.h.sessionID != 0x7001 {
		t.Errorf("the CDN's header names session %#x, want the peer's", cdn.h.sessionID)
	}
	b.state(tunnelEstablished)
	if len(b.tun.calls) != 0 || len(b.tun.byPeer) != 0 || b.failed[lnsKey("tg-1", b.cfg.id, local)] != failStalled || b.counts["calls-cleared"] != 1 {
		t.Errorf("the tunnel holds %d calls; failed %v; counters %v", len(b.tun.calls), b.failed, b.counts)
	}
	b.ack()
	if again := b.ring(0x7003); again == 0 || len(b.tun.calls) != 1 {
		t.Error("the cleared call still holds the tunnel's one session")
	}
}

// ADR 0087 point 13, ADR 0076 point 6: an LNS that acknowledges our
// SCCRQ or our ICRQ and never answers it is, for the session, an LNS
// whose exchange was exhausted: it enters its dead time and the
// session goes to the next of its set. What differs is what the LNS is
// sent, since it is there to hear a StopCCN or a CDN, and the reason
// it is listed with (ADR 0087 point 20).
func TestAnLnsThatAcknowledgesAndNeverAnswersIsMarkedDeadAndTheSessionMovesOn(t *testing.T) {
	for _, c := range []struct {
		name   string
		deafen func(*lnsScript)
		heard  []messageType
		want   result
	}{
		{"our SCCRQ", func(l *lnsScript) { l.mutes = true }, []messageType{msgSCCRQ, msgStopCCN}, result{code: 1}},
		{"our ICRQ", func(l *lnsScript) { l.holds = true }, []messageType{msgSCCRQ, msgSCCCN, msgICRQ, msgCDN}, result{code: 4}},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := newStation(t, twoLNS(), lnsB)
			a := st.lns[lnsA]
			c.deafen(a)
			key := st.handOff(firstMAC)
			st.until("the session reaches the next LNS", func() bool { return st.evidence(key) != nil })
			if ev := st.evidence(key); st.plane.tunnel(ev.GetTunnelId()).GetPeerIp() != lnsB {
				t.Fatal("the session is not on the next LNS")
			}
			dead := st.deadPeers()
			if len(dead) != 1 || dead[0].address.String() != lnsA || dead[0].reason != deadExchangeStalled || st.counter("peers-marked-dead") != 1 {
				t.Fatalf("dead peers %+v", dead)
			}
			if st.counter("retransmissions-exhausted") != 0 {
				t.Error("an acknowledged exchange was counted as retransmission exhausted")
			}
			st.eventually("the LNS hears why", func() bool { return a.waiting() == len(c.heard) })
			heard := a.take()
			for i, h := range heard {
				if h.w.m.typ != c.heard[i] {
					t.Fatalf("message %d the LNS heard is a %s, want a %s", i, h.w.m.typ, c.heard[i])
				}
			}
			wantResult(t, heard[len(heard)-1].w, c.want)
		})
	}
}

// ADR 0087 point 20: an LNS in its dead time for a stalled exchange is
// shown in the state tree with the reason EXCHANGE_STALLED, a value of
// the module's enumeration, so an operator tells a peer that hangs
// from one that is unreachable.
func TestAnLnsWhoseExchangeStalledIsShownDeadWithTheReasonExchangeStalled(t *testing.T) {
	st := newStation(t, twoLNS(), lnsB)
	st.lns[lnsA].mutes = true
	key := st.handOff(firstMAC)
	st.until("the session reaches the next LNS", func() bool { return st.evidence(key) != nil })
	st.settled()
	if err := st.comp.AddProviders(st.c.StateProvider()); err != nil {
		t.Fatal(err)
	}
	waitConverged(t, st.comp)
	tree, err := st.comp.State(context.Background(), nil, []config.Path{l2tpRoot})
	if err != nil {
		t.Fatal(err)
	}
	p := "/subscriber-management/l2tp/dead-peers/dead-peer[network-instance=default][address=" + lnsA + "]/state/reason"
	if got := leafOf(tree, p); got != "EXCHANGE_STALLED" {
		t.Fatalf("%s = %q", p, got)
	}
}

// ADR 0087 point 14: a tunnel group holds no more tunnels that never
// established than its tunnel profile's tunnel-limit: the ones still in
// wait-ctl-conn and the ones kept only for the retention of a StopCCN
// that refused them. At the limit a further tunnel id zero SCCRQ on the
// circuit is dropped and counted under its own reason, with nothing
// sent and nothing made for it: no tunnel id, no tunnel, no record, no
// entity. A retransmission of an SCCRQ that has its tunnel is still
// that tunnel's duplicate. When one of the counted tunnels establishes
// there is room again.
func TestATunnelGroupHoldsNoMoreUnestablishedTunnelsThanItsTunnelLimit(t *testing.T) {
	w := twoLNS()
	w.tunnelProfile += `, "tunnel-limit": 2`
	st := newGroupStation(t, w, true)
	held := func() (tunnels, ids int) {
		st.provider(func() {
			st.c.mu.Lock()
			tunnels = len(st.c.tunnels)
			st.c.mu.Unlock()
			a := st.c.allocator("default", netip.MustParseAddr("192.0.2.1"))
			a.mu.Lock()
			ids = len(a.held)
			a.mu.Unlock()
		})
		return tunnels, ids
	}

	// One in wait-ctl-conn, one refused (row S7: tg-1's peer entry has
	// no secret) and kept for its retention.
	waiting := st.lac(lacA, 0x5001)
	waiting.sccrq()
	sccrp := waiting.next(msgSCCRP)
	refused := st.lac(lacA, 0x5002)
	refused.sccrq(avpOctets(attrChallenge, []byte("a challenge of 16")))
	wantResult(t, refused.next(msgStopCCN), resultNoSecret)
	refused.ack()
	st.settled()
	tunnels, ids := held()
	if tunnels != 2 || ids != 2 || liveRecords(t, st) != 2 {
		t.Fatalf("before the limit: %d tunnels, %d ids, %d records", tunnels, ids, liveRecords(t, st))
	}

	// From another address of the prefix, and from the first again with
	// another id: both are further tunnels.
	other := st.lac("198.51.100.9", 0x5003)
	other.sccrq()
	again := st.lac(lacA, 0x5004)
	again.sccrq()
	st.settled()
	if got := st.dropped("sccrq-not-established-limit"); got != 2 {
		t.Fatalf("dropped %d SCCRQs at the limit, want 2", got)
	}
	tunnels, ids = held()
	if tunnels != 2 || ids != 2 || liveRecords(t, st) != 2 || len(st.plane.tunnelIDs()) != 2 || !other.heardNone() || !again.heardNone() {
		t.Fatalf("at the limit: %d tunnels, %d ids, %d records, %d entities", tunnels, ids, liveRecords(t, st), len(st.plane.tunnelIDs()))
	}
	if st.counter("tunnels-accepted") != 1 || st.counter("tunnels-refused") != 1 {
		t.Fatalf("accepted %d, refused %d", st.counter("tunnels-accepted"), st.counter("tunnels-refused"))
	}

	// A retransmission of the SCCRQ that opened the waiting tunnel.
	st.zero("tg-1", lacA, lnsPort, waiting.request())
	st.eventually("the retransmitted SCCRQ is its tunnel's duplicate", func() bool { return st.held(waiting.tunnel).t.snapshot().channel.duplicates == 1 })
	if got := st.dropped("sccrq-not-established-limit"); got != 2 {
		t.Fatalf("a retransmitted SCCRQ was dropped at the limit: %d", got)
	}

	// The waiting tunnel establishes: one is counted, and there is room.
	waiting.ours = sccrp.u16(attrAssignedTunnelID)
	waiting.send(0, msgSCCCN)
	st.eventually("the tunnel is established", func() bool { return st.held(waiting.tunnel).t.snapshot().state == tunnelEstablished })
	other.sccrq()
	other.next(msgSCCRP)
	if got := st.dropped("sccrq-not-established-limit"); got != 2 {
		t.Fatalf("an SCCRQ under the limit was dropped: %d", got)
	}
}

// Row S2 (ADR 0076 point 12): a tunnel made only to refuse its SCCRQ
// was never in service and does not count toward the peer's
// tunnel-limit, so a correct SCCRQ that follows a refused one at once,
// before the refusing tunnel has said anything, is not refused for the
// limit.
func TestATunnelKeptForARefusalDoesNotCountTowardThePeersTunnelLimit(t *testing.T) {
	w := twoLNS()
	w.tunnelProfile += `, "tunnel-limit": 2`
	st := newGroupStation(t, w, true)
	st.lac(lacA, 0x5001).open()

	refused, good := st.lac(lacA, 0x5002), st.lac(lacA, 0x5003)
	challenged, plain := refused.request(avpOctets(attrChallenge, []byte("a challenge of 16"))), good.request()
	for _, l := range []*lacPeer{refused, good} {
		l.mu.Lock()
		l.ns = 1
		l.mu.Unlock()
	}
	// Both in one event of the provider, as two datagrams that arrive
	// together are: nothing a tunnel reports is read between them.
	st.provider(func() {
		st.c.unassigned("tg-1", lacA, lnsPort, challenged)
		st.c.unassigned("tg-1", lacA, lnsPort, plain)
		if got := st.c.peerTunnels(peerKey{"default", netip.MustParseAddr(lacA)}); got != 2 {
			t.Errorf("the peer is counted %d tunnels, want the two in service", got)
		}
	})
	wantResult(t, refused.next(msgStopCCN), resultNoSecret)
	var first wire
	st.eventually("the correct SCCRQ is answered", func() bool {
		good.mu.Lock()
		defer good.mu.Unlock()
		if len(good.heard) == 0 {
			return false
		}
		first = good.heard[0]
		return true
	})
	// The tunnel is counted as accepted once its SCCRP is sent, in the
	// same event of the provider (tunnel.go, the send and then the
	// count), so hearing the SCCRP does not mean the count is made:
	// read the counters after that event has ended, which an empty
	// event queued behind it says.
	st.provider(func() {})
	if first.m.typ != msgSCCRP || st.counter("tunnels-refused") != 1 || st.counter("tunnels-accepted") != 2 {
		t.Fatalf("the correct SCCRQ was answered with a %s; refused %d, accepted %d", first.m.typ, st.counter("tunnels-refused"), st.counter("tunnels-accepted"))
	}
}

// rfc2661 4.4.4, rows N2 and S13: the Assigned Session ID is what the
// peer's session is known by within the tunnel, so an ICRQ that assigns
// one another call of the tunnel already has, established or in
// wait-connect, is refused with a CDN, Result Code 2 and Error Code 3,
// that names no session of ours. The call that has the id is untouched:
// a CDN that names it by that id (4.4.4, header Session ID 0) still
// ends that call and no other. A retransmitted ICRQ is the channel's
// duplicate (5.8) and is not refused.
func TestAnIcrqThatAssignsASessionIdAnotherCallHasIsRefused(t *testing.T) {
	b := newGroupBed(t)
	b.answer()
	up := b.pickUp(0x7001)
	// The second call's ICRQ, kept to send again.
	icrq, err := message{typ: msgICRQ, avps: lacICRQ(0x7002)}.marshal(header{tunnelID: b.tun.localID, ns: b.peerNs, nr: b.peerNr}, nil)
	if err != nil {
		t.Fatal(err)
	}
	b.peerRaw(slices.Clone(icrq))
	ringing := lnsKey("tg-1", b.cfg.id, b.one(msgICRP).u16(attrAssignedSessionID))

	for _, id := range []uint16{0x7001, 0x7002} {
		b.peer(0, msgICRQ, lacICRQ(id)...)
		cdn := b.one(msgCDN)
		wantResult(t, cdn, result{code: 2, hasErr: true, err: 3})
		wantU16(t, cdn, attrAssignedSessionID, 0)
		if cdn.h.sessionID != id {
			t.Errorf("the CDN's header names session %#x, want %#x", cdn.h.sessionID, id)
		}
	}
	if len(b.tun.calls) != 2 || b.tun.calls[up].state != callEstablished || b.tun.calls[ringing].state != callWaitConnect ||
		b.tun.byPeer[0x7001] != b.tun.calls[up] || b.tun.byPeer[0x7002] != b.tun.calls[ringing] {
		t.Fatalf("the calls that had the ids were touched: %d calls", len(b.tun.calls))
	}
	if len(b.down) != 0 || len(b.failed) != 0 || b.counts["calls-refused"] != 2 || b.counts["calls-accepted"] != 2 {
		t.Fatalf("ended %v, failed %v, counters %v", b.down, b.failed, b.counts)
	}

	// The same ICRQ again, with the Ns it had.
	b.do(item{kind: itemDatagram, b: icrq, port: lnsPort})
	b.none()
	if got := b.tun.snapshot().channel.duplicates; got != 1 || len(b.tun.calls) != 2 || b.counts["calls-refused"] != 2 {
		t.Fatalf("a retransmitted ICRQ: %d duplicates, %d calls, %d refused", got, len(b.tun.calls), b.counts["calls-refused"])
	}

	b.peer(0, msgCDN, cdnAVPs(result{code: cdnLossOfCarrier}, 0x7001)...)
	if _, ended := b.down[up]; !ended || len(b.tun.calls) != 1 || b.tun.calls[ringing] == nil {
		t.Fatalf("a CDN for the first call's id ended %v", b.down)
	}
}
