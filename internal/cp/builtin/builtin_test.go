// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package builtin

import (
	"slices"
	"testing"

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

// The list is the registrations' modules, so a component added to
// cmd/osvbng-cp and not here fails this test rather than rendering
// nothing in the CLI.
func TestModulesAreTheRegistrations(t *testing.T) {
	var want []string
	for _, m := range config.BaseModules() {
		want = append(want, m.Name)
	}
	for _, r := range []config.Registration{system.Registration(nil, nil), userplanes.Registration(nil), netinst.Registration(nil), access.Registration(nil),
		routing.Registration(nil), pipeline.Registration(), ipam.Registration(), aaa.Registration(), radius.Registration(), httpaaa.Registration(),
		ipoe.Registration(), ppp.Registration(), pppoe.Registration(), l2tp.Registration(), l2gw.Registration(), qos.Registration(nil), nat.Registration(nil, nil, nil, nil, nil), netconf.Registration()} {
		for _, m := range r.Modules {
			want = append(want, m.Name)
		}
	}
	var got []string
	for _, m := range Modules() {
		got = append(got, m.Name)
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("modules %v, registrations carry %v", got, want)
	}
	if _, err := Schema(); err != nil {
		t.Fatal(err)
	}
}
