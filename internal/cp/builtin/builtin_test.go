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
	rules := 0
	for _, m := range config.BaseModules() {
		want = append(want, m.Name)
	}
	for _, r := range []config.Registration{system.Registration(nil, nil), userplanes.Registration(nil), netinst.Registration(nil), access.Registration(nil),
		routing.Registration(nil), pipeline.Registration(), ipam.Registration(), aaa.Registration(), radius.Registration(), httpaaa.Registration(),
		ipoe.Registration(), ppp.Registration(), pppoe.Registration(), l2tp.Registration(), l2gw.Registration(), qos.Registration(nil), nat.Registration(nil, nil, nil, nil, nil), netconf.Registration()} {
		for _, m := range r.Modules {
			want = append(want, m.Name)
		}
		for name := range r.Verifiers {
			if Verifiers()[name] == nil {
				t.Errorf("verifier %s of component %s is not in Verifiers", name, r.Component)
			}
			rules++
		}
	}
	if rules != len(Verifiers()) || rules == 0 {
		t.Fatalf("Verifiers holds %d, the registrations %d", len(Verifiers()), rules)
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

// osvbng-types' ipv6-address and ipv6-prefix are checked for their
// structure where the value is typed (config value.go, structure), so
// an address that is only the right characters is refused at the set,
// alone and as a member of a union, and the forms rfc4291 gives are
// taken.
func TestAnIPv6ValueIsCheckedForItsStructure(t *testing.T) {
	s, err := Schema()
	if err != nil {
		t.Fatal(err)
	}
	endpoint := "/subscriber-management/l2tp/tunnel-sets/tunnel-set[name=s]/tunnels/tunnel[name=t]/config/server-endpoint"
	address := "/network-instances/network-instance[name=default]/interfaces/interface[id=lo]/config/ipv6-address"
	gateway := "/access/resilience-groups/resilience-group[name=g]/config/gateway-ipv6-address"
	for _, c := range []struct {
		path, value string
		ok          bool
	}{
		{endpoint, "10.100.0.11", true},
		{endpoint, "2001:db8::1", true},
		{endpoint, "999.100.0.11", false},
		{endpoint, "2001:db8:::1", false},
		{gateway, "2001:db8:1::1", true},
		{gateway, "::ffff:192.0.2.1", true},
		{gateway, "1.2.3.4", false},
		{gateway, "2001:db8::g", false},
		{address, "2001:db8:1::1/64", true},
		{address, "2001:db8:1::1/129", false},
		{address, "2001:db8:1:::1/64", false},
	} {
		p, err := config.ParsePath(c.path)
		if err != nil {
			t.Fatal(err)
		}
		e, err := s.Resolve(p)
		if err != nil {
			t.Fatal(err)
		}
		tree := config.NewTree(s)
		var doc any = c.value
		if e.IsLeafList() {
			doc = []any{c.value}
		}
		err = tree.MergeJSON(p, doc, false)
		if (err == nil) != c.ok {
			t.Errorf("%s = %q: %v, want accepted %v", p[len(p)-1].Name, c.value, err, c.ok)
		}
	}
}
