// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package dhcpv6

import journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"

// TrimEvidence makes a session record's DHCPv6 evidence follow its
// binding (vbng #601): the evidence names the client's DUID and the
// IAIDs of its IA_NA and IA_PD, so a record that holds neither an
// IA_NA address nor a delegated prefix names a client of nothing, and
// the evidence goes. It reports whether it changed the record. Every
// frontend that serves DHCPv6 answers the core's Narrowed with it
// (pipeline.Frontend), so the rule is one for IPoE and for a PPP link.
func TrimEvidence(sc *journalv1.SessionContext) bool {
	if sc.GetDhcpv6() == nil || sc.GetIpv6Address() != "" || sc.GetDelegatedPrefix() != "" {
		return false
	}
	sc.Dhcpv6 = nil
	return true
}
