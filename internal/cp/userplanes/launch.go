// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package userplanes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"google.golang.org/protobuf/proto"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// Placer is what the reconciler renders into (cp.Server).
type Placer interface {
	PlacedEntities(logicalUP string) []*upv1.Entity
	PlacedUPs() []string
	ApplyTo(logicalUP string, upserts []*upv1.Entity, deletions []*upv1.Deletion) (uint64, error)
}

// workers is the leaf's union: a number, or AUTO for as many as the user
// plane's machine allows when its dataplane starts (ADR 0136).
type workers struct {
	count uint32
	auto  bool
}

func (w *workers) UnmarshalJSON(b []byte) error {
	if string(b) == `"AUTO"` {
		*w = workers{auto: true}
		return nil
	}
	*w = workers{}
	return json.Unmarshal(b, &w.count)
}

// launchConfig is user-plane/dataplane/config; an absent leaf is the
// dataplane's default, carried as zero on the wire.
type launchConfig struct {
	Workers       *workers `json:"workers"`
	PacketBuffers *uint32  `json:"packet-buffers"`
	HeapSize      *uint32  `json:"heap-size"`
	StatsSize     *uint32  `json:"stats-size"`
	// Profile is the plugin set (ADR 0062 point 13), BNG materialised by
	// the schema's default whenever the container exists.
	Profile string `json:"profile"`
	// JumboFrames is the leaf as given, nil when it is not: the two
	// are told apart (Reconcile).
	JumboFrames *bool `json:"jumbo-frames"`
	// The ring sizes of every port of the user plane (ADR 0148).
	RxDescriptors *uint32 `json:"rx-descriptors"`
	TxDescriptors *uint32 `json:"tx-descriptors"`
}

// verifyDescriptors (osvbng:validate "ring-descriptors", ADR 0148): a
// ring is a power of two, which the schema's range cannot say, and a
// port's own size is refused where the operator named a kernel
// interface as the port's device: af_packet has no ring of the
// dataplane's, and a size that did nothing would read as taken. The
// user plane's size passes such a port by.
func verifyDescriptors(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the marked ways
		return err
	}
	ring := func(what string, n *uint32) error {
		if n != nil && *n&(*n-1) != 0 {
			return fmt.Errorf("%s %d is not a power of two", what, *n)
		}
		return nil
	}
	for _, up := range cfg.UserPlane {
		who := "user-plane " + up.Config.Name
		if lc := up.Dataplane.Config; lc != nil {
			if err := errors.Join(ring(who+": rx-descriptors", lc.RxDescriptors), ring(who+": tx-descriptors", lc.TxDescriptors)); err != nil {
				return err
			}
		}
		for _, p := range up.Ports.Port {
			c := p.Config
			if c.RxDescriptors == nil && c.TxDescriptors == nil {
				continue
			}
			port := who + " port " + c.Name
			if err := errors.Join(ring(port+": rx-descriptors", c.RxDescriptors), ring(port+": tx-descriptors", c.TxDescriptors)); err != nil {
				return err
			}
			for _, d := range c.Device {
				if !strings.Contains(d, ":") {
					return fmt.Errorf("%s: its device %s is a kernel interface, whose ring is the kernel's and not the port's to size", port, d)
				}
			}
		}
	}
	return nil
}

// singleSegmentMTU is the largest port MTU one receive buffer carries
// (ADR 0114 point 4); the VPP driver holds the same number, where a
// port over it is refused on a dataplane started single-segment.
const singleSegmentMTU = 2000

// profileOf maps the leaf to the contract's enum; the default BNG and an
// unset leaf are the same plugin set.
func profileOf(profile string) upv1.DataplaneLaunch_Profile {
	if profile == "CGNAT" {
		return upv1.DataplaneLaunch_PROFILE_CGNAT
	}
	return upv1.DataplaneLaunch_PROFILE_BNG
}

const launchType = "dataplane_launch"

// value is a leaf as the contract carries it: zero where it is unset,
// which the UP reads as its own default.
func value(leaf *uint32) uint32 {
	if leaf == nil {
		return 0
	}
	return *leaf
}

// verifyProfile (osvbng:validate "dataplane-profile"): a CGNAT profile
// loads no session plugin, so an access circuit whose handover port the
// user plane holds could never come up there; refused at commit naming
// the circuit (design/cgnat.md, the fourth section's verifier list).
func verifyProfile(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the marked ways
		return err
	}
	cgnat := map[string]bool{}
	for _, up := range cfg.UserPlane {
		if up.Dataplane.Config != nil && up.Dataplane.Config.Profile == "CGNAT" {
			cgnat[up.Config.Name] = true
		}
	}
	if len(cgnat) == 0 {
		return nil
	}
	ports, err := DecodePorts(t)
	if err != nil { // covskip: decode only fails in the marked ways
		return err
	}
	var access struct {
		VxlanTerminators struct {
			VxlanTerminator []struct {
				Config struct {
					Name            string `json:"name"`
					ResilienceGroup string `json:"resilience-group"`
				} `json:"config"`
			} `json:"vxlan-terminator"`
		} `json:"vxlan-terminators"`
		Circuits struct {
			Circuit []struct {
				Config struct {
					ID string `json:"id"`
				} `json:"config"`
				Handover struct {
					Config struct {
						Port            string `json:"port"`
						VxlanTerminator string `json:"vxlan-terminator"`
					} `json:"config"`
				} `json:"handover"`
			} `json:"circuit"`
		} `json:"circuits"`
		ResilienceGroups struct {
			ResilienceGroup []struct {
				Config struct {
					Name string `json:"name"`
				} `json:"config"`
				Members struct {
					Member []struct {
						Config struct {
							UserPlane string `json:"user-plane"`
						} `json:"config"`
					} `json:"member"`
				} `json:"members"`
			} `json:"resilience-group"`
		} `json:"resilience-groups"`
	}
	if err := t.Decode(accessPath, &access); err != nil && !errors.Is(err, config.ErrNoNode) && !errors.Is(err, config.ErrNoSchemaNode) { // covskip: the only decode failures on this path are the two handled here
		return err
	}
	// A VXLAN terminator is held by every member of its group, and the
	// circuits inside it with it (design/vxlan.md "The CP render"): its
	// holders are the group's members, as a port's are the user planes
	// that have it.
	members := map[string][]string{}
	for _, g := range access.ResilienceGroups.ResilienceGroup {
		for _, m := range g.Members.Member {
			members[g.Config.Name] = append(members[g.Config.Name], m.Config.UserPlane)
		}
	}
	for _, vt := range access.VxlanTerminators.VxlanTerminator {
		ports[vt.Config.Name] = members[vt.Config.ResilienceGroup]
	}
	for _, c := range access.Circuits.Circuit {
		parent := c.Handover.Config.Port
		if vt := c.Handover.Config.VxlanTerminator; vt != "" {
			parent = vt // set only on a VXLAN_TERMINATOR parent, which has no port
		}
		for _, up := range ports[parent] {
			if cgnat[up] {
				return fmt.Errorf("user-plane %s: profile CGNAT loads no session plugin and circuit %s rides its port %q", up, c.Config.ID, parent)
			}
		}
	}
	return nil
}

var accessPath = config.MustParsePath("/access")

// classify (ULS-1, ULS-2): every change under a UP's dataplane
// container is a startup knob, dataplane-restart, naming the UP. The
// datastore accepts and stages it (CFG-45); the reconciler below
// still places the entity, because the UP must hold the settings to
// start with them (ADR 0048 point 2).
func classify(c config.Change) (config.Impact, string) {
	p := c.Path
	if len(p) >= 3 && p[0].Name == "user-planes" && p[1].Name == "user-plane" && p[2].Name == "dataplane" {
		return config.DataplaneRestart, "user-plane " + p[1].Keys["name"]
	}
	// A port's aggregation (ADR 0111 point 4, AGG-6): what the
	// dataplane fixes when it makes the aggregate is a startup knob of
	// the same kind; min-links is the UP's own and is hitless. A change
	// that names the container and no leaf (its removal) is classed by
	// the worst it can hold.
	if len(p) >= 6 && p[0].Name == "user-planes" && p[1].Name == "user-plane" && p[2].Name == "ports" &&
		p[4].Name == "aggregation" && aggregationRestarts(p[len(p)-1].Name) {
		return config.DataplaneRestart, "user-plane " + p[1].Keys["name"] + " port " + p[3].Keys["name"]
	}
	// A port's devices (ADR 0127 point 5) and its ring sizes (ADR 0148):
	// VPP takes both when it starts.
	if len(p) >= 6 && p[0].Name == "user-planes" && p[1].Name == "user-plane" && p[2].Name == "ports" &&
		p[4].Name == "config" && (p[5].Name == "device" || p[5].Name == "rx-descriptors" || p[5].Name == "tx-descriptors") {
		return config.DataplaneRestart, "user-plane " + p[1].Keys["name"] + " port " + p[3].Keys["name"]
	}
	return config.Hitless, ""
}

// classifier is classify, and for an entry that comes or goes whole, a
// user plane or one of its ports, the worst of what it holds: the diff
// has one change for it, at its own path (osvbng #799). A user plane
// that is not associated has no running dataplane as far as anyone
// knows, and takes the settings when it starts, so configuring one
// before it exists asks for nothing.
func classifier(src Source) config.Classifier {
	return func(c config.Change) (config.Impact, string) {
		impact, what := classify(c)
		p := c.Path
		if len(p) < 2 || p[0].Name != "user-planes" || p[1].Name != "user-plane" ||
			src == nil || !src.Associated(p[1].Keys["name"]) {
			return impact, what
		}
		for _, held := range c.Content() {
			// A port that comes with its user plane is an entry too.
			for _, h := range append(held.Content(), held) {
				if i, w := classify(h); i > impact {
					impact, what = i, w
				}
			}
		}
		return impact, what
	}
}

type reconciler struct{ placer Placer }

func (r *reconciler) Name() string  { return "sci-render" }
func (r *reconciler) Priority() int { return 0 }

// rendered are the entity types this module places; anything else on
// a UP is another module's.
var rendered = map[string]bool{launchType: true, portType: true, puntPolicerType: true}

// puntPolicerType is the contract's node-wide punt rate (v0.19), one per
// protocol the operator sized, id the protocol's name.
const puntPolicerType = "punt_policer"

// Reconcile places on each UP its DataplanePorts (ports.go), its
// PuntPolicers, and one DataplaneLaunch, id the UP's name, when it has
// a launch setting, and deletes what is no longer configured (ULS-4): a
// UP that loses its settings returns to the defaults at its next start,
// a port that is no longer named goes down, and a protocol no longer
// listed gets the dataplane's default rate back.
func (r *reconciler) Reconcile(_ context.Context, committed *config.Tree) (int, error) {
	cfg, err := decode(committed)
	if err != nil { // covskip: decode only fails in the ways marked there
		return 0, err
	}
	desired := map[string][]*upv1.Entity{}
	for _, up := range cfg.UserPlane {
		name := up.Config.Name
		for _, p := range up.Ports.Port {
			desired[name] = append(desired[name], portEntity(p.Config.Name, p.Config.MTU, p.Config.FlowControl,
				p.Aggregation.Config, p.Config.Device))
		}
		for _, p := range up.PuntPolicers.PuntPolicer {
			pp := &upv1.PuntPolicer{Id: p.Config.Protocol,
				Protocol: upv1.PuntProtocol(upv1.PuntProtocol_value["PUNT_PROTOCOL_"+p.Config.Protocol]),
				RatePps:  float64(p.Config.RatePps)}
			if p.Config.Burst != nil {
				pp.Burst = *p.Config.Burst
			}
			desired[name] = append(desired[name], &upv1.Entity{Kind: &upv1.Entity_PuntPolicer{PuntPolicer: pp}})
		}
		lc := up.Dataplane.Config
		// ADR 0114 point 3: the operator's word where the leaf is
		// given; not given, the ports decide, so a user plane whose
		// port needs more than one buffer starts multi-segment with
		// no leaf (a configuration from before the setting keeps its
		// jumbo ports across an upgrade and a restart).
		jumbo := false
		if lc != nil && lc.JumboFrames != nil {
			jumbo = *lc.JumboFrames
		} else {
			for _, p := range up.Ports.Port {
				if p.Config.MTU != nil && *p.Config.MTU > singleSegmentMTU {
					jumbo = true
				}
			}
		}
		if lc == nil {
			lc = &launchConfig{}
		}
		// The rings are the launch's (ADR 0148): the user plane's for
		// every port, and each port's own beside them, by role.
		var rings []*upv1.PortDescriptors
		for _, p := range up.Ports.Port {
			if c := p.Config; c.RxDescriptors != nil || c.TxDescriptors != nil {
				rings = append(rings, &upv1.PortDescriptors{Port: c.Name, RxDescriptors: value(c.RxDescriptors), TxDescriptors: value(c.TxDescriptors)})
			}
		}
		if !jumbo && lc.Workers == nil && lc.PacketBuffers == nil && lc.HeapSize == nil && lc.StatsSize == nil && lc.Profile == "" &&
			lc.RxDescriptors == nil && lc.TxDescriptors == nil && rings == nil {
			continue
		}
		e := &upv1.DataplaneLaunch{Id: name, Profile: profileOf(lc.Profile), JumboFrames: jumbo,
			RxDescriptors: value(lc.RxDescriptors), TxDescriptors: value(lc.TxDescriptors), PortDescriptors: rings}
		if lc.Workers != nil {
			e.Workers, e.WorkersAuto, e.WorkersGiven = lc.Workers.count, lc.Workers.auto, true
		}
		if lc.PacketBuffers != nil {
			e.PacketBuffers = *lc.PacketBuffers
		}
		if lc.HeapSize != nil {
			e.HeapSizeMb = *lc.HeapSize
		}
		if lc.StatsSize != nil {
			e.StatsSizeMb = *lc.StatsSize
		}
		desired[name] = append(desired[name], &upv1.Entity{Kind: &upv1.Entity_DataplaneLaunch{DataplaneLaunch: e}})
	}
	ups := map[string]bool{}
	for up := range desired {
		ups[up] = true
	}
	for _, up := range r.placer.PlacedUPs() {
		ups[up] = true
	}
	applied := 0
	for up := range ups {
		n, err := r.place(up, desired[up])
		applied += n
		if err != nil {
			return applied, err
		}
	}
	return applied, nil
}

// place converges one UP's entities of this module in one Apply: an
// upsert for each that differs from what is placed, a deletion for
// each placed one no longer wanted.
func (r *reconciler) place(up string, want []*upv1.Entity) (int, error) {
	have := map[[2]string]*upv1.Entity{}
	for _, e := range r.placer.PlacedEntities(up) {
		if typeName, id, _ := contract.EntityKey(e); rendered[typeName] {
			have[[2]string{typeName, id}] = e
		}
	}
	var upserts []*upv1.Entity
	for _, e := range want {
		typeName, id, _ := contract.EntityKey(e)
		key := [2]string{typeName, id}
		if h, ok := have[key]; !ok || !proto.Equal(h, e) {
			upserts = append(upserts, e)
		}
		delete(have, key)
	}
	var dels []*upv1.Deletion
	for key := range have {
		dels = append(dels, &upv1.Deletion{EntityType: key[0], EntityId: key[1]})
	}
	if len(upserts) == 0 && len(dels) == 0 {
		return 0, nil
	}
	if _, err := r.placer.ApplyTo(up, upserts, dels); err != nil {
		return 0, fmt.Errorf("place on %q: %w", up, err)
	}
	return len(upserts) + len(dels), nil
}
