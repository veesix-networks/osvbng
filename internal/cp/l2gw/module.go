// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package l2gw is the layer 2 wholesale gateway's control plane (ADR
// 0091 point 5 and its amendment for vbng #634; context/design/l2gw.md):
// the osvbng-l2gw module and its verifier, the circuits' arming and the
// static maps the access render places, and the frontend of access
// protocol L2GW, whose sessions are the lines a first frame makes.
// Identity, AAA, placement, accounting, the journal and the group's
// projection are the pipeline core's; this package owns the trigger,
// the handoff's resolution and the egress allocator.
package l2gw

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

//go:embed yang/osvbng-l2gw.yang
var l2gwYANG string

// Module is the osvbng-l2gw YANG module as loaded into the schema.
var Module = config.Module{Name: "osvbng-l2gw", YANG: l2gwYANG}

// AccessProtocol is the identity a line's session context records.
const AccessProtocol = "L2GW"

// Registration is what main hands the config component. No reconciler:
// a circuit's arming and its static line are rendered by the access
// reconciler with the circuit (Render), and a dynamic line is a session.
//
// Resilience contract (rule 10): an L2GW circuit, its arming and its
// static line are placed on every member that holds the circuit; a
// dynamic line is a session the core projects to every member of its
// group; the plugin gates both by the group's state; the allocator is
// derived from the journal (frontend.go), so a CP failover reads it
// back and a switchover touches nothing here.
func Registration() config.Registration {
	return config.Registration{
		Component: "l2gw",
		Modules:   []config.Module{Module},
		Verifiers: map[string]config.Verifier{"l2gw": verify},
	}
}

var (
	accessPath   = config.MustParsePath("/access")
	handoffsPath = config.MustParsePath("/subscriber-management/l2gw/handoff-groups")
)

// The tree as plain JSON decodes it: the circuits' l2gw binding and
// everything beside it the verifier reads, the terminators' and the
// groups' membership, the handoff groups.
type accessConfig struct {
	VxlanTerminators struct {
		VxlanTerminator []struct {
			Config struct {
				Name            string `json:"name"`
				ResilienceGroup string `json:"resilience-group"`
			} `json:"config"`
		} `json:"vxlan-terminator"`
	} `json:"vxlan-terminators"`
	Circuits struct {
		Circuit []circuit `json:"circuit"`
	} `json:"circuits"`
	ResilienceGroups struct {
		ResilienceGroup []struct {
			Config struct {
				Name string `json:"name"`
			} `json:"config"`
			Members struct {
				Member []struct {
					Config struct {
						UserPlane   string   `json:"user-plane"`
						LogicalPort []string `json:"logical-port"`
					} `json:"config"`
				} `json:"member"`
			} `json:"members"`
		} `json:"resilience-group"`
	} `json:"resilience-groups"`
}

type circuit struct {
	Config struct {
		ID                  string   `json:"id"`
		UnnumberedInterface string   `json:"unnumbered-interface"`
		PuntProtocol        []string `json:"punt-protocol"`
		ResilienceGroups    []string `json:"resilience-groups"`
		IpoeProfile         string   `json:"ipoe-profile"`
		PppoeProfile        string   `json:"pppoe-profile"`
		L2tpProfile         string   `json:"l2tp-profile"`
		SubscriberProfile   string   `json:"subscriber-profile"`
	} `json:"config"`
	Handover struct {
		Config struct {
			ParentType      string `json:"parent-type"`
			Port            string `json:"port"`
			VxlanTerminator string `json:"vxlan-terminator"`
		} `json:"config"`
		Tags struct {
			Tag []struct {
				Config struct {
					Position uint8  `json:"position"`
					Vid      uint32 `json:"vid"`
					Any      bool   `json:"any"`
					Tpid     string `json:"tpid"`
					VidLast  uint32 `json:"vid-last"`
				} `json:"config"`
			} `json:"tag"`
		} `json:"tags"`
	} `json:"handover"`
	Lac struct {
		Config struct {
			TunnelProfile string `json:"tunnel-profile"`
		} `json:"config"`
	} `json:"lac"`
	L2gw struct {
		Config struct {
			Mode         string `json:"mode"`
			HandoffGroup string `json:"handoff-group"`
			HandoffSvlan uint32 `json:"handoff-svlan"`
		} `json:"config"`
	} `json:"l2gw"`
}

// handoffGroup is one handoff group's configuration.
type handoffGroup struct {
	Name            string `json:"name"`
	ParentType      string `json:"parent-type"`
	Port            string `json:"port"`
	VxlanTerminator string `json:"vxlan-terminator"`
	OuterTpid       string `json:"outer-tpid"`
	SvlanFirst      uint32 `json:"svlan-first"`
	SvlanLast       uint32 `json:"svlan-last"`
	CvlanFirst      uint32 `json:"cvlan-first"`
	CvlanLast       uint32 `json:"cvlan-last"`
	KeepCvlan       bool   `json:"keep-cvlan"`
}

// The handover parent identities (osvbng-access).
const (
	parentPort  = "PORT"
	parentVXLAN = "VXLAN_TERMINATOR"
)

func decodeAt(t *config.Tree, p config.Path, into any) error {
	v, err := t.EncodeJSON(p, false, true)
	// Absent, or a schema without osvbng-l2gw (a CP or a test that loads
	// the access module alone): no L2GW configuration either way.
	if errors.Is(err, config.ErrNoNode) || errors.Is(err, config.ErrNoSchemaNode) {
		return nil
	}
	if err != nil { // covskip: the only EncodeJSON failure on a schema path is the absent node handled above
		return err
	}
	raw, err := json.Marshal(v)
	if err != nil { // covskip: a value the tree encoded always marshals back to JSON
		return err
	}
	return json.Unmarshal(raw, into)
}

// view is the configuration a verifier, the render and the frontend
// read, decoded once per tree.
type view struct {
	acc      accessConfig
	groups   map[string]handoffGroup
	circuits map[string]*circuit
	// terminator -> its resilience group; group -> its members.
	termGroup map[string]string
	members   map[string][]string
	logical   map[string]map[string][]string // group -> member -> logical ports
	// ports is which UPs hold a port, by role name.
	ports userplanes.Ports
}

func decode(t *config.Tree) (*view, error) {
	v := &view{groups: map[string]handoffGroup{}, circuits: map[string]*circuit{}, termGroup: map[string]string{},
		members: map[string][]string{}, logical: map[string]map[string][]string{}}
	if err := decodeAt(t, accessPath, &v.acc); err != nil { // covskip: decodeAt only fails in the two marked ways
		return nil, err
	}
	var hg struct {
		HandoffGroup []struct {
			Config handoffGroup `json:"config"`
		} `json:"handoff-group"`
	}
	if err := decodeAt(t, handoffsPath, &hg); err != nil { // covskip: decodeAt only fails in the two marked ways
		return nil, err
	}
	for _, g := range hg.HandoffGroup {
		v.groups[g.Config.Name] = g.Config
	}
	for i := range v.acc.Circuits.Circuit {
		c := &v.acc.Circuits.Circuit[i]
		v.circuits[c.Config.ID] = c
	}
	for _, tc := range v.acc.VxlanTerminators.VxlanTerminator {
		v.termGroup[tc.Config.Name] = tc.Config.ResilienceGroup
	}
	for _, g := range v.acc.ResilienceGroups.ResilienceGroup {
		v.logical[g.Config.Name] = map[string][]string{}
		for _, m := range g.Members.Member {
			v.members[g.Config.Name] = append(v.members[g.Config.Name], m.Config.UserPlane)
			v.logical[g.Config.Name][m.Config.UserPlane] = m.Config.LogicalPort
		}
	}
	ports, err := userplanes.DecodePorts(t)
	if err != nil { // covskip: DecodePorts only fails in its marked ways
		return nil, err
	}
	v.ports = ports
	return v, nil
}

// mode is the circuit's l2gw mode, "" for a circuit that is not one.
func (c *circuit) mode() string { return c.L2gw.Config.Mode }

// outer is the circuit's outer tag: its first VID, its last (the first
// when no range) and whether a second tag follows.
func (c *circuit) outer() (first, last uint32, tpid string, twoTags bool) {
	for _, tag := range c.Handover.Tags.Tag {
		switch tag.Config.Position {
		case 1:
			first, last, tpid = tag.Config.Vid, tag.Config.VidLast, tag.Config.Tpid
		case 2:
			twoTags = true
		}
	}
	if last == 0 {
		last = first
	}
	return first, last, tpid, twoTags
}

// groupsOf is the resilience groups a circuit's sessions may be placed
// in: a terminator's group for a circuit inside one, else the
// circuit's candidates, else every group a member of which lists the
// circuit's port.
func (v *view) groupsOf(c *circuit) []string {
	h := c.Handover.Config
	if h.ParentType == parentVXLAN {
		if g := v.termGroup[h.VxlanTerminator]; g != "" {
			return []string{g}
		}
		return nil
	}
	if len(c.Config.ResilienceGroups) > 0 {
		return c.Config.ResilienceGroups
	}
	var out []string
	for g, byMember := range v.logical {
		for _, ports := range byMember {
			if slices.Contains(ports, h.Port) {
				out = append(out, g)
				break
			}
		}
	}
	slices.Sort(out)
	return out
}

// verify (osvbng:validate "l2gw") holds design/l2gw.md's L1 to L9, each
// refused by name (rule 8a).
func verify(t *config.Tree) error {
	v, err := decode(t)
	if err != nil { // covskip: decode only fails in the marked ways
		return err
	}
	ports, err := userplanes.DecodePorts(t)
	if err != nil { // covskip: DecodePorts only fails in its marked ways
		return err
	}
	for _, g := range v.groups {
		if err := verifyHandoffGroup(g); err != nil {
			return err
		}
	}
	egress := map[string]string{} // handoff parent and S -> the static circuit leaving with it
	for i := range v.acc.Circuits.Circuit {
		c := &v.acc.Circuits.Circuit[i]
		if err := v.verifyCircuit(c, ports, egress); err != nil {
			return err
		}
	}
	return v.verifyParents(egress)
}

// circuitParent is the parent key a circuit's frames arrive on.
func circuitParent(c *circuit) string {
	if c.Handover.Config.ParentType == parentVXLAN {
		return ParentKey("", c.Handover.Config.VxlanTerminator)
	}
	return ParentKey(c.Handover.Config.Port, "")
}

// verifyParents holds every S-VLAN of a parent to one owner: bng_l2gw
// takes an armed or mapped S-VLAN before ethernet-input sees it, and a
// handoff's S-VLANs as a line's way back (L2GW-15).
//   - an L2GW circuit's range overlaps no other circuit's outer tag on
//     its parent, L2GW or not (the other's frames would be taken);
//   - a handoff group's allocator S range overlaps no circuit's outer
//     tag on its handoff parent and no static map's egress S there (a
//     line's pair would take that S's frames from the handoff).
func (v *view) verifyParents(egress map[string]string) error {
	type span struct {
		first, last uint32
		owner       string
		l2gw        bool
	}
	byParent := map[string][]span{}
	for i := range v.acc.Circuits.Circuit {
		c := &v.acc.Circuits.Circuit[i]
		first, last, _, _ := c.outer()
		if first == 0 {
			continue
		}
		byParent[circuitParent(c)] = append(byParent[circuitParent(c)], span{first, last, "circuit " + c.Config.ID, c.mode() != ""})
	}
	overlap := func(a, b span) bool { return a.first <= b.last && b.first <= a.last }
	for parent, spans := range byParent {
		for i := range spans {
			for j := i + 1; j < len(spans); j++ {
				// Two circuits that are not L2GW share an S-VLAN as
				// QinQ does, told apart by their C-VLANs (every IPoE
				// and PPPoE suite's access0 shape).
				if (spans[i].l2gw || spans[j].l2gw) && overlap(spans[i], spans[j]) {
					return fmt.Errorf("%s and %s share S-VLANs on %s: an L2GW circuit's range takes every frame of its S-VLANs", spans[i].owner, spans[j].owner, parent)
				}
			}
		}
	}
	for _, g := range v.groups {
		sf, sl := rangeOf(g.SvlanFirst, g.SvlanLast)
		if sf == 0 {
			continue
		}
		mine := span{sf, sl, "l2gw handoff-group " + g.Name, true}
		for _, s := range byParent[g.ParentKey()] {
			if overlap(mine, s) {
				return fmt.Errorf("%s's S-VLANs %d to %d on %s overlap %s's: a line's pair would take that circuit's frames", g.Name, sf, sl, g.ParentKey(), s.owner)
			}
		}
		for s := sf; s <= sl; s++ {
			if owner, ok := egress[fmt.Sprintf("%s/%d", g.ParentKey(), s)]; ok {
				return fmt.Errorf("%s's S-VLANs %d to %d on %s include S-VLAN %d, which circuit %s's static map leaves with", g.Name, sf, sl, g.ParentKey(), s, owner)
			}
		}
	}
	return nil
}

func verifyHandoffGroup(g handoffGroup) error {
	name := "l2gw handoff-group " + g.Name
	switch g.ParentType {
	case parentPort:
		if g.Port == "" {
			return fmt.Errorf("%s: parent-type PORT needs port", name)
		}
	case parentVXLAN:
		if g.VxlanTerminator == "" {
			return fmt.Errorf("%s: parent-type VXLAN_TERMINATOR needs vxlan-terminator", name)
		}
	default:
		return fmt.Errorf("%s: parent-type %s is not PORT or VXLAN_TERMINATOR", name, g.ParentType)
	}
	sf, sl := rangeOf(g.SvlanFirst, g.SvlanLast)
	cf, cl := rangeOf(g.CvlanFirst, g.CvlanLast)
	// L8.
	if sf > sl || cf > cl {
		return fmt.Errorf("%s: a range's first is above its last", name)
	}
	if g.SvlanLast != 0 && g.SvlanFirst == 0 || g.CvlanLast != 0 && g.CvlanFirst == 0 {
		return fmt.Errorf("%s: a range's last needs its first", name)
	}
	if g.CvlanFirst != 0 && g.SvlanFirst == 0 {
		return fmt.Errorf("%s: a C-VLAN range needs an S-VLAN range", name)
	}
	if g.KeepCvlan && g.CvlanFirst != 0 {
		return fmt.Errorf("%s: keep-cvlan and a C-VLAN range are two answers to one question", name)
	}
	return nil
}

// rangeOf is a first and last as the tree holds them, the last the
// first when absent.
func rangeOf(first, last uint32) (uint32, uint32) {
	if last == 0 {
		return first, first
	}
	return first, last
}

func (v *view) verifyCircuit(c *circuit, ports userplanes.Ports, egress map[string]string) error {
	name := "circuit " + c.Config.ID
	mode := c.mode()
	tags := c.Handover.Tags.Tag
	for _, tag := range tags {
		if tag.Config.VidLast == 0 {
			continue
		}
		// Decision 1: a range on an L2GW circuit's outer tag only.
		if mode == "" {
			return fmt.Errorf("%s: vid-last is an L2GW circuit's outer tag only (l2gw mode unset)", name)
		}
		if tag.Config.Position != 1 || tag.Config.Any {
			return fmt.Errorf("%s: vid-last is the outer tag's only", name)
		}
		if tag.Config.VidLast < tag.Config.Vid {
			return fmt.Errorf("%s: vid-last %d is below vid %d", name, tag.Config.VidLast, tag.Config.Vid)
		}
	}
	if mode == "" {
		return nil
	}
	cc := c.Config
	// L1: nothing terminates on an L2GW circuit.
	switch {
	case cc.IpoeProfile != "", cc.PppoeProfile != "", cc.L2tpProfile != "", c.Lac.Config.TunnelProfile != "":
		return fmt.Errorf("%s: an L2GW circuit sets no ipoe, pppoe or l2tp profile and no lac binding", name)
	case len(cc.PuntProtocol) > 0:
		return fmt.Errorf("%s: an L2GW circuit lists no punt-protocol (its mode arms its triggers)", name)
	case cc.UnnumberedInterface != "":
		return fmt.Errorf("%s: an L2GW circuit has no unnumbered-interface", name)
	}
	h := c.Handover.Config
	if h.ParentType != parentPort && h.ParentType != parentVXLAN {
		return fmt.Errorf("%s: an L2GW circuit's parent is a port or a VXLAN terminator", name)
	}
	// L2: one tag, or two with the inner any.
	first, last, _, twoTags := c.outer()
	switch {
	case len(tags) == 1 && first != 0 && !tags[0].Config.Any:
	case len(tags) == 2 && first != 0 && twoTags && innerAny(c):
	default:
		return fmt.Errorf("%s: an L2GW circuit's stack is one S-VLAN, or an S-VLAN and any C-VLAN", name)
	}
	l := c.L2gw.Config
	g, hasGroup := v.groups[l.HandoffGroup]
	if l.HandoffGroup != "" && !hasGroup { // covskip: the leafref refuses an unknown handoff group before verifiers run
		return fmt.Errorf("%s: handoff-group %s is not configured", name, l.HandoffGroup)
	}
	if mode == "STATIC" {
		// L5.
		if !hasGroup {
			return fmt.Errorf("%s: a static L2GW circuit needs a handoff-group", name)
		}
	} else {
		// L3, L4.
		if cc.SubscriberProfile == "" {
			return fmt.Errorf("%s: a %s L2GW circuit needs a subscriber-profile (its lines are authenticated)", name, mode)
		}
		if l.HandoffSvlan != 0 {
			return fmt.Errorf("%s: handoff-svlan is a static map's; a %s line's egress is AAA's or the allocator's", name, mode)
		}
	}
	groups := v.groupsOf(c)
	if hasGroup {
		if err := v.verifyHandoff(name, g, groups, h.Port, ports); err != nil {
			return err
		}
	}
	if mode != "STATIC" {
		return nil
	}
	if len(groups) > 1 {
		return fmt.Errorf("%s: a static L2GW circuit is in one resilience group at most, not %v", name, groups)
	}
	out := staticOuter(l.HandoffSvlan, g)
	if out != 0 && first != last {
		return fmt.Errorf("%s: an S-VLAN range leaves its handoff with each S as it is; one egress S (handoff-svlan or the group's svlan) would name every S of the range", name)
	}
	// L9: one egress S on one handoff names one static line.
	parent := g.ParentKey()
	for s := first; s <= last; s++ {
		e := s
		if out != 0 {
			e = out
		}
		key := fmt.Sprintf("%s/%d", parent, e)
		if other, ok := egress[key]; ok {
			return fmt.Errorf("%s: S-VLAN %d leaves handoff-group %s as circuit %s does; a frame from the handoff would name both", name, e, g.Name, other)
		}
		egress[key] = c.Config.ID
	}
	return nil
}

// verifyHandoff is L6 and L7: the handoff exists wherever the
// circuit's lines are active.
func (v *view) verifyHandoff(name string, g handoffGroup, groups []string, accessPort string, ports userplanes.Ports) error {
	if g.ParentType == parentVXLAN {
		tg := v.termGroup[g.VxlanTerminator]
		if len(groups) != 1 || groups[0] != tg {
			return fmt.Errorf("%s: handoff-group %s leaves through vxlan-terminator %s of resilience-group %s, and the circuit's lines are in %v: the terminator's VTEP draws its traffic to its own group's active member", name, g.Name, g.VxlanTerminator, tg, groups)
		}
		return nil
	}
	var ups []string
	for _, grp := range groups {
		ups = append(ups, v.members[grp]...)
	}
	if len(groups) == 0 {
		ups = ports[accessPort]
	}
	for _, up := range ups {
		if !slices.Contains(ports[g.Port], up) {
			return fmt.Errorf("%s: handoff-group %s leaves through port %s, which user-plane %s does not have", name, g.Name, g.Port, up)
		}
	}
	return nil
}

func innerAny(c *circuit) bool {
	for _, tag := range c.Handover.Tags.Tag {
		if tag.Config.Position == 2 {
			return tag.Config.Any
		}
	}
	return false // covskip: called only for a two-tag stack
}

// staticOuter is the egress S of a static map: handoff-svlan, else the
// handoff group's one S, else 0 (each S as it arrived).
func staticOuter(handoffSvlan uint32, g handoffGroup) uint32 {
	if handoffSvlan != 0 {
		return handoffSvlan
	}
	if f, l := rangeOf(g.SvlanFirst, g.SvlanLast); f != 0 && f == l {
		return f
	}
	return 0
}

// tpid is the contract's TPID of a handoff group's outer tag (L2GW-14).
func (g handoffGroup) tpid() upv1.Tpid {
	// The leaf's enums are the contract's, less its prefix.
	if t := upv1.Tpid(upv1.Tpid_value["TPID_"+g.OuterTpid]); t != upv1.Tpid_TPID_UNSPECIFIED {
		return t
	}
	return upv1.Tpid_TPID_DOT1AD
}

// parent is the handoff group's Handover parent.
func (g handoffGroup) handover() *upv1.Handover {
	if g.ParentType == parentVXLAN {
		return &upv1.Handover{Parent: &upv1.Handover_VxlanTerminator{VxlanTerminator: g.VxlanTerminator}}
	}
	return &upv1.Handover{Parent: &upv1.Handover_Port{Port: g.Port}}
}

var modes = map[string]upv1.L2GwMode{
	"STATIC": upv1.L2GwMode_L2GW_MODE_STATIC,
	"DHCP":   upv1.L2GwMode_L2GW_MODE_DHCP,
	"PACKET": upv1.L2GwMode_L2GW_MODE_PACKET,
}

// Arming is every L2GW circuit's arming by circuit id, for the access
// render to set on the circuit's entity (design/l2gw.md The CP). A
// static circuit's carries its map, configuration that lives with the
// circuit (R-173 deletes sessions, never a static map), and the group
// gating it: its one group, "" for none.
func Arming(t *config.Tree) (map[string]*upv1.L2GwArming, error) {
	v, err := decode(t)
	if err != nil { // covskip: decode only fails in the marked ways
		return nil, err
	}
	out := map[string]*upv1.L2GwArming{}
	for i := range v.acc.Circuits.Circuit {
		c := &v.acc.Circuits.Circuit[i]
		mode, ok := modes[c.mode()]
		if !ok {
			continue
		}
		a := &upv1.L2GwArming{Mode: mode}
		if mode == upv1.L2GwMode_L2GW_MODE_STATIC {
			g := v.groups[c.L2gw.Config.HandoffGroup]
			a.Handoff = g.handover()
			if s := staticOuter(c.L2gw.Config.HandoffSvlan, g); s != 0 {
				a.Handoff.Stack = []*upv1.Tag{{Vid: s, Tpid: g.tpid()}}
			}
			if groups := v.groupsOf(c); len(groups) == 1 {
				a.SrgId = groups[0]
			}
		}
		out[c.Config.ID] = a
	}
	return out, nil
}
