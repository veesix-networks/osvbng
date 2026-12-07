// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	_ "embed"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

//go:embed yang/osvbng-subscriber-management.yang
var subscriberManagementYANG string

// Module is the subscriber-management YANG module as loaded into the
// schema: the root the core owns (ADR 0030,
// context/design/subscriber-management.md), holding the service
// profiles and the subscribers state tree. Every protocol, allocator
// and authenticator module augments it and changes nothing here.
var Module = config.Module{Name: "osvbng-subscriber-management", YANG: subscriberManagementYANG}

// Registration is what main hands the config component. There is no
// reconciler: a service profile is read at admission and never
// rendered to a UP, and the subscribers tree is filled from the
// journal's records (step 7), never from configuration.
//
// Resilience contract (rule 10): a profile applies on every member of
// a group identically; a session's entry names its group and the
// member forwarding it, and only that member changes on a switchover.
func Registration() config.Registration {
	return config.Registration{
		Component:   "subscriber-management",
		Modules:     []config.Module{Module},
		Verifiers:   map[string]config.Verifier{"sm-tcp-mss-clamp": verifyTCPMSSClamp},
		Classifiers: []config.Classifier{classify},
	}
}

// classify: a session captures its service profile at admission and
// is never re-read against it (v0's service group rule, kept: an
// operator who wants a changed profile on a live session clears the
// session), so every change here reaches new admissions only.
func classify(config.Change) (config.Impact, string) {
	return config.Hitless, ""
}
