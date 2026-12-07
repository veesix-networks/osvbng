// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package qos owns the qos root of the configuration tree (ADR 0060;
// context/design/qos.md): the policer and scheduler profiles a service
// profile names, the profile's qos container, the subscriber's QoS
// counters and the logical port's tree (ports.go). It is a config
// component in the ADR 0019 shape with verifiers, a classifier and two
// reconcilers: a policer is per session, carried inline on the
// ServiceBundle the pipeline's services stage builds from the view
// here, so nothing of it is projected (ADR 0060 point 8); a scheduler
// profile is a shape many sessions share, so it is projected to every
// UP as a SchedulerProfile entity and the session carries its id with
// the rate; a port's tree is one UP's, projected to that UP as a
// PortScheduler named by the port (point 5).
//
// Resilience contract (rule 10): a policer's values and a scheduler's
// rate are the same on every member of a group (the session entity
// carries them), every member holds every profile and each its own
// ports' trees, nothing here changes on a switchover, and everything
// lives in the committed tree every CP replica reads.
package qos

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

//go:embed yang/osvbng-qos.yang
var qosYANG string

// Module is the qos YANG module as loaded into the schema.
var Module = config.Module{Name: "osvbng-qos", YANG: qosYANG}

// Placer is what the reconciler renders into (cp.Server), the shape the
// network-instances reconciler takes, plus the capability view the
// scheduler gate reads (ADR 0060 point 8).
type Placer interface {
	PlacedEntities(logicalUP string) []*upv1.Entity
	ApplyTo(logicalUP string, upserts []*upv1.Entity, deletions []*upv1.Deletion) (uint64, error)
	// Capabilities is what an associated UP advertised; false while the
	// UP has not associated, in which case the gate lets the placement
	// through and the UP's apply result says the rest.
	Capabilities(logicalUP string) (*upv1.Capabilities, bool)
}

// Registration is what main hands the config component.
func Registration(p Placer) config.Registration {
	return config.Registration{
		Component: "qos",
		Modules:   []config.Module{Module},
		Verifiers: map[string]config.Verifier{
			"qos-policer":         verifyPolicers,
			"qos-scheduler":       verifySchedulers,
			"qos-service-profile": verifyServiceProfiles,
			"qos-port":            verifyPorts,
		},
		Classifiers: []config.Classifier{classify},
		Reconcilers: []config.Reconciler{&reconciler{placer: p}, &portReconciler{placer: p}},
	}
}

var (
	root   = config.MustParsePath("/qos")
	smPath = config.MustParsePath("/subscriber-management")
)

// The running tree's qos root, as plain JSON decodes it (identityrefs
// as bare names, defaults materialised).
type tree struct {
	Policers struct {
		Policer []struct {
			Config policerConfig `json:"config"`
		} `json:"policer"`
	} `json:"policers"`
	SchedulerProfiles struct {
		SchedulerProfile []struct {
			Config schedulerConfig `json:"config"`
		} `json:"scheduler-profile"`
	} `json:"scheduler-profiles"`
}

type schedulerConfig struct {
	Name          string  `json:"name"`
	ClassMode     string  `json:"class-mode"`
	Burst         *uint32 `json:"burst"`
	QueueLimit    *uint32 `json:"queue-limit"`
	Overhead      int32   `json:"overhead"`
	MPU           uint32  `json:"mpu"`
	ATM           bool    `json:"atm"`
	CodelTarget   uint32  `json:"codel-target"`
	CodelInterval uint32  `json:"codel-interval"`
}

// actionConfig is one color's pair of leaves (the config container
// holds leaves only, YM-11, so the three actions are six leaves).
type actionConfig struct {
	Type string
	DSCP *uint8
}

type policerConfig struct {
	Name          string  `json:"name"`
	Type          string  `json:"type"`
	CIR           *uint64 `json:"cir"`
	PIR           *uint64 `json:"pir"`
	BC            *uint32 `json:"bc"`
	BE            *uint32 `json:"be"`
	ConformAction string  `json:"conform-action"`
	ConformDSCP   *uint8  `json:"conform-dscp"`
	ExceedAction  string  `json:"exceed-action"`
	ExceedDSCP    *uint8  `json:"exceed-dscp"`
	ViolateAction string  `json:"violate-action"`
	ViolateDSCP   *uint8  `json:"violate-dscp"`
}

func (c policerConfig) actions() [3]struct {
	name string
	cfg  actionConfig
} {
	return [3]struct {
		name string
		cfg  actionConfig
	}{
		{"conform-action", actionConfig{c.ConformAction, c.ConformDSCP}},
		{"exceed-action", actionConfig{c.ExceedAction, c.ExceedDSCP}},
		{"violate-action", actionConfig{c.ViolateAction, c.ViolateDSCP}},
	}
}

func decode(t *config.Tree) (tree, error) {
	var cfg tree
	// The module is compiled in and the path is its own: an absent root
	// is no policers, and a decode failure would be a schema the loader
	// refused.
	if err := t.Decode(root, &cfg); err != nil && !isNoNode(err) { // covskip: the only decode failure on a schema path is the absent node handled here
		return cfg, err
	}
	return cfg, nil
}

func isNoNode(err error) bool { return errors.Is(err, config.ErrNoNode) }

// identity reports whether a lexical names the identity, prefixed by
// its module or not.
func identity(lexical, name string) bool {
	return lexical == name || strings.HasSuffix(lexical, ":"+name)
}

// verifyPolicers (osvbng:validate "qos-policer") refuses at commit what
// the type does not take and what could never conform: the committed
// rate and burst are mandatory, a two-rate policer needs its peak rate
// at or above the committed one and its peak burst, a one-rate policer
// may not carry either (a value silently ignored is a contradiction,
// refused), both bursts must hold the largest packet (rfc2698 section
// 2's recommendation, against the largest logical port MTU in the
// tree), and a DSCP rides a MARK_DSCP action alone (rule 8a: nothing
// is derived, nothing is quietly dropped).
func verifyPolicers(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the marked way
		return err
	}
	mtu, err := largestPortMTU(t)
	if err != nil { // covskip: the user-planes decode only fails in its marked ways
		return err
	}
	for _, p := range cfg.Policers.Policer {
		c := p.Config
		twoRate := identity(c.Type, "TWO_RATE_THREE_COLOR")
		if c.CIR == nil || *c.CIR == 0 {
			return fmt.Errorf("policer %s: cir is required and above zero", c.Name)
		}
		if c.BC == nil || *c.BC == 0 {
			return fmt.Errorf("policer %s: bc is required and above zero", c.Name)
		}
		if *c.BC < mtu {
			return fmt.Errorf("policer %s: bc %d bytes is below the largest port MTU %d, so a full packet could never conform", c.Name, *c.BC, mtu)
		}
		if twoRate {
			if c.PIR == nil || *c.PIR < *c.CIR {
				return fmt.Errorf("policer %s: a two-rate policer needs pir at or above cir (rfc2698 section 2)", c.Name)
			}
			if c.BE == nil || *c.BE == 0 {
				return fmt.Errorf("policer %s: a two-rate policer needs be above zero", c.Name)
			}
			if *c.BE < mtu {
				return fmt.Errorf("policer %s: be %d bytes is below the largest port MTU %d", c.Name, *c.BE, mtu)
			}
		} else {
			if c.PIR != nil || c.BE != nil {
				return fmt.Errorf("policer %s: a one-rate policer takes no pir or be", c.Name)
			}
			if !identity(c.ExceedAction, "TRANSMIT") || c.ExceedDSCP != nil {
				return fmt.Errorf("policer %s: a one-rate policer has no exceed color", c.Name)
			}
		}
		for _, a := range c.actions() {
			mark := identity(a.cfg.Type, "MARK_DSCP")
			if mark && a.cfg.DSCP == nil {
				return fmt.Errorf("policer %s: %s MARK_DSCP needs a dscp", c.Name, a.name)
			}
			if !mark && a.cfg.DSCP != nil {
				return fmt.Errorf("policer %s: %s carries a dscp without MARK_DSCP", c.Name, a.name)
			}
		}
	}
	return nil
}

// verifySchedulers (osvbng:validate "qos-scheduler") refuses at commit a
// scheduler profile that could never send or hold a frame, and a
// CoDel that could never engage: burst and queue-limit are mandatory
// and at or above the largest port MTU (a bucket that cannot hold one
// frame releases nothing, a limit that cannot hold one queues nothing;
// rule 8a: neither is derived), and codel-target is below
// codel-interval (rfc8289 3.2, 3.3: the estimator needs a sojourn above
// TARGET for an INTERVAL; its 4.3 puts TARGET at 5 to 10 percent of
// INTERVAL).
func verifySchedulers(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the marked way
		return err
	}
	mtu, err := largestPortMTU(t)
	if err != nil { // covskip: the user-planes decode only fails in its marked ways
		return err
	}
	for _, p := range cfg.SchedulerProfiles.SchedulerProfile {
		c := p.Config
		if c.Burst == nil || *c.Burst == 0 {
			return fmt.Errorf("scheduler-profile %s: burst is required and above zero", c.Name)
		}
		if *c.Burst < mtu {
			return fmt.Errorf("scheduler-profile %s: burst %d bytes is below the largest port MTU %d, so a full frame could never be released", c.Name, *c.Burst, mtu)
		}
		if c.QueueLimit == nil || *c.QueueLimit == 0 {
			return fmt.Errorf("scheduler-profile %s: queue-limit is required and above zero", c.Name)
		}
		if *c.QueueLimit < mtu {
			return fmt.Errorf("scheduler-profile %s: queue-limit %d bytes is below the largest port MTU %d, so a full frame could never be queued", c.Name, *c.QueueLimit, mtu)
		}
		if c.CodelTarget >= c.CodelInterval {
			return fmt.Errorf("scheduler-profile %s: codel-target %d us is not below codel-interval %d us (rfc8289 section 4.3)", c.Name, c.CodelTarget, c.CodelInterval)
		}
	}
	return nil
}

// verifyServiceProfiles (osvbng:validate "qos-service-profile") refuses
// the contradictions of a service profile's qos container (ADR 0060
// point 4): a downstream policer beside a downstream scheduler (a
// profile is the rate-limited mode or the shaped one, never both), a
// scheduler without its rate (the profile is the shape, the service
// profile the rate), and a rate with no scheduler to apply it to (a
// value silently ignored, refused).
func verifyServiceProfiles(t *config.Tree) error {
	profiles, err := ProfileNames(t)
	if err != nil { // covskip: the decode only fails in its marked way
		return err
	}
	names := make([]string, 0, len(profiles))
	for name := range profiles {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		q := profiles[name]
		if q.Downstream != "" && q.Scheduler != "" {
			return fmt.Errorf("service-profile %s: downstream-policer and downstream-scheduler together; a profile rate limits or shapes its downstream, never both", name)
		}
		if q.Scheduler != "" && q.DownstreamRate == 0 {
			return fmt.Errorf("service-profile %s: downstream-scheduler %s needs downstream-rate", name, q.Scheduler)
		}
		if q.Scheduler == "" && q.DownstreamRate != 0 {
			return fmt.Errorf("service-profile %s: downstream-rate without a downstream-scheduler to shape to", name)
		}
	}
	return nil
}

// largestPortMTU is the bound a burst must reach: the largest mtu of
// any logical port, a VXLAN terminator's among them (the IP MTU of the
// circuits inside it, as a port's mtu is of the circuits on it;
// design/vxlan.md "The tree"), DefaultMTU when none sets one or no
// port exists.
func largestPortMTU(t *config.Tree) (uint32, error) {
	mtus, err := userplanes.MTUs(t)
	if err != nil { // covskip: the user-planes decode only fails in its marked ways
		return 0, err
	}
	terminators, err := terminatorMTUs(t)
	if err != nil { // covskip: the path is a compiled-in module's
		return 0, err
	}
	largest := uint32(userplanes.DefaultMTU)
	for _, byUP := range mtus {
		for _, m := range byUP {
			largest = max(largest, m)
		}
	}
	for _, m := range terminators {
		largest = max(largest, m)
	}
	return largest, nil
}

// classify: every leaf here is hitless. A policer's rates, bursts and
// actions reach the sessions admitted after the commit, and a live
// session on its next re-assert (a CoA, a profile change, a member's
// full sync), as a service profile's own leaves do: a session is never
// re-read against its profiles (subscriber-management's rule), so no
// commit here drops anything. A scheduler profile's leaves reach every
// session naming it on the UP, in place, through the entity the
// reconciler projects. Deleting a profile a service profile names is
// the leafref's refusal. A port's tree appearing, changing or leaving
// is hitless too (ADR 0060 point 5's classification, deviated from
// with the reason in design/qos.md): the UP moves the port's sessions'
// queues with their packets under its barrier, so nothing drops and
// no session is touched.
func classify(config.Change) (config.Impact, string) {
	return config.Hitless, ""
}

// SchedulerProfiles is the committed scheduler-profile list as the
// contract carries it (ADR 0060 point 8: the same shape on every UP,
// bytes and microseconds as the tree holds them), by name.
func SchedulerProfiles(t *config.Tree) (map[string]*upv1.SchedulerProfile, error) {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the marked way
		return nil, err
	}
	out := make(map[string]*upv1.SchedulerProfile, len(cfg.SchedulerProfiles.SchedulerProfile))
	for _, p := range cfg.SchedulerProfiles.SchedulerProfile {
		c := p.Config
		sp := &upv1.SchedulerProfile{Id: c.Name, ClassMode: upv1.SchedulerProfile_CLASS_MODE_DIFFSERV4,
			OverheadBytes: c.Overhead, MpuBytes: c.MPU, Atm: c.ATM,
			CodelTargetUs: c.CodelTarget, CodelIntervalUs: c.CodelInterval}
		switch {
		case identity(c.ClassMode, "BEST_EFFORT"):
			sp.ClassMode = upv1.SchedulerProfile_CLASS_MODE_BEST_EFFORT
		case identity(c.ClassMode, "DIFFSERV3"):
			sp.ClassMode = upv1.SchedulerProfile_CLASS_MODE_DIFFSERV3
		}
		if c.Burst != nil {
			sp.BurstBytes = *c.Burst
		}
		if c.QueueLimit != nil {
			sp.QueueLimitBytes = *c.QueueLimit
		}
		out[c.Name] = sp
	}
	return out, nil
}

// The entity type the reconciler owns on a UP: what it diffs against
// and deletes when the tree no longer holds it.
const schedulerProfileType = "scheduler_profile"

type reconciler struct{ placer Placer }

func (r *reconciler) Name() string  { return "scheduler-profiles" }
func (r *reconciler) Priority() int { return 0 }

// Reconcile projects every scheduler profile to every user plane the
// committed tree names as a SchedulerProfile entity (ADR 0060 point
// 8), the network-instances reconciler's shape: the desired set diffed
// against what the UP holds, an unchanged profile sending nothing
// (QOS-41), one gone from the tree deleted. The tree's user-planes
// list is the set, not the UPs placed so far: a profile must be on a
// UP before the first session naming it arrives there, and at the
// commit that creates both nothing is placed yet (the first lab run
// placed the profile a minute after the sessions, on the resync). A UP
// that has associated without qos_scheduler receives none and the
// component stays unconverged naming it, the MPLS gate's shape (ADR
// 0057 point 7); a UP that has not associated is placed and its apply
// result says the rest. A UP without the bit and a tree without
// profiles is converged: there is nothing to refuse.
func (r *reconciler) Reconcile(_ context.Context, committed *config.Tree) (int, error) {
	profiles, err := SchedulerProfiles(committed)
	if err != nil { // covskip: decode only fails in the marked way
		return 0, err
	}
	names := make([]string, 0, len(profiles))
	for name := range profiles {
		names = append(names, name)
	}
	slices.Sort(names)
	var desired []*upv1.Entity
	for _, name := range names {
		desired = append(desired, &upv1.Entity{Kind: &upv1.Entity_SchedulerProfile{SchedulerProfile: profiles[name]}})
	}
	ups, err := userplanes.Names(committed)
	if err != nil { // covskip: the user-planes decode only fails in its marked ways
		return 0, err
	}
	slices.Sort(ups)
	applied := 0
	var errs []error
	for _, up := range ups {
		if len(desired) > 0 {
			if caps, known := r.placer.Capabilities(up); known && !caps.GetQosScheduler() {
				errs = append(errs, fmt.Errorf("user-plane %s does not advertise qos_scheduler; its scheduler profiles are not placed", up))
				continue
			}
		}
		n, err := r.place(up, desired)
		applied += n
		if err != nil {
			return applied, err
		}
	}
	return applied, errors.Join(errs...)
}

func (r *reconciler) place(up string, desired []*upv1.Entity) (int, error) {
	want := map[string]*upv1.Entity{}
	for _, e := range desired {
		_, id, _ := contract.EntityKey(e)
		want[id] = e
	}
	have := map[string]*upv1.Entity{}
	for _, e := range r.placer.PlacedEntities(up) {
		typeName, id, _ := contract.EntityKey(e)
		if typeName == schedulerProfileType {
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
	for id := range have {
		if _, ok := want[id]; !ok {
			dels = append(dels, &upv1.Deletion{EntityType: schedulerProfileType, EntityId: id})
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

// Policers is the committed policer list as the contract carries a
// policer (ADR 0060 point 8: the same values on every member, bits per
// second and bytes as the tree holds them), by name. The pipeline's
// view reads it per generation; the services stage resolves a
// profile's names through it.
func Policers(t *config.Tree) (map[string]*upv1.Policer, error) {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the marked way
		return nil, err
	}
	out := make(map[string]*upv1.Policer, len(cfg.Policers.Policer))
	for _, p := range cfg.Policers.Policer {
		c := p.Config
		pol := &upv1.Policer{Type: upv1.Policer_TYPE_TWO_RATE_THREE_COLOR}
		if identity(c.Type, "ONE_RATE_TWO_COLOR") {
			pol.Type = upv1.Policer_TYPE_ONE_RATE_TWO_COLOR
		}
		if c.CIR != nil {
			pol.CirBps = *c.CIR
		}
		if c.PIR != nil {
			pol.PirBps = *c.PIR
		}
		if c.BC != nil {
			pol.BcBytes = *c.BC
		}
		if c.BE != nil {
			pol.BeBytes = *c.BE
		}
		acts := c.actions()
		pol.Conform = action(acts[0].cfg, upv1.PolicerAction_TYPE_TRANSMIT)
		pol.Exceed = action(acts[1].cfg, upv1.PolicerAction_TYPE_TRANSMIT)
		pol.Violate = action(acts[2].cfg, upv1.PolicerAction_TYPE_DROP)
		out[c.Name] = pol
	}
	return out, nil
}

// action is one color's action with the schema's default for an unset
// type (the YANG descriptions name them: TRANSMIT, TRANSMIT, DROP).
func action(a actionConfig, unset upv1.PolicerAction_Type) *upv1.PolicerAction {
	out := &upv1.PolicerAction{Type: unset}
	switch {
	case identity(a.Type, "TRANSMIT"):
		out.Type = upv1.PolicerAction_TYPE_TRANSMIT
	case identity(a.Type, "DROP"):
		out.Type = upv1.PolicerAction_TYPE_DROP
	case identity(a.Type, "MARK_DSCP"):
		out.Type = upv1.PolicerAction_TYPE_MARK_DSCP
		if a.DSCP != nil {
			out.Dscp = uint32(*a.DSCP)
		}
	}
	return out
}

// ProfileQos is each service profile's qos container as names and the
// rate ("" and 0 for none), by profile name: the policer per direction,
// the downstream scheduler and its rate in bits per second, what the
// pipeline's view keeps beside the profile's own leaves.
type ProfileQos struct {
	Upstream, Downstream string
	Scheduler            string
	DownstreamRate       uint64
}

func ProfileNames(t *config.Tree) (map[string]ProfileQos, error) {
	var sm struct {
		ServiceProfiles struct {
			ServiceProfile []struct {
				Config struct {
					Name string `json:"name"`
				} `json:"config"`
				Qos struct {
					Config struct {
						Upstream   string `json:"upstream-policer"`
						Downstream string `json:"downstream-policer"`
						Scheduler  string `json:"downstream-scheduler"`
						Rate       uint64 `json:"downstream-rate"`
					} `json:"config"`
				} `json:"qos"`
			} `json:"service-profile"`
		} `json:"service-profiles"`
	}
	if err := t.Decode(smPath, &sm); err != nil && !isNoNode(err) { // covskip: the only decode failure on a schema path is the absent node handled here
		return nil, err
	}
	out := make(map[string]ProfileQos, len(sm.ServiceProfiles.ServiceProfile))
	for _, s := range sm.ServiceProfiles.ServiceProfile {
		out[s.Config.Name] = ProfileQos{Upstream: s.Qos.Config.Upstream, Downstream: s.Qos.Config.Downstream,
			Scheduler: s.Qos.Config.Scheduler, DownstreamRate: s.Qos.Config.Rate}
	}
	return out, nil
}
