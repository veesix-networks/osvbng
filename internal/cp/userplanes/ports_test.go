// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package userplanes

import (
	"strings"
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

// AGG-1, AGG-5, AGG-6 (ADR 0111): a port with no aggregation leaf set
// is rendered with none, so a UP holding it as one device takes it as
// before; one leaf set renders the whole message with the other
// leaves' defaults; nothing of a member is in the entity; a change of
// what the dataplane fixes at the aggregate's creation is
// dataplane-restart naming the UP and the port, and min-links alone
// is hitless and re-placed.
func TestPortAggregationRenderedAndClassed(t *testing.T) {
	p := &fakePlacer{byUP: map[string]map[string]*upv1.Entity{}}
	comp := startPlaced(t, p)
	if _, err := commit(t, comp, twoUPs); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "placed", func() bool { return p.port("up1", "access0") != nil })
	if a := p.port("up1", "access0").GetAggregation(); a != nil {
		t.Fatalf("a port with no aggregation leaf carries %v", a)
	}

	lag := `{"user-plane":[{"config":{"name":"up1"},"ports":{"port":[{"config":{"name":"access0"},"aggregation":{"config":{"min-links":2}}}]}}]}`
	if _, err := commit(t, comp, lag); err != nil {
		t.Fatalf("min-links alone is hitless: %v", err)
	}
	waitFor(t, "aggregation placed", func() bool { return p.port("up1", "access0").GetAggregation() != nil })
	a := p.port("up1", "access0").GetAggregation()
	if a.GetLagType() != upv1.PortAggregation_LAG_TYPE_LACP || a.GetHash() != upv1.PortAggregation_HASH_L34 ||
		a.GetLacpInterval() != upv1.PortAggregation_LACP_INTERVAL_FAST || a.GetLacpMode() != upv1.PortAggregation_LACP_MODE_ACTIVE ||
		a.GetMinLinks() != 2 {
		t.Fatalf("defaults beside min-links: %v", a)
	}

	static := `{"user-plane":[{"config":{"name":"up1"},"ports":{"port":[{"config":{"name":"access0"},"aggregation":{"config":{"lag-type":"STATIC","hash":"L2","lacp-interval":"SLOW","lacp-mode":"PASSIVE"}}}]}}]}`
	_, err := commit(t, comp, static)
	if err == nil || !strings.Contains(err.Error(), "dataplane-restart") {
		t.Fatalf("a change of lag-type committed without its class acknowledged: %v", err)
	}
	if _, err := commit(t, comp, static, config.DataplaneRestart); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "static placed", func() bool {
		return p.port("up1", "access0").GetAggregation().GetLagType() == upv1.PortAggregation_LAG_TYPE_STATIC
	})
	a = p.port("up1", "access0").GetAggregation()
	if a.GetHash() != upv1.PortAggregation_HASH_L2 || a.GetLacpInterval() != upv1.PortAggregation_LACP_INTERVAL_SLOW ||
		a.GetLacpMode() != upv1.PortAggregation_LACP_MODE_PASSIVE || a.GetMinLinks() != 2 {
		t.Fatalf("every leaf rendered, min-links kept by the merge: %v", a)
	}
}

// PFC-1, PFC-2 (ADR 0115): a port's entity says flow control off
// unless the leaf says true, and setting it is hitless: it applies
// live on the user plane.
func TestPortFlowControlIsOffUnlessSet(t *testing.T) {
	p := &fakePlacer{byUP: map[string]map[string]*upv1.Entity{}}
	comp := startPlaced(t, p)
	if _, err := commit(t, comp, twoUPs); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "placed", func() bool { return p.port("up1", "access0") != nil })
	if p.port("up1", "access0").GetFlowControl() || p.port("up1", "core0").GetFlowControl() {
		t.Fatalf("flow control on with no leaf: %v", p.port("up1", "access0"))
	}
	if _, err := commit(t, comp, `{"user-plane":[{"config":{"name":"up1"},"ports":{"port":[{"config":{"name":"core0","flow-control":true}}]}}]}`); err != nil {
		t.Fatalf("flow control is a live setting: %v", err)
	}
	waitFor(t, "re-placed", func() bool { return p.port("up1", "core0").GetFlowControl() })
	if p.port("up1", "access0").GetFlowControl() {
		t.Fatal("one port's setting reached another")
	}
}
