// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"errors"
	"log/slog"
	"net"
	"testing"

	"google.golang.org/protobuf/proto"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/aaa"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv4"
	"github.com/veesix-networks/osvbng/internal/cp/ipam"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// bfdOn turns BFD on in the lab's one service profile.
const bfdOn = `{"subscriber-management": {"service-profiles": {"service-profile": [{"config": {"name": "basic"}, "bfd": {"config": {"enabled": true, "required-min-rx": 2000}}}]}}}`

func mac(last byte) net.HardwareAddr { return net.HardwareAddr{2, 0, 0, 0, 0, last} }

// renew is the subscriber's unicast renewal, which re-asserts its
// session entity.
func (l *lab) renew(t *testing.T, acID string, m net.HardwareAddr, ip net.IP) {
	t.Helper()
	l.punt(t, acID, clientFrame{msgType: dhcpv4.TypeRequest, mac: m, ciaddr: ip})
	if l.inj.lastType(t) != dhcpv4.TypeAck {
		t.Fatalf("renewal of %s not acknowledged: %v", m, l.fe.counted())
	}
}

// draws pins the frontend's random source to a sequence.
func (l *lab) draws(t *testing.T, seq ...uint32) {
	t.Helper()
	l.fe.discriminator = func(string, uint32) uint32 {
		if len(seq) == 0 {
			t.Fatal("more discriminators drawn than the test gave")
		}
		d := seq[0]
		seq = seq[1:]
		return d
	}
}

// ADR 0109 points 3, 5 and 8 (BFD-66, BFD-67, BFD-76): the frontend's
// rule for a session BFD is enabled for, one case per reason, and the
// session that passes it.
func TestBfdRefusalNamesEachReason(t *testing.T) {
	f := &Frontend{}
	with, without := &upv1.Capabilities{IpoeBfd: true}, &upv1.Capabilities{}
	id := &journalv1.IpoeBfd{LocalDiscriminator: 9, LocalAddress: "10.1.1.1"}
	for name, c := range map[string]struct {
		sc      *journalv1.SessionContext
		members []*upv1.Capabilities
		want    string
	}{
		"installed":                         {&journalv1.SessionContext{Ipv4Address: "10.1.1.10", IpoeBfd: id}, []*upv1.Capabilities{with, with}, ""},
		"installed, no member associated":   {&journalv1.SessionContext{Ipv4Address: "10.1.1.10", IpoeBfd: id}, nil, ""},
		"ipv6 only":                         {&journalv1.SessionContext{Ipv6Address: "2001:db8::10", IpoeBfd: id}, []*upv1.Capabilities{with}, bfdNoIPv4Address},
		"never held a lease":                {&journalv1.SessionContext{}, []*upv1.Capabilities{with}, bfdNoIPv4Address},
		"a router that is not ours":         {&journalv1.SessionContext{Ipv4Address: "10.1.1.10", IpoeBfd: &journalv1.IpoeBfd{LocalDiscriminator: 9}}, []*upv1.Capabilities{with}, bfdNoGatewayAddr},
		"a record from before the identity": {&journalv1.SessionContext{Ipv4Address: "10.1.1.10"}, []*upv1.Capabilities{with}, bfdNoGatewayAddr},
		"the backup lacks the capability":   {&journalv1.SessionContext{Ipv4Address: "10.1.1.10", IpoeBfd: id}, []*upv1.Capabilities{with, without}, bfdMemberNoSupport},
		"a member advertised nothing yet":   {&journalv1.SessionContext{Ipv4Address: "10.1.1.10", IpoeBfd: id}, []*upv1.Capabilities{nil}, bfdMemberNoSupport},
	} {
		if got := f.BfdRefusal(c.sc, c.members); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
		// The entity follows the rule, and carries nothing for a session
		// the core did not resolve BFD for.
		common := pipeline.EntityCommon{Bfd: &pipeline.Bfd{DesiredMinTxMs: 1000, RequiredMinRxMs: 2000, DetectMultiplier: 3}, MemberCapabilities: c.members}
		if got := f.bfdEntity(c.sc, common); (got != nil) != (c.want == "") {
			t.Errorf("%s: entity %v", name, got)
		}
		if got := f.bfdEntity(c.sc, pipeline.EntityCommon{MemberCapabilities: c.members}); got != nil {
			t.Errorf("%s: bfd without the core's resolution: %v", name, got)
		}
	}
	var _ pipeline.BfdFrontend = f
}

// ADR 0109 points 4, 5 and 8 (BFD-66, BFD-67, BFD-68, BFD-76; rules 5,
// 10 and 12): a session on a group whose members all advertise the
// capability carries the BFD session with the discriminator of its
// record, the gateway its ACK named as the router and the profile's
// timers; the renewal re-asserts the identical entity; with a member
// that does not advertise it the session is admitted and acknowledged
// as before and carries none; a member that is not associated is not
// held against the others; and a session BFD is off for has the
// identity on its record all the same, ready for a CoA.
func TestBfdRidesTheIpoeEntity(t *testing.T) {
	l := rig(t)
	if err := commit(t, l.ds, bfdOn); err != nil {
		t.Fatal(err)
	}
	l.store.bfd = map[string]bool{"up1": true, "up2": true}
	l.draws(t, 0xc0ffee01)
	ip := l.online4(t, "ac-g", mac(7))
	key := "ac-g/" + mac(7).String()
	want := &upv1.SubscriberBfd{LocalDiscriminator: 0xc0ffee01, LocalAddress: "10.1.1.1", DesiredMinTxMs: 1000, RequiredMinRxMs: 2000, DetectMultiplier: 3}
	first := l.lastSession(t)
	if !proto.Equal(first.GetBfd(), want) || first.GetSrgId() != "srg-g" {
		t.Fatalf("bfd %v on %q, want %v", first.GetBfd(), first.GetSrgId(), want)
	}
	rec := l.sessionContext(t, key).GetIpoeBfd()
	if rec.GetLocalDiscriminator() != 0xc0ffee01 || rec.GetLocalAddress() != "10.1.1.1" {
		t.Fatalf("the record's identity: %v", rec)
	}
	// The renewal draws nothing and asserts the same entity.
	l.draws(t)
	l.renew(t, "ac-g", mac(7), ip)
	if again := l.lastSession(t); !proto.Equal(first, again) {
		t.Fatalf("the re-assert differs:\n%v\n%v", first, again)
	}
	// The backup stops advertising: the session stays, without BFD.
	l.store.bfd = map[string]bool{"up1": true}
	l.renew(t, "ac-g", mac(7), ip)
	if l.lastSession(t).GetBfd() != nil || !installed(l, key) {
		t.Fatalf("bfd toward a member without the capability: %v", l.lastSession(t).GetBfd())
	}
	// The backup is not associated at all: the active's word is enough.
	l.store.away = map[string]bool{"up2": true}
	l.renew(t, "ac-g", mac(7), ip)
	if !proto.Equal(l.lastSession(t).GetBfd(), want) {
		t.Fatalf("an absent member took BFD from the session: %v", l.lastSession(t).GetBfd())
	}
	// No member advertises: a new subscriber is admitted exactly as
	// before the feature.
	l.store.away, l.store.bfd = nil, nil
	l.draws(t, 0xc0ffee02)
	l.online4(t, "ac-g", mac(8))
	if l.lastSession(t).GetBfd() != nil || !installed(l, "ac-g/"+mac(8).String()) || l.fe.counted()["dhcpv4-acks"] != 5 {
		t.Fatalf("admission without the capability: bfd %v counters %v", l.lastSession(t).GetBfd(), l.fe.counted())
	}
}

// ADR 0109 point 5 (BFD-66): a profile that leaves BFD off installs
// none, and the session still holds its identity, so a CoA that turns
// BFD on (Veesix-BFD 1) re-asserts the entity with it and one that
// turns it off again takes it away, the discriminator unchanged.
func TestBfdOffByDefaultAndTurnedOnByACoA(t *testing.T) {
	l := rig(t)
	l.store.bfd = map[string]bool{"up1": true}
	l.draws(t, 77)
	l.online4(t, "ac-1", mac(7))
	key := "ac-1/" + mac(7).String()
	if l.lastSession(t).GetBfd() != nil {
		t.Fatalf("bfd on a profile that never names it: %v", l.lastSession(t).GetBfd())
	}
	sc := l.sessionContext(t, key)
	if sc.GetIpoeBfd().GetLocalDiscriminator() != 77 || sc.GetIpoeBfd().GetLocalAddress() != "10.1.1.1" {
		t.Fatalf("the identity of a session without BFD: %v", sc.GetIpoeBfd())
	}
	m := pipeline.Match{MAC: mac(7), Policies: []string{sc.GetAaaPolicy()}}
	on, off := true, false
	l.draws(t)
	if out, err := l.p.Change(m, pipeline.Change{Bfd: &on}); err != nil || out.Changed != 1 {
		t.Fatalf("coa on: %+v %v", out, err)
	}
	// The profile has no bfd container: the schema's defaults.
	want := &upv1.SubscriberBfd{LocalDiscriminator: 77, LocalAddress: "10.1.1.1", DesiredMinTxMs: 1000, RequiredMinRxMs: 1000, DetectMultiplier: 3}
	if got := l.lastSession(t).GetBfd(); !proto.Equal(got, want) {
		t.Fatalf("coa on: bfd %v, want %v", got, want)
	}
	if out, err := l.p.Change(m, pipeline.Change{Bfd: &off}); err != nil || out.Changed != 1 || l.lastSession(t).GetBfd() != nil {
		t.Fatalf("coa off: %+v %v bfd %v", out, err, l.lastSession(t).GetBfd())
	}
	if got := l.sessionContext(t, key).GetIpoeBfd().GetLocalDiscriminator(); got != 77 {
		t.Fatalf("the discriminator moved: %d", got)
	}
}

// ADR 0109 point 4 (rfc5880 6.8.1; rules 10 and 12): the discriminator
// is drawn nonzero and unique among the shard's sessions, a zero or a
// collision drawn again; it is the journal's across a restart or a
// takeover, where the set in use is rebuilt from the records, so the
// next CP life sends the same value and draws around it; and it is
// free again when its session ends.
func TestBfdDiscriminatorIsNonzeroUniqueStableAndReleased(t *testing.T) {
	first := rig(t)
	if err := commit(t, first.ds, bfdOn); err != nil {
		t.Fatal(err)
	}
	first.fe.SetCore(first.p)
	first.store.bfd = map[string]bool{"up1": true}
	// rfc5880 6.8.1: never zero.
	first.draws(t, 0, 41)
	ip7 := first.online4(t, "ac-1", mac(7))
	if got := first.lastSession(t).GetBfd().GetLocalDiscriminator(); got != 41 {
		t.Fatalf("first discriminator %d", got)
	}
	// Unique: one in use is drawn again.
	first.draws(t, 41, 41, 42)
	ip8 := first.online4(t, "ac-1", mac(8))
	if got := first.lastSession(t).GetBfd().GetLocalDiscriminator(); got != 42 {
		t.Fatalf("second discriminator %d", got)
	}
	before := first.store.entities[0].GetIpoeSession()

	// The next life: the same journal, a frontend that has drawn
	// nothing, the server's desired state as its own replay gives it.
	second := rigOver(t, first.ds, first.j, first.redis, &fakeStore{entities: first.store.entities, bfd: first.store.bfd})
	second.fe.SetCore(second.p)
	second.draws(t)
	second.renew(t, "ac-1", mac(7), ip7)
	if after := second.lastSession(t); !proto.Equal(before, after) {
		t.Fatalf("the entity after the restart differs:\n%v\n%v", before, after)
	}
	// A new subscriber draws around the two the records hold.
	second.draws(t, 41, 42, 43)
	second.online4(t, "ac-1", mac(9))
	if got := second.lastSession(t).GetBfd().GetLocalDiscriminator(); got != 43 {
		t.Fatalf("a discriminator of a restored session was drawn again: %d", got)
	}
	// The session ends: its discriminator is free, the others are held.
	second.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRelease, mac: mac(8), ciaddr: ip8, serverID: serverIP})
	if installed(second, "ac-1/"+mac(8).String()) {
		t.Fatal("the release did not end the session")
	}
	second.draws(t, 41, 43, 42)
	second.online4(t, "ac-1", mac(10))
	if got := second.lastSession(t).GetBfd().GetLocalDiscriminator(); got != 42 {
		t.Fatalf("the ended session's discriminator was not free: %d", got)
	}
	// The source outside a test: the same subscriber draws the same
	// value again (a gateway told AdminDown keeps naming it, tests/59),
	// another attempt and another subscriber draw others, and another
	// control plane's secret gives another value.
	draw, other := keyedDiscriminator(), keyedDiscriminator()
	a := draw("ac-1/02:00:00:00:00:07", 0)
	if a != draw("ac-1/02:00:00:00:00:07", 0) {
		t.Fatal("one subscriber drew two values")
	}
	if a == draw("ac-1/02:00:00:00:00:07", 1) || a == draw("ac-1/02:00:00:00:00:08", 0) || a == other("ac-1/02:00:00:00:00:07", 0) {
		t.Fatalf("a value drawn twice where it should differ: %d", a)
	}
}

// A subscriber whose session ended and is admitted again holds the
// discriminator it had (tests/59: a gateway told AdminDown names the
// old value in every packet after its renew).
func TestBfdDiscriminatorIsTheSubscribersAgainAfterItsSessionEnded(t *testing.T) {
	l := rig(t)
	if err := commit(t, l.ds, bfdOn); err != nil {
		t.Fatal(err)
	}
	l.fe.SetCore(l.p)
	l.store.bfd = map[string]bool{"up1": true}
	l.fe.discriminator = keyedDiscriminator()
	ip := l.online4(t, "ac-1", mac(7))
	first := l.lastSession(t).GetBfd().GetLocalDiscriminator()
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRelease, mac: mac(7), ciaddr: ip, serverID: serverIP})
	if installed(l, "ac-1/"+mac(7).String()) {
		t.Fatal("the release did not end the session")
	}
	l.online4(t, "ac-1", mac(7))
	if again := l.lastSession(t).GetBfd().GetLocalDiscriminator(); first == 0 || again != first {
		t.Fatalf("the subscriber came back with discriminator %d, had %d", again, first)
	}
}

// A Commit the core refuses gives back the discriminator drawn for it,
// unless the refusal came after the record was written (the install's
// Apply): that session is on record with the value, and the client's
// retransmission asserts it.
func TestBfdDiscriminatorOfARefusedCommit(t *testing.T) {
	l := rig(t)
	if err := commit(t, l.ds, bfdOn); err != nil {
		t.Fatal(err)
	}
	l.store.bfd = map[string]bool{"up1": true}
	held := func(d uint32) bool {
		l.fe.mu.Lock()
		defer l.fe.mu.Unlock()
		_, ok := l.fe.discriminators[d]
		return ok
	}
	// The journal refuses the session context: nothing is on record.
	// The allowance is the writes before it: the admission's two and
	// the offer for the DISCOVER, the bind for the REQUEST, which
	// reuses the attempt.
	j := &flakyJournal{Journal: l.j, allow: 4}
	alloc := ipam.New(slog.Default(), l.ds, j)
	p := pipeline.New(slog.Default(), l.store, l.inj, l.ds, j, l.locker, aaa.New(slog.Default(), l.ds), alloc, l.fe)
	l.p = p
	l.draws(t, 51)
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: mac(7)})
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: mac(7), requested: net.ParseIP("10.1.1.10"), serverID: serverIP})
	if l.fe.counted()["install-failures"] != 1 || len(p.Sessions("IPOE")) != 0 {
		t.Fatalf("the context record was not refused: %v sessions %d", l.fe.counted(), len(p.Sessions("IPOE")))
	}
	if held(51) {
		t.Fatal("a discriminator of a session that does not exist is held")
	}
	// The Apply refuses: the record is written and holds the value.
	l.store.applyErr = errors.New("journal full")
	j.allow = 1 << 20
	l.draws(t, 52)
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: mac(7), requested: net.ParseIP("10.1.1.10"), serverID: serverIP})
	if l.fe.counted()["install-failures"] != 2 || len(p.Sessions("IPOE")) != 1 || !held(52) {
		t.Fatalf("the install's refusal: %v sessions %d held %v", l.fe.counted(), len(p.Sessions("IPOE")), held(52))
	}
	l.store.applyErr = nil
	l.draws(t)
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: mac(7), requested: net.ParseIP("10.1.1.10"), serverID: serverIP})
	if got := l.lastSession(t).GetBfd().GetLocalDiscriminator(); got != 52 {
		t.Fatalf("the retransmission's discriminator: %d", got)
	}
}

// ADR 0109 point 8 (BFD-67; rfc2132 3.5): under RELAY and PROXY the
// router is the upstream server's to name. A session holds a BFD
// session only when the first router of its ACK is an address of the
// circuit's own interface; another router's address, or no router
// option, leaves it without one and says so.
func TestBfdAddressesAreOfTheSubnetTheLeaseDescribes(t *testing.T) {
	// BFD-56 (rfc5881 section 6): on a multiaccess network both
	// addresses of a Control packet are part of the subnet. Under
	// CONNECTED_SUBNET the address the session answers BFD from is the
	// circuit's address inside the pool's prefix, so it and the lease
	// are in the one subnet the acknowledgement's mask describes.
	l := rig(t)
	if err := commit(t, l.ds, bfdOn); err != nil {
		t.Fatal(err)
	}
	l.store.bfd = map[string]bool{"up1": true, "up2": true}
	l.draws(t, 71, 72)
	ip := l.online4(t, "ac-g", mac(7))
	subnet := net.IPNet{IP: ip.Mask(net.IPMask(l.inj.last(t).opts[dhcpv4.OptSubnetMask])), Mask: net.IPMask(l.inj.last(t).opts[dhcpv4.OptSubnetMask])}
	local := net.ParseIP(l.lastSession(t).GetBfd().GetLocalAddress())
	if ones, _ := subnet.Mask.Size(); ones == 0 || ones == 32 || local == nil || !subnet.Contains(local) || !subnet.Contains(ip) {
		t.Fatalf("bfd from %v to %v, subnet %v", local, ip, subnet.String())
	}
	// Under UNNUMBERED_PTP the lease is a /32 and its router is the
	// circuit's address outside it: no subnet exists on the circuit,
	// and the session still holds BFD, from that router (ADR 0109
	// amendment, point 16: the recorded reading of rfc5881 section 6).
	l.punt(t, "ac-ptp", clientFrame{msgType: dhcpv4.TypeDiscover, mac: mac(8)})
	offer := l.inj.last(t)
	l.punt(t, "ac-ptp", clientFrame{msgType: dhcpv4.TypeRequest, mac: mac(8), requested: offer.yiaddr, serverID: net.IP(offer.opts[dhcpv4.OptServerID])})
	ack := l.inj.last(t)
	bfd := l.lastSession(t).GetBfd()
	if l.inj.lastType(t) != dhcpv4.TypeAck || !net.IP(ack.opts[dhcpv4.OptSubnetMask]).Equal(net.IPv4bcast) ||
		bfd.GetLocalAddress() != net.IP(ack.opts[dhcpv4.OptServerID]).String() || bfd.GetLocalDiscriminator() != 72 {
		t.Fatalf("ptp: mask %v, bfd %v", ack.opts[dhcpv4.OptSubnetMask], bfd)
	}
}

func TestBfdGatewayOfARelayedLeaseIsTheRouterTheServerNamed(t *testing.T) {
	for name, c := range map[string]struct {
		router []byte
		want   string
	}{
		"our gateway":               {[]byte{10, 1, 1, 1}, "10.1.1.1"},
		"our gateway first of two":  {[]byte{10, 1, 1, 1, 10, 1, 1, 254}, "10.1.1.1"},
		"another router":            {[]byte{10, 1, 1, 254}, ""},
		"another router before us":  {[]byte{10, 1, 1, 254, 10, 1, 1, 1}, ""},
		"no router option":          {nil, ""},
		"a malformed router option": {[]byte{10, 1, 1}, ""},
	} {
		l := relayRig(t)
		if err := commit(t, l.ds, bfdOn); err != nil {
			t.Fatal(err)
		}
		l.store.bfd = map[string]bool{"up1": true}
		l.draws(t, 61)
		yiaddr := net.ParseIP("10.1.1.100")
		l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC, params: []byte{1, 3, 6}})
		l.reply(t, serverFrame{typ: dhcpv4.TypeOffer, src: kea1, mac: subMAC, yiaddr: yiaddr, lease: 180, mask: []byte{255, 255, 255, 0}, router: c.router})
		l.puntOn(t, "ac-relay", 300, clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: yiaddr, serverID: kea1, params: []byte{1, 3, 6}})
		l.reply(t, serverFrame{typ: dhcpv4.TypeAck, src: kea1, mac: subMAC, yiaddr: yiaddr, lease: 180, mask: []byte{255, 255, 255, 0}, router: c.router})
		sc := contextOf(t, l, keyRelay)
		if sc == nil || len(l.store.entities) != 1 {
			t.Fatalf("%s: no session: %v", name, l.fe.counted())
		}
		if got := sc.GetIpoeBfd(); got.GetLocalAddress() != c.want || got.GetLocalDiscriminator() != 61 {
			t.Errorf("%s: identity %v, want the address %q", name, got, c.want)
		}
		bfd := l.lastSession(t).GetBfd()
		if c.want == "" {
			if bfd != nil || l.fe.BfdRefusal(sc, nil) != bfdNoGatewayAddr {
				t.Errorf("%s: bfd %v refusal %q", name, bfd, l.fe.BfdRefusal(sc, nil))
			}
			continue
		}
		if bfd.GetLocalAddress() != c.want || bfd.GetLocalDiscriminator() != 61 || bfd.GetRequiredMinRxMs() != 2000 {
			t.Errorf("%s: bfd %v", name, bfd)
		}
	}
}
