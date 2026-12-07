// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"testing"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
)

// ADR 0043 point 4, PP-116: an IPoE subscriber's link is Ethernet and
// the protocol negotiates no MTU, so the clamp derives from rfc894's
// 1500 whatever the record says, never from the access port's MTU.
func TestLinkMtuIsEthernet(t *testing.T) {
	f := &Frontend{}
	for _, sc := range []*journalv1.SessionContext{nil, {AccessProtocol: "IPOE"}} {
		if got := f.LinkMTU(sc); got != 1500 {
			t.Fatalf("link mtu %d, want 1500", got)
		}
	}
}
