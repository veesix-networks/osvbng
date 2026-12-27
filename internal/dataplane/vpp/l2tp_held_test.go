// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"testing"
	"time"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// The bounds of what is held for an entity not applied yet (ADR 0073;
// TestAFrameForAnL2tpEntityNotAppliedYetIsHeldForIt has the path a
// frame takes): a sweep drops what is past its bound and keeps the
// rest of the same entity's in their order; an entity that arrived
// between the refusal and the hold is said to be there, for the
// caller to resolve again; a held frame its entity does not carry is
// counted and the apply stands; and a frame addressed to no entity
// names none.
func TestWhatIsHeldForAnL2tpEntityKeepsItsBounds(t *testing.T) {
	d, f, _ := startL2tpDriver(t)
	session := func(id string, n byte, protocol cpriv1.Protocol) *cpriv1.CpFrame {
		return &cpriv1.CpFrame{Target: &cpriv1.CpFrame_SessionEntity{SessionEntity: id},
			Protocol: protocol, Payload: []byte{0xc0, 0x21, 0x01, n, 0x00, 0x04}}
	}
	for n := byte(1); n <= 3; n++ {
		if err := d.Inject(session("s-6", n, cpriv1.Protocol_PROTOCOL_PPP)); err != nil {
			t.Fatal(err)
		}
	}
	d.heldMu.Lock()
	d.held["s-6"][1].until = time.Now().Add(-time.Second)
	d.sweepHeld(time.Now())
	kept := d.held["s-6"]
	count := d.heldCount
	d.heldMu.Unlock()
	if len(kept) != 2 || kept[0].frame.GetPayload()[3] != 1 || kept[1].frame.GetPayload()[3] != 3 || count != 2 || d.Stats().InjectDrops != 1 {
		t.Fatalf("after the sweep: %d kept, %d counted, %d dropped", len(kept), count, d.Stats().InjectDrops)
	}

	// The session's entity is there when the hold looks again.
	mustApply(t, d, "l2tp_session", "s-6", lnsSessionEntity("s-6", func(s *upv1.L2TpSession) { s.LocalSessionId, s.PeerSessionId = 26, 36 }))
	if out := f.readEgress(); len(out) != 2 {
		t.Fatalf("%d frames left for the applied session, want the 2 kept", len(out))
	}
	if kept, retry := d.hold(session("s-6", 4, cpriv1.Protocol_PROTOCOL_PPP), time.Now()); kept || !retry {
		t.Fatalf("a frame for an entity that arrived: kept %v, retry %v", kept, retry)
	}

	// A frame of a protocol a session does not carry, held while the
	// session was not there: its send is refused after the apply, and
	// the apply stands.
	if err := d.Inject(session("s-7", 1, cpriv1.Protocol_PROTOCOL_L2TP)); err != nil {
		t.Fatal(err)
	}
	mustApply(t, d, "l2tp_session", "s-7", lnsSessionEntity("s-7", func(s *upv1.L2TpSession) { s.LocalSessionId, s.PeerSessionId = 27, 37 }))
	if out := f.readEgress(); len(out) != 0 || d.heldCount != 0 {
		t.Fatalf("a frame the session does not carry: %d sent, %d held", len(out), d.heldCount)
	}

	if id := l2tpTargetID(&cpriv1.CpFrame{}); id != "" {
		t.Fatalf("a frame addressed to no entity names %q", id)
	}
}
