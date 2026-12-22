// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pppoe

import (
	"testing"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// AIV-7 (rfc2516 section 4: the SESSION_ID with the two Ethernet
// addresses "defines a PPPoE session"): an id a session of the host's
// MAC holds is never drawn for another, on whatever circuit, a session
// on record from before this process included; it is free again when the
// session that holds it ends, and the end of another does not free it.
func TestASessionIdIsHeldByOneSessionOfAMac(t *testing.T) {
	const mac = "02:00:00:00:00:01"
	l := rig(t)
	c := newClient(t, l, "ac-none", 1)
	c.ipcp(c.open()[1])
	l.inj.take(t)

	// A second life of the CP knows the id from the record alone.
	l2 := rigOver(t, l.ds, l.j, l.redis, l.store)
	taken := func(id uint16) bool {
		l2.fe.mu.Lock()
		defer l2.fe.mu.Unlock()
		_, held := l2.fe.ids.held[mac][id]
		return held
	}
	l2.fe.loadIDs()
	if !taken(c.id) {
		t.Fatalf("id %d of the session on record is free", c.id)
	}
	// Every id but the held one and 7 is another session's: 7 is drawn.
	l2.fe.mu.Lock()
	for id := 1; id < sessionIDReserved; id++ {
		if uint16(id) != c.id && id != 7 {
			l2.fe.holdID(mac, uint16(id), "another")
		}
	}
	l2.fe.mu.Unlock()
	if id, ok := l2.fe.allocID("ac-pap/"+mac, "ac-pap", mac, t0); !ok || id != 7 {
		t.Fatalf("drew %d, %v", id, ok)
	}
	if id, ok := l2.fe.allocID("ac-pap/x", "ac-pap", mac, t0); ok {
		t.Fatalf("drew %d with none free", id)
	}
	if _, ok := l2.fe.allocID("ac-pap/y", "ac-pap", "02:00:00:00:00:02", t0); !ok {
		t.Fatal("another mac was refused")
	}
	l2.fe.mu.Lock()
	l2.fe.releaseID(mac, c.id, "not its key")
	l2.fe.mu.Unlock()
	if !taken(c.id) {
		t.Fatal("another session's end freed the id")
	}
	if err := l2.p.Terminate(c.key, journalv1.TerminateCause_TERMINATE_CAUSE_ADMIN_RESET); err != nil {
		t.Fatal(err)
	}
	if taken(c.id) {
		t.Fatal("the id outlived its session")
	}
}

// AIV-1, AIV-2, AIV-7: two hosts with one MAC on two C-VLANs of a
// circuit that matches any inner tag are two links with two ids. The
// entity names the line, and what the timer sends, with no frame of the
// host behind it, leaves on the line's own tags.
func TestTwoHostsWithOneMacOnTwoLinesAreTwoLinks(t *testing.T) {
	l := rig(t)
	v, err := config.DecodeJSON([]byte(`{"access": {"circuits": {"circuit": [{"config": {"id": "ac-none"}, "handover": {"tags": {"tag": [
	  {"config": {"position": 2, "any": true}}]}}}]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test", Acknowledge: []config.Impact{config.EntityDisruptive}}, func(tree *config.Tree) error {
		return tree.MergeJSON(config.Path{}, v, false)
	}); err != nil {
		t.Fatal(err)
	}
	hosts := map[uint32]*client{}
	for _, cvlan := range []uint32{10, 11} {
		l.inner = cvlan
		c := newClient(t, l, "ac-none", 1)
		c.ipcp(c.open()[1])
		hosts[cvlan] = c
		l.inj.take(t)
	}
	if len(l.fe.sessions) != 2 || hosts[10].id == hosts[11].id {
		t.Fatalf("%d links, ids %d and %d", len(l.fe.sessions), hosts[10].id, hosts[11].id)
	}
	for cvlan := range hosts {
		key := "ac-none@10/02:00:00:00:00:01"
		if cvlan == 11 {
			key = "ac-none@11/02:00:00:00:00:01"
		}
		s := l.session(key)
		if s == nil || s.line != (pipeline.Line{Circuit: "ac-none", OuterVlan: 100, InnerVlan: cvlan}) {
			t.Fatalf("%s: %+v", key, s)
		}
		s.Send(protoLCP, packet{code: 9, id: 1, data: be32(0)}.encode())
		if v := l.inj.frames[0].frame.GetCircuit().GetVlan(); v.GetInnerVlan() != cvlan {
			t.Fatalf("%s: a timer's frame left on C-VLAN %d", key, v.GetInnerVlan())
		}
		l.inj.take(t)
		// The goodbye reads the line from the record.
		if err := l.p.Terminate(key, journalv1.TerminateCause_TERMINATE_CAUSE_LOST_CARRIER); err != nil {
			t.Fatal(err)
		}
		if v := l.inj.frames[0].frame.GetCircuit().GetVlan(); v.GetInnerVlan() != cvlan {
			t.Fatalf("%s: the goodbye left on C-VLAN %d", key, v.GetInnerVlan())
		}
		l.inj.take(t)
	}
}
