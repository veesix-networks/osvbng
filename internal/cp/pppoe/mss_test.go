// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pppoe

import (
	"testing"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
)

// ADR 0043 point 4, PP-116: the link MTU the MSS clamp derives from is
// the peer's acknowledged MRU on the record (rfc1661 6.1), the same
// value the entity carries as ppp_mtu; a record without the arm has
// none.
func TestLinkMtuIsThePeerMru(t *testing.T) {
	f := New(nil, nil, nil)
	if got := f.LinkMTU(record("ac-1/02:00:00:00:00:01", "ac-1", "02:00:00:00:00:01", 77)); got != 1400 {
		t.Fatalf("link mtu %d, want the record's MRU 1400", got)
	}
	if got := f.LinkMTU(&journalv1.SessionContext{AccessProtocol: "PPPOE"}); got != 0 {
		t.Fatalf("link mtu %d for a record without the pppoe arm", got)
	}
}
