// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package userplanes owns the user-planes root (ADR 0030): the logical
// UPs and the logical ports each holds. The ports are inventory the
// access and network-instances modules refer to by name (rule 5). Each
// port is rendered into a DataplanePort placed on its UP, the role name
// and the MTU (ports.go, ADR 0052 point 4): the UP forwards on a port
// only once it is named, and refuses one it has no device for. A
// UP's launch settings (dataplane/config, ADR 0048) are rendered here
// into a DataplaneLaunch entity placed on that UP, and every change to
// them is classified dataplane-restart (launch.go). Its state
// (state.go) is what the association server knows of each UP:
// association, capabilities, convergence and drift, the audit, the
// pending restart, the ports' link (ADR 0044 point 6, ADR 0022 point
// 4).
//
// Resilience contract (rule 10): a UP's ports are the same on every
// member of a group, with the same MTU (the access module's verifier,
// DPP-17); nothing here changes on a group state change.
// The launch settings are per UP, never per group, so the members of a
// group are restarted one at a time. Every UP shows under its own name
// on every CP replica that holds its association; the placement is
// journaled like every placement.
package userplanes

import (
	_ "embed"
	"encoding/json"
	"errors"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

//go:embed yang/osvbng-user-planes.yang
var userPlanesYANG string

// Module is the user-planes YANG module as loaded into the schema.
var Module = config.Module{Name: "osvbng-user-planes", YANG: userPlanesYANG}

// Registration adds the module under its own component so its
// convergence is reported like every other root's (CFG-46), with the
// state provider over the association server and the launch settings'
// classifier. The reconciler renders into the source when it is also
// the placer, as cp.Server is in main: the one server knows the UPs
// and places on them. A nil source (a test of another module's schema)
// knows no UP, so every UP reads as not associated and has no state,
// and renders nothing.
func Registration(src Source) config.Registration {
	r := config.Registration{
		Component:   "user-planes",
		Modules:     []config.Module{Module},
		Verifiers:   map[string]config.Verifier{"dataplane-profile": verifyProfile, "ring-descriptors": verifyDescriptors},
		Classifiers: []config.Classifier{classifier(src)},
		State:       []config.StateProvider{provider{src: src}},
	}
	if p, ok := src.(Placer); ok {
		r.Reconcilers = []config.Reconciler{&reconciler{placer: p}}
	}
	return r
}

// Ports is what the other modules' verifiers and renderers ask: which
// UPs hold a port by that role name, keyed by port name.
type Ports map[string][]string

var root = config.MustParsePath("/user-planes")

type tree struct {
	UserPlane []struct {
		Config struct {
			Name string `json:"name"`
		} `json:"config"`
		Dataplane struct {
			Config *launchConfig `json:"config"`
		} `json:"dataplane"`
		Ports struct {
			Port []struct {
				Config struct {
					Name string  `json:"name"`
					MTU  *uint32 `json:"mtu"`
					// FlowControl is the port's flow-control leaf (ADR
					// 0115): absent and false are the same, off.
					FlowControl bool `json:"flow-control"`
					// Device is the devices of this UP that carry the
					// role (ADR 0127), in order.
					Device []string `json:"device"`
					// The port's own ring sizes (ADR 0148), nil where
					// the user plane's are left to stand.
					RxDescriptors *uint32 `json:"rx-descriptors"`
					TxDescriptors *uint32 `json:"tx-descriptors"`
				} `json:"config"`
				Aggregation struct {
					Config *aggregationConfig `json:"config"`
				} `json:"aggregation"`
			} `json:"port"`
		} `json:"ports"`
		PuntPolicers struct {
			PuntPolicer []struct {
				Config struct {
					Protocol string  `json:"protocol"`
					RatePps  uint32  `json:"rate-pps"`
					Burst    *uint32 `json:"burst"`
				} `json:"config"`
			} `json:"punt-policer"`
		} `json:"punt-policers"`
	} `json:"user-plane"`
}

func decode(t *config.Tree) (tree, error) {
	var cfg tree
	v, err := t.EncodeJSON(root, false, true)
	if errors.Is(err, config.ErrNoNode) {
		return cfg, nil
	}
	if err != nil { // covskip: the only EncodeJSON failure on a schema path is the absent node handled above
		return cfg, err
	}
	raw, err := json.Marshal(v)
	if err != nil { // covskip: a value the tree encoded always marshals back to JSON
		return cfg, err
	}
	if err := json.Unmarshal(raw, &cfg); err != nil { // covskip: the tree's own encoding always decodes
		return cfg, err
	}
	return cfg, nil
}

// DecodePorts reads the user-planes subtree of a tree; an absent
// subtree is no UPs, not an error.
func DecodePorts(t *config.Tree) (Ports, error) {
	out := Ports{}
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the marked ways
		return nil, err
	}
	for _, up := range cfg.UserPlane {
		for _, p := range up.Ports.Port {
			out[p.Config.Name] = append(out[p.Config.Name], up.Config.Name)
		}
	}
	return out, nil
}

// DefaultMTU is a port's MTU when its mtu leaf is unset, on every port
// kind (ADR 0052 point 4).
const DefaultMTU = 1500

// MTUs reads each port's MTU by UP: port name to UP name to MTU, an
// unset leaf DefaultMTU. What the group verifier compares across a
// group's members (DPP-17).
func MTUs(t *config.Tree) (map[string]map[string]uint32, error) {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the marked ways
		return nil, err
	}
	out := map[string]map[string]uint32{}
	for _, up := range cfg.UserPlane {
		for _, p := range up.Ports.Port {
			mtu := uint32(DefaultMTU)
			if p.Config.MTU != nil {
				mtu = *p.Config.MTU
			}
			if out[p.Config.Name] == nil {
				out[p.Config.Name] = map[string]uint32{}
			}
			out[p.Config.Name][up.Config.Name] = mtu
		}
	}
	return out, nil
}

// Names lists the configured logical UPs in order: what a renderer
// placing something on every UP of the shard iterates (a static route
// with no UP, ADR 0038).
func Names(t *config.Tree) ([]string, error) {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the marked ways
		return nil, err
	}
	var out []string
	for _, up := range cfg.UserPlane {
		out = append(out, up.Config.Name)
	}
	return out, nil
}
