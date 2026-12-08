// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package userplanes

import (
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

func (f *fakePlacer) puntPolicer(up, protocol string) *upv1.PuntPolicer {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.byUP[up][puntPolicerType+"/"+protocol].GetPuntPolicer()
}

// Contract v0.19: each listed protocol is one PuntPolicer on its UP, id
// the protocol's name, the burst left zero when unset; a change re-places
// it and a removed protocol is deleted, which gives the UP's dataplane
// its default rate back.
func TestPuntPolicersPlacedPerUP(t *testing.T) {
	p := &fakePlacer{byUP: map[string]map[string]*upv1.Entity{}}
	comp := startPlaced(t, p)
	doc := `{"user-plane":[{"config":{"name":"up1"},"punt-policers":{"punt-policer":[
	  {"protocol":"PPPOE_SESSION","config":{"protocol":"PPPOE_SESSION","rate-pps":30000,"burst":3000}},
	  {"protocol":"PPP","config":{"protocol":"PPP","rate-pps":15000}}]}},{"config":{"name":"up2"}}]}`
	if _, err := commit(t, comp, doc); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "placed", func() bool { return p.puntPolicer("up1", "PPP") != nil })
	if e := p.puntPolicer("up1", "PPPOE_SESSION"); e.GetProtocol() != upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION ||
		e.GetRatePps() != 30000 || e.GetBurst() != 3000 {
		t.Fatalf("pppoe-session %v", e)
	}
	if e := p.puntPolicer("up1", "PPP"); e.GetProtocol() != upv1.PuntProtocol_PUNT_PROTOCOL_PPP || e.GetRatePps() != 15000 || e.GetBurst() != 0 {
		t.Fatalf("ppp %v", e)
	}
	if p.puntPolicer("up2", "PPP") != nil {
		t.Fatal("up2 lists no policer and got one")
	}

	d := comp.Datastore()
	cand, _ := d.Enter("op")
	if err := cand.Tree().Delete(config.MustParsePath("/user-planes/user-plane[name=up1]/punt-policers/punt-policer[protocol=PPP]")); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Commit(config.CommitRequest{Principal: "op", Frontend: "test"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "deleted", func() bool { return p.puntPolicer("up1", "PPP") == nil })
	if p.puntPolicer("up1", "PPPOE_SESSION").GetRatePps() != 30000 {
		t.Fatal("deleting one policer touched the other")
	}
}
