// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package userplanes

import (
	"testing"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// The ports index the other modules ask for: which UPs hold a port by
// role name; an empty tree is no UPs, and the module loads under the
// ADR 0030 conventions.
func TestDecodePorts(t *testing.T) {
	s, err := config.Load(append(config.BaseModules(), Module), config.WithConventions())
	if err != nil {
		t.Fatal(err)
	}
	tree := config.NewTree(s)
	ports, err := DecodePorts(tree)
	if err != nil || len(ports) != 0 {
		t.Fatalf("empty tree: %v %v", ports, err)
	}
	v, err := config.DecodeJSON([]byte(`{"user-planes": {"user-plane": [
	  {"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "core0"}}]}},
	  {"config": {"name": "up2"}, "ports": {"port": [{"config": {"name": "access0"}}]}}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := tree.MergeJSON(config.Path{}, v, false); err != nil {
		t.Fatal(err)
	}
	ports, err = DecodePorts(tree)
	if err != nil {
		t.Fatal(err)
	}
	if len(ports["access0"]) != 2 || len(ports["core0"]) != 1 || ports["core0"][0] != "up1" {
		t.Fatalf("ports %v", ports)
	}
	names, err := Names(tree)
	if err != nil || len(names) != 2 || names[0] != "up1" || names[1] != "up2" {
		t.Fatalf("names %v %v", names, err)
	}
	if r := Registration(nil); r.Component != "user-planes" || len(r.Modules) != 1 || len(r.State) != 1 || len(r.Reconcilers) != 0 {
		t.Fatalf("registration %+v", r)
	}
}
