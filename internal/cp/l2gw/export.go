// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2gw

import (
	"fmt"
	"slices"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// What the frontend (package line) reads of the configuration. The
// frontend lives apart because it implements the pipeline's interface,
// and the access render, which the pipeline's own tests load, imports
// this package for the arming: one package for both would be a cycle.

// View is the configuration as one tree holds it.
type View struct{ v *view }

// Decode reads a tree's view.
func Decode(t *config.Tree) (*View, error) {
	v, err := decode(t)
	if err != nil { // covskip: decode only fails in its marked ways
		return nil, err
	}
	return &View{v}, nil
}

// Circuit is the L2GW circuit by id, false for none.
func (v *View) Circuit(id string) (Circuit, bool) {
	c, ok := v.v.circuits[id]
	if !ok || c.mode() == "" {
		return Circuit{}, false
	}
	return Circuit{c}, true
}

// Group is the handoff group by name, false for none.
func (v *View) Group(name string) (HandoffGroup, bool) {
	g, ok := v.v.groups[name]
	return g, ok
}

// Claimed names what already takes S-VLAN s on a handoff parent: a
// static map's egress or a circuit's outer tag there. AAA's pair is held
// to it, as the verifier holds the allocator's ranges (L2GW-15).
func (v *View) Claimed(parentKey string, s uint32) (string, bool) {
	for i := range v.v.acc.Circuits.Circuit {
		c := &v.v.acc.Circuits.Circuit[i]
		if circuitParent(c) == parentKey {
			if first, last, _, _ := c.outer(); s >= first && s <= last {
				return "circuit " + c.Config.ID, true
			}
		}
		if c.mode() == "STATIC" {
			g := v.v.groups[c.L2gw.Config.HandoffGroup]
			if g.ParentKey() != parentKey {
				continue
			}
			first, last, _, _ := c.outer()
			if out := staticOuter(c.L2gw.Config.HandoffSvlan, g); out != 0 {
				first, last = out, out
			}
			if s >= first && s <= last {
				return "circuit " + c.Config.ID + "'s static map", true
			}
		}
	}
	return "", false
}

// HeldFor reports why a handoff group cannot carry a line of resilience
// group srg, "" when it can: a terminator of that group, or a port every
// member of it has (the verifier's L6 and L7, for a group AAA named).
func (v *View) HeldFor(g HandoffGroup, srg string) string {
	if g.IsVXLAN() {
		if tg := v.v.termGroup[g.VxlanTerminator]; tg != srg {
			return fmt.Sprintf("vxlan-terminator %s is resilience-group %s's, the line is %s's", g.VxlanTerminator, tg, srg)
		}
		return ""
	}
	for _, up := range v.v.members[srg] {
		if !slices.Contains(v.v.ports[g.Port], up) {
			return fmt.Sprintf("user-plane %s of resilience-group %s has no port %s", up, srg, g.Port)
		}
	}
	return ""
}

// Circuit is one L2GW circuit.
type Circuit struct{ c *circuit }

func (c Circuit) ID() string   { return c.c.Config.ID }
func (c Circuit) Mode() string { return c.c.mode() }

// HandoffGroup is the circuit's default handoff group, "" for none.
func (c Circuit) HandoffGroup() string { return c.c.L2gw.Config.HandoffGroup }

// TwoTags reports whether a line of the circuit is an S and C pair.
func (c Circuit) TwoTags() bool {
	_, _, _, two := c.c.outer()
	return two
}

// HandoffGroup is one handoff group's configuration.
type HandoffGroup = handoffGroup

// IsVXLAN reports whether the group leaves through a terminator.
func (g handoffGroup) IsVXLAN() bool { return g.ParentType == parentVXLAN }

// ParentKey names the group's handoff parent, the scope in which an
// egress pair names one line (L2GW-15).
func (g handoffGroup) ParentKey() string {
	if g.IsVXLAN() {
		return ParentKey("", g.VxlanTerminator)
	}
	return ParentKey(g.Port, "")
}

// ParentKey names a handoff parent by a port or a terminator.
func ParentKey(port, terminator string) string {
	if terminator != "" {
		return "vxlan/" + terminator
	}
	return "port/" + port
}

// Ranges are the group's S-VLAN and C-VLAN ranges, each last its first
// when absent and both zero when the range is.
func (g handoffGroup) Ranges() (sFirst, sLast, cFirst, cLast uint32) {
	sFirst, sLast = rangeOf(g.SvlanFirst, g.SvlanLast)
	cFirst, cLast = rangeOf(g.CvlanFirst, g.CvlanLast)
	return
}
