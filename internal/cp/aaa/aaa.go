// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package aaa owns subscriber authentication (ADR 0030,
// context/design/subscriber-management.md): the AAA policies that name
// a provider and build the username, and the local user store. It is
// the Authenticate stage's provider home (cp-admission-pipeline.md
// stage 3): LOCAL and ACCEPT_ALL are identities here, RADIUS arrives
// at step 4 as its own module and identity.
//
// Resilience contract (rule 10): nothing here is per UP; a policy
// decides at admission and the decision rides the session context in
// the journal (ADR 0031).
package aaa

import (
	_ "embed"
	"fmt"
	"slices"

	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/template"
)

//go:embed yang/osvbng-aaa.yang
var aaaYANG string

// Module is the aaa YANG module as loaded into the schema.
var Module = config.Module{Name: "osvbng-aaa", YANG: aaaYANG}

// Registration is what main hands the config component. No reconciler:
// policies and users are read at admission.
func Registration() config.Registration {
	return config.Registration{
		Component:   "aaa",
		Modules:     []config.Module{Module},
		Verifiers:   map[string]config.Verifier{"username-format": verifyFormats},
		Classifiers: []config.Classifier{classify},
	}
}

// variables are what a username-format may expand: v0's set
// (osvbng docs/configuration/aaa.md), kept so a v0 policy ports as it
// is, plus the PPP peer's own name. $circuit-id$ and $remote-id$ are
// rfc3046 3.1 and 3.2 evidence (the rfc4679 vendor tags for PPPoE),
// $hostname$ rfc2132 3.14, $peer-id$ the PAP Peer-ID or CHAP Name
// (rfc1334 2.2.1, rfc1994 4.1), empty for a protocol without one.
// $circuit$ is the access circuit's id, for every protocol: an L2GW
// line is named by its circuit and tags, never its MAC (ADR 0091 point
// 5, L2GW-3), as v0's $subscriber-group$.$svlan$.$cvlan$ was.
var variables = map[string]bool{
	"circuit":     true,
	"mac-address": true, "svlan": true, "cvlan": true,
	"circuit-id": true, "remote-id": true, "hostname": true, "peer-id": true,
}

type policiesConfig struct {
	Policy []struct {
		Config struct {
			Name                   string `json:"name"`
			AuthenticationProvider string `json:"authentication-provider"`
			UsernameFormat         string `json:"username-format"`
		} `json:"config"`
	} `json:"policy"`
}

var policiesPath = config.MustParsePath("/subscriber-management/aaa/policies")

func decode(t *config.Tree) (policiesConfig, error) {
	var cfg policiesConfig
	err := t.Decode(policiesPath, &cfg)
	return cfg, err
}

// verifyFormats (osvbng:validate "username-format"): every $variable$ in
// a policy's format is one the pipeline can fill; a lone $ is an
// unterminated variable, not a literal, so a typo cannot become a
// username (rule 8a: refuse, never guess).
func verifyFormats(t *config.Tree) error {
	cfg, err := decode(t)
	if err != nil { // covskip: decode only fails in the two marked ways above
		return err
	}
	for _, p := range cfg.Policy {
		if err := CheckFormat(p.Config.UsernameFormat); err != nil {
			return fmt.Errorf("aaa policy %s: username-format %w", p.Config.Name, err)
		}
	}
	return nil
}

// CheckFormat checks a template over the username-format variables:
// the username-format here, the RADIUS password and NAS-Port-Id
// templates in the radius module (research/radius.md), each rendered
// with template.Expand. A template may name the username-format
// variables plus any extra the caller's template defines ($circuit$
// for NAS-Port-Id). The parse and the refusals are template.Check's;
// the caller prefixes the policy and the leaf.
func CheckFormat(format string, extra ...string) error {
	return template.Check(format, func(name string) bool {
		return variables[name] || slices.Contains(extra, name)
	})
}

// classify: policies and users decide at admission and the decision
// rides the session (ADR 0031); disabling or deleting a user does not
// drop its sessions, that is the operator's clear. Everything here is
// hitless.
func classify(config.Change) (config.Impact, string) {
	return config.Hitless, ""
}
