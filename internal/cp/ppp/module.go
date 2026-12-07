// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ppp

import (
	_ "embed"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

//go:embed yang/osvbng-ppp.yang
var pppYANG string

// Module is the ppp YANG module as loaded into the schema: the
// ppp-config and ppp-ipv6 groupings and the PPP_AUTHENTICATION
// identities, with no data nodes of its own (ADR 0072 point 4). The
// frontends' modules import it.
var Module = config.Module{Name: "osvbng-ppp", YANG: pppYANG}

// Registration is what main hands the config component: the module
// alone. No verifier, reconciler or state: the groupings' leaves sit
// in the using module's tree and their rules are the using
// component's (the pppoe component's pppoe-ipv6).
func Registration() config.Registration {
	return config.Registration{Component: "ppp", Modules: []config.Module{Module}}
}
