// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package qos

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

// The port tree (ADR 0060 point 5; context/design/qos.md, "The port
// tree"; TR-101 5.2 R-196 to R-203): the logical port's qos container
// this module augments onto user-planes, its verifier, the decode the
// reconciler and the pipeline read, and the second reconciler, which
// projects each port's tree to the one UP whose port it is as a
// PortScheduler entity named by the port (rule 5). The leaf `rate` is
// the switch (YM-14, no presence container): a port with a rate
// carries a tree, one without carries none and lists no group.

var userPlanesPath = config.MustParsePath("/user-planes")

// The user-planes subtree as this module reads it: each UP's ports and
// their qos augment, as plain JSON decodes them (defaults materialised,
// so an absent weight reads 1).
type userPlanesTree struct {
	UserPlane []struct {
		Config struct {
			Name string `json:"name"`
		} `json:"config"`
		Ports struct {
			Port []struct {
				Config struct {
					Name string  `json:"name"`
					MTU  *uint32 `json:"mtu"`
				} `json:"config"`
				Qos *struct {
					Config struct {
						Rate  *uint64 `json:"rate"`
						Burst *uint32 `json:"burst"`
					} `json:"config"`
					SvlanGroups struct {
						SvlanGroup []struct {
							Config svlanGroupConfig `json:"config"`
						} `json:"svlan-group"`
					} `json:"svlan-groups"`
				} `json:"qos"`
			} `json:"port"`
		} `json:"ports"`
	} `json:"user-plane"`
}

type svlanGroupConfig struct {
	Name   string   `json:"name"`
	Svids  []string `json:"svids"`
	Rate   *uint64  `json:"rate"`
	Burst  *uint32  `json:"burst"`
	Weight uint32   `json:"weight"`
}

var accessPath = config.MustParsePath("/access")

// terminatorMTUs is each VXLAN terminator's mtu by its name, read by
// path: osvbng-access's package cannot be imported here, since the
// pipeline imports this one and access's tests import the pipeline. A
// schema assembled without osvbng-access has none.
func terminatorMTUs(t *config.Tree) (map[string]uint32, error) {
	var access struct {
		VxlanTerminators struct {
			VxlanTerminator []struct {
				Config struct {
					Name string `json:"name"`
					MTU  uint32 `json:"mtu"`
				} `json:"config"`
			} `json:"vxlan-terminator"`
		} `json:"vxlan-terminators"`
	}
	if err := t.Decode(accessPath, &access); err != nil && !errors.Is(err, config.ErrNoSchemaNode) { // covskip: the only decode failure on a schema path is the absent schema handled here
		return nil, err
	}
	out := map[string]uint32{}
	for _, tc := range access.VxlanTerminators.VxlanTerminator {
		out[tc.Config.Name] = tc.Config.MTU
	}
	return out, nil
}

func decodeUserPlanes(t *config.Tree) (userPlanesTree, error) {
	var cfg userPlanesTree
	if err := t.Decode(userPlanesPath, &cfg); err != nil && !isNoNode(err) { // covskip: the only decode failure on a schema path is the absent node handled here
		return cfg, err
	}
	return cfg, nil
}

// parseVlanSet is one svids entry as the tree holds it, "N" or "N-M",
// as the contract's range; the pattern admits the digits, the bounds
// and the order are checked here (osvbng:validate qos-port).
func parseVlanSet(s string) (*upv1.VlanRange, error) {
	lo, hi, found := strings.Cut(s, "-")
	if !found {
		hi = lo
	}
	low, err := strconv.ParseUint(lo, 10, 32)
	if err != nil { // covskip: the leaf's pattern admits digits alone
		return nil, fmt.Errorf("svid %q: %w", s, err)
	}
	high, err := strconv.ParseUint(hi, 10, 32)
	if err != nil { // covskip: as above
		return nil, fmt.Errorf("svid %q: %w", s, err)
	}
	if low < 1 || high > 4094 || low > high {
		return nil, fmt.Errorf("svid %q is not a value or range within 1 to 4094 in order", s)
	}
	return &upv1.VlanRange{Low: uint32(low), High: uint32(high)}, nil
}

// verifyPorts (osvbng:validate "qos-port") refuses at commit a tree that
// could not be built as written (ADR 0060 point 5): a group under a
// port with no rate (the rate is the tree), a port rate without its
// burst or a burst without the rate, a burst below the port's MTU (the
// scheduler's rule: a bucket that cannot hold one frame releases
// nothing; nothing derives it, rule 8a), a group rate above its port's
// (a cap that never binds), a group burst without a rate or a rate
// without a burst, a malformed or out-of-order S-VID entry, and an
// S-VID in two groups of one port (a circuit's outer tag names one
// group). The sum of the groups' rates may exceed the port's, and the
// subscribers' their group's: oversubscription is the operator's
// ordinary case and the DRR shares the parent then.
//
// A tree on the name of a VXLAN terminator is refused (design/vxlan.md
// T7; ADR 0091 point 6, VXL-12): no scheduler tree is rooted at a
// tunnel, and per-session QoS inside one needs none. osvbng-access's T4
// refuses a port of that name in the first place; this is the tree's
// own reason, said where the tree is verified.
func verifyPorts(t *config.Tree) error {
	cfg, err := decodeUserPlanes(t)
	if err != nil { // covskip: decode only fails in the marked way
		return err
	}
	terminators, err := terminatorMTUs(t)
	if err != nil { // covskip: the path is a compiled-in module's
		return err
	}
	for _, up := range cfg.UserPlane {
		for _, p := range up.Ports.Port {
			if p.Qos == nil {
				continue
			}
			where := fmt.Sprintf("user-plane %s port %s", up.Config.Name, p.Config.Name)
			mtu := uint32(userplanes.DefaultMTU)
			if p.Config.MTU != nil {
				mtu = *p.Config.MTU
			}
			rate, burst := p.Qos.Config.Rate, p.Qos.Config.Burst
			if rate == nil {
				if burst != nil {
					return fmt.Errorf("%s: qos burst without a rate; the rate is the tree", where)
				}
				if len(p.Qos.SvlanGroups.SvlanGroup) > 0 {
					return fmt.Errorf("%s: svlan-groups without a qos rate; the rate is the tree", where)
				}
				continue
			}
			if _, ok := terminators[p.Config.Name]; ok {
				return fmt.Errorf("%s: a port tree on the name of vxlan-terminator %s; a terminator carries no tree (ADR 0091 point 6; design/vxlan.md T7)", where, p.Config.Name)
			}
			if *rate == 0 {
				return fmt.Errorf("%s: qos rate must be above zero", where)
			}
			if burst == nil || *burst == 0 {
				return fmt.Errorf("%s: qos rate needs a burst above zero", where)
			}
			if *burst < mtu {
				return fmt.Errorf("%s: qos burst %d bytes is below the port MTU %d, so a full frame could never be released", where, *burst, mtu)
			}
			holder := map[uint32]string{}
			for _, g := range p.Qos.SvlanGroups.SvlanGroup {
				c := g.Config
				gw := fmt.Sprintf("%s svlan-group %s", where, c.Name)
				if (c.Rate == nil) != (c.Burst == nil) {
					return fmt.Errorf("%s: rate and burst go together", gw)
				}
				if c.Rate != nil {
					if *c.Rate == 0 || *c.Burst == 0 {
						return fmt.Errorf("%s: rate and burst must be above zero", gw)
					}
					if *c.Rate > *rate {
						return fmt.Errorf("%s: rate %d is above the port's %d", gw, *c.Rate, *rate)
					}
					if *c.Burst < mtu {
						return fmt.Errorf("%s: burst %d bytes is below the port MTU %d", gw, *c.Burst, mtu)
					}
				}
				for _, s := range c.Svids {
					r, err := parseVlanSet(s)
					if err != nil {
						return fmt.Errorf("%s: %w", gw, err)
					}
					for v := r.Low; v <= r.High; v++ {
						if other, taken := holder[v]; taken && other != c.Name {
							return fmt.Errorf("%s: svid %d is also in svlan-group %s; a circuit's outer tag names one group", gw, v, other)
						}
						holder[v] = c.Name
					}
				}
			}
		}
	}
	return nil
}

// PortSchedulers is every committed port tree as the contract carries
// it (ADR 0060 point 8), by UP name then port name: the entity the
// reconciler places and the pipeline's view reads for the gate. A port
// without a rate has no tree and no entry.
func PortSchedulers(t *config.Tree) (map[string]map[string]*upv1.PortScheduler, error) {
	cfg, err := decodeUserPlanes(t)
	if err != nil { // covskip: decode only fails in the marked way
		return nil, err
	}
	out := map[string]map[string]*upv1.PortScheduler{}
	for _, up := range cfg.UserPlane {
		for _, p := range up.Ports.Port {
			if p.Qos == nil || p.Qos.Config.Rate == nil {
				continue
			}
			ps := &upv1.PortScheduler{Id: p.Config.Name, RateBps: *p.Qos.Config.Rate}
			if p.Qos.Config.Burst != nil {
				ps.BurstBytes = *p.Qos.Config.Burst
			}
			for _, g := range p.Qos.SvlanGroups.SvlanGroup {
				c := g.Config
				sg := &upv1.SvlanGroup{Name: c.Name, Weight: c.Weight}
				if c.Rate != nil {
					sg.RateBps = *c.Rate
				}
				if c.Burst != nil {
					sg.BurstBytes = *c.Burst
				}
				for _, s := range c.Svids {
					r, err := parseVlanSet(s)
					if err != nil { // covskip: the verifier refused it before the commit
						return nil, err
					}
					sg.Svids = append(sg.Svids, r)
				}
				ps.Groups = append(ps.Groups, sg)
			}
			if out[up.Config.Name] == nil {
				out[up.Config.Name] = map[string]*upv1.PortScheduler{}
			}
			out[up.Config.Name][p.Config.Name] = ps
		}
	}
	return out, nil
}

const portSchedulerType = "port_scheduler"

type portReconciler struct{ placer Placer }

func (r *portReconciler) Name() string  { return "port-schedulers" }
func (r *portReconciler) Priority() int { return 0 }

// Reconcile projects each port's tree to the one user plane whose port
// it is (a port is the UP's, ADR 0030; the scheduler profiles went to
// every UP because a profile is everyone's, a tree is one port's) as a
// PortScheduler named by the port, with the upsert-and-delete diff
// against PlacedEntities: an unchanged tree sends nothing (QOS-41), a
// container that lost its rate deletes the entity. A UP that has
// associated without qos_hierarchy and whose tree names a port
// receives none and the component stays unconverged naming it (the
// scheduler-profiles reconciler's shape); a UP that has not associated
// is placed and its apply result says the rest.
func (r *portReconciler) Reconcile(_ context.Context, committed *config.Tree) (int, error) {
	trees, err := PortSchedulers(committed)
	if err != nil { // covskip: decode only fails in the marked way
		return 0, err
	}
	ups, err := userplanes.Names(committed)
	if err != nil { // covskip: the user-planes decode only fails in its marked ways
		return 0, err
	}
	slices.Sort(ups)
	applied := 0
	var errs []error
	for _, up := range ups {
		want := map[string]*upv1.Entity{}
		for port, ps := range trees[up] {
			want[port] = &upv1.Entity{Kind: &upv1.Entity_PortScheduler{PortScheduler: ps}}
		}
		if len(want) > 0 {
			if caps, known := r.placer.Capabilities(up); known && !caps.GetQosHierarchy() {
				errs = append(errs, fmt.Errorf("user-plane %s does not advertise qos_hierarchy; its port schedulers are not placed", up))
				continue
			}
		}
		n, err := r.place(up, want)
		applied += n
		if err != nil {
			return applied, err
		}
	}
	return applied, errors.Join(errs...)
}

func (r *portReconciler) place(up string, want map[string]*upv1.Entity) (int, error) {
	have := map[string]*upv1.Entity{}
	for _, e := range r.placer.PlacedEntities(up) {
		typeName, id, _ := contract.EntityKey(e)
		if typeName == portSchedulerType {
			have[id] = e
		}
	}
	var upserts []*upv1.Entity
	var dels []*upv1.Deletion
	ids := make([]string, 0, len(want))
	for id := range want {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		if cur, ok := have[id]; !ok || !proto.Equal(cur, want[id]) {
			upserts = append(upserts, want[id])
		}
	}
	haveIDs := make([]string, 0, len(have))
	for id := range have {
		haveIDs = append(haveIDs, id)
	}
	slices.Sort(haveIDs)
	for _, id := range haveIDs {
		if _, ok := want[id]; !ok {
			dels = append(dels, &upv1.Deletion{EntityType: portSchedulerType, EntityId: id})
		}
	}
	if len(upserts) == 0 && len(dels) == 0 {
		return 0, nil
	}
	if _, err := r.placer.ApplyTo(up, upserts, dels); err != nil {
		return 0, fmt.Errorf("place on %q: %w", up, err)
	}
	return len(upserts) + len(dels), nil
}
