// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"net"
	"testing"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv4"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
)

// The Place stage as the frontend runs it (stage 2b, ADR 0065 point
// 3): before any reply and before anything is forwarded. These cases
// hold the two ways a frame goes no further there, on every engine
// path that places: another member's copy of a placed subscriber's
// frame, dropped in silence, and a refusal, counted and logged.

// secondMember adds up2 on access0 and a second group on that port
// whose active member it is, beside a group whose active is up1: every
// circuit of the port is then in two groups and both members punt its
// broadcasts.
func secondMember(t *testing.T, l *lab, first string) {
	t.Helper()
	regrouped(t, l, first)
}

// regrouped is secondMember with the groups named leaving the running
// tree in the same commit: the port of an attempt already forwarded
// passes from the group it was placed in to two others, which is the
// one way a circuit's group goes while the circuit stays (ADR 0149).
func regrouped(t *testing.T, l *lab, first string, gone ...string) {
	t.Helper()
	v, err := config.DecodeJSON([]byte(secondMemberDocument(first)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		for _, g := range gone {
			if err := tree.Delete(config.MustParsePath("/access/resilience-groups/resilience-group[name=" + g + "]")); err != nil {
				return err
			}
		}
		return tree.MergeJSON(config.Path{}, v, false)
	}); err != nil {
		t.Fatal(err)
	}
}

func secondMemberDocument(first string) string {
	return `{
	  "user-planes": {"user-plane": [{"config": {"name": "up2"}, "ports": {"port": [{"config": {"name": "access0"}}]}}]},
	  "access": {"resilience-groups": {"resilience-group": [
	    {"config": {"name": "` + first + `", "virtual-mac": "02:00:5e:00:01:01", "gateway-ipv4-address": ["10.1.1.1"], "active-member": "up1"},
	     "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}, {"config": {"user-plane": "up2", "logical-port": ["access0"]}}]}},
	    {"config": {"name": "srg-z", "virtual-mac": "02:00:5e:00:01:0a", "active-member": "up2"},
	     "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}, {"config": {"user-plane": "up2", "logical-port": ["access0"]}}]}}
	  ]}}}`
}

// accessDown has both members report access0 down: no group of the
// port has an active member that can serve, which is the Place stage's
// refusal (TR-459 R-74 through ADR 0065 point 3).
func accessDown(l *lab) {
	down := &upv1.StatusReport{Ports: []*upv1.PortStatus{{Port: "access0", LinkUp: false}}}
	l.store.status = map[string]*upv1.StatusReport{"up1": down, "up2": down}
}

// punt6From punts a client's DHCPv6 frame as the member named saw it.
func (l *lab) punt6From(t *testing.T, up, acID, port string, vid uint32, c v6Frame) {
	t.Helper()
	l.p.HandlePunt(up, &cpriv1.UpFrame{
		Circuit:  &cpriv1.CircuitRef{AcId: acID, Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: port, OuterVlan: vid}}},
		Protocol: cpriv1.Protocol_PROTOCOL_DHCPV6,
		Payload:  c.build(),
	})
}

// untouched fails when the dropped frame left anything behind: a frame
// injected, an admission record, a lease or a session.
func untouched(t *testing.T, l *lab, key string, mark int) {
	t.Helper()
	if n := len(l.inj.frames) - mark; n != 0 {
		t.Fatalf("%d frames injected for a frame that was not the group's active member's", n)
	}
	if inFlight(t, l, key) {
		t.Fatal("an admission was recorded")
	}
	if _, held := l.alloc.Lookup(key); held {
		t.Fatal("a lease is held")
	}
	if sessionUp(l, key) {
		t.Fatal("a session was installed")
	}
	if n := l.fe.counted()["refused: placement"]; n != 0 {
		t.Fatalf("another member's copy was counted as a refusal %d times: it is dropped in silence", n)
	}
}

// ADR 0065 point 3 (LB-25), the DHCPv6 server: on a port in two groups
// a Solicit punted by the member that is not its group's active is
// dropped before any reply, with nothing admitted or leased, and the
// active member's copy of the same Solicit is the one answered.
func TestDhcpv6SolicitFromAMemberThatIsNotTheGroupsActiveIsDropped(t *testing.T) {
	l := rigDoc(t, dualDocument)
	if err := commit(t, l.ds, `{"access": {"resilience-groups": {"resilience-group": [
	  {"config": {"name": "srg-h", "virtual-mac": "02:00:5e:00:01:0a", "active-member": "up2"},
	   "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access9"]}}, {"config": {"user-plane": "up2", "logical-port": ["access9"]}}]}}]}}}`); err != nil {
		t.Fatal(err)
	}
	key := "ac-g/" + subMAC.String()
	solicit := v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true}
	// No session anywhere: the tie goes to srg-g, whose active is up1.
	l.punt6From(t, "up2", "ac-g", "access9", 109, solicit)
	untouched(t, l, key, 0)
	l.punt6From(t, "up1", "ac-g", "access9", 109, solicit)
	rep := l.toClient6(t, 0)
	if len(rep) != 1 || rep[0].m.Type != dhcpv6.TypeAdvertise || l.inj.ups[0] != "up1" || l.inj.frames[0].GetSrgId() != "srg-g" {
		t.Fatalf("the active member's solicit: %+v through %v", rep, l.inj.ups)
	}
}

// ADR 0065 point 3 (LB-25), the DHCPv4 relay: the DISCOVER punted by
// the member that is not its group's active is dropped before anything
// is forwarded to a server, and the active member's copy is forwarded.
func TestRelayedDiscoverFromAMemberThatIsNotTheGroupsActiveIsNotForwarded(t *testing.T) {
	l := relayRig(t)
	secondMember(t, l, "srg-a")
	discover := clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC}
	l.puntFrom(t, "up2", "ac-relay", discover)
	untouched(t, l, keyRelay, 0)
	l.puntFrom(t, "up1", "ac-relay", discover)
	if fw := l.forwards(t, 0); len(fw) != 2 || !fw[0].dst.Equal(kea1) || !fw[1].dst.Equal(kea2) {
		t.Fatalf("the active member's discover: %+v", fw)
	}
}

// ADR 0065 point 3 (LB-25), the DHCPv6 relay: the Solicit punted by
// the member that is not its group's active is dropped before anything
// is forwarded to a server, and the active member's copy is forwarded.
func TestRelayedSolicitFromAMemberThatIsNotTheGroupsActiveIsNotForwarded(t *testing.T) {
	l := relay6Rig(t)
	secondMember(t, l, "srg-1")
	solicit := v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true}
	l.punt6From(t, "up2", "ac-relay6", "access0", 300, solicit)
	untouched(t, l, keyRelay6, 0)
	l.punt6From(t, "up1", "ac-relay6", "access0", 300, solicit)
	if fw := l.forwards6(t, 0); len(fw) != 2 || !fw[0].dst.Equal(kea1v6) || !fw[1].dst.Equal(kea2v6) {
		t.Fatalf("the active member's solicit: %+v", fw)
	}
}

// ADR 0065 point 3, the refusal on the DHCPv4 reply path: a server's
// OFFER for an attempt forwarded while the port was in no group, come
// back after the port was put in two groups neither of whose active
// members can serve, is refused at the Place stage: counted "refused:
// placement", nothing relayed to the client and no lease offered.
func TestRelayedOfferIsRefusedWhenNoGroupOfTheCircuitCanServe(t *testing.T) {
	l := relayRig(t)
	l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	mark := len(l.inj.frames)
	if mark != 2 {
		t.Fatalf("discover forwarded %d times", mark)
	}
	regrouped(t, l, "srg-a", "srg-0")
	accessDown(l)
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, src: kea1, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180})
	if n := len(l.inj.frames) - mark; n != 0 {
		t.Fatalf("%d frames injected for a refused offer", n)
	}
	if n := l.fe.counted()["refused: placement"]; n != 1 {
		t.Fatalf("refused: placement counted %d, want 1 (all: %v)", n, l.fe.counted())
	}
	if _, held := l.alloc.Lookup(keyRelay); held {
		t.Fatal("a lease is held for a refused offer")
	}
	// The members' ports back, the same OFFER is placed and relayed.
	l.store.status = nil
	l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, src: kea1, mac: subMAC, yiaddr: net.ParseIP("10.1.1.100"), lease: 180})
	if offers := l.toClient(t, mark); len(offers) != 1 || !offers[0].yiaddr.Equal(net.ParseIP("10.1.1.100")) {
		t.Fatalf("offer once a group can serve: %+v", offers)
	}
}

// ADR 0065 point 3, the refusal on the DHCPv6 reply path: a server's
// Advertise for an attempt whose group left the running tree, come
// back with the port in two other groups neither of whose active
// members can serve, is refused at the Place stage: counted "refused:
// placement", nothing relayed to the client and no lease offered.
func TestRelayedAdvertiseIsRefusedWhenNoGroupOfTheCircuitCanServe(t *testing.T) {
	l := relay6Rig(t)
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true})
	mark := len(l.inj.frames)
	if mark != 2 {
		t.Fatalf("solicit forwarded %d times", mark)
	}
	regrouped(t, l, "srg-y", "srg-1")
	accessDown(l)
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeAdvertise, na: true})
	if n := len(l.inj.frames) - mark; n != 0 {
		t.Fatalf("%d frames injected for a refused advertise", n)
	}
	if n := l.fe.counted()["refused: placement"]; n != 1 {
		t.Fatalf("refused: placement counted %d, want 1 (all: %v)", n, l.fe.counted())
	}
	if _, held := l.alloc.Lookup(keyRelay6); held {
		t.Fatal("a lease is held for a refused advertise")
	}
}
