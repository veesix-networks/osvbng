// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"
)

// ourTunnelID is the Tunnel ID the peer model writes in what it
// sends: ours, as the recipient's (rfc2661 3.1).
const ourTunnelID = 7

// helloAVPs is the AVP section of a HELLO as a peer sends it, built
// from rfc2661's numbers and not with the code under test: one
// Message Type AVP (4.4.1), M set, Length 8, Vendor ID 0, Attribute
// Type 0, value 6 (3.2: HELLO).
var helloAVPs = []byte{0x80, 0x08, 0x00, 0x00, 0x00, 0x00, 0x00, 0x06}

// rig is a channel with the owner's side of it: a clock moved by
// hand, what was transmitted, what was recorded, and one log of both
// in the order they happened.
type rig struct {
	t         *testing.T
	c         *channel
	start     time.Time
	now       time.Time
	sent      []header
	zlb       []bool
	records   []channelState
	log       []string
	recordErr error
}

func (r *rig) config() channelConfig {
	return channelConfig{
		transmit: func(b []byte) {
			h, body, drop := parseHeader(b)
			if drop != headerOK {
				r.t.Fatalf("the channel transmitted a malformed header: %s", drop)
			}
			r.sent = append(r.sent, h)
			r.zlb = append(r.zlb, len(body) == 0)
			r.log = append(r.log, fmt.Sprintf("transmit ns=%d nr=%d zlb=%t", h.ns, h.nr, len(body) == 0))
		},
		record: func(st channelState) error {
			if r.recordErr != nil {
				return r.recordErr
			}
			st.queue = slices.Clone(st.queue)
			r.records = append(r.records, st)
			r.log = append(r.log, fmt.Sprintf("record ns=%d nr=%d queue=%d", st.ns, st.nr, len(st.queue)))
			return nil
		},
		// The profile's defaults (5.8's recommended values).
		interval:           time.Second,
		intervalCap:        16 * time.Second,
		maxRetransmissions: 5,
	}
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{t: t, start: time.Unix(1_000_000, 0)}
	r.now = r.start
	r.c = newChannel(r.config())
	return r
}

func restoredRig(t *testing.T, st channelState) *rig {
	t.Helper()
	r := &rig{t: t, start: time.Unix(1_000_000, 0)}
	r.now = r.start
	r.c = restoreChannel(r.config(), st)
	return r
}

// hello sends one message of ours; the channel does not care which.
func (r *rig) hello() {
	r.t.Helper()
	if err := r.c.send(r.now, 0, message{typ: msgHello}); err != nil {
		r.t.Fatalf("send: %v", err)
	}
}

// tick runs the channel at the rig's instant, as the owner's timer
// would, and reports exhaustion.
func (r *rig) tick() bool {
	r.t.Helper()
	exhausted, err := r.c.tick(r.now)
	if err != nil {
		r.t.Fatalf("tick: %v", err)
	}
	return exhausted
}

// settle does what the owner does after every call: it runs the
// channel while its next instant is not in the future.
func (r *rig) settle() {
	r.t.Helper()
	for due(r.c.next(), r.now) {
		if r.tick() {
			r.t.Fatalf("unexpected exhaustion at %v", r.now.Sub(r.start))
		}
	}
}

// to moves the clock to an offset from the start and settles.
func (r *rig) to(d time.Duration) {
	r.t.Helper()
	r.now = r.start.Add(d)
	r.settle()
}

// peer hands the channel one message of the peer with the given Ns
// and Nr, a HELLO, and settles.
func (r *rig) peer(ns, nr uint16) (delivery, bool) {
	r.t.Helper()
	d, ok, drop := r.c.receive(r.now, header{tunnelID: ourTunnelID, ns: ns, nr: nr}.marshal(helloAVPs))
	if drop != headerOK {
		r.t.Fatalf("the peer model's message was dropped: %s", drop)
	}
	r.settle()
	return d, ok
}

// peerZLB hands the channel a ZLB of the peer and settles.
func (r *rig) peerZLB(ns, nr uint16) {
	r.t.Helper()
	_, ok, drop := r.c.receive(r.now, header{tunnelID: ourTunnelID, ns: ns, nr: nr}.marshal(nil))
	if ok || drop != headerOK {
		r.t.Fatalf("a ZLB was delivered (%t) or dropped (%q)", ok, drop)
	}
	r.settle()
}

// take returns what was transmitted since the last take.
func (r *rig) take() []header {
	s := r.sent
	r.sent, r.zlb = nil, nil
	return s
}

// takeOne is take for a step that must transmit exactly one thing.
func (r *rig) takeOne(what string, zlb bool) header {
	r.t.Helper()
	if len(r.sent) != 1 || r.zlb[0] != zlb {
		r.t.Fatalf("%s: transmitted %v (zlb %v), want one with zlb=%t", what, r.sent, r.zlb, zlb)
	}
	return r.take()[0]
}

func (r *rig) wantNothing(what string) {
	r.t.Helper()
	if len(r.sent) != 0 {
		r.t.Fatalf("%s: transmitted %v, want nothing", what, r.sent)
	}
}

func wantSeq(t *testing.T, what string, h header, ns, nr uint16) {
	t.Helper()
	if h.ns != ns || h.nr != nr {
		t.Fatalf("%s: Ns %d Nr %d, want Ns %d Nr %d", what, h.ns, h.nr, ns, nr)
	}
}

// L2TP-1 (rfc2661 3.0), L2TP-125 (5.8): a message is held and
// retransmitted until an Nr covers it, and not after.
func TestAControlMessageIsRetransmittedUntilAcknowledged(t *testing.T) {
	r := newRig(t)
	r.hello()
	wantSeq(t, "first transmission", r.takeOne("send", false), 0, 0)

	r.to(999 * time.Millisecond)
	r.wantNothing("before the interval")
	r.to(1 * time.Second)
	wantSeq(t, "first retransmission", r.takeOne("1 s", false), 0, 0)
	r.to(3 * time.Second)
	wantSeq(t, "second retransmission", r.takeOne("3 s", false), 0, 0)

	r.peerZLB(0, 1)
	if !r.c.next().IsZero() {
		t.Fatalf("a timer still runs after the acknowledgement: %v", r.c.next())
	}
	r.to(time.Hour)
	r.wantNothing("after the acknowledgement")
	if got := r.c.counters; got.sent != 1 || got.retransmissions != 2 {
		t.Fatalf("counters %+v, want 1 sent and 2 retransmissions", got)
	}
}

// exhaust sends one message to a peer that never answers and returns
// the interval before each retransmission and the one before the
// channel gives up, driving the clock from next as the owner does.
func exhaust(t *testing.T, r *rig) (gaps []time.Duration, end time.Duration) {
	t.Helper()
	r.hello()
	r.take()
	last := r.now
	for {
		r.now = r.c.next()
		if r.now.IsZero() {
			t.Fatal("no timer runs with a message unacknowledged")
		}
		if r.tick() {
			return gaps, r.now.Sub(last)
		}
		wantSeq(t, "retransmission", r.takeOne("retransmission", false), 0, 0)
		gaps = append(gaps, r.now.Sub(last))
		last = r.now
	}
}

func seconds(n ...int) []time.Duration {
	var d []time.Duration
	for _, s := range n {
		d = append(d, time.Duration(s)*time.Second)
	}
	return d
}

// defaultCycle is design choice 1 with the defaults: five
// retransmissions after 1, 2, 4, 8 and 16 s and the end 16 s after
// the fifth, 47 s in all.
func defaultCycle(t *testing.T) {
	r := newRig(t)
	gaps, end := exhaust(t, r)
	if !slices.Equal(gaps, seconds(1, 2, 4, 8, 16)) || end != 16*time.Second {
		t.Fatalf("retransmissions after %v and the end %v later, want 1 2 4 8 16 s and 16 s", gaps, end)
	}
	if got := r.now.Sub(r.start); got != 47*time.Second {
		t.Fatalf("the tunnel is cleared after %v, want 47 s", got)
	}
	if r.c.counters.retransmissions != 5 {
		t.Fatalf("%d retransmissions counted, want 5", r.c.counters.retransmissions)
	}
	if !r.c.next().IsZero() {
		t.Fatal("the retransmission timer still runs after the channel gave up")
	}
}

// L2TP-1, L2TP-127 (5.8).
func TestTheTunnelIsClearedAfterTheLastRetransmissionInterval(t *testing.T) {
	defaultCycle(t)
}

// L2TP-127 (5.8), design choice 1.
func TestTheTunnelIsClearedWhenTheIntervalAfterTheNthRetransmissionExpires(t *testing.T) {
	defaultCycle(t)
}

// L2TP-126 (5.8): the interval doubles and stops at the cap, here
// the lowest a profile may hold.
func TestTheBackoffDoublesToTheCap(t *testing.T) {
	r := newRig(t)
	r.c.intervalCap = 8 * time.Second
	gaps, end := exhaust(t, r)
	if !slices.Equal(gaps, seconds(1, 2, 4, 8, 8)) || end != 8*time.Second {
		t.Fatalf("retransmissions after %v and the end %v later, want 1 2 4 8 8 s and 8 s", gaps, end)
	}
}

// L2TP-127, ADR 0076 point 5: the count in force is the owner's
// value, 7 s for a count of 2, and the switch the owner makes when
// the tunnel establishes applies to the cycle that is running.
func TestTheTwoRetransmissionCountsAreReadFromTheProfile(t *testing.T) {
	r := newRig(t)
	r.c.maxRetransmissions = 2
	gaps, end := exhaust(t, r)
	if !slices.Equal(gaps, seconds(1, 2)) || end != 4*time.Second {
		t.Fatalf("a count of 2: retransmissions after %v and the end %v later, want 1 2 s and 4 s", gaps, end)
	}

	r = newRig(t)
	r.c.maxRetransmissions = 2
	r.hello()
	r.to(1 * time.Second)
	r.to(3 * time.Second)
	r.c.maxRetransmissions = 5
	r.to(7 * time.Second)
	if got := r.c.counters.retransmissions; got != 3 {
		t.Fatalf("%d retransmissions at 7 s after the switch to 5, want 3", got)
	}

	r = newRig(t)
	r.c.maxRetransmissions = 0
	if gaps, end := exhaust(t, r); len(gaps) != 0 || end != time.Second {
		t.Fatalf("a count of 0: %v retransmissions and the end after %v, want none and 1 s", gaps, end)
	}
}

// wraps runs both numbers once round the sequence space: 65537
// messages each way, in lock step.
func wraps(t *testing.T) {
	r := newRig(t)
	for i := 0; i <= 65536; i++ {
		want := uint16(i)
		r.hello()
		h := r.takeOne("our message", false)
		wantSeq(t, fmt.Sprintf("our message %d", i), h, want, want)
		if _, ok := r.peer(want, want+1); !ok {
			t.Fatalf("the peer's message %d was not delivered", i)
		}
	}
	if st := r.c.state(); st.ns != 1 || st.nr != 1 {
		t.Fatalf("after 65537 messages each way Ns %d Nr %d, want 1 and 1", st.ns, st.nr)
	}
}

// L2TP-2, L2TP-15, L2TP-16 (3.0, 3.1).
func TestNsAndNrAdvanceModulo65536FromZero(t *testing.T) {
	wraps(t)
}

// L2TP-119 (5.8).
func TestNsStartsAtZeroAndWrapsAt65536(t *testing.T) {
	wraps(t)
}

// L2TP-2, L2TP-15, L2TP-16, ADR 0070 point 2: the record holds the
// new Ns and the queued message before the message leaves and the new
// Nr before anything that acknowledges it leaves; what moves neither
// number writes nothing; a record that fails transmits nothing.
func TestNsAndNrAreRecordedBeforeTheMessageLeaves(t *testing.T) {
	r := newRig(t)
	r.hello()
	if want := []string{"record ns=1 nr=0 queue=1", "transmit ns=0 nr=0 zlb=false"}; !slices.Equal(r.log, want) {
		t.Fatalf("a send: %q, want %q", r.log, want)
	}
	if h, _, _ := parseHeader(r.records[0].queue[0]); h.ns != 0 {
		t.Fatalf("the recorded queue holds Ns %d, want the message as sent, Ns 0", h.ns)
	}

	// A retransmission writes nothing.
	r.log = nil
	r.to(1 * time.Second)
	if want := []string{"transmit ns=0 nr=0 zlb=false"}; !slices.Equal(r.log, want) {
		t.Fatalf("a retransmission: %q, want %q", r.log, want)
	}

	// The peer's message acknowledges ours and moves Nr: the record
	// first, then the ZLB.
	r.log = nil
	r.peer(0, 1)
	r.to(1100 * time.Millisecond)
	if want := []string{"record ns=1 nr=1 queue=0", "transmit ns=1 nr=1 zlb=true"}; !slices.Equal(r.log, want) {
		t.Fatalf("an acknowledgement by ZLB: %q, want %q", r.log, want)
	}

	// Piggybacked: one record holds the new Nr and the new Ns.
	r.log = nil
	r.peer(1, 1)
	r.hello()
	if want := []string{"record ns=2 nr=2 queue=1", "transmit ns=1 nr=2 zlb=false"}; !slices.Equal(r.log, want) {
		t.Fatalf("an acknowledgement on a message: %q, want %q", r.log, want)
	}

	// A duplicate, a message ahead and a ZLB, and the ZLB that
	// answers the first two, write nothing.
	r.log = nil
	r.peer(1, 1)
	r.peer(9, 1)
	r.peerZLB(2, 2)
	r.to(2 * time.Second)
	if want := []string{"transmit ns=2 nr=2 zlb=true"}; !slices.Equal(r.log, want) {
		t.Fatalf("a duplicate, a message ahead and a ZLB: %q, want %q", r.log, want)
	}

	// A record that cannot be written: the message is not sent and
	// takes no Ns.
	r.log = nil
	r.recordErr = errors.New("journal closed")
	if err := r.c.send(r.now, 0, message{typ: msgHello}); !errors.Is(err, r.recordErr) {
		t.Fatalf("send with a failing record: %v", err)
	}
	if st := r.c.state(); st.ns != 2 || len(st.queue) != 0 || len(r.log) != 0 {
		t.Fatalf("after the failed send Ns %d, %d queued, log %q; want 2, 0 and nothing", st.ns, len(st.queue), r.log)
	}

	// And an acknowledgement is not sent while its Nr cannot be
	// recorded; it goes when the record can be written.
	if _, ok := r.peer(2, 2); !ok {
		t.Fatal("the peer's message was not delivered")
	}
	r.now = r.now.Add(zlbDelay)
	if _, err := r.c.tick(r.now); !errors.Is(err, r.recordErr) {
		t.Fatalf("tick with a failing record: %v", err)
	}
	if len(r.log) != 0 || r.c.next().After(r.now) {
		t.Fatalf("after the failed tick: log %q, next %v; want nothing sent and the deadline standing", r.log, r.c.next())
	}
	r.recordErr = nil
	r.settle()
	if want := []string{"record ns=2 nr=3 queue=0", "transmit ns=2 nr=3 zlb=true"}; !slices.Equal(r.log, want) {
		t.Fatalf("once the record can be written: %q, want %q", r.log, want)
	}
}

// A message the codec refuses to build is not queued (avp.go's
// marshal: a 4.4 AVP outside its lengths).
func TestAMessageThatCannotBeBuiltTakesNoNs(t *testing.T) {
	r := newRig(t)
	bad := message{typ: msgSCCRQ, avps: []avp{{typ: attrProtocolVersion, m: true, value: []byte{1}}}}
	if err := r.c.send(r.now, 0, bad); err == nil {
		t.Fatal("a Protocol Version AVP of one octet was sent")
	}
	if st := r.c.state(); st.ns != 0 || len(st.queue) != 0 || len(r.log) != 0 {
		t.Fatalf("Ns %d, %d queued, log %q; want nothing", st.ns, len(st.queue), r.log)
	}
}

// zlbWhenNothingQueued: the acknowledgement of a received message is
// a ZLB 100 ms after it when nothing was queued for the peer, and
// rides on a message queued inside that time, with no ZLB after it.
func zlbWhenNothingQueued(t *testing.T) {
	r := newRig(t)
	if _, ok := r.peer(0, 0); !ok {
		t.Fatal("the peer's first message was not delivered")
	}
	r.to(zlbDelay - time.Millisecond)
	r.wantNothing("inside the delay")
	r.to(zlbDelay)
	wantSeq(t, "the ZLB", r.takeOne("at the delay", true), 0, 1)
	r.to(time.Hour)
	r.wantNothing("after the ZLB")

	// A second message inside the delay of the first does not move
	// the instant: the ZLB answers both, 100 ms after the first.
	r.peer(1, 0)
	r.to(time.Hour + 60*time.Millisecond)
	r.peer(2, 0)
	r.to(time.Hour + zlbDelay)
	wantSeq(t, "one ZLB for two messages", r.takeOne("two messages", true), 0, 3)

	r.peer(3, 0)
	r.to(time.Hour + zlbDelay + 50*time.Millisecond)
	r.hello()
	wantSeq(t, "the message that carries the acknowledgement", r.takeOne("piggyback", false), 0, 4)
	r.peerZLB(4, 1)
	r.to(2 * time.Hour)
	r.wantNothing("after a piggybacked acknowledgement")
}

// L2TP-97 (5.1).
func TestAZlbIsSentOnlyWhenNothingIsQueued(t *testing.T) {
	zlbWhenNothingQueued(t)
}

// L2TP-101 (5.2).
func TestAZlbIsSentWhenNothingIsQueued(t *testing.T) {
	zlbWhenNothingQueued(t)
}

// L2TP-107 (5.4), L2TP-119 (5.8): the numbers are a tunnel's own.
func TestEachTunnelHasItsOwnNsAndNr(t *testing.T) {
	a, b := newRig(t), newRig(t)
	for i := range uint16(3) {
		a.hello()
		a.peerZLB(0, i+1)
		a.peer(i, i+1)
	}
	b.hello()
	wantSeq(t, "the second tunnel's first message", b.takeOne("b", false), 0, 0)
	a.hello()
	a.take()
	if sa, sb := a.c.state(), b.c.state(); sa.ns != 4 || sa.nr != 3 || sb.ns != 1 || sb.nr != 0 {
		t.Fatalf("tunnel a Ns %d Nr %d, tunnel b Ns %d Nr %d; want 4 3 and 1 0", sa.ns, sa.nr, sb.ns, sb.nr)
	}
}

// L2TP-122 (5.8): a ZLB takes no slot, sent or received.
func TestAZlbTakesNoSequenceNumber(t *testing.T) {
	r := newRig(t)
	r.peer(0, 0)
	r.to(zlbDelay)
	wantSeq(t, "our ZLB", r.takeOne("ZLB", true), 0, 1)
	r.hello()
	wantSeq(t, "the message after our ZLB", r.takeOne("message", false), 0, 1)

	// The peer's ZLB carries the Ns its next message will take; that
	// message is then in order.
	r.peerZLB(1, 1)
	if st := r.c.state(); st.nr != 1 {
		t.Fatalf("a received ZLB moved Nr to %d", st.nr)
	}
	if _, ok := r.peer(1, 1); !ok {
		t.Fatal("the message after the peer's ZLB, with the ZLB's Ns, was not delivered")
	}
	if got := r.c.counters; got.sent != 1 || got.received != 2 {
		t.Fatalf("counters %+v: a ZLB was counted as a message", got)
	}
}

// L2TP-123 (5.8).
func TestNrIsTheNextExpectedAndAZlbsNrFlushesTheQueue(t *testing.T) {
	r := newRig(t)
	r.peer(0, 0)
	r.peer(1, 0)
	r.hello()
	wantSeq(t, "Nr after Ns 0 and 1", r.takeOne("message", false), 0, 2)

	r.peerZLB(2, 1)
	st := r.c.state()
	if len(st.queue) != 0 {
		t.Fatalf("%d messages queued after a ZLB whose Nr covers them", len(st.queue))
	}
	if st.nr != 2 {
		t.Fatalf("the ZLB's Ns moved Nr to %d, want 2", st.nr)
	}
	// An Nr behind the queue and one past what was sent move nothing.
	r.hello()
	r.take()
	r.peerZLB(2, 1)
	r.peerZLB(2, 3)
	if st := r.c.state(); len(st.queue) != 1 {
		t.Fatalf("%d queued after an old Nr and an Nr for a message never sent, want 1", len(st.queue))
	}
}

// received16 is a channel whose last received number is 15, 5.8's
// own example.
func received16(t *testing.T) *rig {
	t.Helper()
	r := newRig(t)
	for ns := range uint16(16) {
		if _, ok := r.peer(ns, 0); !ok {
			t.Fatalf("Ns %d was not delivered", ns)
		}
	}
	r.to(zlbDelay)
	r.take()
	return r
}

// L2TP-120 (5.8): "if the last received sequence number was 15, then
// messages with sequence numbers 0 through 15, as well as 32784
// through 65535, would be considered less than or equal".
func TestTheDuplicateWindowIsThePreceding32767Values(t *testing.T) {
	r := received16(t)
	for i, ns := range []uint16{0, 15, 32784, 65535} {
		if _, ok := r.peer(ns, 0); ok {
			t.Fatalf("Ns %d was delivered with 15 the last received", ns)
		}
		if got := r.c.counters; got.duplicates != uint64(i+1) || got.outOfOrder != 0 {
			t.Fatalf("Ns %d: counters %+v, want a duplicate", ns, got)
		}
	}
	for i, ns := range []uint16{17, 32783} {
		if _, ok := r.peer(ns, 0); ok {
			t.Fatalf("Ns %d was delivered with 16 expected", ns)
		}
		if got := r.c.counters; got.duplicates != 4 || got.outOfOrder != uint64(i+1) {
			t.Fatalf("Ns %d: counters %+v, want a message ahead of the one expected", ns, got)
		}
	}
	if _, ok := r.peer(16, 0); !ok {
		t.Fatal("Ns 16 was not delivered with 15 the last received")
	}
}

// L2TP-121 (5.8): a duplicate is not processed and is acknowledged,
// by a ZLB or by a message in queue.
func TestADuplicateIsDiscardedAndAcknowledged(t *testing.T) {
	r := received16(t)
	if _, ok := r.peer(15, 0); ok {
		t.Fatal("a duplicate was delivered")
	}
	r.to(2 * zlbDelay)
	wantSeq(t, "the ZLB that answers a duplicate", r.takeOne("ZLB", true), 0, 16)

	r.peer(15, 0)
	r.hello()
	wantSeq(t, "the message that answers a duplicate", r.takeOne("message", false), 0, 16)
	r.peerZLB(16, 1)
	r.to(time.Hour)
	r.wantNothing("after the piggybacked acknowledgement")
	if st := r.c.state(); st.nr != 16 {
		t.Fatalf("duplicates moved Nr to %d", st.nr)
	}
}

// L2TP-194, Appendix B.1 and B.2 with their numbers, this end the
// LNS: the ZLB carries the Ns our next message will take and the
// current Nr, a duplicate is answered with a ZLB, and our lost reply
// is retransmitted on its own timer with its original Ns.
func TestAZlbCarriesTheCurrentNsAndNr(t *testing.T) {
	r := newRig(t)
	// B.1: SCCRQ Nr 0 Ns 0; SCCRP Nr 1 Ns 0; SCCCN Nr 1 Ns 1; ZLB
	// Nr 2 Ns 1.
	r.peer(0, 0)
	r.hello()
	wantSeq(t, "B.1 SCCRP", r.takeOne("SCCRP", false), 0, 1)
	r.peer(1, 1)
	r.to(zlbDelay)
	wantSeq(t, "B.1 ZLB", r.takeOne("ZLB", true), 1, 2)

	// B.2: ICRQ Nr 1 Ns 2; our ICRP Nr 3 Ns 1 is lost.
	r.to(10 * time.Second)
	r.peer(2, 1)
	r.hello()
	wantSeq(t, "B.2 ICRP", r.takeOne("ICRP", false), 1, 3)
	// The LAC's timer fires first: the ICRQ again, answered with a
	// ZLB Nr 3 Ns 2.
	r.to(10*time.Second + 800*time.Millisecond)
	if _, ok := r.peer(2, 1); ok {
		t.Fatal("the retransmitted ICRQ was delivered a second time")
	}
	r.to(10*time.Second + 900*time.Millisecond)
	wantSeq(t, "B.2 ZLB for the duplicate", r.takeOne("ZLB", true), 2, 3)
	// Our timer fires: the ICRP, Nr 3 Ns 1.
	r.to(11 * time.Second)
	wantSeq(t, "B.2 ICRP retransmitted", r.takeOne("ICRP again", false), 1, 3)
	// ICCN Nr 2 Ns 3; ZLB Nr 4 Ns 2.
	r.peer(3, 2)
	r.to(11*time.Second + zlbDelay)
	wantSeq(t, "B.2 last ZLB", r.takeOne("ZLB", true), 2, 4)
}

// L2TP-124 (5.8): a message ahead of the one expected and past the
// window we advertise is discarded and acknowledged with the current Nr.
func TestAnOutOfOrderMessageIsDiscardedAndAcknowledged(t *testing.T) {
	r := newRig(t)
	r.peer(0, 0)
	r.to(zlbDelay)
	r.take()
	records := len(r.records)

	if _, ok := r.peer(2, 0); ok {
		t.Fatal("Ns 2 was delivered with 1 expected")
	}
	r.to(2 * zlbDelay)
	wantSeq(t, "the ZLB that answers it", r.takeOne("ZLB", true), 0, 1)
	if len(r.records) != records {
		t.Fatal("a discarded message wrote the record")
	}
	if r.c.counters.outOfOrder != 1 {
		t.Fatalf("out of order counted %d, want 1", r.c.counters.outOfOrder)
	}
}

// L2TP-124 (5.8): what reaches the owner is each message once, in
// the order of its Ns, whatever order and number of copies arrive,
// with the session id of its header and the codec's verdict.
func TestMessagesAreDeliveredInOrderAndOnce(t *testing.T) {
	r := newRig(t)
	var delivered []uint16
	for _, ns := range []uint16{1, 0, 0, 2, 1, 1, 3, 2, 5, 3, 4, 4, 5, 5} {
		if _, ok := r.peer(ns, 0); ok {
			delivered = append(delivered, ns)
		}
	}
	// The peer retransmits what was discarded ahead of its turn.
	if want := []uint16{0, 1, 2, 3, 4, 5}; !slices.Equal(delivered, want) {
		t.Fatalf("delivered %v, want %v", delivered, want)
	}

	// A HELLO for session 9 of ours is delivered as the codec read
	// it.
	d, ok, _ := r.c.receive(r.now, header{tunnelID: ourTunnelID, sessionID: 9, ns: 6}.marshal(helloAVPs))
	if !ok || d.sessionID != 9 || d.m.typ != msgHello || d.v != verdictAccept {
		t.Fatalf("delivery %+v ok=%t, want an accepted HELLO for session 9", d, ok)
	}
	// A message the codec ends the tunnel for has still taken its
	// slot: it is delivered with the verdict and acknowledged. Here
	// the first AVP is not the Message Type (4.4.1): Attribute Type 7
	// with an empty value.
	bad := []byte{0x80, 0x06, 0x00, 0x00, 0x00, 0x07}
	d, ok, _ = r.c.receive(r.now, header{tunnelID: ourTunnelID, ns: 7}.marshal(bad))
	if !ok || d.v != verdictEnd || d.r != resultMissingAvp(attrMessageType) {
		t.Fatalf("delivery %+v ok=%t, want verdictEnd for a missing Message Type", d, ok)
	}
	if st := r.c.state(); st.nr != 8 {
		t.Fatalf("Nr %d, want 8", st.nr)
	}

	// A datagram that is no control message is dropped with the
	// codec's reason and moves nothing.
	if _, ok, drop := r.c.receive(r.now, []byte{0xc8, 0x02}); ok || drop != dropShort {
		t.Fatalf("a two octet datagram: ok=%t drop=%q, want dropShort", ok, drop)
	}
}

// L2TP-125 (5.8): "The retransmitted message contains the same Ns
// value, but the Nr value MUST be updated".
func TestARetransmissionKeepsItsNsAndCarriesTheCurrentNr(t *testing.T) {
	r := newRig(t)
	r.c.peerTunnelID = 300
	if err := r.c.send(r.now, 21, message{typ: msgHello}); err != nil {
		t.Fatal(err)
	}
	first := r.takeOne("send", false)
	wantSeq(t, "first transmission", first, 0, 0)
	if first.tunnelID != 300 || first.sessionID != 21 {
		t.Fatalf("header ids %d and %d, want the peer's tunnel id 300 and session id 21", first.tunnelID, first.sessionID)
	}

	// Two messages of the peer arrive that do not acknowledge ours.
	r.to(500 * time.Millisecond)
	r.peer(0, 0)
	r.peer(1, 0)
	r.to(1 * time.Second)
	again := r.takeOne("retransmission", false)
	wantSeq(t, "retransmission", again, 0, 2)
	if again.tunnelID != 300 || again.sessionID != 21 {
		t.Fatalf("the retransmission's ids %d and %d changed", again.tunnelID, again.sessionID)
	}
	// It carried the acknowledgement, so no ZLB follows.
	r.to(2 * time.Second)
	r.wantNothing("after a retransmission that carried the acknowledgement")
	r.to(3 * time.Second)
	wantSeq(t, "second retransmission", r.takeOne("3 s", false), 0, 2)
}

// grow acknowledges messages in lock step until the congestion window
// is n.
func grow(t *testing.T, r *rig, n int) {
	t.Helper()
	for r.c.cwnd < n {
		before := r.c.cwnd
		r.hello()
		r.peerZLB(r.c.state().nr, r.c.state().ns)
		if r.c.cwnd != before+1 {
			t.Fatalf("slow start: CWND %d after an acknowledgement at %d", r.c.cwnd, before)
		}
	}
	r.take()
}

// outstanding is how many of our messages the peer has been sent and
// has not acknowledged, read from the wire: the highest Ns
// transmitted so far against the Nr the peer model last gave.
func outstanding(sent []header, acked uint16) int {
	n := 0
	for _, h := range sent {
		if !seqLE(h.ns, acked-1) {
			n = max(n, int(h.ns-acked)+1)
		}
	}
	return n
}

// window sends twelve messages at once to a peer with the given
// window that acknowledges one message at a time, and fails when more
// than the window are ever outstanding. Every message arrives, in
// order: one that waits for the window is queued, not refused.
func window(t *testing.T, r *rig, peerWindow int) {
	t.Helper()
	base := r.c.state().ns
	for range 12 {
		r.hello()
	}
	var all []header
	acked := base
	for acked != base+12 {
		all = append(all, r.take()...)
		if got := outstanding(all, acked); got > peerWindow {
			t.Fatalf("%d messages outstanding with a peer window of %d", got, peerWindow)
		}
		acked++
		r.peerZLB(0, acked)
	}
	all = append(all, r.take()...)
	if len(all) != 12 {
		t.Fatalf("%d messages transmitted, want 12", len(all))
	}
	for i, h := range all {
		if h.ns != base+uint16(i) {
			t.Fatalf("message %d left with Ns %d, want %d", i, h.ns, base+uint16(i))
		}
	}
	if r.c.cwnd != peerWindow {
		t.Fatalf("CWND %d after twelve acknowledgements, want the peer's window %d", r.c.cwnd, peerWindow)
	}
}

// L2TP-129 (5.8): with a Receive Window Size of N, no more than N
// are outstanding.
func TestThePeersReceiveWindowIsNeverExceeded(t *testing.T) {
	for _, n := range []uint16{1, 2, 3, 8} {
		r := newRig(t)
		r.c.setPeerWindow(n)
		window(t, r, int(n))
		if st := r.c.state(); st.peerWindow != n {
			t.Fatalf("the state holds a peer window of %d, want %d", st.peerWindow, n)
		}
	}
	// A window smaller than the congestion window has grown to takes
	// effect at once.
	r := newRig(t)
	grow(t, r, 4)
	r.c.setPeerWindow(2)
	window(t, r, 2)
}

// L2TP-61 (4.4.3): "If absent, the peer must assume a Window Size of
// 4 for its transmit window."
func TestThePeersReceiveWindowIsNeverExceededAnd4IsAssumedWhenAbsent(t *testing.T) {
	r := newRig(t)
	window(t, r, 4)
	if st := r.c.state(); st.peerWindow != 4 {
		t.Fatalf("the state holds a peer window of %d with no AVP read, want 4", st.peerWindow)
	}
}

// L2TP-130 (5.8): an implementation "MUST accept a window of up to 4
// from its peer (e.g. have the ability to send 4 messages before
// backing off)".
func TestFourMessagesAreSentBeforeWaiting(t *testing.T) {
	r := newRig(t)
	grow(t, r, 4)
	base := r.c.state().ns
	for range 6 {
		r.hello()
	}
	sent := r.take()
	if len(sent) != 4 {
		t.Fatalf("%d messages left before an acknowledgement, want 4", len(sent))
	}
	for i, h := range sent {
		if h.ns != base+uint16(i) {
			t.Fatalf("message %d has Ns %d, want %d", i, h.ns, base+uint16(i))
		}
	}
	// One acknowledgement that covers all four lets the two that
	// waited leave.
	r.peerZLB(0, base+4)
	if sent := r.take(); len(sent) != 2 || sent[0].ns != base+4 || sent[1].ns != base+5 {
		t.Fatalf("after the acknowledgement %v left, want Ns %d and %d", sent, base+4, base+5)
	}
}

// L2TP-131, L2TP-193, Appendix A as written.
func TestSlowStartAndCongestionAvoidanceFollowAppendixA(t *testing.T) {
	r := newRig(t)
	r.c.setPeerWindow(8)
	// "CWND is initialized to one packet, and SSHTRESH is initialized
	// to the advertised window".
	if r.c.cwnd != 1 || r.c.ssthresh != 8 {
		t.Fatalf("CWND %d SSTHRESH %d at the start, want 1 and 8", r.c.cwnd, r.c.ssthresh)
	}
	// "The sender then transmits one packet and waits for its
	// acknowledgement".
	r.hello()
	r.hello()
	if sent := r.take(); len(sent) != 1 {
		t.Fatalf("%d messages left at the start, want 1", len(sent))
	}
	// "When the acknowledgement is received, the congestion window is
	// incremented from one to two."
	r.peerZLB(0, 1)
	if r.c.cwnd != 2 {
		t.Fatalf("CWND %d after the first acknowledgement, want 2", r.c.cwnd)
	}
	r.peerZLB(0, 2)
	// "CWND is increased by one packet each time an ACK ... is
	// received", up to the advertised window and never past it.
	grow(t, r, 8)
	for range 20 {
		r.hello()
		r.peerZLB(0, r.c.state().ns)
	}
	if r.c.cwnd != 8 {
		t.Fatalf("CWND %d, want it held at the peer's window of 8", r.c.cwnd)
	}

	// "When congestion occurs (indicated by the triggering of a
	// retransmission) one half of the CWND is saved in SSTHRESH, and
	// CWND is set to one."
	r.take()
	r.hello()
	r.to(r.now.Sub(r.start) + time.Second)
	if r.c.cwnd != 1 || r.c.ssthresh != 4 {
		t.Fatalf("CWND %d SSTHRESH %d after a retransmission, want 1 and 4", r.c.cwnd, r.c.ssthresh)
	}
	r.peerZLB(0, r.c.state().ns)

	// "The sender then reenters the slow start phase": one per
	// acknowledgement while CWND is below SSTHRESH.
	grow(t, r, 4)
	// "When the value of CWND reaches SSHTRESH ... the congestion
	// avoidance phase begins": "CWND is increased by one packet after
	// CWND new ACKs have been received".
	for _, want := range []int{4, 4, 4, 5, 5, 5, 5, 5, 6, 6, 6, 6, 6, 6, 7} {
		r.hello()
		r.peerZLB(0, r.c.state().ns)
		if r.c.cwnd != want {
			t.Fatalf("congestion avoidance: CWND %d, want %d", r.c.cwnd, want)
		}
	}

	// A second retransmission of the same message halves the window
	// of that moment, which is one.
	r.take()
	r.hello()
	at := r.now.Sub(r.start)
	r.to(at + time.Second)
	r.to(at + 3*time.Second)
	if r.c.cwnd != 1 || r.c.ssthresh != 0 {
		t.Fatalf("CWND %d SSTHRESH %d after two retransmissions, want 1 and 0", r.c.cwnd, r.c.ssthresh)
	}
}

// L2TP-132 (5.8): "A peer MUST NOT withhold acknowledgment of
// messages as a technique for flow controlling control messages".
// Our own messages blocked behind a full window do not hold back the
// acknowledgement of the peer's.
func TestAnAcknowledgementIsNeverWithheld(t *testing.T) {
	r := newRig(t)
	r.c.setPeerWindow(1)
	r.hello()
	r.hello()
	r.hello()
	wantSeq(t, "the one message the window allows", r.takeOne("window of 1", false), 0, 0)

	for ns := range uint16(5) {
		at := r.now
		if _, ok := r.peer(ns, 0); !ok {
			t.Fatalf("Ns %d was not delivered", ns)
		}
		r.now = at.Add(zlbDelay)
		r.settle()
		wantSeq(t, "the ZLB", r.takeOne("acknowledgement behind a full window", true), 3, ns+1)
	}
}

// restored is a tunnel record a new leader starts from: Ns 10, Nr 5,
// one unacknowledged message with Ns 9, a peer window of 4.
func restored(t *testing.T) *rig {
	t.Helper()
	queued := header{tunnelID: 300, ns: 9, nr: 5}.marshal(helloAVPs)
	r := restoredRig(t, channelState{ns: 10, nr: 5, queue: [][]byte{queued}, peerWindow: 4})
	r.c.peerTunnelID = 300
	// ADR 0070 point 6: "At a restore the leader sends a Hello on
	// every established tunnel at once."
	r.hello()
	// The queue leaves oldest first under a fresh slow start: the
	// message of the record, then the Hello when it is acknowledged.
	wantSeq(t, "the first message after a restore", r.takeOne("restore", false), 9, 5)
	return r
}

// strict fails unless the channel is strict again: a peer Ns and a
// peer Nr ahead of ours move nothing.
func strict(t *testing.T, r *rig) {
	t.Helper()
	before := r.c.state()
	if _, ok := r.peer(before.nr+3, before.ns+3); ok {
		t.Fatal("a message ahead of the one expected was delivered after the right had ended")
	}
	after := r.c.state()
	if after.ns != before.ns || after.nr != before.nr || len(after.queue) != len(before.queue) || after.resynchronised != before.resynchronised {
		t.Fatalf("the channel moved from %+v to %+v after the right had ended", before, after)
	}
}

// ADR 0070 point 6, a stale Ns: the peer has seen messages of ours up
// to Ns 12 that the record does not hold. It treats ours as a
// duplicate and its ZLB carries Nr 13.
func TestAStaleNsMovesForwardToThePeersNr(t *testing.T) {
	r := restored(t)
	r.peerZLB(5, 13)
	st := r.c.state()
	if st.ns != 13 || st.nr != 5 || len(st.queue) != 0 || !st.resynchronised {
		t.Fatalf("state %+v, want Ns 13, Nr 5, an empty queue and the resynchronisation reported", st)
	}
	if !r.c.next().IsZero() {
		t.Fatal("a timer runs for a queue the peer has acknowledged")
	}
	// The next message takes the peer's number and the record holds
	// the move before it leaves.
	r.hello()
	wantSeq(t, "the message after the resynchronisation", r.takeOne("message", false), 13, 5)
	if last := r.records[len(r.records)-1]; last.ns != 14 || !last.resynchronised {
		t.Fatalf("the record holds %+v, want Ns 14 and the resynchronisation", last)
	}
	strict(t, r)
}

// ADR 0070 point 6, a stale Nr: the peer has sent up to Ns 7 and the
// record holds Nr 5. Its next message has Ns 8.
func TestAStaleNrMovesForwardToThePeersNs(t *testing.T) {
	r := restored(t)
	if _, ok := r.peer(8, 10); !ok {
		t.Fatal("the peer's first message after the restore was not delivered")
	}
	st := r.c.state()
	if st.ns != 11 || st.nr != 9 || !st.resynchronised {
		t.Fatalf("state %+v, want Ns 11, Nr 9 and the resynchronisation reported", st)
	}
	// Its Nr of 10 acknowledged the record's message, so the Hello
	// left with the new Nr, recorded first.
	wantSeq(t, "the Hello", r.takeOne("Hello", false), 10, 9)
	if last := r.records[len(r.records)-1]; last.nr != 9 || !last.resynchronised {
		t.Fatalf("the record holds %+v, want Nr 9 and the resynchronisation", last)
	}
	strict(t, r)

	// The same from a ZLB, which carries the Ns the peer's next
	// message will take.
	r = restored(t)
	r.peerZLB(8, 9)
	if st := r.c.state(); st.nr != 8 || !st.resynchronised {
		t.Fatalf("state %+v after a ZLB with Ns 8, want Nr 8", st)
	}
	if _, ok := r.peer(8, 9); !ok {
		t.Fatal("the peer's message with the ZLB's Ns was not delivered")
	}
}

// ADR 0070 point 6, both stale.
func TestAStaleNsAndNrBothMoveForwardOnce(t *testing.T) {
	r := restored(t)
	if _, ok := r.peer(8, 13); !ok {
		t.Fatal("the peer's first message after the restore was not delivered")
	}
	st := r.c.state()
	if st.ns != 13 || st.nr != 9 || len(st.queue) != 0 || !st.resynchronised {
		t.Fatalf("state %+v, want Ns 13, Nr 9, an empty queue and the resynchronisation reported", st)
	}
	r.to(zlbDelay)
	wantSeq(t, "the ZLB", r.takeOne("ZLB", true), 13, 9)
	strict(t, r)
}

// ADR 0070 point 6: "A peer that does not answer is cleared by
// retransmission exhaustion as always", and the right ends with that
// retransmission cycle.
func TestAPeerThatNeverAnswersIsClearedAndTheRightEnds(t *testing.T) {
	r := restored(t)
	var cleared time.Duration
	for {
		r.now = r.c.next()
		if r.tick() {
			cleared = r.now.Sub(r.start)
			break
		}
	}
	if cleared != 47*time.Second || r.c.counters.retransmissions != 5 {
		t.Fatalf("cleared after %v and %d retransmissions, want 47 s and 5", cleared, r.c.counters.retransmissions)
	}
	r.take()
	strict(t, r)
	if r.c.state().resynchronised {
		t.Fatal("a resynchronisation is reported that never happened")
	}
}

// ADR 0070 point 6: "the tunnel moves forward once", from "the first
// message the peer sends after the restore". A first message that is
// in step ends the right unused; a datagram that is no control
// message is not a message of the peer and leaves it; a record that
// says an earlier restore used its right still grants this one.
func TestTheResynchronisationIsUsedOnceAndOnlyByTheFirstMessage(t *testing.T) {
	r := restored(t)
	r.peerZLB(5, 10)
	if st := r.c.state(); st.ns != 11 || st.nr != 5 || st.resynchronised {
		t.Fatalf("state %+v after a first message in step, want Ns 11, Nr 5 and nothing reported", st)
	}
	r.take()
	strict(t, r)

	// A duplicate is a first message too.
	r = restored(t)
	if _, ok := r.peer(4, 9); ok {
		t.Fatal("a duplicate was delivered")
	}
	strict(t, r)

	r = restored(t)
	if _, _, drop := r.c.receive(r.now, []byte{0xc8, 0x02, 0x00}); drop != dropShort {
		t.Fatalf("drop %q, want dropShort", drop)
	}
	r.peerZLB(8, 13)
	if st := r.c.state(); st.ns != 13 || st.nr != 8 || !st.resynchronised {
		t.Fatalf("state %+v: a malformed datagram spent the right", st)
	}

	r = restoredRig(t, channelState{ns: 10, nr: 5, peerWindow: 4, resynchronised: true})
	r.peerZLB(8, 13)
	if st := r.c.state(); st.ns != 13 || st.nr != 8 || !st.resynchronised {
		t.Fatalf("state %+v: a second restore was granted no resynchronisation", st)
	}
	r = restoredRig(t, channelState{ns: 10, nr: 5, peerWindow: 4, resynchronised: true})
	r.peerZLB(5, 10)
	if !r.c.state().resynchronised {
		t.Fatal("the record's note of an earlier resynchronisation was lost")
	}
}

// ADR 0070 point 5: a restored channel has the record's numbers,
// queue and window, and sends the queue again oldest first.
func TestARestoredChannelContinuesFromItsRecord(t *testing.T) {
	queue := [][]byte{
		header{tunnelID: 300, ns: 65534, nr: 2}.marshal(helloAVPs),
		header{tunnelID: 300, ns: 65535, nr: 2}.marshal(helloAVPs),
	}
	r := restoredRig(t, channelState{ns: 0, nr: 5, queue: queue, peerWindow: 2})
	if st := r.c.state(); st.ns != 0 || st.nr != 5 || len(st.queue) != 2 || st.peerWindow != 2 || st.resynchronised {
		t.Fatalf("state %+v is not the record's", st)
	}
	if !r.c.next().IsZero() {
		t.Fatal("a restored channel wants a tick before its owner has sent")
	}
	r.hello()
	wantSeq(t, "the oldest message of the record", r.takeOne("restore", false), 65534, 5)
	r.peerZLB(5, 65535)
	// Appendix A: the acknowledgement makes the window two.
	sent := r.take()
	if len(sent) != 2 {
		t.Fatalf("%d messages left after one acknowledgement, want 2", len(sent))
	}
	wantSeq(t, "the second message of the record", sent[0], 65535, 5)
	wantSeq(t, "the Hello", sent[1], 0, 5)
	r.peerZLB(5, 1)
	if st := r.c.state(); len(st.queue) != 0 || st.resynchronised {
		t.Fatalf("state %+v, want an empty queue and no resynchronisation", st)
	}
}

// L2TP-124 (5.8), osvbng #882: "messages arriving out of order may be
// queued for in-order delivery when the missing messages are received".
// A tunnel's messages arrive on several workers, so each run of a window
// may come in any order: every one is delivered once, in the order of its
// Ns, and none is acknowledged before those in front of it are here.
func TestAMessageAheadWaitsForItsTurn(t *testing.T) {
	r := newRig(t)
	r.c.window = 4
	var got []uint16
	arrive := func(ns uint16) {
		b, err := message{typ: msgHello}.marshal(header{ns: ns}, nil)
		if err != nil {
			t.Fatal(err)
		}
		for ok := true; ok; b, ok = r.c.ready() {
			if _, delivered, _ := r.c.receive(r.now, b); delivered {
				h, _, _ := parseHeader(b)
				got = append(got, h.ns)
			}
		}
	}
	for _, ns := range []uint16{2, 1, 3} {
		arrive(ns)
	}
	if len(got) != 0 || r.c.nr != 0 {
		t.Fatalf("delivered %v and acknowledges %d with the first message missing", got, r.c.nr)
	}
	// One held already is a duplicate, and one past the window is not held.
	arrive(3)
	arrive(4)
	if c := r.c.counters; c.duplicates != 1 || c.outOfOrder != 4 || len(r.c.held) != 3 {
		t.Errorf("%d held, counters %+v: want three held, a duplicate and four ahead", len(r.c.held), c)
	}
	arrive(0)
	if !slices.Equal(got, []uint16{0, 1, 2, 3}) || r.c.nr != 4 || len(r.c.held) != 0 {
		t.Fatalf("delivered %v, Nr %d, %d still held, want the four in order", got, r.c.nr, len(r.c.held))
	}
	arrive(4)
	if !slices.Equal(got, []uint16{0, 1, 2, 3, 4}) {
		t.Errorf("delivered %v: the one past the window is taken when it is sent again", got)
	}
}
