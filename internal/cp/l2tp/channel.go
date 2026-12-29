// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"encoding/binary"
	"slices"
	"time"
)

const (
	// How long an acknowledgement waits for a message to ride on
	// before it is sent as a ZLB. rfc2661 5.8 states no delay, so it
	// is a constant of the component and only bounds the wait for a
	// piggyback (design/l2tp.md "The control channel").
	zlbDelay = 100 * time.Millisecond

	// rfc2661 4.4.3, Receive Window Size: "If absent, the peer must
	// assume a Window Size of 4 for its transmit window."
	assumedPeerWindow = 4

	// Where Nr sits in a control header (rfc2661 3.1), for the one
	// field a retransmission rewrites.
	headerNrAt = 10
)

// channelState is the channel's part of the tunnel record (ADR 0070
// point 1): what a new leader needs to continue the tunnel. The queue
// is every message that has taken an Ns and is not acknowledged,
// oldest first, each from its L2TP header. It is the channel's own
// memory and is valid for the call it is handed to; a caller that
// keeps it copies it.
type channelState struct {
	ns, nr         uint16
	queue          [][]byte
	peerWindow     uint16
	resynchronised bool
}

// channelCounters is what the state tree shows per tunnel
// (design/l2tp.md "The tree", the tunnel's counters). sent and
// received count messages, which a ZLB is not (5.8: every control
// message takes a slot of the sequence space "except the ZLB"):
// sent is first transmissions, received is in-order deliveries.
type channelCounters struct {
	sent            uint64
	received        uint64
	retransmissions uint64
	duplicates      uint64
	outOfOrder      uint64
}

// channelConfig is what the owner gives a channel. transmit takes one
// datagram payload from the L2TP header, a copy the callee may keep.
// record writes the tunnel record with the state it is handed and the
// owner's own state of that moment; it is called before a message
// with a new Ns is transmitted and before anything that acknowledges
// a newly received message is (ADR 0070 point 2), and when it fails
// nothing is transmitted.
type channelConfig struct {
	transmit func([]byte)
	record   func(channelState) error
	// The tunnel's shared secret, empty when it has none (4.3).
	secret []byte
	// 5.8: the first retransmission interval and the cap on its
	// doubling, the profile's retransmission-interval and
	// retransmission-cap.
	interval    time.Duration
	intervalCap time.Duration
	// The count in force (design choice 1: retransmissions sent). The
	// owner writes it again when the tunnel establishes.
	maxRetransmissions int
	// The Receive Window Size we advertise (4.4.3): how far ahead of
	// the message expected the peer may have sent.
	window int
}

// channel is the reliable control channel of one tunnel, rfc2661 5.8
// and Appendix A. It belongs to the tunnel's goroutine (ADR 0070
// point 3) and so has no lock, no goroutine and no timer, and reads
// no clock: every entry point takes the instant, and next is when
// tick wants to be called. After every call of send, receive or tick
// the owner arms its one timer from next.
//
// A message takes its Ns when it is queued, not when the window lets
// it leave, so the record of ADR 0070 point 2 is written once per
// message, with the owner's state as it is when the owner sends.
type channel struct {
	channelConfig

	// The peer's Assigned Tunnel ID, zero until the owner has read it
	// (4.4.3, L2TP-59). The owner writes it.
	peerTunnelID uint16

	counters channelCounters

	// 5.8: ns is the next sequence number a message takes, nr the
	// next expected from the peer.
	ns, nr uint16
	// Every unacknowledged message, oldest first. The first inFlight
	// of them have been transmitted and the rest wait for the window.
	queue    [][]byte
	inFlight int
	// After a restore, how many messages at the front of the queue
	// the leader before this one may have transmitted. The peer may
	// acknowledge any of them before this process sends it again.
	restored int

	// Appendix A's variables, in messages. acks counts new
	// acknowledgements toward the next step of congestion avoidance.
	peerWindow int
	cwnd       int
	ssthresh   int
	acks       int

	// The retransmission timer of the front message: the interval
	// that runs now, the retransmissions it has had, when it expires.
	rto     time.Duration
	retries int
	rtoAt   time.Time
	// When the ZLB is due, zero while nothing is owed.
	ackAt time.Time
	// The in-order messages received since an acknowledgement last
	// left, on a message or as a ZLB. At the window we advertise the
	// peer has sent all it may and waits for that acknowledgement
	// (owe).
	unacked int
	// Set when the window has opened for a waiting message, which
	// leaves at the next tick and not inside receive: it carries the
	// current Nr, and the owner has not yet applied the effect of the
	// message receive is about to hand it (ADR 0070 point 2).
	wakeAt time.Time

	// Nr, or after a resynchronisation Ns, has moved since the record
	// was last written.
	dirty bool

	// 5.8: messages that came ahead of the one expected, by Ns, "queued
	// for in-order delivery when the missing messages are received". A
	// tunnel's messages arrive on several workers of a user plane, each
	// from its own queue of the card (ADR 0131), so what the peer sent
	// in order is often a few microseconds out of it here. Never more
	// than the window we advertise, never acknowledged while they wait,
	// and no part of the record: a new leader is sent them again.
	held map[uint16][]byte

	// ADR 0070 point 6: the right to one forward resynchronisation,
	// and whether any was ever used.
	resync         bool
	resynchronised bool
}

// newChannel is the channel of a tunnel that starts now. 5.8: "The
// message sequence number, Ns, begins at 0". Appendix A: "CWND is
// initialized to one packet, and SSHTRESH is initialized to the
// advertised window", which is the assumed one until setPeerWindow.
func newChannel(cfg channelConfig) *channel {
	return &channel{
		channelConfig: cfg,
		peerWindow:    assumedPeerWindow,
		cwnd:          1,
		ssthresh:      assumedPeerWindow,
		rto:           cfg.interval,
	}
}

// restoreChannel continues a tunnel from its record (ADR 0070 point
// 5) and grants the one forward resynchronisation of point 6. Nothing
// of the queue is in flight for this process: it leaves again, oldest
// first, under a fresh slow start when the owner sends its Hello.
func restoreChannel(cfg channelConfig, st channelState) *channel {
	c := newChannel(cfg)
	c.ns, c.nr, c.queue = st.ns, st.nr, st.queue
	c.restored = len(st.queue)
	c.setPeerWindow(st.peerWindow)
	c.resynchronised = st.resynchronised
	c.resync = true
	return c
}

// setPeerWindow takes the Receive Window Size of the peer's SCCRQ or
// SCCRP. Appendix A: SSTHRESH starts at the advertised window and
// "CWND is never allowed to exceed" it. The owner refuses a value of
// zero before it gets here (5.8: "A value of 0 ... is invalid").
func (c *channel) setPeerWindow(n uint16) {
	c.peerWindow = int(n)
	c.ssthresh = int(n)
	c.cwnd = min(c.cwnd, int(n))
}

// state is the channel's part of the tunnel record as it stands, for
// the record function and for a record the owner writes for its own
// reasons.
func (c *channel) state() channelState {
	return channelState{
		ns:             c.ns,
		nr:             c.nr,
		queue:          c.queue,
		peerWindow:     uint16(c.peerWindow),
		resynchronised: c.resynchronised,
	}
}

// next is the instant at which tick has work, zero when it has none.
func (c *channel) next() time.Time {
	var t time.Time
	for _, at := range [...]time.Time{c.rtoAt, c.ackAt, c.wakeAt} {
		if !at.IsZero() && (t.IsZero() || at.Before(t)) {
			t = at
		}
	}
	return t
}

// send queues a message for the peer, records it, and transmits it
// when the window allows. sessionID is the peer's Assigned Session
// ID, zero for a tunnel message and until it is known (3.1: the ids
// are the recipient's; L2TP-67). An error is a message the codec
// refuses to build or a record that could not be written; either way
// the message is not queued and has taken no Ns.
func (c *channel) send(now time.Time, sessionID uint16, m message) error {
	b, err := m.marshal(header{tunnelID: c.peerTunnelID, sessionID: sessionID, ns: c.ns, nr: c.nr}, c.secret)
	if err != nil {
		return err
	}
	// 5.8: "Each subsequent message is sent with the next increment
	// of the sequence number ... a free running counter represented
	// modulo 65536", which is what a uint16 does.
	c.queue = append(c.queue, b)
	c.ns++
	// ADR 0070 point 2: "The record with the new Ns and the queued
	// message, before the message is sent."
	if err := c.persist(); err != nil {
		c.queue = c.queue[:len(c.queue)-1]
		c.ns--
		return err
	}
	c.pump(now)
	return nil
}

// delivery is one message handed to the owner: the Session ID of its
// header, which is ours and names the call, and what the codec made
// of its AVPs.
type delivery struct {
	sessionID uint16
	m         message
	v         verdict
	r         result
}

// receive takes one datagram from the tunnel's peer, at the L2TP
// header. The owner hands it only what arrived from the tunnel's own
// peer address and port for the tunnel's own id: the channel cannot
// see the source, and the resynchronisation of ADR 0070 point 6
// trusts it. The second value says whether there is a message to
// process: 5.8 has the transport deliver "in order and without
// duplication to the upper level". A drop other than headerOK is a
// malformed header, discarded, for the owner to count (7.1).
func (c *channel) receive(now time.Time, b []byte) (delivery, bool, headerDrop) {
	h, body, drop := parseHeader(b)
	if drop != headerOK {
		return delivery{}, false, drop
	}

	// 5.8: the front of the queue "is held until a control message
	// arrives from the peer in which the Nr field indicates receipt
	// of this message", a ZLB's Nr included. n is how many messages
	// this Nr covers, counted from the oldest unacknowledged Ns. An
	// Nr behind that is an old one, and an Nr past what has been
	// transmitted acknowledges nothing we sent; neither moves the
	// queue. What the record held at a restore was transmitted by the
	// leader that wrote it, so the peer's Nr may cover it all before
	// this process has sent any of it again.
	n := int(h.nr - (c.ns - uint16(len(c.queue))))
	if n > max(c.inFlight, c.restored) {
		n = 0
	}

	// ADR 0070 point 6, an extension beyond rfc2661: from the first
	// message of the peer after a restore the tunnel moves forward
	// once, "our Ns to the peer's Nr when that is greater, dropping
	// from the queue what the peer has acknowledged, and our Nr to
	// the peer's Ns when that is greater". "The right ends with that
	// message" whether it moved anything or not.
	if c.resync {
		c.resync = false
		if !seqLE(h.nr, c.ns) {
			// Every queued message has an Ns below the peer's Nr.
			n = len(c.queue)
			c.ns = h.nr
			c.resynchronised, c.dirty = true, true
		}
		if !seqLE(h.ns, c.nr) {
			c.nr = h.ns
			c.resynchronised, c.dirty = true, true
		}
	}

	if n > 0 {
		c.acknowledged(n, now)
	}

	// 5.8: the ZLB takes no slot, and "Nr of the next message sent
	// is not be updated by the Ns of the ZLB". Its Nr is all it
	// carried, and a ZLB is never answered.
	if len(body) == 0 {
		return delivery{}, false, headerOK
	}

	if h.ns != c.nr {
		// 5.8: a number in "the range of the last received number
		// and the preceding 32767 values, inclusive" is "a duplicate
		// of a message already received and ignored from
		// processing", and "receipt of duplicate messages MUST be
		// acknowledged". Any other number is ahead of the one
		// expected: held for its turn when the peer's window lets it
		// be there, and discarded past it, "requiring a
		// retransmission by the peer". Acknowledged either way with
		// the current Nr (design, "The control channel"). Neither
		// moves Nr, so neither is recorded.
		switch ahead := int(h.ns - c.nr); {
		case seqLE(h.ns, c.nr-1), c.held[h.ns] != nil:
			c.counters.duplicates++
		case ahead < c.window:
			if c.held == nil {
				c.held = map[uint16][]byte{}
			}
			c.held[h.ns] = slices.Clone(b)
			fallthrough
		default:
			c.counters.outOfOrder++
		}
		c.owe(now)
		return delivery{}, false, headerOK
	}

	// 5.8: Nr is "the last Ns of a non-ZLB message received plus 1,
	// modulo 65536". The message has taken its slot whatever the
	// codec makes of it, so a message the owner answers with a
	// StopCCN or a CDN is acknowledged too (5.8: "A peer MUST NOT
	// withhold acknowledgment").
	c.nr++
	c.dirty = true
	c.counters.received++
	c.unacked++
	c.owe(now)
	m, v, r := parseMessage(body, c.secret)
	return delivery{sessionID: h.sessionID, m: m, v: v, r: r}, true, headerOK
}

// ready is the held message whose turn has come, for the owner to give
// back to receive, or false. The owner asks after each message until
// there is none: receive takes one message and delivers one.
func (c *channel) ready() ([]byte, bool) {
	b, ok := c.held[c.nr]
	delete(c.held, c.nr)
	return b, ok
}

// tick does what is due at now: the retransmission of the front
// message, the messages the window has opened for, the ZLB. It
// reports true when the interval after the last retransmission has
// expired (5.8: "the tunnel and all sessions within MUST be
// cleared", the owner's to do); the timer is then stopped until
// something is transmitted again. An error is the record's: nothing
// was transmitted and every deadline stands, so the owner decides
// how it goes on and must not simply arm its timer from next again.
func (c *channel) tick(now time.Time) (bool, error) {
	timeout := due(c.rtoAt, now)
	// 5.8: "If no peer response is detected after several
	// retransmissions". Design choice 1: the count is of
	// retransmissions sent, and the end is when the interval after
	// the last of them expires. ADR 0070 point 6: the right to
	// resynchronise ends with "one retransmission cycle" when no
	// message of the peer ended it.
	if timeout && c.retries >= c.maxRetransmissions {
		c.rtoAt = time.Time{}
		c.resync = false
		return true, nil
	}
	// ADR 0070 point 2: "The new Nr and the message's effect, before
	// its acknowledgement is sent, piggybacked or ZLB". Everything
	// below carries the current Nr. When Nr has not moved this is no
	// call: a retransmission and a ZLB write nothing.
	if c.dirty {
		if err := c.persist(); err != nil {
			return false, err
		}
	}
	if timeout {
		// Appendix A: "When congestion occurs (indicated by the
		// triggering of a retransmission) one half of the CWND is
		// saved in SSTHRESH, and CWND is set to one. The sender then
		// reenters the slow start phase."
		c.ssthresh = c.cwnd / 2
		c.cwnd = 1
		c.acks = 0
		// 5.8: "Each subsequent retransmission of a message MUST
		// employ an exponential backoff interval", up to the cap an
		// implementation "MAY place" on it.
		c.retries++
		c.rto = min(c.rto*2, c.intervalCap)
		c.rtoAt = now.Add(c.rto)
		c.counters.retransmissions++
		c.emit(c.queue[0])
	}
	c.pump(now)
	if due(c.ackAt, now) {
		// 5.8: the ZLB carries the Ns the next message will take and
		// does not take it (Appendix B.1).
		c.ackAt = time.Time{}
		c.unacked = 0
		c.transmit(header{tunnelID: c.peerTunnelID, ns: c.ns, nr: c.nr}.marshal(nil))
	}
	return false, nil
}

// acknowledged takes the n oldest messages off the queue.
func (c *channel) acknowledged(n int, now time.Time) {
	c.queue = c.queue[n:]
	// More than was in flight only after a restore, where the peer's
	// Nr covers messages this process never transmitted.
	c.inFlight = max(c.inFlight-n, 0)
	c.restored = max(c.restored-n, 0)

	// Appendix A: "Slow start is used while CWND is less than
	// SSHTRESH", where "CWND is increased by one packet each time an
	// ACK (explicit ZLB or piggybacked) is received". In congestion
	// avoidance "CWND is increased by one packet after CWND new ACKs
	// have been received". Either way "any increase will be limited
	// by the Receive Window Size".
	if c.cwnd < c.ssthresh {
		c.cwnd++
	} else if c.acks++; c.acks >= c.cwnd {
		c.cwnd++
		c.acks = 0
	}
	c.cwnd = min(c.cwnd, c.peerWindow)

	// The timer and the count are the front message's (5.8), and the
	// front is a new message now.
	c.retries = 0
	c.rto = c.interval
	c.rtoAt = time.Time{}
	if c.inFlight > 0 {
		c.rtoAt = now.Add(c.rto)
	}
	if len(c.queue) > c.inFlight {
		c.wakeAt = now
	}
}

// pump transmits what waits while the window has room. 5.8: with a
// Receive Window Size of N the sender "is now allowed to have up to N
// outstanding control messages. Once N have been sent, it must wait".
// The congestion window is never above the peer's, so it is the one
// bound.
func (c *channel) pump(now time.Time) {
	c.wakeAt = time.Time{}
	for c.inFlight < len(c.queue) && c.inFlight < c.cwnd {
		c.emit(c.queue[c.inFlight])
		c.counters.sent++
		c.inFlight++
	}
	if c.rtoAt.IsZero() && c.inFlight > 0 {
		c.rtoAt = now.Add(c.rto)
	}
}

// emit transmits a queued message. 5.8: "The retransmitted message
// contains the same Ns value, but the Nr value MUST be updated with
// the sequence number of the next expected message", and a message
// that waited for the window is no different. Carrying the current
// Nr, it is the acknowledgement of whatever was owed one.
func (c *channel) emit(b []byte) {
	binary.BigEndian.PutUint16(b[headerNrAt:], c.nr)
	c.ackAt = time.Time{}
	c.unacked = 0
	// A copy: the queue's own bytes are written again at the next
	// retransmission, after the owner's inject may have kept these.
	c.transmit(slices.Clone(b))
}

// owe starts the wait for something to carry the acknowledgement of
// a message just received, unless an earlier message already did.
// 5.8: the acknowledgement is "piggybacked on a message in queue, or
// explicitly via a ZLB ACK".
//
// The wait ends at once when the peer cannot send: 5.8, "Once N have
// been sent, it must wait for an acknowledgment that advances the
// window before sending new control messages", N being the Receive
// Window Size we advertised. A window of messages we have nothing to
// say to (a LAC's ICCNs) waited zlbDelay with the peer's window shut,
// which paced a tunnel to one window every 100 ms (osvbng #964). A
// peer still in its slow start is stopped by fewer than N, which this
// channel cannot see, and its acknowledgement waits for a piggyback
// as before.
func (c *channel) owe(now time.Time) {
	if c.window > 0 && c.unacked >= c.window {
		c.ackAt = now
		return
	}
	if c.ackAt.IsZero() {
		c.ackAt = now.Add(zlbDelay)
	}
}

func (c *channel) persist() error {
	if err := c.record(c.state()); err != nil {
		return err
	}
	c.dirty = false
	return nil
}

// seqLE is 5.8's ordering: a is "less than or equal to" b "if its
// value lies in the range of [b] and the preceding 32767 values,
// inclusive".
func seqLE(a, b uint16) bool {
	return b-a <= 32767
}

func due(at, now time.Time) bool {
	return !at.IsZero() && !now.Before(at)
}
