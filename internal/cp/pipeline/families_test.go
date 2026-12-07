// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"errors"
	"net"
	"testing"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
)

// The unified session's core seams (ADR 0040 point 2; design/dhcpv6-
// ipoe.md "The pipeline, ipam and RADIUS"): a session with several
// arms narrows to what the binding still holds and ends when nothing
// bound remains; the arms ride the entity; the context's addresses
// follow the binding.
func TestReinstallNarrowsOrEnds(t *testing.T) {
	r := newRig(t)
	f := r.frame("ac-1")
	adm, err := f.Admit(key1, "02:00:00:00:00:01", Evidence{}, Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	dual := Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true,
		NA: &Lease6{Address: net.ParseIP("2001:db8:1::10"), Bound: true},
		PD: &Lease6{Prefix: &net.IPNet{IP: net.ParseIP("2001:db8:100::"), Mask: net.CIDRMask(56, 128)}, Bound: true}}
	if err := f.Commit(adm, dual, noFill); err != nil {
		t.Fatal(err)
	}
	e := r.store.entities[len(r.store.entities)-1].GetIpoeSession().GetAddressing()
	if e.GetIpv4Address() != "10.1.1.10" || e.GetIpv6Address() != "2001:db8:1::10" || e.GetDelegatedPrefix() != "2001:db8:100::/56" {
		t.Fatalf("entity addressing %+v", e)
	}
	sc, _ := f.Context(key1)
	if sc.GetIpv4Address() != "10.1.1.10" || sc.GetIpv6Address() != "2001:db8:1::10" || sc.GetDelegatedPrefix() != "2001:db8:100::/56" {
		t.Fatalf("context addresses %+v", sc)
	}
	// The IPv4 arm goes: the session narrows, the entity is re-asserted
	// without it, the context record rewritten, nothing deleted.
	r.alloc.bound[key1] = Binding{NA: dual.NA, PD: dual.PD}
	ended, err := f.Reinstall(key1, journalv1.TerminateCause_TERMINATE_CAUSE_USER_REQUEST)
	if err != nil || ended {
		t.Fatalf("narrow %v %v", ended, err)
	}
	e = r.store.entities[len(r.store.entities)-1].GetIpoeSession().GetAddressing()
	if e.GetIpv4Address() != "" || e.GetIpv6Address() != "2001:db8:1::10" || len(r.store.deletions) != 0 {
		t.Fatalf("narrowed entity %+v, deletions %d", e, len(r.store.deletions))
	}
	if sc, _ := f.Context(key1); sc.GetIpv4Address() != "" || sc.GetIpv6Address() != "2001:db8:1::10" {
		t.Fatalf("context after the narrow %+v", sc)
	}
	if recs := r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT); recs[SessionID(key1)].GetSessionContext().GetIpv4Address() != "" {
		t.Fatal("the record kept the released address")
	}
	// A reserved arm alone is not a session: nothing bound remains, the
	// session ends through the routine with the cause.
	r.alloc.bound[key1] = Binding{NA: &Lease6{Address: net.ParseIP("2001:db8:1::10")}}
	ended, err = f.Reinstall(key1, journalv1.TerminateCause_TERMINATE_CAUSE_USER_REQUEST)
	if err != nil || !ended || len(r.store.deletions) != 1 || r.fe.endings[len(r.fe.endings)-1].cause != userRequest {
		t.Fatalf("end %v %v deletions %d endings %+v", ended, err, len(r.store.deletions), r.fe.endings)
	}
	// A key with no session and nothing held: the attempt is over.
	if _, err := f.Admit("ac-1/bb", "bb", Evidence{}, Credentials{}); err != nil {
		t.Fatal(err)
	}
	delete(r.alloc.bound, "ac-1/bb")
	if ended, err := r.p.Narrow("ac-1/bb", journalv1.TerminateCause_TERMINATE_CAUSE_LOST_CARRIER); err != nil || ended {
		t.Fatalf("narrow of an attempt %v %v", ended, err)
	}
	if len(r.live(t, journalv1.Kind_KIND_ADMISSION)) != 0 {
		t.Fatal("the attempt's record survived")
	}
}

// Tick: an expired arm narrows the session when another bound arm
// remains and ends it with Lost Carrier when none does; a timed-out
// reservation with nothing else abandons the attempt.
func TestExpiredArmsNarrowOrEnd(t *testing.T) {
	r := newRig(t)
	f := r.frame("ac-1")
	adm, _ := f.Admit(key1, "02:00:00:00:00:01", Evidence{}, Credentials{})
	na := &Lease6{Address: net.ParseIP("2001:db8:1::10"), Bound: true}
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true, NA: na}, noFill); err != nil {
		t.Fatal(err)
	}
	r.alloc.bound[key1] = Binding{NA: na}
	r.alloc.expired = []Expired{{Key: key1, Arm: ArmIPv4, WasBound: true}}
	if n := r.p.Tick(t0); n != 0 || len(r.store.deletions) != 0 {
		t.Fatalf("an arm's expiry ended the session: %d %+v", n, r.store.deletions)
	}
	if e := r.store.entities[len(r.store.entities)-1].GetIpoeSession().GetAddressing(); e.GetIpv4Address() != "" || e.GetIpv6Address() == "" {
		t.Fatalf("entity after the ipv4 expiry %+v", e)
	}
	delete(r.alloc.bound, key1)
	r.alloc.expired = []Expired{{Key: key1, Arm: ArmNA, WasBound: true}}
	if n := r.p.Tick(t0); n != 1 || len(r.store.deletions) != 1 || r.fe.endings[len(r.fe.endings)-1].cause != lostCarrier {
		t.Fatalf("the last arm's expiry: %d ended, %+v, %+v", n, r.store.deletions, r.fe.endings)
	}
}

// AAA once per establishment (ADR 0040 point 2): a second Admit for a
// key whose attempt is in flight reuses the provider's answer, so a
// retransmission or the other family's first message sends no second
// request; an installed session's admission is rebuilt from its
// context with the addressing decisions the Authenticate stage made.
func TestAdmissionCachesTheAuthResult(t *testing.T) {
	r := newRig(t)
	r.auth.res = AuthResult{ServiceProfile: "gold", IPv4Pool: "homes", IPv6Pool: "homes6", PDPool: "pd", IPv6Address: net.ParseIP("2001:db8:1::50"),
		DelegatedPrefix: &net.IPNet{IP: net.ParseIP("2001:db8:200::"), Mask: net.CIDRMask(48, 128)}, DNS6: []net.IP{net.ParseIP("2001:db8::53")},
		SLAACPool: "slaac", InterfaceID: []byte{2, 0, 0, 0xff, 0xfe, 0, 0, 7}}
	f := r.frame("ac-1")
	a1, err := f.Admit(key1, "02:00:00:00:00:01", Evidence{CircuitID: "dslam1/7", RemoteID: "r-7"}, Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	// The other family's first message carries no evidence of its
	// own: the cached admission keeps the evidence the provider was
	// asked with, which is what the context records.
	a2, err := f.Admit(key1, "02:00:00:00:00:01", Evidence{}, Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	if r.auth.calls != 1 {
		t.Fatalf("the provider was asked %d times for one attempt", r.auth.calls)
	}
	if a2.AccountingSessionID != a1.AccountingSessionID || a2.IPv6Pool != "homes6" || !a2.IPv6Address.Equal(a1.IPv6Address) || a2.Evidence != a1.Evidence || a2.Evidence.RemoteID != "r-7" {
		t.Fatalf("the cached admission differs: %+v %+v", a1, a2)
	}
	if err := f.Commit(a1, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, noFill); err != nil {
		t.Fatal(err)
	}
	// The attempt ended with the install: a new DISCOVER admits anew.
	if _, err := f.Admit(key1, "02:00:00:00:00:01", Evidence{}, Credentials{}); err != nil || r.auth.calls != 2 {
		t.Fatalf("re-admission after the install: %v, %d calls", err, r.auth.calls)
	}
	f.Abandon(key1)
	// The installed session's admission from the context.
	adm, ok := f.Admitted(key1)
	if !ok || adm.ServiceProfile != "gold" || adm.IPv6Pool != "homes6" || adm.PDPool != "pd" || !adm.IPv6Address.Equal(net.ParseIP("2001:db8:1::50")) || adm.DelegatedPrefix.String() != "2001:db8:200::/48" || len(adm.DNS6) != 1 || adm.IPv4Pool != "homes" || adm.ClientMAC != "02:00:00:00:00:01" || adm.Circuit != "ac-1" || adm.AccountingSessionID != a1.AccountingSessionID {
		t.Fatalf("admitted %+v %v", adm, ok)
	}
	// The PPP link's decisions ride the same record (PP-107, PP-109):
	// the SLAAC pool by name and the Framed-Interface-Id as hex.
	if adm.SLAACPool != "slaac" || string(adm.InterfaceID) != string([]byte{2, 0, 0, 0xff, 0xfe, 0, 0, 7}) {
		t.Fatalf("slaac decisions restored as %q %x", adm.SLAACPool, adm.InterfaceID)
	}
	if ArmSLAAC.String() != "slaac" || Arm(9).String() != "?" {
		t.Fatalf("arm names %q %q", ArmSLAAC.String(), Arm(9).String())
	}
	if _, ok := f.Admitted("ac-1/nobody"); ok {
		t.Fatal("an admission for a key with no session")
	}
	// A refused attempt caches nothing: the next try asks again.
	r.auth.err = errors.New("refused")
	if _, err := f.Admit("ac-1/cc", "cc", Evidence{}, Credentials{}); err == nil {
		t.Fatal("refused attempt admitted")
	}
	r.auth.err = nil
	calls := r.auth.calls
	if _, err := f.Admit("ac-1/cc", "cc", Evidence{}, Credentials{}); err != nil || r.auth.calls != calls+1 {
		t.Fatalf("a refused attempt was cached: %v %d", err, r.auth.calls)
	}
}
