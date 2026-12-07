// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package userplanes

import upv1 "github.com/veesix-networks/osvbng/gen/up/v1"

const portType = "dataplane_port"

// portEntity renders one logical port as the DataplanePort placed on
// its UP (ADR 0052 point 4, DPP-1, DPP-3): the role name, as id and
// name, and the MTU, an unset leaf rendered as DefaultMTU so the UP
// never guesses. Nothing node-local is known here to render: the
// device behind the role is the node's binding (point 1).
func portEntity(name string, mtu *uint32) *upv1.Entity {
	e := &upv1.DataplanePort{Id: name, Name: name, Mtu: DefaultMTU}
	if mtu != nil {
		e.Mtu = *mtu
	}
	return &upv1.Entity{Kind: &upv1.Entity_DataplanePort{DataplanePort: e}}
}
