// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"bytes"
	"log/slog"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
)

// The control connection of rfc2661 7.2.1 (design/l2tp.md "The control
// connection", rows C1 to C16), the tie breaker of 4.4.3, Hello (5.5),
// the retention after a StopCCN (5.7) and the one goroutine a tunnel
// is (ADR 0070 point 3).
//
// 7.2: the protocol "is not distinguishable between the LNS and LAC,
// but is distinguishable between the originator and receiver"
// (L2TP-155). A tunnel starts one of two ways: start is the
// originator's Local Open request (row C1) and accept the receiver's
// SCCRQ (rows C2 and C3), and each has its own state before
// established. Here the originator is always a LAC and the receiver
// always a tunnel group's LNS (ADR 0071 points 2 and 3), so the role
// of the configuration is what tells the two apart where a message
// has to (an ICRQ is accepted on a tunnel a peer opened and on no
// other).

// vendorName is the Vendor Name AVP we send (4.4.3; L2TP-56), the
// brand as UTF-8.
const vendorName = "veesix ::networks"

// failure is why a call did not establish, or why a tunnel ended. The
// provider reads it to choose between the next LNS and the dead time
// (ADR 0076 point 6), so each value is one class of that decision and
// names no result code.
type failure uint8

const (
	// Row S18: a message's retransmissions ran out (5.8). Dead time.
	failExhausted failure = iota + 1
	// Row R1: a StopCCN arrived while the tunnel was in its exchange.
	// Dead time.
	failStoppedInExchange
	// Rows S6 to S8: tunnel authentication failed, the
	// Tunnel-Server-Auth-ID check included (ADR 0074 point 7). Dead
	// time.
	failAuthentication
	// Rows C7 and C9: the peer's answer to our SCCRQ was not one the
	// tunnel could be opened on, for a reason that is not
	// authentication (rows S4, S11 to S16).
	failTunnelRefused
	// Row R3: a CDN answered our ICRQ. The LNS is alive and refused
	// this call; no dead time.
	failCallRefused
	// Rows A6 to A8: the LNS's answer to our ICRQ was not acceptable
	// or out of sequence, and we ended the call with a CDN.
	failCallUnacceptable
	// Reading 25: the LNS's SCCRP did not advertise synchronous
	// framing, so it cannot be sent our calls (4.4.3, L2TP-46).
	failNoSyncFraming
	// The tunnel ended while the call was not yet established, for a
	// reason none of the above names: the clear action, a StopCCN on
	// an established tunnel, a lost tie breaker, the component
	// stopping.
	failTunnelClosed
	// ADR 0070 point 5: a restore withdrew the call or its tunnel from
	// an exchange in flight. The same call can be placed again.
	failWithdrawn
	// Something of ours failed: the record could not be written, the
	// entity could not be placed, no id was free, the caller's AVPs
	// could not be encoded.
	failLocal
	// ADR 0087 point 13: the peer acknowledged our SCCRQ or our ICRQ and
	// never answered it, and the wait ran out. For the candidate it is
	// what exhaustion is: dead time.
	failStalled
)

// tunnelState is 7.2.1's state. Idle is not one: before start a
// tunnel has no state, and the idle a StopCCN leads to is
// tunnelStopped, kept for the retention of 5.7.
type tunnelState uint8

const (
	tunnelWaitReply tunnelState = iota
	// wait-ctl-conn: our SCCRP is sent and the SCCCN awaited.
	tunnelWaitConn
	tunnelEstablished
	tunnelStopped
)

// tunnelFacts is what the L2tpTunnel entity holds that the tunnel
// decides or learns. On a tunnel we originate the peer's id and port
// are zero until its SCCRP is read and then change the entity in place
// (ADR 0073 point 1); on one a peer opened they are its SCCRQ's.
// They are protocol values and mean the same on every member of the
// group (rule 5).
type tunnelFacts struct {
	id            string
	localTunnelID uint16
	peerTunnelID  uint16
	peerPort      uint16
}

// establishedCall is what the owner of a call needs for its evidence
// and its bridge member once the LNS has acknowledged the ICCN.
type establishedCall struct {
	localSessionID   uint16
	peerSessionID    uint16
	callSerialNumber uint32
}

// ender is what ended an established call its owner did not release.
// The terminate cause is LOST_SERVICE for nearly all of them, so the
// owner's log line reads this to say which it was.
type ender uint8

const (
	// We closed the tunnel under the call: our StopCCN for a tunnel
	// message of the peer's that could not be accepted (rows S11 to
	// S16).
	endedByTunnelClose ender = iota
	// The peer's CDN (rows R4 and R5, row N8).
	endedByCDN
	// The peer's StopCCN (row C16, row R2).
	endedByStopCCN
	// The operator's clear of the tunnel (row C14).
	endedByClear
	// The tunnel was lost: retransmission to the peer was exhausted
	// (5.8, row S18). A stalled exchange (ADR 0087 point 13) is not
	// here: a tunnel in its exchange holds no established call.
	endedByExhaustion
	// Our CDN for a call message of the peer's that could not be
	// accepted (rows A11 and N10).
	endedByRejection
	// Something of ours failed under the tunnel, as failLocal.
	endedByFailure
)

// enderNames is an ender for a log line.
var enderNames = map[ender]string{
	endedByTunnelClose: "tunnel closed from our side",
	endedByCDN:         "CDN",
	endedByStopCCN:     "StopCCN",
	endedByClear:       "tunnel cleared by the operator",
	endedByExhaustion:  "tunnel lost, retransmission exhausted",
	endedByRejection:   "our CDN for a message that was not acceptable",
	endedByFailure:     "local failure",
}

// tunnelEnders is what ended the established calls of a tunnel that
// ended for a failure of the tunnel's own. Every other failure a
// tunnel with an established call can end for is a close from our
// side.
var tunnelEnders = map[failure]ender{
	failExhausted: endedByExhaustion,
	failLocal:     endedByFailure,
}

// callEnd is how an established call ended when the owner did not
// release it. result is the peer's Result Code AVP when received is
// set (a CDN's or a StopCCN's), its Error Message made valid UTF-8.
type callEnd struct {
	cause    journalv1.TerminateCause
	result   result
	received bool
	by       ender
}

// line is the end for the owner's log: the message for what ended
// (a "call" of a peer's, a "session" of ours) and the attributes after
// its key and tunnel. Only an end by a message of the far end's says
// so and carries that message's Result Code; the cause alone would
// read the same for an operator's clear as for a peer's CDN. "by" is
// the line's last attribute: the lab suites match these lines by their
// text (tests/45 reads cause, result_received and result in a row), so
// a new attribute goes after the ones a suite already reads.
func (e callEnd) line(what string) (string, []any) {
	args := []any{"cause", e.cause.String()}
	if e.by != endedByCDN && e.by != endedByStopCCN {
		return "l2tp: " + what + " ended", append(args, "by", enderNames[e.by])
	}
	return "l2tp: " + what + " ended by the far end", append(args,
		"result_received", e.received, "result", e.result.code, "error", e.result.err, "text", e.result.message,
		"by", enderNames[e.by])
}

// tunnelHost is everything a tunnel needs from outside itself. The
// component implements it; every method but now is called on the
// tunnel's goroutine and must not wait on that tunnel.
type tunnelHost interface {
	// now is the clock the goroutine arms its timer by.
	now() time.Time
	// transmit sends one control message, from its L2TP header, to the
	// peer through the tunnel's entity. The bytes are the callee's to
	// keep.
	transmit(id string, b []byte)
	// applyTunnel places the tunnel's entity, or changes it in place
	// when the peer's id and port are learned.
	applyTunnel(f tunnelFacts) error
	// deleteTunnel removes the entity. It is the last thing a tunnel
	// asks for: the tunnel is gone and takes no further item.
	deleteTunnel(id string)
	// tunnelEnded says the tunnel left service and why, when it
	// happens. The tunnel may stay for the retention of 5.7.
	tunnelEnded(id string, why failure)
	// callEstablished says the LNS acknowledged the call's ICCN.
	callEstablished(key string, c establishedCall)
	// callFailed says a call ended before callEstablished.
	callFailed(key string, why failure)
	// callEnded says an established call ended and the owner did not
	// release it.
	callEnded(key string, e callEnd)
	// callLinkInfo hands over the AVPs of a Set-Link-Info received on
	// an established call (6.14).
	callLinkInfo(key string, avps []avp)
	// serves says whether a peer's call can be served at all: the
	// L2TP access protocol has its frontend (7.4.2 row N1).
	serves() bool
	// sequences says whether every member of the tunnel's group can
	// send Ns on the data channel, which an ICCN with Sequencing
	// Required asks of the session (row S24).
	sequences() bool
	// applySession places the L2tpSession of a peer's call whose ICCN
	// is accepted (ADR 0087 point 1), before callConnected.
	applySession(c connectedCall) error
	// callConnected says a peer's call is established (7.4.2 row N5)
	// and its entity placed. Its end is callEnded, as for any call.
	callConnected(c connectedCall)
	// count adds to a leaf of statistics/state/counters.
	count(leaf string, n uint64)
	// drop counts one message under a reason of the drops list.
	drop(reason string)
}

// tunnelConfig is what a tunnel is made with. Nothing in it changes
// afterwards, so any goroutine may read it.
type tunnelConfig struct {
	log *slog.Logger
	// The L2tpTunnel entity's id, the record's key.
	id   string
	role journalv1.L2TpTunnelRecord_Role
	// The tunnel group's circuit of a tunnel a peer opened (ADR 0075
	// point 8); empty for a LAC's tunnel, which serves every circuit of
	// its key.
	circuit string
	// The tunnel key's members and where the tunnel runs (ADR 0076
	// point 3).
	resilienceGroup string
	networkInstance string
	localAddress    netip.Addr
	peerAddress     netip.Addr
	profile         tunnelProfile
	// The set's Tunnel-Client-Auth-ID, sent as the Host Name in place
	// of the profile's when it names one (ADR 0074 point 7).
	clientName string
	// The Host Name the peer must send, empty for any: the set's
	// Tunnel-Server-Auth-ID for the SCCRP of a tunnel we open (row S8),
	// the peer entry's host-name for the SCCRQ of one a peer opens (row
	// S1).
	serverName   string
	assignmentID string
	// The shared secret, empty for none (5.1.1, 4.3).
	secret []byte
	// The build's version, for the Firmware Revision AVP (reading 26).
	version string
	// The random source of the Tie Breaker and the Challenge.
	random  func(n int) []byte
	journal tunnelJournal
	// The tunnel ids of this network instance and local address.
	ids     *idAllocator
	serials *callSerials
}

// tunnelSnapshot is what the state list shows of a tunnel beside its
// configuration (design "The tree", tunnels/tunnel/state). The
// goroutine stores a new one after every item and a reader loads the
// pointer, so no reader ever waits on a tunnel and no tunnel on a
// reader.
type tunnelSnapshot struct {
	state             tunnelState
	localTunnelID     uint16
	peerTunnelID      uint16
	peerPort          uint16
	peerHostName      string
	peerVendorName    string
	peerReceiveWindow uint16
	authenticated     bool
	establishedAt     time.Time
	sessions          int
	resynchronised    bool
	channel           channelCounters
	hellosSent        uint64
	hellosReceived    uint64
}

type itemKind uint8

const (
	// itemTimer carries nothing: what is due is run after every item.
	itemTimer itemKind = iota
	itemStart
	itemAccept
	itemResume
	itemWithdraw
	itemDatagram
	itemOpen
	itemRelease
	itemClear
	itemCollision
	itemHalt
)

// item is one thing a tunnel is asked to do. Everything that touches a
// tunnel's state is one of these (ADR 0070 point 3).
type item struct {
	kind itemKind
	// itemDatagram and itemAccept: the message from its L2TP header,
	// and for a datagram the UDP source port it came from.
	// itemCollision: the Tie Breaker of the peer's SCCRQ, nil when it
	// carried none.
	b    []byte
	port uint16
	// itemOpen and itemRelease.
	key   string
	icrq  []avp
	iccn  []avp
	cause journalv1.TerminateCause
	// itemRelease: the call is one a restore found that no session
	// holds, and its CDN is row S35's (ADR 0087 point 1).
	withdrawn bool
	// itemClear: where the count of sessions ended goes.
	reply chan int
}

// itemQueue is the tunnel's one queue. It has no bound: a caller may
// be the tunnel's own goroutine inside a host callback, which a full
// queue would block for ever. The lock is held for an append or a pop
// and for nothing else.
type itemQueue struct {
	mu     sync.Mutex
	items  []item
	closed bool
	wake   chan struct{}
}

// put reports false when the tunnel is gone and the item was not
// taken.
func (q *itemQueue) put(it item) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return false
	}
	q.items = append(q.items, it)
	select {
	case q.wake <- struct{}{}:
	default:
	}
	return true
}

func (q *itemQueue) take() (item, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return item{}, false
	}
	it := q.items[0]
	q.items = q.items[1:]
	return it, true
}

// close ends the queue and returns what was never handled.
func (q *itemQueue) close() []item {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	left := q.items
	q.items = nil
	return left
}

// tunnel is one control connection with its calls. Everything below
// the queue belongs to the tunnel's goroutine alone (ADR 0070 point
// 3; rfc2661 7.3: a call that waits blocks no other, L2TP-165).
type tunnel struct {
	cfg  tunnelConfig
	host tunnelHost

	// Fixed at construction. 4.4.3: the Assigned Tunnel ID we send in
	// the SCCRQ and again in a StopCCN (L2TP-60), and the Tie Breaker
	// of our SCCRQ.
	localID    uint16
	tieBreaker []byte
	// For a tunnel a peer opened: its SCCRQ is not acceptable (row C3),
	// and the result and the class of the StopCCN that says so. The
	// tunnel then exists only to carry that StopCCN through its
	// retention, which the component must know before the goroutine has
	// run (ADR 0087 point 14; component.go, hold).
	refusing   bool
	refusal    result
	refusedFor failure

	queue itemQueue
	done  chan struct{}
	snap  atomic.Pointer[tunnelSnapshot]

	ch    *channel
	state tunnelState
	// gone: the tunnel takes no further item.
	gone bool
	// Why it ended, for a call that asks to open afterwards.
	why failure

	// The Challenge of our SCCRQ, or of our SCCRP on a tunnel a peer
	// opened; nil without a secret (5.1.1).
	challenge []byte

	peerID         uint16
	peerPort       uint16
	peerHostName   string
	peerVendorName string
	authenticated  bool
	establishedAt  time.Time
	// Reading 25: the peer's Framing Capabilities lack the sync bit.
	noSync bool

	// The tunnel's own timers beside the channel's: the end of the wait
	// for the peer's SCCRP or SCCCN (ADR 0087 point 13), the next Hello
	// (5.5), the close of an empty tunnel (idle-timeout), the end of
	// the retention after a StopCCN (5.7).
	exchangeUntil time.Time
	helloAt       time.Time
	idleAt        time.Time
	retainUntil   time.Time

	hellosSent     uint64
	hellosReceived uint64
	// What of the channel's counters the component has been told.
	counted channelCounters
	resyncs bool

	// The session ids of this tunnel (L2TP-65, L2TP-191).
	sessions *idAllocator
	// Every call by its owner's key; those whose ICRQ has left by our
	// session id, and by the peer's once its ICRP is read.
	calls   map[string]*call
	byLocal map[uint16]*call
	byPeer  map[uint16]*call
	// Calls that wait for the tunnel (7.4.1 wait-tunnel), in arrival
	// order, and calls whose ICCN is not yet acknowledged, in Ns order.
	waiting []*call
	unacked []*call
	// ADR 0087 point 13: calls whose ICRQ or ICRP the peer has not yet
	// acknowledged, in Ns order, and calls whose ICRQ or ICRP it has
	// acknowledged and not answered, by the end of their wait, soonest
	// first. A call that has left its exchange stays listed until its
	// turn comes and is skipped then.
	unanswered []*call
	answering  []*call
	// Calls of the record a restore withdraws (ADR 0070 point 5).
	withdrawn []*journalv1.L2TpTunnelRecord_Call
	// Every call that may still be in its exchange, so a write of the
	// record visits those and not every call the tunnel carries; and
	// what the journal holds of the tunnel beside its record (ADR
	// 0103, record.go).
	exchanging map[string]*call
	kept       journalled
}

// newTunnel makes the tunnel of row C1's Local Open request. Nothing
// is written or sent until the goroutine handles the start item it
// queues. It fails only when the allocator has no tunnel id free.
func newTunnel(cfg tunnelConfig, host tunnelHost, now time.Time) (*tunnel, bool) {
	id, ok := cfg.ids.take(now)
	if !ok {
		return nil, false
	}
	t := makeTunnel(cfg, host, id)
	t.ch = newChannel(t.channelConfig(cfg.profile.maxRetransmissionsNotEstablished))
	// 4.4.3: "The Tie Breaker Value is an 8 octet value". Sent in
	// every SCCRQ (L2TP-53).
	t.tieBreaker = cfg.random(8)
	// 5.1.1: "If an LAC or LNS wishes to authenticate the identity of
	// the peer it is contacting ... a Challenge AVP is included in the
	// SCCRQ". A tunnel with a secret always does (L2TP-98).
	if len(cfg.secret) > 0 {
		t.challenge = cfg.random(challengeLen)
	}
	t.queue.put(item{kind: itemStart})
	t.publish()
	return t, true
}

// acceptTunnel makes the tunnel of a peer's SCCRQ (rows C2 and C3),
// whose header carried tunnel id zero and Ns zero and which matched no
// tunnel. b is that SCCRQ from its L2TP header; peerID is its Assigned
// Tunnel ID, zero when it carried none, and port the UDP port it came
// from: both are the tunnel's from here on, so a retransmission of the
// SCCRQ finds this tunnel and never opens a second (ADR 0080 point 1).
// over says the peer is at the profile's tunnel limit. Nothing is
// written or sent until the goroutine handles the accept item this
// queues, and a refusal is also a tunnel: a StopCCN can only leave
// through an applied entity (ADR 0073 point 5). Whether the SCCRQ is
// refused is decided here, on the caller's goroutine, so the caller
// knows what it holds before the tunnel has run (tunnel.refusing). It
// fails only when the allocator has no tunnel id free.
func acceptTunnel(cfg tunnelConfig, host tunnelHost, now time.Time, b []byte, peerID, port uint16, over bool) (*tunnel, bool) {
	id, ok := cfg.ids.take(now)
	if !ok {
		return nil, false
	}
	t := makeTunnel(cfg, host, id)
	t.state = tunnelWaitConn
	// The caller handed over a well formed header and a body.
	_, body, _ := parseHeader(b)
	m, v, r := parseMessage(body, cfg.secret)
	if r, why, acceptable := examineRequest(cfg, m, v, r, peerID, over); !acceptable {
		t.refusing, t.refusal, t.refusedFor = true, r, why
	}
	t.ch = newChannel(t.channelConfig(cfg.profile.maxRetransmissionsNotEstablished))
	// 4.4.3: the id goes in "the Tunnel ID header field of all control
	// and data messages" to the peer, the StopCCN of row C3 included.
	t.peerID, t.peerPort = peerID, port
	t.ch.peerTunnelID = peerID
	// 5.1.1: an LNS that "wishes to authenticate the identity of the
	// peer it is ... being contacted by" includes a Challenge in the
	// SCCRP. A tunnel with a secret always does (ADR 0075 point 7),
	// whether the peer challenged or not.
	if len(cfg.secret) > 0 {
		t.challenge = cfg.random(challengeLen)
	}
	t.queue.put(item{kind: itemAccept, b: b})
	t.publish()
	return t, true
}

func makeTunnel(cfg tunnelConfig, host tunnelHost, localID uint16) *tunnel {
	return &tunnel{
		cfg:        cfg,
		host:       host,
		localID:    localID,
		queue:      itemQueue{wake: make(chan struct{}, 1)},
		done:       make(chan struct{}),
		sessions:   newSessionIDAllocator(cfg.random),
		calls:      map[string]*call{},
		exchanging: map[string]*call{},
		kept:       journalled{calls: map[string]callMark{}},
		byLocal:    map[uint16]*call{},
		byPeer:     map[uint16]*call{},
	}
}

// channelConfig is the channel of this tunnel with the retransmission
// count in force (ADR 0076 point 5).
func (t *tunnel) channelConfig(count uint32) channelConfig {
	return channelConfig{
		transmit:           func(b []byte) { t.host.transmit(t.cfg.id, b) },
		record:             t.write,
		secret:             t.cfg.secret,
		interval:           t.cfg.profile.retransmissionInterval,
		intervalCap:        t.cfg.profile.retransmissionCap,
		maxRetransmissions: int(count),
		window:             int(t.cfg.profile.receiveWindow),
	}
}

// run is the tunnel's goroutine: one item at a time, and the timer
// between them. It returns when the tunnel is gone.
func (t *tunnel) run() {
	defer close(t.done)
	timer := time.NewTimer(0)
	defer timer.Stop()
	for !t.gone {
		if it, ok := t.queue.take(); ok {
			t.handle(t.host.now(), it)
			continue
		}
		// A tunnel that is not gone always has a deadline, so next is
		// never the zero time, which would arm the timer in the past
		// and turn this loop into a spin: in its exchange the
		// retransmission of its SCCRQ or SCCRP and, once that is
		// acknowledged, the end of the wait for the peer's answer (ADR
		// 0087 point 13); established its next Hello; stopped the end
		// of its retention.
		timer.Reset(t.next().Sub(t.host.now()))
		select {
		case <-t.queue.wake:
		case <-timer.C:
			t.handle(t.host.now(), item{kind: itemTimer})
		}
	}
	for _, it := range t.queue.close() {
		t.abandon(it)
	}
}

// deliver hands the tunnel one control message that arrived from its
// peer for it, from the L2TP header, with the UDP source port. The
// caller has matched the source address and the tunnel id (ADR 0080
// point 1); the tunnel checks nothing of the source and learns the
// port from the SCCRP (L2TP-184).
func (t *tunnel) deliver(b []byte, port uint16) bool {
	return t.queue.put(item{kind: itemDatagram, b: b, port: port})
}

// open asks for a call for the session of key (7.4.1 row A1). The
// AVPs are the caller's part of the ICRQ and of the ICCN; the tunnel
// adds what the call owns. The answer is callEstablished or
// callFailed, exactly one, unless the caller releases first. False
// means the tunnel is gone and there will be no answer.
func (t *tunnel) open(key string, icrq, iccn []avp) bool {
	return t.queue.put(item{kind: itemOpen, key: key, icrq: icrq, iccn: iccn})
}

// release ends the call of key from our side for a terminate cause
// (rows A3, A9, A12). Nothing is reported back for it.
func (t *tunnel) release(key string, cause journalv1.TerminateCause) bool {
	return t.queue.put(item{kind: itemRelease, key: key, cause: cause})
}

// withdraw ends the call of key that a restore found established and
// no session holds, with the CDN of row S35 (ADR 0087 point 1).
func (t *tunnel) withdraw(key string) bool {
	return t.queue.put(item{kind: itemRelease, key: key, withdrawn: true})
}

// clear is the Admin Tunnel Close of row C14 and returns how many
// sessions ended with the tunnel. False means the tunnel was gone.
func (t *tunnel) clear() (int, bool) {
	reply := make(chan int, 1)
	if !t.queue.put(item{kind: itemClear, reply: reply}) {
		return 0, false
	}
	return <-reply, true
}

// collide tells the tunnel that its peer sent an SCCRQ of its own
// while ours may be outstanding, with that SCCRQ's Tie Breaker, nil
// when it had none (row C8).
func (t *tunnel) collide(tieBreaker []byte) bool {
	return t.queue.put(item{kind: itemCollision, b: tieBreaker})
}

// halt stops the goroutine and returns when it has. Row S21: a
// stopping component sends nothing, deletes nothing and leaves the
// record for the next leader.
func (t *tunnel) halt() {
	t.queue.put(item{kind: itemHalt})
	<-t.done
}

// snapshot is the tunnel as of its last item.
func (t *tunnel) snapshot() tunnelSnapshot {
	return *t.snap.Load()
}

// handle does one item, then whatever is due at now. It is the whole
// of what the goroutine does, so a test drives it with a clock moved
// by hand.
func (t *tunnel) handle(now time.Time, it item) {
	switch it.kind {
	case itemStart:
		t.start(now)
	case itemAccept:
		t.accept(now, it.b)
	case itemResume:
		t.resume(now)
	case itemWithdraw:
		// ADR 0070 point 5, row S34: a tunnel a restore found in its
		// exchange with the peer's id in its record.
		t.stop(now, resultTunnelWithdrawn, failWithdrawn)
	case itemDatagram:
		t.datagram(now, it.b, it.port)
		t.awaitAnswers(now)
	case itemOpen:
		t.openCall(now, it.key, it.icrq, it.iccn)
	case itemRelease:
		r := releaseResult(it.cause)
		if it.withdrawn {
			r = resultCallWithdrawn
		}
		t.releaseCall(now, it.key, r)
	case itemClear:
		it.reply <- t.clearNow(now)
	case itemCollision:
		t.collision(now, it.b)
	case itemHalt:
		t.gone = true
	}
	if !t.gone {
		t.timers(now)
	}
	t.publish()
}

// abandon answers an item the goroutine ended without handling, so no
// caller waits for ever and no call is lost without a word.
func (t *tunnel) abandon(it item) {
	switch it.kind {
	case itemOpen:
		t.host.callFailed(it.key, failTunnelClosed)
	case itemClear:
		it.reply <- 0
	}
}

// next is when the tunnel next has something due, zero for never.
func (t *tunnel) next() time.Time {
	var at, answer time.Time
	if len(t.answering) > 0 {
		answer = t.answering[0].answerBy
	}
	for _, d := range [...]time.Time{t.ch.next(), t.exchangeUntil, answer, t.helloAt, t.idleAt, t.retainUntil} {
		if !d.IsZero() && (at.IsZero() || d.Before(at)) {
			at = d
		}
	}
	return at
}

// timers runs what is due at now.
func (t *tunnel) timers(now time.Time) {
	if due(t.ch.next(), now) {
		exhausted, err := t.ch.tick(now)
		switch {
		case err != nil:
			// The record could not be written, so nothing that would
			// acknowledge may leave (ADR 0070 point 2). See send.
			t.cfg.log.Error("l2tp: tunnel record not written, tunnel closed", "tunnel", t.cfg.id, "error", err)
			t.abort(now, failLocal)
		case exhausted && t.state != tunnelStopped:
			// 5.8: "If no peer response is detected after several
			// retransmissions ... the tunnel and all sessions within
			// MUST be cleared." Row S18: nothing is sent and nothing
			// is retained, since 5.8's retention binds a shutdown "for
			// reasons other than loss of connectivity". An undelivered
			// Hello ends here too (5.5, L2TP-115).
			t.host.count("retransmissions-exhausted", 1)
			t.abort(now, failExhausted)
		}
		// Exhausted in tunnelStopped is our StopCCN never acknowledged:
		// the retention runs to its end all the same (L2TP-182).
	}
	if t.gone {
		return
	}
	if due(t.exchangeUntil, now) {
		// ADR 0087 point 13: one full retransmission cycle of the
		// exchange has passed since the peer acknowledged our SCCRQ or
		// SCCRP, and its SCCRP or SCCCN has not come. A StopCCN says so
		// and the state is kept for the retention, as for any tunnel we
		// close (5.7).
		t.cfg.log.Warn("l2tp: the peer's answer never came, tunnel cleared", "tunnel", t.cfg.id, "peer", t.cfg.peerAddress.String())
		t.stop(now, resultTunnelStalled, failStalled)
	}
	for len(t.answering) > 0 && due(t.answering[0].answerBy, now) {
		c := t.answering[0]
		t.answering = t.answering[1:]
		// A call that was answered, or ended, meanwhile.
		if t.calls[c.key] == c && c.inExchange() {
			t.stalled(now, c)
		}
	}
	if due(t.helloAt, now) {
		t.hello(now)
	}
	if due(t.idleAt, now) {
		// Row C14, row S20: the empty tunnel's idle-timeout ran out.
		t.stop(now, resultTunnelCleared, failTunnelClosed)
	}
	if due(t.retainUntil, now) {
		// 5.7, ADR 0070 point 2: the retransmission cycle that follows
		// a StopCCN is over; the record and the entity go.
		t.remove(now)
	}
}

// awaitAnswers starts the wait of ADR 0087 point 13 for what the
// peer's last datagram acknowledged and did not answer. While a
// message of ours is unacknowledged the channel bounds the exchange:
// it retransmits and gives up (5.8, row S18). Once the peer has
// acknowledged it the channel has nothing left to give up on, and
// neither 7.2.1 nor 7.4 has a row that ends the wait for the answer,
// so from that acknowledgement the answer is given one full
// retransmission cycle of an exchange: the tunnel's SCCRP or SCCCN,
// each call's ICRP or ICCN. The wait starts once and nothing the peer
// sends but the answer ends it, so a peer cannot hold state here by
// acknowledging again.
func (t *tunnel) awaitAnswers(now time.Time) {
	st := t.ch.state()
	wait := exchangeCycle(t.cfg.profile)
	// In its exchange a tunnel has sent one message, its SCCRQ or its
	// SCCRP, so an empty queue is that message acknowledged.
	if (t.state == tunnelWaitReply || t.state == tunnelWaitConn) && t.exchangeUntil.IsZero() && len(st.queue) == 0 {
		t.exchangeUntil = now.Add(wait)
	}
	// 5.8: every message below the oldest one still queued has been
	// acknowledged.
	oldest := st.ns - uint16(len(st.queue))
	for len(t.unanswered) > 0 && !seqLE(oldest, t.unanswered[0].askedNs) {
		c := t.unanswered[0]
		t.unanswered = t.unanswered[1:]
		// A call the same datagram answered, or one that ended, waits
		// for nothing.
		if t.calls[c.key] == c && c.inExchange() {
			c.answerBy = now.Add(wait)
			t.answering = append(t.answering, c)
		}
	}
}

// publish stores the snapshot and tells the component what the
// channel has counted since the last item.
func (t *tunnel) publish() {
	c := t.ch.counters
	for _, d := range [...]struct {
		leaf string
		n    uint64
	}{
		{"retransmissions", c.retransmissions - t.counted.retransmissions},
		{"duplicates-received", c.duplicates - t.counted.duplicates},
		{"out-of-order-received", c.outOfOrder - t.counted.outOfOrder},
	} {
		if d.n > 0 {
			t.host.count(d.leaf, d.n)
		}
	}
	t.counted = c
	st := t.ch.state()
	// ADR 0070 point 6: the state says the right was used.
	if st.resynchronised && !t.resyncs {
		t.resyncs = true
		t.host.count("tunnels-resynchronised", 1)
	}
	t.snap.Store(&tunnelSnapshot{
		state:             t.state,
		localTunnelID:     t.localID,
		peerTunnelID:      t.peerID,
		peerPort:          t.peerPort,
		peerHostName:      t.peerHostName,
		peerVendorName:    t.peerVendorName,
		peerReceiveWindow: st.peerWindow,
		authenticated:     t.authenticated,
		establishedAt:     t.establishedAt,
		sessions:          len(t.calls),
		resynchronised:    st.resynchronised,
		channel:           c,
		hellosSent:        t.hellosSent,
		hellosReceived:    t.hellosReceived,
	})
}

// send queues a message on the channel, which records it before it
// leaves. A message that cannot be sent ends the tunnel: either the
// record could not be written, and ADR 0070 point 2 then forbids the
// message, or the codec refused a message of ours. What the tunnel
// should do about a failed write is not decided anywhere (retry, or
// clear), so it does the one thing that cannot lose a subscriber
// without a word: it closes, and every call's owner is told. The
// caller's AVPs of an ICRQ and an ICCN are checked before the call is
// placed and never fail here.
func (t *tunnel) send(now time.Time, sessionID uint16, m message) bool {
	if err := t.ch.send(now, sessionID, m); err != nil {
		t.cfg.log.Error("l2tp: control message not sent, tunnel closed", "tunnel", t.cfg.id, "message", m.typ.String(), "error", err)
		t.abort(now, failLocal)
		return false
	}
	return true
}

// facts is the entity's part the tunnel owns, as it stands.
func (t *tunnel) facts() tunnelFacts {
	return tunnelFacts{id: t.cfg.id, localTunnelID: t.localID, peerTunnelID: t.peerID, peerPort: t.peerPort}
}

// hostName is the Host Name AVP we send (4.4.3): the set's
// Tunnel-Client-Auth-ID when it names one, else the profile's
// host-name (ADR 0074 point 7, ADR 0075 point 4).
func (t *tunnel) hostName() string {
	if t.cfg.clientName != "" {
		return t.cfg.clientName
	}
	return t.cfg.profile.hostName
}

// start is row C1: idle, Local Open request, Send SCCRQ,
// wait-ctl-reply. ADR 0070 point 2 gives the order: "The record,
// before the L2tpTunnel entity is applied and before an SCCRQ or
// SCCRP leaves".
func (t *tunnel) start(now time.Time) {
	if err := t.write(t.ch.state()); err != nil {
		t.cfg.log.Error("l2tp: tunnel record not written, tunnel not opened", "tunnel", t.cfg.id, "error", err)
		t.abort(now, failLocal)
		return
	}
	if err := t.host.applyTunnel(t.facts()); err != nil {
		t.cfg.log.Error("l2tp: tunnel entity not placed, tunnel not opened", "tunnel", t.cfg.id, "error", err)
		t.abort(now, failLocal)
		return
	}
	// 6.1: Protocol Version, Host Name, Framing Capabilities and
	// Assigned Tunnel ID "MUST be present"; the rest "MAY be".
	sccrq := message{typ: msgSCCRQ, avps: []avp{
		// 4.4.3: Ver 1, Rev 0 (L2TP-44).
		avpU16(attrProtocolVersion, protocolVersion),
		avpOctets(attrHostName, []byte(t.hostName())),
		// 4.4.3: both framing bits, so every Framing Type a peer sends
		// is one we advertised (L2TP-45; reading 25).
		avpU32(attrFramingCapabilities, framingSync|framingAsync),
		// 4.4.3: a peer that places no outgoing call "should therefore
		// set the A and D bits of this AVP to 0" (L2TP-47, L2TP-50).
		avpU32(attrBearerCapabilities, 0),
		// 4.4.3: "a 2 octet non-zero unsigned integer" (L2TP-57).
		avpU16(attrAssignedTunnelID, t.localID),
		avpU16(attrReceiveWindowSize, t.cfg.profile.receiveWindow),
		avpOctets(attrTieBreaker, t.tieBreaker),
		avpU16(attrFirmwareRevision, firmwareRevision(t.cfg.version)),
		avpOctets(attrVendorName, []byte(vendorName)),
	}}
	if t.challenge != nil {
		sccrq.avps = append(sccrq.avps, avpOctets(attrChallenge, t.challenge))
	}
	// 4.4.3: until the peer's Assigned Tunnel ID is read the header's
	// Tunnel ID is 0, which is what the channel writes (L2TP-106).
	if t.send(now, 0, sccrq) {
		t.host.count("tunnels-opened", 1)
	}
}

// accept is rows C2 and C3: idle, Receive SCCRQ. The order is design
// "An LNS session, step by step", step 2, and ADR 0070 point 2: the
// record, then the entity on every member with the peer's id and
// port, then the SCCRP, or the StopCCN "from a tunnel that lives for
// one retention".
func (t *tunnel) accept(now time.Time, b []byte) {
	if err := t.write(t.ch.state()); err != nil {
		t.cfg.log.Error("l2tp: tunnel record not written, SCCRQ not answered", "tunnel", t.cfg.id, "error", err)
		t.abort(now, failLocal)
		return
	}
	if err := t.host.applyTunnel(t.facts()); err != nil {
		t.cfg.log.Error("l2tp: tunnel entity not placed, SCCRQ not answered", "tunnel", t.cfg.id, "error", err)
		t.abort(now, failLocal)
		return
	}
	// The component handed over a well formed header with Ns zero and a
	// body, which is what a channel that starts takes as its first
	// message (5.8: "The message sequence number, Ns, begins at 0"), so
	// there is always a delivery and it is the SCCRQ.
	d, _, _ := t.ch.receive(now, b)
	t.ignored(d.m)
	m := d.m
	if t.refusing {
		// Row C3: Send StopCCN, Clean up.
		r := t.refusal
		t.cfg.log.Warn("l2tp: SCCRQ not acceptable", "tunnel", t.cfg.id, "peer", t.cfg.peerAddress.String(), "result", r.code, "error", r.err, "text", r.message)
		t.refused(now, r, t.refusedFor)
		return
	}

	// Row C2: Send SCCRP, wait-ctl-conn.
	host, _ := m.value(0, attrHostName)
	t.peerHostName = text(host)
	vendor, _ := m.value(0, attrVendorName)
	t.peerVendorName = text(vendor)
	// 4.4.3: "If absent, the peer must assume a Window Size of 4".
	if w, ok := m.u16(attrReceiveWindowSize); ok {
		t.ch.setPeerWindow(w)
	}
	// 6.2: Protocol Version, Framing Capabilities, Host Name and
	// Assigned Tunnel ID "MUST be present"; the rest "MAY be". The
	// values are the SCCRQ's of a tunnel we open (start).
	sccrp := message{typ: msgSCCRP, avps: []avp{
		avpU16(attrProtocolVersion, protocolVersion),
		avpU32(attrFramingCapabilities, framingSync|framingAsync),
		avpOctets(attrHostName, []byte(t.hostName())),
		avpU16(attrAssignedTunnelID, t.localID),
		avpU32(attrBearerCapabilities, 0),
		avpU16(attrReceiveWindowSize, t.cfg.profile.receiveWindow),
		avpU16(attrFirmwareRevision, firmwareRevision(t.cfg.version)),
		avpOctets(attrVendorName, []byte(vendorName)),
	}}
	// 5.1.1: "If a Challenge AVP is received in an SCCRQ or SCCRP, a
	// Challenge Response AVP MUST be sent in the following SCCRP or
	// SCCCN, respectively" (L2TP-98); 4.4.3: its ID is this message's
	// type.
	if challenge, ok := m.value(0, attrChallenge); ok {
		sccrp.avps = append(sccrp.avps, avpOctets(attrChallengeResponse, challengeResponse(msgSCCRP, t.cfg.secret, challenge)))
	}
	if t.challenge != nil {
		sccrp.avps = append(sccrp.avps, avpOctets(attrChallenge, t.challenge))
	}
	// ADR 0070 point 2: the record this send writes holds the new Nr
	// before the SCCRP, which acknowledges the SCCRQ, leaves.
	if t.send(now, 0, sccrp) {
		t.host.count("tunnels-accepted", 1)
	}
}

// examineRequest says whether a peer's SCCRQ is acceptable (row C2),
// and when it is not, the result of row C3's StopCCN and the class of
// the failure. m, v and r are what the codec made of the SCCRQ, peerID
// its Assigned Tunnel ID, zero when it carried none, and over the
// component's word that the peer is at its tunnel limit. The first
// three tests are design step 1's, in its order; tunnel authentication
// and the codec's own rules follow.
func examineRequest(cfg tunnelConfig, m message, v verdict, r result, peerID uint16, over bool) (result, failure, bool) {
	// ADR 0075 point 8: the peer entry's host-name is "the Host Name the
	// peer must send" (row S1). An SCCRQ without one does not carry it.
	if host, _ := m.value(0, attrHostName); cfg.serverName != "" && string(host) != cfg.serverName {
		return resultHostNameRefused, failTunnelRefused, false
	}
	// ADR 0076 point 12: "a tunnel refused for a limit a StopCCN with
	// the general error for insufficient resources" (row S2).
	if over {
		return resultTunnelLimit, failTunnelRefused, false
	}
	// 1.0 is the one version there is (4.4.3; row S3, L2TP-162). An
	// SCCRQ that states none is the missing AVP below.
	if v, ok := m.u16(attrProtocolVersion); ok && v != protocolVersion {
		return resultVersionUnsupported, failTunnelRefused, false
	}
	// 5.1.1: "To participate in tunnel authentication, a single shared
	// secret MUST exist". A peer that challenges a tunnel group's entry
	// with no secret cannot be answered (row S7, ADR 0075 point 7).
	if _, ok := m.value(0, attrChallenge); ok && len(cfg.secret) == 0 {
		return resultNoSecret, failAuthentication, false
	}
	// Rows S11 to S15: an unknown mandatory AVP, a malformed or missing
	// one (4.1, 7.1).
	if v != verdictAccept {
		return r, failTunnelRefused, false
	}
	// 4.4.3: "The Assigned Tunnel ID is a 2 octet non-zero unsigned
	// integer"; 0 is a value the AVP's type forbids (row S13).
	if peerID == 0 {
		return resultValueOutOfRange, failTunnelRefused, false
	}
	return result{}, 0, true
}

// refused is rows C3, C7 and C11: the peer's SCCRQ, SCCRP or SCCCN is
// not acceptable, Send StopCCN, Clean up.
func (t *tunnel) refused(now time.Time, r result, why failure) {
	t.host.count("tunnels-refused", 1)
	if why == failAuthentication {
		t.host.count("authentication-failures", 1)
	}
	t.stop(now, r, why)
}

// scccn is rows C10 and C11: wait-ctl-conn, Receive SCCCN. 7.2.1:
// "upon receipt, the challenge response is checked. The tunnel either
// is established, or is torn down if an authorization failure is
// detected" (L2TP-163).
func (t *tunnel) scccn(now time.Time, d delivery) {
	r, why, acceptable := d.r, failTunnelRefused, d.v == verdictAccept
	// 5.1.1: "If the expected response and response received from a
	// peer does not match, establishment of the tunnel MUST be
	// disallowed" (row S5, L2TP-99). An absent response is no match.
	if acceptable && t.challenge != nil {
		response, ok := d.m.value(0, attrChallengeResponse)
		if !ok || !challengeResponseMatches(msgSCCCN, t.cfg.secret, t.challenge, response) {
			r, why, acceptable = resultAuthenticationFailed, failAuthentication, false
		}
	}
	if !acceptable {
		// Row C11: Send StopCCN, Clean up.
		t.cfg.log.Warn("l2tp: SCCCN not acceptable", "tunnel", t.cfg.id, "result", r.code, "error", r.err, "text", r.message)
		t.refused(now, r, why)
		return
	}
	// Row C10: established. An LNS opens no call, so no session waits
	// on the tunnel-open event. ADR 0070 point 2: the channel writes
	// the record, which now holds "established", before the ZLB that
	// acknowledges the SCCCN leaves.
	t.state = tunnelEstablished
	t.establishedAt = now
	t.exchangeUntil = time.Time{}
	t.authenticated = t.challenge != nil
	// ADR 0076 point 5: the count of an established tunnel from here.
	t.ch.maxRetransmissions = int(t.cfg.profile.maxRetransmissions)
	t.helloAt = now.Add(t.cfg.profile.helloInterval)
	// The idle rule is not applied here: 5.6 is about the tunnel
	// "after the last session is cleared", and this one has had none
	// yet. Its peer opened it to place a call.
}

// ignored logs the AVPs of a message that 7.1 has us leave out: an AVP
// with M clear that cannot be read "should be ignored (with the
// exception of logging a local error message) and the message
// accepted".
func (t *tunnel) ignored(m message) {
	for _, a := range m.dropped {
		t.cfg.log.Warn("l2tp: AVP ignored", "tunnel", t.cfg.id, "message", m.typ.String(), "vendor", a.vendor, "attribute", uint16(a.typ))
	}
}

// firmwareRevision is reading 26: "the build's major version times
// 256 plus its minor, 0 for a build with no version" (4.4.3: "a
// vendor specific format"). A version whose major or minor does not
// fit an octet has no value in this format and is sent as none.
func firmwareRevision(version string) uint16 {
	parts := strings.SplitN(strings.TrimPrefix(version, "v"), ".", 3)
	if len(parts) < 2 {
		return 0
	}
	major, err := strconv.ParseUint(parts[0], 10, 8)
	if err != nil {
		return 0
	}
	minor, err := strconv.ParseUint(parts[1], 10, 8)
	if err != nil {
		return 0
	}
	return uint16(major)<<8 | uint16(minor)
}

// retransmissionCycle is design choice 1's full cycle with the
// profile's timers: a message sent once and retransmitted
// max-retransmissions times, ended "when the interval after the Nth
// expires". 47 s at the defaults. It is how long state is kept after
// a StopCCN (5.7, L2TP-117, L2TP-128) and how long a released id
// stays out of use (design "The control channel").
func retransmissionCycle(p tunnelProfile) time.Duration {
	return cycleOf(p, p.maxRetransmissions)
}

// exchangeCycle is the same cycle at
// `max-retransmissions-not-established`, the count of a tunnel in its
// exchange (ADR 0076 point 5): 7 s at a count of 2 with the default
// timers. It is how long a tunnel or a call waits for the peer's
// answer to a message the peer acknowledged (ADR 0087 point 13), which
// is as long as the channel would have retransmitted that message had
// the peer not.
func exchangeCycle(p tunnelProfile) time.Duration {
	return cycleOf(p, p.maxRetransmissionsNotEstablished)
}

// cycleOf is the time from a message's first transmission to the
// expiry of the interval after its last retransmission, with count
// retransmissions (5.8; design choice 1).
func cycleOf(p tunnelProfile, count uint32) time.Duration {
	var cycle time.Duration
	interval := p.retransmissionInterval
	for range count + 1 {
		cycle += interval
		interval = min(interval*2, p.retransmissionCap)
	}
	return cycle
}

// text is a peer's string as we keep and show it: valid UTF-8 (4.4.2
// and 4.4.3 ask the Error Message and the Vendor Name to be UTF-8;
// nothing makes a peer comply).
func text(b []byte) string {
	return strings.ToValidUTF8(string(b), "�")
}

// datagram takes one control message from the peer, and after it those
// that came before it and waited for it (5.8).
func (t *tunnel) datagram(now time.Time, b []byte, port uint16) {
	for ok := true; ok; b, ok = t.ch.ready() {
		t.message(now, b, port)
	}
}

// message takes one control message in its turn.
func (t *tunnel) message(now time.Time, b []byte, port uint16) {
	d, ok, drop := t.ch.receive(now, b)
	if drop != headerOK {
		// 7.1: "A control message with a malformed header should be
		// discarded" (reading 21). Counted, never answered.
		t.host.drop(string(drop))
		return
	}
	if t.state == tunnelEstablished {
		// 5.5: a Hello is sent after a period "since the last data or
		// control message was received". ADR 0070 point 4 and reading
		// 20: only control counts, and a ZLB, a duplicate and a
		// message ahead are control messages from the peer.
		t.helloAt = now.Add(t.cfg.profile.helloInterval)
	}
	// The Nr of what just arrived may acknowledge an ICCN.
	t.acknowledged()
	if !ok || t.state == tunnelStopped {
		// 5.7: in the retention after a StopCCN the channel
		// acknowledges and nothing else is done (rows C4 and C16: "is
		// acknowledged and changes nothing").
		return
	}
	t.ignored(d.m)
	m := d.m
	switch {
	case d.v == verdictIgnore:
		// 4.4.1: an unknown message type with M clear "may" be
		// ignored; the channel has acknowledged it (L2TP-33).
	case m.typ == msgStopCCN:
		// Row C16, in every state. A StopCCN that is itself malformed
		// still says the peer is closing, and is never answered with
		// one (reading 18).
		t.stopCCN(now, m)
	case m.typ.ofCall():
		t.callMessage(now, d)
	case m.typ == msgSCCRP && t.state == tunnelWaitReply:
		t.sccrp(now, d, port)
	case m.typ == msgSCCCN && t.state == tunnelWaitConn:
		t.scccn(now, d)
	case d.v == verdictEnd:
		// Rows S11 to S15: a tunnel message with an unknown mandatory
		// AVP, a malformed or missing one, or an unknown mandatory
		// type (4.1, 4.4.1, 7.1: "the control connection cleared").
		t.cfg.log.Warn("l2tp: invalid control message, tunnel cleared", "tunnel", t.cfg.id, "message", m.typ.String(), "error", d.r.message)
		t.stop(now, d.r, t.blame())
	case m.typ == msgHello:
		// 6.5: acknowledged by the channel like any message, never
		// expected (L2TP-138).
		t.hellosReceived++
		t.host.count("hellos-received", 1)
	default:
		// Rows C9, C12 and C15: an SCCRQ, SCCRP or SCCCN the state
		// has no row for. 7.1: "a control message that is received in
		// an improper sequence (e.g. an SCCCN sent in reply to an
		// SCCRQ)" clears the control connection; reading 1 and row
		// S16 give the StopCCN. An SCCRQ that gets here took a slot of
		// the sequence space, so it is neither the peer's own open of
		// row C8 (tunnel id zero, through collide) nor a retransmission
		// of the SCCRQ that opened this tunnel, which the channel
		// acknowledges as a duplicate.
		t.cfg.log.Warn("l2tp: control message out of sequence, tunnel cleared", "tunnel", t.cfg.id, "message", m.typ.String())
		t.stop(now, resultTunnelOutOfSequence, t.blame())
	}
}

// blame is why the tunnel's calls fail when a message of the peer
// makes us close it: in the exchange the peer refused to become a
// tunnel, afterwards the tunnel closed under them.
func (t *tunnel) blame() failure {
	if t.state == tunnelWaitReply || t.state == tunnelWaitConn {
		return failTunnelRefused
	}
	return failTunnelClosed
}

// sccrp is rows C6 and C7: wait-ctl-reply, Receive SCCRP.
func (t *tunnel) sccrp(now time.Time, d delivery, port uint16) {
	m := d.m
	// 4.4.3: the peer's Assigned Tunnel ID goes in "the Tunnel ID
	// header field of all control and data messages" from here on, and
	// 8.1 lets the responder answer from "a free port on its own
	// system (which may or may not be 1701)" (L2TP-184, L2TP-SEC-7).
	// Both are learned whichever row follows: the StopCCN of row C7 is
	// addressed with them too. The entity changes in place before the
	// reply leaves, since the reply is sent through it.
	if id, ok := m.u16(attrAssignedTunnelID); ok && id != 0 {
		t.peerID, t.peerPort = id, port
		t.ch.peerTunnelID = id
		if err := t.host.applyTunnel(t.facts()); err != nil {
			t.cfg.log.Error("l2tp: tunnel entity not changed, tunnel closed", "tunnel", t.cfg.id, "error", err)
			t.abort(now, failLocal)
			return
		}
	}
	r, why := d.r, failTunnelRefused
	acceptable := d.v == verdictAccept
	if acceptable {
		r, why, acceptable = t.examine(m)
	}
	if !acceptable {
		// Row C7: Send StopCCN, Clean up.
		t.cfg.log.Warn("l2tp: SCCRP not acceptable", "tunnel", t.cfg.id, "result", r.code, "error", r.err, "text", r.message)
		t.refused(now, r, why)
		return
	}

	// Row C6: Send SCCCN, Send tunnel-open event to waiting sessions,
	// established.
	t.state = tunnelEstablished
	t.establishedAt = now
	t.exchangeUntil = time.Time{}
	t.authenticated = t.challenge != nil
	host, _ := m.value(0, attrHostName)
	t.peerHostName = text(host)
	vendor, _ := m.value(0, attrVendorName)
	t.peerVendorName = text(vendor)
	// 4.4.3: "If absent, the peer must assume a Window Size of 4",
	// which is the channel's own start. A value of 0 never gets here:
	// the codec ends the message with row S13 (reading 22).
	if w, ok := m.u16(attrReceiveWindowSize); ok {
		t.ch.setPeerWindow(w)
	}
	// 4.4.3: a peer "MUST NOT request an incoming or outgoing call
	// with a Framing Type AVP specifying a value not advertised in the
	// Framing Capabilities AVP it received". Our ICCN asks for sync,
	// so an LNS without the S bit is sent no call; the tunnel stands
	// and is left to its idle rule (reading 25).
	framing, _ := m.u32(attrFramingCapabilities)
	t.noSync = framing&framingSync == 0
	// ADR 0076 point 5: the count of an established tunnel from here.
	t.ch.maxRetransmissions = int(t.cfg.profile.maxRetransmissions)

	scccn := message{typ: msgSCCCN}
	// 5.1.1: "If a Challenge AVP is received in an SCCRQ or SCCRP, a
	// Challenge Response AVP MUST be sent in the following SCCRP or
	// SCCCN, respectively."
	if challenge, ok := m.value(0, attrChallenge); ok {
		scccn.avps = []avp{avpOctets(attrChallengeResponse, challengeResponse(msgSCCCN, t.cfg.secret, challenge))}
	}
	// ADR 0070 point 2: the record this send writes holds
	// "established" and the new Nr before the SCCCN, which carries the
	// acknowledgement of the SCCRP, leaves.
	if !t.send(now, 0, scccn) {
		return
	}
	t.helloAt = now.Add(t.cfg.profile.helloInterval)
	waiting := t.waiting
	t.waiting = nil
	for _, c := range waiting {
		// A call released while it waited, or told of a tunnel that a
		// failed write closed under this loop, is no longer here.
		if t.calls[c.key] == c {
			t.place(now, c)
		}
	}
	t.emptied(now)
}

// examine says whether an SCCRP that the codec accepted is acceptable
// (row C6's "Acceptable adds to the RFC"), and when it is not, the
// result of row C7's StopCCN and the class of the failure.
func (t *tunnel) examine(m message) (result, failure, bool) {
	// 7.2.1 wait-ctl-reply: the SCCRP "is examined for a compatible
	// version ... If the version is earlier and not supported, a
	// StopCCN MUST be sent". 1.0 is the one version there is, so any
	// other is not supported (row S4, L2TP-44).
	if v, _ := m.u16(attrProtocolVersion); v != protocolVersion {
		return resultVersionUnsupported, failTunnelRefused, false
	}
	// 4.4.3: "The Assigned Tunnel ID is a 2 octet non-zero unsigned
	// integer"; 0 is a value the AVP's type forbids (row S13,
	// L2TP-105).
	if id, _ := m.u16(attrAssignedTunnelID); id == 0 {
		return resultValueOutOfRange, failTunnelRefused, false
	}
	// 5.1.1: "If the expected response and response received from a
	// peer does not match, establishment of the tunnel MUST be
	// disallowed" (row S6, L2TP-99). An absent response is no match.
	if t.challenge != nil {
		response, ok := m.value(0, attrChallengeResponse)
		if !ok || !challengeResponseMatches(msgSCCRP, t.cfg.secret, t.challenge, response) {
			return resultAuthenticationFailed, failAuthentication, false
		}
	}
	// 5.1.1: "To participate in tunnel authentication, a single
	// shared secret MUST exist". A peer that challenges a tunnel with
	// no secret cannot be answered (row S7).
	if _, ok := m.value(0, attrChallenge); ok && len(t.cfg.secret) == 0 {
		return resultNoSecret, failAuthentication, false
	}
	// ADR 0074 point 7: the SCCRP's Host Name is the set's
	// Tunnel-Server-Auth-ID when the set names one, and a mismatch is
	// a failed tunnel authentication (row S8).
	if host, _ := m.value(0, attrHostName); t.cfg.serverName != "" && string(host) != t.cfg.serverName {
		return resultServerNameRefused, failAuthentication, false
	}
	// vbng #563: the rfc3308 answer under dscp-unsupported joins here
	// (row S32).
	return result{}, 0, true
}

// collision is row C8: wait-ctl-reply, Receive SCCRQ, lose
// tie-breaker, Clean up. 7.2.1: "The originator checks to see if
// another connection has been requested from the same peer, and if
// so, handles the collision" (L2TP-161). In any other state our SCCRQ
// is not outstanding and the peer's is simply a new tunnel (L2TP-96).
// The row's "Re-queue SCCRQ for idle state" is the component's, which
// holds the peer's SCCRQ (Component.unassigned).
func (t *tunnel) collision(now time.Time, theirs []byte) {
	if t.state != tunnelWaitReply || !tieBreakerLost(t.tieBreaker, theirs) {
		return
	}
	// 4.4.3: "the 'loser' MUST silently discard its tunnel". Row S10:
	// nothing is sent, so nothing is retained either.
	t.cfg.log.Info("l2tp: tie breaker lost, tunnel discarded", "tunnel", t.cfg.id)
	t.abort(now, failTunnelClosed)
}

// tieBreakerLost applies 4.4.3 to the tunnel whose SCCRQ carried
// ours, against the Tie Breaker of the peer's SCCRQ, nil when it
// carried none: "The lower value 'wins', and the 'loser' MUST
// silently discard its tunnel. In the case where a tie breaker is
// present on both sides, and the value is equal, both sides MUST
// discard their tunnels. If a tie breaker is received, and an
// outstanding SCCRQ had no tie breaker value, the initiator which
// included the Tie Breaker AVP 'wins'." Every SCCRQ of ours carries
// one, so a peer without one loses to us and the case of neither
// side does not arise (L2TP-51, L2TP-52).
func tieBreakerLost(ours, theirs []byte) bool {
	return theirs != nil && bytes.Compare(ours, theirs) >= 0
}

// tieBreakerWon says whether the peer's SCCRQ, which carried theirs
// (nil for none), is the winner of 4.4.3 against a tunnel of ours whose
// SCCRQ carried ours: the lower value, and never an equal one, on
// which "both sides MUST discard their tunnels". It is what decides
// row C8's "Re-queue SCCRQ for idle state": only the winner's SCCRQ is
// a tunnel its sender still wants.
func tieBreakerWon(theirs, ours []byte) bool {
	return theirs != nil && bytes.Compare(theirs, ours) < 0
}

// hello sends the keepalive of 5.5 and 6.5: "sending a HELLO if a
// period of time ... has passed without receiving any message" from
// the peer (L2TP-139). It carries the Message Type alone and Session
// ID 0 (6.5: "The Session ID in a HELLO message MUST be 0").
func (t *tunnel) hello(now time.Time) {
	t.helloAt = now.Add(t.cfg.profile.helloInterval)
	if t.send(now, 0, message{typ: msgHello}) {
		t.hellosSent++
		t.host.count("hellos-sent", 1)
	}
}

// clearNow is row C14: Admin Tunnel Close, Send StopCCN, Clean up.
// 5.7: the StopCCN alone ends every session, "it is not necessary to
// clear each session individually" (row S19). A tunnel still in its
// exchange is closed the same way (5.7: teardown "may be initiated by
// either" end; its StopCCN carries the Assigned Tunnel ID the peer
// knows us by, L2TP-60). It returns the sessions that ended.
func (t *tunnel) clearNow(now time.Time) int {
	n := len(t.calls)
	t.stopBy(now, resultTunnelCleared, failTunnelClosed, endedByClear)
	return n
}

// stop closes the tunnel from our side with a StopCCN (5.7: "a single
// StopCCN control message") and keeps it for the retention.
func (t *tunnel) stop(now time.Time, r result, why failure) {
	t.stopBy(now, r, why, tunnelEnders[why])
}

// stopBy is stop with what its established calls are said to have
// ended by: the operator's clear is, to the calls not yet established,
// the same closed tunnel as any other (failTunnelClosed), and only
// this tells it apart.
func (t *tunnel) stopBy(now time.Time, r result, why failure, by ender) {
	if t.state == tunnelStopped {
		return
	}
	t.end(why, callEnd{cause: journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE, by: by})
	// 6.4: Assigned Tunnel ID and Result Code "MUST be present". 4.4.3:
	// the id "MUST be the same as the Assigned Tunnel ID AVP first sent
	// to the receiving peer" (L2TP-60, L2TP-137).
	if t.send(now, 0, message{typ: msgStopCCN, avps: []avp{
		avpU16(attrAssignedTunnelID, t.localID),
		avpResult(r),
	}}) {
		t.retain(now)
	}
}

// stopCCN is row C16: Receive StopCCN, Clean up, in every state. 6.4:
// "all active sessions are implicitly cleared (without sending any
// explicit call control messages)" (L2TP-118). The channel sends the
// ZLB of 5.7.
func (t *tunnel) stopCCN(now time.Time, m message) {
	r, received := m.result()
	r.message = text([]byte(r.message))
	t.cfg.log.Info("l2tp: StopCCN received", "tunnel", t.cfg.id, "result", r.code, "error", r.err, "text", r.message)
	// Row R1: in the exchange the LNS enters its dead time and the
	// waiting sessions move on. Row R2: on an established tunnel
	// neither.
	why := failTunnelClosed
	if t.state == tunnelWaitReply {
		why = failStoppedInExchange
	}
	// The terminate cause of a session a StopCCN ended is
	// LOST_SERVICE (design, after table R).
	t.end(why, callEnd{cause: journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE, result: r, received: received, by: endedByStopCCN})
	t.retain(now)
}

// end takes the tunnel out of service once: its state, its calls'
// owners, the component.
func (t *tunnel) end(why failure, e callEnd) {
	if t.state == tunnelStopped {
		return
	}
	t.state = tunnelStopped
	t.why = why
	t.exchangeUntil, t.helloAt, t.idleAt = time.Time{}, time.Time{}, time.Time{}
	t.endCalls(why, e)
	t.host.count("tunnels-cleared", 1)
	t.host.tunnelEnded(t.cfg.id, why)
}

// retain starts the retention after a StopCCN, sent or received. 5.7:
// the receiver must "maintain enough control connection state to
// properly accept StopCCN retransmissions over at least a full
// retransmission cycle"; 5.8 and 7.1: the sender must let "the
// reliable delivery mechanism" run "for the full retransmission
// interval after the final message exchange" (L2TP-117, L2TP-128,
// L2TP-154). The cycle is the profile's with the established count,
// whichever state the tunnel stopped in, so a StopCCN we sent is
// retransmitted for exactly as long as the state is kept.
func (t *tunnel) retain(now time.Time) {
	t.ch.maxRetransmissions = int(t.cfg.profile.maxRetransmissions)
	t.retainUntil = now.Add(retransmissionCycle(t.cfg.profile))
}

// abort ends the tunnel with nothing sent and nothing retained: row
// S18 (exhaustion), row S10 (the tie breaker lost) and a failure of
// our own.
func (t *tunnel) abort(now time.Time, why failure) {
	t.end(why, callEnd{cause: journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE, by: tunnelEnders[why]})
	t.remove(now)
}

// remove is the end of a tunnel's state: the entity, the record (ADR
// 0070 point 2: "The deletion, after the retransmission cycle that
// follows a StopCCN") and the tunnel id, which stays out of use for
// one more cycle (L2TP-191: a peer may still hold it).
func (t *tunnel) remove(now time.Time) {
	t.gone = true
	t.host.deleteTunnel(t.cfg.id)
	t.erase()
	t.cfg.ids.release(t.localID, now.Add(retransmissionCycle(t.cfg.profile)))
}
