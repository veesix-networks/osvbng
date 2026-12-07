// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"errors"
	"net"
	"strings"
	"testing"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv4"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The frontend's drops and refusals on the IPv6 side, each counted by
// name: an unparseable punt, an unknown circuit, a relaying profile
// (#204), a refused admission, a Solicit with no IA, an
// Information-request and a Confirm answered without a session, a
// Decline withholding the address, an attempt abandoned when its
// Rebind binds nothing, a refused install, a refused inject and Redis
// away.
func TestDhcpv6DropsAndRefusalsAreCounted(t *testing.T) {
	l := rigDoc(t, dualDocument)
	l.p.HandlePunt("up", &cpriv1.UpFrame{Circuit: &cpriv1.CircuitRef{AcId: "ac-1"}, Protocol: cpriv1.Protocol_PROTOCOL_DHCPV6, Payload: []byte{1, 2, 3}})
	l.punt6(t, "ac-unknown", v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true})
	l.punt6(t, "ac-local", v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, rapid: true, na: true})
	l.punt6(t, "ac-1", v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, rapid: true})
	l.punt6(t, "ac-1", v6Frame{typ: dhcpv6.TypeInfoRequest, mac: subMAC})
	_, rep := l.inj.last6(t)
	if rep.Type != dhcpv6.TypeReply || len(rep.DNS) != 1 || len(l.store.entities) != 0 {
		t.Fatalf("info-request %+v", rep)
	}
	l.punt6(t, "ac-v6", v6Frame{typ: dhcpv6.TypeRebind, mac: subMAC, na: true, naAddr: net.ParseIP("2001:db8:2::5")})
	if _, rep := l.inj.last6(t); iaStatus(rep.IANA) != dhcpv6.StatusNoBinding {
		t.Fatalf("rebind without rapid commit %+v", rep.IANA)
	}
	want := map[string]uint64{
		"dhcpv6 unparseable":                 1,
		"refused: circuit is not configured": 1,
		"refused: authenticate":              1,
		"dhcpv6 dropped":                     1,
		"dhcpv6-replies":                     2,
	}
	got := l.fe.counted()
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%q counted %d, want %d (all: %v)", k, got[k], v, got)
		}
	}
	if n := len(l.live(t, journalv1.Kind_KIND_ADMISSION)); n != 0 {
		t.Fatalf("%d attempts left in flight", n)
	}
	// A Decline after a Reply: the address withheld, the session gone
	// (its only arm), the next Solicit given another address.
	l.punt6(t, "ac-1", v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, rapid: true, na: true})
	_, rep = l.inj.last6(t)
	addr := rep.IANA[0].Addresses[0].Address
	l.punt6(t, "ac-1", v6Frame{typ: dhcpv6.TypeDecline, mac: subMAC, serverID: serverDU, na: true, naAddr: addr})
	if len(l.store.deletions) != 1 || l.fe.counted()["dhcpv6-declines"] != 1 || l.fe.counted()["sessions-ended"] != 1 {
		t.Fatalf("decline: %d deletions %v", len(l.store.deletions), l.fe.counted())
	}
	l.punt6(t, "ac-1", v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, rapid: true, na: true})
	if _, rep := l.inj.last6(t); rep.IANA[0].Addresses[0].Address.Equal(addr) {
		t.Fatal("the declined address was handed out again")
	}
	// A Decline whose withdrawal the store refuses is logged, the
	// session kept for the retry.
	l.punt6(t, "ac-1", v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, rapid: true, na: true})
	_, rep = l.inj.last6(t)
	l.store.applyErr = errors.New("journal full")
	l.punt6(t, "ac-1", v6Frame{typ: dhcpv6.TypeDecline, mac: subMAC, serverID: serverDU, na: true, naAddr: rep.IANA[0].Addresses[0].Address})
	if len(l.p.Sessions("IPOE")) != 1 {
		t.Fatal("a refused withdrawal lost the session")
	}
	// The arm is gone and the session queued: the timer's retry ends it
	// once the store answers (the pipeline's drops queue).
	l.store.applyErr = nil
	l.p.Tick(l.now)
	if len(l.p.Sessions("IPOE")) != 0 {
		t.Fatal("the retry after the store came back did not end the session")
	}
	// The same for a Release while the store refuses, then the retry.
	l.punt6(t, "ac-1", v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, rapid: true, na: true})
	l.store.applyErr = errors.New("journal full")
	l.punt6(t, "ac-1", v6Frame{typ: dhcpv6.TypeRelease, mac: subMAC, serverID: serverDU, na: true})
	if len(l.p.Sessions("IPOE")) != 1 {
		t.Fatal("a refused withdrawal on release lost the session")
	}
	l.store.applyErr = nil
	l.p.Tick(l.now)
	if len(l.p.Sessions("IPOE")) != 0 {
		t.Fatal("the retry after the release did not end the session")
	}
	// A refused install announces nothing; a refused inject is counted.
	other := net.HardwareAddr{2, 0, 0, 0, 0, 8}
	l.store.applyErr = errors.New("journal full")
	l.punt6(t, "ac-1", v6Frame{typ: dhcpv6.TypeSolicit, mac: other, rapid: true, na: true})
	if l.fe.counted()["install-failures"] != 1 {
		t.Fatalf("install failure not counted: %v", l.fe.counted())
	}
	// The Release of a session whose withdrawal the store refuses is
	// logged, the session kept for the retry.
	l.punt6(t, "ac-1", v6Frame{typ: dhcpv6.TypeRelease, mac: subMAC, serverID: serverDU, na: true})
	l.store.applyErr = nil
	l.inj.err = errors.New("cpri down")
	l.punt6(t, "ac-1", v6Frame{typ: dhcpv6.TypeSolicit, mac: other, rapid: true, na: true})
	if l.fe.counted()["inject-failures"] != 1 {
		t.Fatalf("inject failure not counted: %v", l.fe.counted())
	}
	l.inj.err = nil
	// Redis away: the frame is refused and counted, nothing answered.
	replies := len(l.inj.frames)
	// Every command fails while the server keeps its port (a closed
	// one's port can be taken by another test binary's listener, hosted
	// CI of vbng #325).
	l.redisSrv.SetError("redis away")
	l.punt6(t, "ac-1", v6Frame{typ: dhcpv6.TypeSolicit, mac: other, rapid: true, na: true})
	if len(l.inj.frames) != replies || l.fe.counted()["refused: lock"] != 1 {
		t.Fatalf("redis away: %v", l.fe.counted())
	}
	l.redisSrv.SetError("")
}

// The family sweep's edges: no core, a circuit whose delivery is gone,
// a session whose lease is gone, arms already retired, a narrow the
// store refuses; the verifier for a v4-only circuit rebound to a
// dual-stack profile.
func TestFamilySweepEdges(t *testing.T) {
	l := rigDoc(t, dualDocument)
	l.fe.OnCommitted(bus.Event{}) // no core yet: nothing happens
	l.fe.SetCore(l.p)
	l.punt6(t, "ac-1", v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, rapid: true, na: true, pd: true})
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: l.inj.last(t).yiaddr, serverID: serverIP})
	other := net.HardwareAddr{2, 0, 0, 0, 0, 8}
	l.punt6(t, "ac-v6", v6Frame{typ: dhcpv6.TypeSolicit, mac: other, rapid: true, na: true})
	l.punt6(t, "ac-v6", v6Frame{typ: dhcpv6.TypeRequest, mac: other, serverID: serverDU, na: true, naAddr: func() net.IP { _, m := l.inj.last6(t); return m.IANA[0].Addresses[0].Address }()})
	if len(l.p.Sessions("IPOE")) != 2 {
		t.Fatalf("%d sessions", len(l.p.Sessions("IPOE")))
	}
	// ipv6 off on dual: ac-1's arms retire; a second sweep finds them
	// retired and does nothing more.
	if err := commit(t, l.ds, `{"subscriber-management": {"ipoe": {"profiles": {"profile": [{"config": {"name": "dual"}, "ipv6": {"config": {"enabled": false}}}]}}}}`); err != nil {
		t.Fatal(err)
	}
	l.fe.OnCommitted(bus.Event{})
	entities := len(l.store.entities)
	l.fe.OnCommitted(bus.Event{})
	if len(l.store.entities) != entities || l.fe.counted()["ipv6-families-ended"] != 1 {
		t.Fatalf("the second sweep acted: %d entities, %v", len(l.store.entities), l.fe.counted())
	}
	// The ac-v6 session's lease released under it: the sweep skips it.
	l.alloc.Release("ac-v6/" + other.String())
	l.fe.OnCommitted(bus.Event{})
	// The circuit's ipoe-profile removed: delivery is refused and the
	// sweep leaves the session alone.
	if err := commitDelete(t, l.ds, "/access/circuits/circuit[id=ac-v6]/config/ipoe-profile"); err != nil {
		t.Fatal(err)
	}
	l.fe.OnCommitted(bus.Event{})
	if len(l.store.deletions) != 0 {
		t.Fatalf("the sweep ended a session it could not render: %+v", l.store.deletions)
	}
	// A narrow the store refuses is logged and the session kept.
	if err := commit(t, l.ds, `{"subscriber-management": {"ipoe": {"profiles": {"profile": [{"config": {"name": "dual"}, "ipv4": {"config": {"enabled": false}}, "ipv6": {"config": {"enabled": true}}}]}}}}`); err != nil {
		t.Fatal(err)
	}
	l.store.applyErr = errors.New("journal full")
	l.fe.OnCommitted(bus.Event{})
	l.store.applyErr = nil
	if len(l.p.Sessions("IPOE")) != 2 {
		t.Fatalf("a refused narrow lost the session: %d", len(l.p.Sessions("IPOE")))
	}
	// The verifier: a circuit punting DHCPV4 alone rebound to the
	// dual-stack profile.
	err := commit(t, l.ds, `{"access": {"circuits": {"circuit": [{"config": {"id": "ac-v4", "ipoe-profile": "dual"}}]}}}`)
	if err == nil || !strings.Contains(err.Error(), "serves ipv6 but punt-protocol lists no DHCPV6") {
		t.Fatalf("ipoe-punt for ipv6: %v", err)
	}
	if pipeline.Arm(9).String() != "?" {
		t.Fatal("arm name")
	}
}
