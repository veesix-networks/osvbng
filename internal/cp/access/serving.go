// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package access

import "github.com/veesix-networks/osvbng/internal/contract"

// serving is the member that serves a decoded group (contract.Serving,
// ADR 0067 point 7): what the hold and the Promoter's triggers read
// where they once read the configured active member.
func serving(orders contract.Orders, g groupConfig) string {
	members := make([]string, 0, len(g.Members.Member))
	for _, m := range g.Members.Member {
		members = append(members, m.Config.UserPlane)
	}
	return contract.Serving(orders, g.Config.Name, g.Config.ActiveMember, members, g.Config.TrackLogicalPort)
}
