// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package kernelnet

import (
	"errors"
	"fmt"
	"testing"

	"github.com/vishvananda/netlink"
)

// A listing the kernel interrupted is read again, and its answer is
// the one that was whole; one that stays interrupted, and any other
// error, comes back as it is. Found on the dev box, where a lab's
// interfaces came and went under TestEvpnMirrorOnOwnNamespace.
func TestDumpReadsAnInterruptedListingAgain(t *testing.T) {
	reads := 0
	got, err := dump(func() ([]int, error) {
		reads++
		if reads < 3 {
			return []int{1}, fmt.Errorf("links: %w", netlink.ErrDumpInterrupted)
		}
		return []int{1, 2}, nil
	})
	if err != nil || len(got) != 2 || reads != 3 {
		t.Fatalf("got %v, %v after %d reads, want the whole listing at the third", got, err, reads)
	}
	reads = 0
	if _, err := dump(func() ([]int, error) { reads++; return nil, netlink.ErrDumpInterrupted }); !errors.Is(err, netlink.ErrDumpInterrupted) || reads != 5 {
		t.Fatalf("a listing interrupted every time: %v after %d reads, want the error after 5", err, reads)
	}
	reads = 0
	refused := errors.New("operation not permitted")
	if _, err := dump(func() ([]int, error) { reads++; return nil, refused }); !errors.Is(err, refused) || reads != 1 {
		t.Fatalf("another error: %v after %d reads, want it at once", err, reads)
	}
}
