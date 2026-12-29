// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"testing"
	"time"
)

// windowRig is the channel rig advertising a Receive Window Size.
func windowRig(t *testing.T, window int) *rig {
	t.Helper()
	r := &rig{t: t, start: time.Unix(1_000_000, 0)}
	r.now = r.start
	cfg := r.config()
	cfg.window = window
	r.c = newChannel(cfg)
	return r
}

// rfc2661 5.8, osvbng #964: a peer that has sent the N messages our
// Receive Window Size allows "must wait for an acknowledgment that
// advances the window before sending new control messages", so the
// message that fills the window is acknowledged at once and not after
// the wait for a piggyback: a LAC with nothing but ICCNs to send was
// paced to one window every 100 ms. Fewer than a window still wait for
// something to carry the acknowledgement, and the count starts over
// with every acknowledgement that leaves, a ZLB or a message of ours.
func TestAFullWindowIsAcknowledgedAtOnce(t *testing.T) {
	r := windowRig(t, 4)
	for ns := uint16(0); ns < 3; ns++ {
		if _, ok := r.peer(ns, 0); !ok {
			t.Fatalf("message %d was not delivered", ns)
		}
	}
	r.wantNothing("three of a window of four")
	r.peer(3, 0)
	wantSeq(t, "the ZLB for a full window", r.takeOne("the fourth message, no time passed", true), 0, 4)
	r.to(time.Hour)
	r.wantNothing("after the window's ZLB")

	// The next window, part of it: the delay as before.
	r.peer(4, 0)
	r.peer(5, 0)
	r.peer(6, 0)
	r.wantNothing("three of the next window")
	r.to(time.Hour + zlbDelay)
	wantSeq(t, "the ZLB of a part window", r.takeOne("at the delay", true), 0, 7)

	// A message of ours carries the acknowledgement of two, and the
	// peer's window is whole again: four more before the next ZLB at
	// once, not two.
	r.peer(7, 0)
	r.peer(8, 0)
	r.hello()
	wantSeq(t, "the message that carries the acknowledgement", r.takeOne("piggyback", false), 0, 9)
	r.peerZLB(9, 1)
	for ns := uint16(9); ns < 12; ns++ {
		r.peer(ns, 1)
	}
	r.wantNothing("three after a piggybacked acknowledgement")
	r.peer(12, 1)
	wantSeq(t, "the ZLB for the window after the piggyback", r.takeOne("the fourth after the piggyback", true), 1, 13)
}

// A duplicate and a message ahead of its turn fill no window: neither
// advances Nr, so neither is a message the peer waits on, and they are
// acknowledged after the delay as before (5.8: "receipt of duplicate
// messages MUST be acknowledged").
func TestOnlyMessagesInOrderFillTheWindow(t *testing.T) {
	r := windowRig(t, 2)
	r.peer(0, 0)
	for range 4 {
		r.c.receive(r.now, header{tunnelID: ourTunnelID, ns: 0, nr: 0}.marshal(helloAVPs))
		r.settle()
	}
	r.wantNothing("one message and its duplicates")
	r.to(zlbDelay)
	wantSeq(t, "the ZLB after the delay", r.takeOne("at the delay", true), 0, 1)
}
