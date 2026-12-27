// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"encoding/binary"
	"errors"
	"net"
	"testing"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv4"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// rsBytes is a Router Solicitation as the user plane punts it: from
// the Ethernet header, the circuit's two tags, the IPv6 header with
// hop limit 255 and the ICMPv6 message (rfc4861 4.1).
func rsBytes(mac net.HardwareAddr, src net.IP, hopLimit byte) []byte {
	b := append([]byte{0x33, 0x33, 0, 0, 0, 2}, mac...)
	b = binary.BigEndian.AppendUint16(b, 0x8100)
	b = binary.BigEndian.AppendUint16(b, 100)
	b = binary.BigEndian.AppendUint16(b, 0x8100)
	b = binary.BigEndian.AppendUint16(b, 7)
	b = binary.BigEndian.AppendUint16(b, 0x86dd)
	ip := make([]byte, 40)
	ip[0] = 6 << 4
	binary.BigEndian.PutUint16(ip[4:], 8)
	ip[6], ip[7] = 58, hopLimit
	copy(ip[8:24], src.To16())
	copy(ip[24:40], net.ParseIP("ff02::2").To16())
	b = append(b, ip...)
	return append(b, 133, 0, 0, 0, 0, 0, 0, 0)
}

func (l *lab) puntRS(acID string, mac net.HardwareAddr, src net.IP) {
	l.p.HandlePunt("up", &cpriv1.UpFrame{
		Circuit:  &cpriv1.CircuitRef{AcId: acID, Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0", OuterVlan: 100, InnerVlan: 7}}},
		Protocol: cpriv1.Protocol_PROTOCOL_ND_RS,
		Payload:  rsBytes(mac, src, 255),
	})
}

var rsLL = net.ParseIP("fe80::ff:fe00:7")

// RST-1, RST-2, RST-4 (ADR 0105): a Router Solicitation from a
// subscriber with no session admits it and installs a session that is
// its SLAAC prefix alone, the solicitation's source as the next hop
// and the profile's neighbour probe on the entity, with nothing sent
// back (the user plane answered). A second solicitation changes
// nothing. One whose hop limit is not 255, or whose source is not
// link-local, is dropped.
func TestARouterSolicitationStartsASessionWithItsPrefixAndAProbe(t *testing.T) {
	l := slaacRig(t)
	l.puntRS("ac-1", subMAC, rsLL)
	if !sessionUp(l, key7) {
		t.Fatalf("no session: drops %v", l.fe.counted())
	}
	s := l.lastSession(t)
	a := s.GetAddressing()
	if a.GetIpv4Address() != "" || a.GetIpv6Address() != "" || a.GetSlaacPrefix() == "" || a.GetIpv6NextHop() != rsLL.String() {
		t.Fatalf("addressing %+v", a)
	}
	if ra := s.GetSlaac(); ra == nil || ra.GetPrefix() != a.GetSlaacPrefix() || !ra.GetAutonomous() || ra.GetOnLink() {
		t.Fatalf("slaac option %+v", ra)
	}
	if p := s.GetNeighborProbe(); p.GetIntervalSeconds() != 30 || p.GetMaxMissed() != 3 {
		t.Fatalf("probe %+v, want the profile's defaults", p)
	}
	if len(l.inj.frames) != 0 {
		t.Fatalf("%d frames sent for a solicitation the user plane answers", len(l.inj.frames))
	}
	if c := l.fe.counted(); c["rs-sessions-started"] != 1 || c["slaac-prefixes-bound"] != 1 {
		t.Fatalf("counters %v", c)
	}
	entities := len(l.store.entities)
	l.puntRS("ac-1", subMAC, rsLL)
	if len(l.store.entities) != entities || l.fe.counted()["rs-sessions-started"] != 1 {
		t.Fatal("a second solicitation changed the session")
	}

	other := net.HardwareAddr{2, 0, 0, 0, 0, 8}
	l.p.HandlePunt("up", &cpriv1.UpFrame{Circuit: &cpriv1.CircuitRef{AcId: "ac-1"}, Protocol: cpriv1.Protocol_PROTOCOL_ND_RS, Payload: rsBytes(other, rsLL, 64)})
	l.puntRS("ac-1", other, net.ParseIP("2001:db8::1"))
	if sessionUp(l, "ac-1/02:00:00:00:00:08") || l.fe.counted()["rs unparseable"] != 2 {
		t.Fatalf("a solicitation that is not one started a session: %v", l.fe.counted())
	}
}

// RST-3 (ADR 0105 point 3): no session without a prefix, and none
// where a member of the group cannot punt, probe and report. The
// attempt's record does not stay.
func TestARouterSolicitationStartsNothingWithoutAPrefixOrTheCapability(t *testing.T) {
	l := rigDoc(t, dualDocument)
	l.puntRS("ac-1", subMAC, rsLL)
	if sessionUp(l, key7) || l.fe.counted()["rs: no slaac prefix for the subscriber"] != 1 {
		t.Fatalf("a session with no slaac source: %v", l.fe.counted())
	}
	if n := len(l.live(t, journalv1.Kind_KIND_ADMISSION)); n != 0 {
		t.Fatalf("%d admissions left", n)
	}
	l = slaacRig(t)
	l.store.noRs = true
	l.puntRS("ac-1", subMAC, rsLL)
	if sessionUp(l, key7) || l.fe.counted()["refused: rs trigger not advertised"] != 1 {
		t.Fatalf("a session on a member without the trigger: %v", l.fe.counted())
	}
}

// RST-7, RST-8 (ADR 0105 point 4): the session is held by its link.
// A DHCPv4 lease joins it and its release leaves the session as it
// was; the user plane's report that the subscriber is silent ends it
// with Lost Carrier and frees the prefix.
func TestAnRsSessionOutlivesALeaseAndEndsWhenItsSubscriberIsSilent(t *testing.T) {
	l := slaacRig(t)
	l.puntRS("ac-1", subMAC, rsLL)
	prefix := l.lastSession(t).GetAddressing().GetSlaacPrefix()
	addr := l.online4(t, "ac-1", subMAC)
	if a := l.lastSession(t).GetAddressing(); a.GetIpv4Address() != addr.String() || a.GetSlaacPrefix() != prefix {
		t.Fatalf("after the lease joined: %+v", a)
	}
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRelease, mac: subMAC, ciaddr: addr, serverID: serverIP})
	s := l.lastSession(t)
	if a := s.GetAddressing(); len(l.store.deletions) != 0 || a.GetIpv4Address() != "" || a.GetSlaacPrefix() != prefix || s.GetNeighborProbe() == nil {
		t.Fatalf("after the release: %+v, %d deletions", s, len(l.store.deletions))
	}
	l.p.OnSessionEvent(bus.Event{Key: "up1", Msg: &upv1.SessionEvent{SessionId: pipeline.SessionID(key7), Type: upv1.SessionEvent_TYPE_KEEPALIVE_TIMEOUT, Detail: "3 neighbour probes missed"}})
	if len(l.store.deletions) != 1 {
		t.Fatalf("%d deletions after the probe's report", len(l.store.deletions))
	}
	if b, held := l.alloc.Lookup(key7); held && b.Held() {
		t.Fatalf("the key still holds %+v", b)
	}
}

// RST-8 (ADR 0105 point 4; ADR 0040 point 3): a profile that stops
// serving IPv6 ends the session a Router Solicitation started, which
// would hold nothing.
func TestAnRsSessionEndsWhenTheProfileStopsServingIPv6(t *testing.T) {
	l := slaacRig(t)
	l.fe.SetCore(l.p)
	l.puntRS("ac-1", subMAC, rsLL)
	if err := commit(t, l.ds, `{"subscriber-management": {"ipoe": {"profiles": {"profile": [{"config": {"name": "dual"}, "ipv6": {"config": {"enabled": false}}}]}}}}`); err != nil {
		t.Fatal(err)
	}
	l.fe.OnCommitted(bus.Event{})
	if len(l.store.deletions) != 1 || sessionUp(l, key7) {
		t.Fatalf("%d deletions, session up %v", len(l.store.deletions), sessionUp(l, key7))
	}
}

// ADR 0105 point 4: an ending the store refuses leaves the session,
// its prefix already freed, and the commit after ends it. Before, the
// sweep found a session by what it held, so one that held nothing was
// never found again and stayed for good.
func TestAnRsSessionWhoseEndingIsRefusedEndsAtTheNextCommit(t *testing.T) {
	l := slaacRig(t)
	l.fe.SetCore(l.p)
	l.puntRS("ac-1", subMAC, rsLL)
	if err := commit(t, l.ds, `{"subscriber-management": {"ipoe": {"profiles": {"profile": [{"config": {"name": "dual"}, "ipv6": {"config": {"enabled": false}}}]}}}}`); err != nil {
		t.Fatal(err)
	}
	l.store.applyErr = errors.New("journal down")
	l.fe.OnCommitted(bus.Event{})
	if len(l.store.deletions) != 0 || !sessionUp(l, key7) {
		t.Fatalf("a refused ending: %d deletions, session up %v", len(l.store.deletions), sessionUp(l, key7))
	}
	l.store.applyErr = nil
	l.fe.OnCommitted(bus.Event{})
	if len(l.store.deletions) != 1 || sessionUp(l, key7) {
		t.Fatalf("the commit after: %d deletions, session up %v", len(l.store.deletions), sessionUp(l, key7))
	}
}
