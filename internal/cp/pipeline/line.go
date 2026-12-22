// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
)

// A circuit that matches any inner tag is one access line per C-VLAN
// (ADR 0129; research/any-inner-vlan.md; TR-101 2.5.1: with a VLAN a
// user port "the S-Tag/C-Tag pair must be unique within Access Node").
// The line is learned from the subscriber's first frame, is part of who
// the subscriber is, and goes with the session to every user plane.
// Everything the core knows about such a circuit is in this file.

// lineCircuit is what an arrival on one of a circuit's lines hangs
// from: its port, or its VXLAN terminator.
type lineCircuit struct {
	parent     string
	terminator bool
}

// anyInner reports whether the circuit has two tags and the inner one
// matches any, which osvbng-access allows on the innermost tag alone. An
// untagged circuit, one with a single tag and one with two exact tags
// have no lines to tell apart: nothing in this file is theirs.
func (c circuitView) anyInner() bool {
	if len(c.Handover.Tags.Tag) != 2 {
		return false
	}
	return c.Handover.Tags.Tag[0].Config.Any || c.Handover.Tags.Tag[1].Config.Any
}

// Line is where a subscriber is reached: its circuit, and the tags its
// frames arrived with, which on a circuit that matches any inner tag
// are what name its line.
type Line struct {
	Circuit              string
	OuterVlan, InnerVlan uint32
}

// Line is the line a frame arrived on.
func (t Trigger) Line() Line {
	outer, inner := arrivalTags(t.Circuit)
	return Line{Circuit: t.ACID, OuterVlan: outer, InnerVlan: inner}
}

// LineOf is the line a session was established on, from its record.
func LineOf(sc *journalv1.SessionContext) Line {
	return Line{Circuit: sc.GetCircuit(), OuterVlan: sc.GetOuterVlan(), InnerVlan: sc.GetInnerVlan()}
}

// lineRef is the arrival a frame with no trigger behind it is sent
// with. A circuit with exact tags is its own answer. One that matches
// any inner tag has no tag to give, so the arrival says it, as it does
// on the reply to a subscriber's own frame.
func (v *profilesView) lineRef(l Line) *cpriv1.CircuitRef {
	ref := &cpriv1.CircuitRef{AcId: l.Circuit}
	c, ok := v.lines[l.Circuit]
	if !ok {
		return ref
	}
	if c.terminator {
		ref.Arrival = &cpriv1.CircuitRef_Handover{Handover: &cpriv1.HandoverArrival{
			Parent: &cpriv1.HandoverArrival_VxlanTerminator{VxlanTerminator: c.parent},
			Tags:   []*cpriv1.ArrivalTag{{Vid: l.OuterVlan}, {Vid: l.InnerVlan}}}}
		return ref
	}
	ref.Arrival = &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: c.parent, OuterVlan: l.OuterVlan, InnerVlan: l.InnerVlan}}
	return ref
}

// lineMark stands between a circuit's id and the C-VLAN in a key. No
// circuit's id can hold it (osvbng-access, vt:name), so no key of
// another circuit, and no session id made from one, can be the same.
const lineMark = "@"

// lineCircuitKey is the circuit part of a key: the circuit, and on one
// that matches any inner tag the subscriber's C-VLAN with it.
func lineCircuitKey(t Trigger) string {
	if !t.AnyInner {
		return t.ACID
	}
	return fmt.Sprintf("%s%s%d", t.ACID, lineMark, t.Line().InnerVlan)
}

// IdentifyLine is Identify for a frontend whose client is the access
// line itself, whatever MAC speaks on it (the L2 gateway's, L2GW-3):
// the circuit and both tags, on any circuit.
func (f *FrameContext) IdentifyLine() string { return lineKey(f.trigger.Line()) }

func lineKey(l Line) string {
	return fmt.Sprintf("%s/%d.%d", l.Circuit, l.OuterVlan, l.InnerVlan)
}

// refuseLine is the gate of a subscriber on a circuit that matches any
// inner tag: every member of its group must hold it to its line
// (Capabilities.any_inner_vlan, contract v0.31). Asked at Place, before
// an address is given, since a user plane that cannot refuses the
// session and the subscriber would be online with nothing forwarded.
// A member that is absent is not held against the others, as in the
// frontends' own gates.
func (f *FrameContext) refuseLine(key, acID string, members []string) error {
	if !strings.HasPrefix(key, acID+lineMark) {
		return nil
	}
	if strings.HasPrefix(key, acID+lineMark+"0/") {
		return errors.New("place stage: the circuit matches any inner tag and the frame carries no C-VLAN")
	}
	for _, up := range members {
		if caps, ok := f.Capabilities(up); ok && !caps.GetAnyInnerVlan() {
			return fmt.Errorf("place stage: circuit %s matches any inner tag, which user plane %s does not support (no any_inner_vlan)", acID, up)
		}
	}
	return nil
}

// moved reports whether a session's key is not the one its subscriber
// would be given on the circuit as it is now: the circuit's inner tag
// went from exact to any or back, or the record is of a release whose
// key left the line out. Its next frame would find no session, so the
// subscriber would be given a second one beside it.
func (v *profilesView) moved(key string, l Line) bool {
	named := strings.HasPrefix(key, l.Circuit+lineMark)
	if _, any := v.lines[l.Circuit]; any {
		return !named && key != lineKey(l)
	}
	return named
}

// movedKeys is every session whose key moved, in order. Caller holds
// p.mu, or runs before the first punt.
func (p *Pipeline) movedKeys(v *profilesView) []string {
	var keys []string
	for _, s := range p.sessions {
		if v.moved(s.key, LineOf(s.sc)) {
			keys = append(keys, s.key)
		}
	}
	sort.Strings(keys)
	return keys
}
