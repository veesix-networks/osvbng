// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"net"
	"net/netip"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv4"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
)

// slaacPool gives the dual document a pool of /64s and names it as the
// "homes" subscriber profile's slaac-pool.
const slaacPool = `{"subscriber-management": {
  "pd-pools": {"pd-pool": [{"config": {"name": "slaac64", "prefix": "2001:db8:6400::/48", "delegated-length": 64}}]},
  "subscriber-profiles": {"subscriber-profile": [{"config": {"name": "homes", "slaac-pool": ["slaac64"]}}]}}}`

func slaacRig(t *testing.T) *lab {
	t.Helper()
	l := rigDoc(t, dualDocument)
	if err := commit(t, l.ds, slaacPool); err != nil {
		t.Fatal(err)
	}
	return l
}

// online4 runs a DHCPv4 exchange to the ACK and returns the address.
func (l *lab) online4(t *testing.T, acID string, mac net.HardwareAddr) net.IP {
	t.Helper()
	l.punt(t, acID, clientFrame{msgType: dhcpv4.TypeDiscover, mac: mac})
	offered := l.inj.last(t).yiaddr
	l.punt(t, acID, clientFrame{msgType: dhcpv4.TypeRequest, mac: mac, requested: offered, serverID: serverIP})
	if l.inj.lastType(t) != dhcpv4.TypeAck {
		t.Fatal("the request was not acked")
	}
	return offered
}

func (l *lab) lastSession(t *testing.T) *upv1.IpoeSession {
	t.Helper()
	if len(l.store.entities) == 0 {
		t.Fatal("no entity was applied")
	}
	return l.store.entities[len(l.store.entities)-1].GetIpoeSession()
}

// SLA-1, SLA-2, SLA-3 (ADR 0104; rfc8273 sections 3 and 4): a session
// started by DHCPv4 takes a /64 of its own from its subscriber
// profile's slaac-pool at the install, carried as the entity's routed
// prefix and as the one Prefix Information option of its Router
// Advertisement, with A set, L clear and the profile's lifetimes; a
// renewal and a second family joining keep the same prefix and bind
// nothing again.
func TestAnIpoeSessionTakesASlaacPrefixOfItsOwn(t *testing.T) {
	l := slaacRig(t)
	addr := l.online4(t, "ac-1", subMAC)
	s := l.lastSession(t)
	prefix, err := netip.ParsePrefix(s.GetAddressing().GetSlaacPrefix())
	if err != nil || prefix.Bits() != 64 || !netip.MustParsePrefix("2001:db8:6400::/48").Contains(prefix.Addr()) {
		t.Fatalf("the session's slaac prefix %q is not a /64 of the pool", s.GetAddressing().GetSlaacPrefix())
	}
	pio := s.GetSlaac()
	if pio.GetPrefix() != prefix.String() || !pio.GetAutonomous() || pio.GetOnLink() ||
		pio.GetValidLifetimeSeconds() != 240 || pio.GetPreferredLifetimeSeconds() != 120 {
		t.Fatalf("the prefix information option: %+v", pio)
	}
	if s.GetAddressing().GetIpv4Address() != addr.String() || l.fe.counted()["slaac-prefixes-bound"] != 1 {
		t.Fatalf("entity %+v, counters %v", s.GetAddressing(), l.fe.counted())
	}
	// The renewal re-asserts the same entity.
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, ciaddr: addr})
	if got := l.lastSession(t).GetAddressing().GetSlaacPrefix(); l.inj.lastType(t) != dhcpv4.TypeAck || got != prefix.String() {
		t.Fatalf("after the renewal: prefix %q, want %s", got, prefix)
	}
	// DHCPv6 joins the session: its address beside the same prefix.
	l.punt6(t, "ac-1", v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, rapid: true, na: true})
	joined := l.lastSession(t)
	if joined.GetAddressing().GetIpv6Address() == "" || joined.GetAddressing().GetSlaacPrefix() != prefix.String() ||
		joined.GetSlaac().GetPrefix() != prefix.String() || l.fe.counted()["slaac-prefixes-bound"] != 1 {
		t.Fatalf("after dhcpv6 joined: %+v, counters %v", joined.GetAddressing(), l.fe.counted())
	}
	// A second subscriber takes another /64.
	other := net.HardwareAddr{2, 0, 0, 0, 0, 8}
	l.online4(t, "ac-1", other)
	if got := l.lastSession(t).GetAddressing().GetSlaacPrefix(); got == "" || got == prefix.String() {
		t.Fatalf("the second subscriber's prefix %q, the first's %s", got, prefix)
	}
}

// SLA-4 (ADR 0104 point 4; rfc8273 section 5): the prefix has no lease
// of its own and never holds a session: the release of the session's
// last lease ends it, and the prefix is free for the next subscriber.
func TestASlaacPrefixEndsWithTheSessionsLastLease(t *testing.T) {
	l := slaacRig(t)
	addr := l.online4(t, "ac-1", subMAC)
	prefix := l.lastSession(t).GetAddressing().GetSlaacPrefix()
	if prefix == "" {
		t.Fatal("no slaac prefix at the install")
	}
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRelease, mac: subMAC, ciaddr: addr, serverID: serverIP})
	if len(l.store.deletions) != 1 {
		t.Fatalf("%d deletions after the release, want the session's", len(l.store.deletions))
	}
	if b, held := l.alloc.Lookup(key7); held && b.Held() {
		t.Fatalf("the key still holds %+v after its session ended", b)
	}
}

// SLA-9 (rule 9, rule 10): the prefix is offered only when every
// member of the circuit's group advertises ipoe_slaac, and only on a
// profile that serves IPv6; a source the AAA result names is counted
// where it is not honoured, and the session installs either way.
func TestASlaacPrefixIsNotOfferedWhereItCannotBeAdvertised(t *testing.T) {
	l := slaacRig(t)
	l.store.noSlaac = true
	l.online4(t, "ac-1", subMAC)
	if s := l.lastSession(t); s.GetAddressing().GetSlaacPrefix() != "" || s.GetSlaac() != nil || s.GetAddressing().GetIpv4Address() == "" {
		t.Fatalf("a user plane without ipoe_slaac: %+v", s)
	}
	// The local user's slaac-prefix is a named source: counted.
	user := net.HardwareAddr{2, 0, 0, 0, 0, 9}
	l.online4(t, "ac-local", user)
	if s := l.lastSession(t); s.GetAddressing().GetSlaacPrefix() != "" ||
		l.fe.counted()["slaac not offered: user plane does not advertise ipoe slaac"] != 1 {
		t.Fatalf("a named source on a user plane without ipoe_slaac: %+v, counters %v", s.GetAddressing(), l.fe.counted())
	}
	// A profile whose ipv6 is not enabled advertises nothing.
	l.store.noSlaac = false
	off := net.HardwareAddr{2, 0, 0, 0, 0, 0x0a}
	l.online4(t, "ac-off", off)
	if s := l.lastSession(t); s.GetAddressing().GetSlaacPrefix() != "" || s.GetSlaac() != nil || l.fe.counted()["slaac-prefixes-bound"] != 0 {
		t.Fatalf("a profile that serves no ipv6: %+v, counters %v", s, l.fe.counted())
	}
}

// SLA-4 (ADR 0104 point 4; ADR 0040 point 3): a profile that stops
// serving IPv6 ends the prefix on its live sessions at the commit, with
// the family's other arms: the session keeps its IPv4 lease, its entity
// names no prefix and no option, and the prefix is free. Serving IPv6
// again, the session takes a prefix at its next install.
func TestASlaacPrefixEndsWhenTheProfileStopsServingIPv6(t *testing.T) {
	l := slaacRig(t)
	l.fe.SetCore(l.p)
	addr := l.online4(t, "ac-1", subMAC)
	if l.lastSession(t).GetSlaac() == nil {
		t.Fatal("no slaac option at the install")
	}
	if err := commit(t, l.ds, `{"subscriber-management": {"ipoe": {"profiles": {"profile": [{"config": {"name": "dual"}, "ipv6": {"config": {"enabled": false}}}]}}}}`); err != nil {
		t.Fatal(err)
	}
	l.fe.OnCommitted(bus.Event{})
	s := l.lastSession(t)
	if s.GetSlaac() != nil || s.GetAddressing().GetSlaacPrefix() != "" || s.GetAddressing().GetIpv4Address() != addr.String() || len(l.store.deletions) != 0 {
		t.Fatalf("after ipv6 off: %+v, %d deletions", s, len(l.store.deletions))
	}
	if b, _ := l.alloc.Lookup(key7); b.SLAAC != nil || b.Address == nil {
		t.Fatalf("after ipv6 off the key holds %+v", b)
	}
	if c := l.fe.counted(); c["ipv6-families-ended"] != 1 {
		t.Fatalf("counters %v", c)
	}
	if err := commit(t, l.ds, `{"subscriber-management": {"ipoe": {"profiles": {"profile": [{"config": {"name": "dual"}, "ipv6": {"config": {"enabled": true}}}]}}}}`); err != nil {
		t.Fatal(err)
	}
	l.fe.OnCommitted(bus.Event{})
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, ciaddr: addr})
	if s := l.lastSession(t); s.GetSlaac() == nil || s.GetAddressing().GetSlaacPrefix() == "" {
		t.Fatalf("after ipv6 on again and a renewal: %+v", s)
	}
}

// SLA-1 (ADR 0104 point 1): under RELAY the upstream server grants the
// IA_NA and the IA_PD and the /64 is still ours, from the subscriber
// profile's slaac-pool: bound at the install the relayed Reply makes,
// routed and advertised beside the server's grants.
func TestARelayedSessionTakesItsSlaacPrefixFromOurPool(t *testing.T) {
	l := relay6Rig(t)
	if err := commit(t, l.ds, `{"subscriber-management": {
  "pd-pools": {"pd-pool": [{"config": {"name": "slaac64", "prefix": "2001:db8:6400::/48", "delegated-length": 64}}]},
  "subscriber-profiles": {"subscriber-profile": [{"config": {"name": "relayed", "slaac-pool": ["slaac64"]}}]}}}`); err != nil {
		t.Fatal(err)
	}
	bringRelayed6(t, l)
	s := l.lastSession(t)
	a := s.GetAddressing()
	if a.GetIpv6Address() != keaAddr.String() || a.GetDelegatedPrefix() != keaPrefix.String() {
		t.Fatalf("the server's grants: %+v", a)
	}
	prefix, err := netip.ParsePrefix(a.GetSlaacPrefix())
	if err != nil || prefix.Bits() != 64 || !netip.MustParsePrefix("2001:db8:6400::/48").Contains(prefix.Addr()) {
		t.Fatalf("slaac prefix %q", a.GetSlaacPrefix())
	}
	if ra := s.GetSlaac(); ra == nil || ra.GetPrefix() != a.GetSlaacPrefix() || !ra.GetAutonomous() || ra.GetOnLink() {
		t.Fatalf("slaac option %+v", ra)
	}
	if c := l.fe.counted(); c["slaac-prefixes-bound"] != 1 {
		t.Fatalf("counters %v", c)
	}
}

// SLA-4 (ADR 0104 point 4): the prefix is neither family's lease. A
// dual-stack session that releases IPv4 keeps its /64 beside its IPv6
// arms; releasing those ends the session and frees the prefix, so the
// subscriber's next session takes its own static prefix again.
func TestASlaacPrefixOutlivesTheIPv4LeaseAndIsFreeAfterTheSession(t *testing.T) {
	l := rigDoc(t, dualDocument)
	user := net.HardwareAddr{2, 0, 0, 0, 0, 9}
	const key = "ac-local/02:00:00:00:00:09"
	up := func() net.IP {
		l.punt(t, "ac-local", clientFrame{msgType: dhcpv4.TypeDiscover, mac: user})
		addr := l.inj.last(t).yiaddr
		l.punt(t, "ac-local", clientFrame{msgType: dhcpv4.TypeRequest, mac: user, requested: addr, serverID: serverIP})
		if got := l.lastSession(t).GetAddressing().GetSlaacPrefix(); got != "2001:db8:7::/64" {
			t.Fatalf("the user's slaac prefix at the install: %q, drops %v", got, l.fe.counted())
		}
		return addr
	}
	addr := up()
	l.punt6(t, "ac-local", v6Frame{typ: dhcpv6.TypeSolicit, mac: user, rapid: true, na: true})
	_, rep := l.inj.last6(t)
	if rep.Type != dhcpv6.TypeReply || len(rep.IANA) == 0 || len(rep.IANA[0].Addresses) == 0 {
		t.Fatalf("the solicit was not served: %+v", rep)
	}
	na := rep.IANA[0].Addresses[0].Address
	l.punt(t, "ac-local", clientFrame{msgType: dhcpv4.TypeRelease, mac: user, ciaddr: addr, serverID: serverIP})
	s := l.lastSession(t)
	if a := s.GetAddressing(); a.GetIpv4Address() != "" || a.GetIpv6Address() != na.String() || a.GetSlaacPrefix() != "2001:db8:7::/64" || s.GetSlaac() == nil || len(l.store.deletions) != 0 {
		t.Fatalf("after the ipv4 release: %+v, %d deletions", s, len(l.store.deletions))
	}
	l.punt6(t, "ac-local", v6Frame{typ: dhcpv6.TypeRelease, mac: user, serverID: serverDU, na: true, naAddr: na})
	if len(l.store.deletions) != 1 {
		t.Fatalf("%d deletions after the ipv6 release, want the session's", len(l.store.deletions))
	}
	if b, held := l.alloc.Lookup(key); held && b.Held() {
		t.Fatalf("the key still holds %+v after its session ended", b)
	}
	up()
}
