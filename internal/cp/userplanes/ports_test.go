// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package userplanes

import (
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

func (f *fakePlacer) port(up, name string) *upv1.DataplanePort {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.byUP[up]["dataplane_port/"+name].GetDataplanePort()
}

// DPP-1, DPP-3, DPP-16: one DataplanePort per port, placed on its UP,
// the role name as id and name and nothing node-local, an unset mtu
// rendered as 1500; an mtu change is hitless and re-places it, a
// removed port is deleted, and a UP's launch entity is placed beside
// its ports in the same Apply.
func TestPortEntitiesPlacedPerUP(t *testing.T) {
	p := &fakePlacer{byUP: map[string]map[string]*upv1.Entity{}}
	comp := startPlaced(t, p)
	if _, err := commit(t, comp, twoUPs); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "placed", func() bool { return p.port("up2", "access0") != nil && p.port("up1", "core0") != nil })
	if e := p.port("up1", "access0"); e.GetId() != "access0" || e.GetName() != "access0" || e.GetMtu() != 1500 {
		t.Fatalf("up1 access0 %v", e)
	}
	if p.port("up2", "core0") != nil {
		t.Fatal("up2 holds no core0 and got one")
	}

	if _, err := commit(t, comp, `{"user-plane":[{"config":{"name":"up1"},"ports":{"port":[{"config":{"name":"access0","mtu":9000}}]}}]}`); err != nil {
		t.Fatalf("an mtu change is hitless: %v", err)
	}
	waitFor(t, "re-placed", func() bool { return p.port("up1", "access0").GetMtu() == 9000 })

	if _, err := commit(t, comp, `{"user-plane":[{"config":{"name":"up1"},"dataplane":{"config":{"workers":1}}}]}`, config.DataplaneRestart); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "launch beside the ports", func() bool { return p.launch("up1") != nil })
	if p.port("up1", "core0") == nil {
		t.Fatal("placing the launch entity removed a port")
	}

	d := comp.Datastore()
	cand, _ := d.Enter("op")
	if err := cand.Tree().Delete(config.MustParsePath("/user-planes/user-plane[name=up1]/ports/port[name=core0]")); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Commit(config.CommitRequest{Principal: "op", Frontend: "test"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "deleted", func() bool { return p.port("up1", "core0") == nil })
	if p.port("up1", "access0").GetMtu() != 9000 || p.launch("up1") == nil {
		t.Fatal("deleting one port touched the others")
	}
}
