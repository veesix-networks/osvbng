// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package builtin lists the YANG modules built into osvbng-cp, for the
// binaries that read the schema without running the CP: yangtree
// prints them and the osvbng CLI renders against them (see
// context/design/operational-state.md "The CLI"). A new component's
// module is added here beside its registration in cmd/osvbng-cp; the
// test holds the list to the registrations' modules.
package builtin

import (
	"github.com/veesix-networks/osvbng/internal/cp/aaa"
	"github.com/veesix-networks/osvbng/internal/cp/aaa/httpaaa"
	"github.com/veesix-networks/osvbng/internal/cp/aaa/radius"
	"github.com/veesix-networks/osvbng/internal/cp/access"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/ipam"
	"github.com/veesix-networks/osvbng/internal/cp/ipoe"
	"github.com/veesix-networks/osvbng/internal/cp/l2gw"
	"github.com/veesix-networks/osvbng/internal/cp/l2tp"
	"github.com/veesix-networks/osvbng/internal/cp/nat"
	"github.com/veesix-networks/osvbng/internal/cp/netconf"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/ppp"
	"github.com/veesix-networks/osvbng/internal/cp/pppoe"
	"github.com/veesix-networks/osvbng/internal/cp/qos"
	"github.com/veesix-networks/osvbng/internal/cp/routing"
	"github.com/veesix-networks/osvbng/internal/cp/system"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

// Modules is the base modules and every component's, in the order
// config.Load takes them; the netconf component's are the IETF modules
// it implements and its own (ADR 0061 point 10).
func Modules() []config.Module {
	mods := append(config.BaseModules(), aaa.Module, access.Module, httpaaa.Module, ipam.Module, ipoe.Module, l2gw.Module, l2tp.Module, nat.Module, netinst.Module, pipeline.Module, ppp.Module, pppoe.Module, qos.Module, radius.Module, routing.PolicyModule, routing.Module, system.Module, userplanes.Module)
	mods = append(mods, system.LaterModules...)
	return append(mods, netconf.Modules()...)
}

// Schema loads Modules with the conventions the CP applies.
func Schema() (*config.Schema, error) {
	return config.Load(Modules(), config.WithConventions())
}
