// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package dhcpv6

import "testing"

// SLA-5 (rfc8273 section 5): the interval of a link that advertises a
// SLAAC prefix is the profile's while a third of the preferred lifetime
// covers it, a third of the preferred lifetime otherwise, and never
// under rfc4861 6.2.1's 4 s.
func TestASlaacLinkAdvertisesInsideItsPreferredLifetime(t *testing.T) {
	for _, c := range []struct {
		interval  uint16
		preferred uint32
		want      uint32
	}{
		{600, 3600, 600},
		{600, 1800, 600},
		{600, 300, 100},
		{10, 300, 10},
		{1800, 60, 20},
		{600, 9, 4},
		{600, 0, 600},
	} {
		if got := AdvertiseInterval(c.interval, c.preferred); got != c.want {
			t.Errorf("AdvertiseInterval(%d, %d) = %d, want %d", c.interval, c.preferred, got, c.want)
		}
	}
}
