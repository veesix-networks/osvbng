// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package replica

import "testing"

// Followers are listed by name, each with what it has yet to
// acknowledge. Two followers are what the ordering needs, and the
// tests with real streams have two open at once only when their
// timing falls that way: the unit column of the coverage ratchet read
// the comparison covered in one run and not in the next (osvbng
// #1007), so it is held here with no stream at all.
func TestFollowersAreListedByNameWithTheirLag(t *testing.T) {
	log, _ := logger(t)
	j := openJ(t)
	s := NewShipper(log, j)
	last := j.Last()
	s.mu.Lock()
	s.followers["cp-b"] = &Follower{Name: "cp-b", Acked: last}
	s.followers["cp-a"] = &Follower{Name: "cp-a", Acked: last + 5}
	s.followers["cp-c"] = &Follower{Name: "cp-c"}
	s.mu.Unlock()
	got := s.Followers()
	if len(got) != 3 || got[0].Name != "cp-a" || got[1].Name != "cp-b" || got[2].Name != "cp-c" {
		t.Fatalf("followers: %+v", got)
	}
	if got[0].Lag != 0 || got[1].Lag != 0 || got[2].Lag != last {
		t.Errorf("lag of each against a journal at %d: %+v", last, got)
	}
}
