// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// refused places a key of ac-g from up1 and returns the refusal, failing
// when the frame was placed.
func (r *rig) refused(t *testing.T, fe *pppoeFrontend, key string) error {
	t.Helper()
	err := r.punt(fe, "up1").Place(key, "")
	if err == nil {
		t.Fatalf("%s was placed", key)
	}
	return err
}

// osvbng #1002 (Capabilities.max_sessions, "hard limits the CP must
// respect when placing load"): a user plane that holds its limit of a
// kind of session admits no further subscriber of that kind. The
// refusal is at Place, before an address is given, names the member
// and is counted place-refused; the subscribers it has go on, and one
// ending makes room for the next.
func TestPlaceRefusesASubscriberPastAMembersSessionLimit(t *testing.T) {
	r, fe := pppoeRig(t)
	r.store.caps = map[string]*upv1.Capabilities{"up1": {MaxSessions: 2}, "up2": {MaxSessions: 2}}
	first, second, third := "ac-g/02:00:00:00:07:01", "ac-g/02:00:00:00:07:02", "ac-g/02:00:00:00:07:03"
	r.establish(t, fe, "up1", first)
	r.establish(t, fe, "up1", second)
	err := r.refused(t, fe, third)
	if !strings.Contains(err.Error(), "user plane up1 holds the 2 sessions of kind pppoe_session") {
		t.Fatalf("refusal %q", err)
	}
	if n := r.p.counted()["place-refused"]; n != 1 {
		t.Fatalf("place-refused %d, want 1", n)
	}
	if pend := r.pendingGroups(); len(pend) != 0 {
		t.Fatalf("the refused subscriber is held pending: %v", pend)
	}
	// A subscriber that is online is not asked again: its frames are
	// its session's.
	if err := r.punt(fe, "up1").Place(first, ""); err != nil {
		t.Fatalf("a frame of an installed session: %v", err)
	}
	if err := r.p.Terminate(second, lostCarrier); err != nil {
		t.Fatal(err)
	}
	r.establish(t, fe, "up1", third)
}

// osvbng #1002: the limit is each member's, the backup's too, since a
// backup member holds the session's entity whether or not it forwards
// for it; a member that advertises no limit is held to none.
func TestPlaceHoldsABackupMemberToItsSessionLimit(t *testing.T) {
	r, fe := pppoeRig(t)
	r.store.caps = map[string]*upv1.Capabilities{"up1": {}, "up2": {MaxSessions: 1}}
	r.establish(t, fe, "up1", "ac-g/02:00:00:00:07:01")
	if err := r.refused(t, fe, "ac-g/02:00:00:00:07:02"); !strings.Contains(err.Error(), "user plane up2 holds the 1 sessions") {
		t.Fatalf("refusal %q", err)
	}
	r.store.caps = nil
	r.establish(t, fe, "up1", "ac-g/02:00:00:00:07:02")
}

// osvbng #1002: a subscriber on its way counts against the limit from
// its first frame, or a burst would be admitted whole and refused by
// the user plane after each had its address. Its own later frames are
// not refused for the place it holds, and an attempt no frame
// refreshed gives its place back.
func TestPlaceCountsTheSubscribersOnTheirWayAgainstTheLimit(t *testing.T) {
	r, fe := pppoeRig(t)
	r.store.caps = map[string]*upv1.Capabilities{"up1": {MaxSessions: 2}, "up2": {MaxSessions: 2}}
	online, coming, late := "ac-g/02:00:00:00:07:01", "ac-g/02:00:00:00:07:02", "ac-g/02:00:00:00:07:03"
	r.establish(t, fe, "up1", online)
	r.placed(t, fe, "up1", coming, "")
	r.refused(t, fe, late)
	// The attempt's next frame, at the limit it is itself part of.
	r.placed(t, fe, "up1", coming, "")
	r.now = r.now.Add(pendingPlacementLife)
	r.p.expirePending(r.now)
	r.establish(t, fe, "up1", late)
	// The counts are of the view they were made under: a switchover
	// moves no session off a member, and the limit holds across it.
	r.p.load.valid = false
	r.refused(t, fe, coming)
}
