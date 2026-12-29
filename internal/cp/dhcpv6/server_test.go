// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package dhcpv6

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"testing"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/access"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/ipam"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/routing"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
	"github.com/veesix-networks/osvbng/internal/journal"
)

// The engine is tested against the real Address stage (the ipam
// allocator over a datastore and a journal), the way the frontend
// drives it: an ipv6-pool of a /126 (three usable identifiers), a
// pd-pool of two /57s, a dual-stack profile, a PD-only profile and one
// with no IPv6 pools.
const labDoc = `{
  "network-instances": {"network-instance": [{"config": {"name": "default", "type": "DEFAULT_INSTANCE"}}]},
  "subscriber-management": {
    "service-profiles": {"service-profile": [{"config": {"name": "basic"}}]},
    "ipv6-pools": {"ipv6-pool": [{"config": {"name": "na", "prefix": "2001:db8:1::/126"}}]},
    "pd-pools": {"pd-pool": [{"config": {"name": "pd", "prefix": "2001:db8:100::/56", "delegated-length": 57}}]},
    "subscriber-profiles": {"subscriber-profile": [
      {"config": {"name": "dual", "service-profile": "basic", "ipv6-pool": ["na"], "pd-pool": ["pd"]}},
      {"config": {"name": "pdonly", "service-profile": "basic", "pd-pool": ["pd"]}},
      {"config": {"name": "none", "service-profile": "basic"}}
    ]}
  }
}`

type noPlacer struct{}

func (noPlacer) PlacedEntities(string) []*upv1.Entity { return nil }
func (noPlacer) PlacedUPs() []string                  { return nil }
func (noPlacer) ApplyTo(string, []*upv1.Entity, []*upv1.Deletion) (uint64, error) {
	return 0, nil
}
func (noPlacer) Capabilities(string) (*upv1.Capabilities, bool) { return nil, false }
func (noPlacer) SrgOperational(string, string) (upv1.SrgStatus_OperationalState, bool) {
	return upv1.SrgStatus_OPERATIONAL_STATE_UNSPECIFIED, false
}

var t0 = time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)

type rig struct {
	a *ipam.Allocator
	s Server
	d Delivery
}

func newRig(t *testing.T) *rig {
	t.Helper()
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)},
		userplanes.Registration(nil), netinst.Registration(noPlacer{}), access.Registration(noPlacer{}),
		routing.Registration(noPlacer{}), pipeline.Registration(), ipam.Registration())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := comp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { comp.Stop(context.Background()) })
	ds := comp.Datastore()
	v, err := config.DecodeJSON([]byte(labDoc))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.MergeJSON(config.Path{}, v, false)
	}); err != nil {
		t.Fatal(err)
	}
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	return &rig{a: ipam.New(slog.Default(), ds, j), d: Delivery{
		ServerDUID: serverDU, Gateway: gateway, Preferred: 3600, Valid: 7200, RapidCommit: true,
		OfferTimeout: 10 * time.Second, DeclineHold: 10 * time.Minute,
		DNS: []net.IP{net.ParseIP("2001:db8::53")}, DomainList: []string{"lab.example"},
	}}
}

func req(key, profile string) pipeline.AddressRequest {
	return pipeline.AddressRequest{Key: key, Circuit: "ac-1", SubscriberProfile: profile}
}

// message parses a client message built from options as the frontend
// would receive it, from the link-local to ff02::1:2.
func message(t *testing.T, typ uint8, opts ...[]byte) *Message {
	t.Helper()
	m, err := Parse(multicastFrame(clientMessage(typ, opts...)))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func iaNA(iaid uint32, addrs ...net.IP) []byte {
	var sub [][]byte
	for _, a := range addrs {
		sub = append(sub, IAAddrOption(a, 0, 0))
	}
	return IAOption(OptIANA, iaid, 0, 0, sub...)
}

func iaPD(iaid uint32, prefixes ...*net.IPNet) []byte {
	var sub [][]byte
	for _, p := range prefixes {
		sub = append(sub, IAPrefixOption(p, 0, 0))
	}
	return IAOption(OptIAPD, iaid, 0, 0, sub...)
}

func cidr(s string) *net.IPNet {
	_, p, _ := net.ParseCIDR(s)
	return p
}

var (
	cid = Option(OptClientID, clientDU)
	sid = Option(OptServerID, serverDU)
	oro = Option(OptORO, append(u16(OptDNSServers), u16(OptDomainList)...))
)

// decode reads a reply the engine built.
func decode(t *testing.T, r Result) *Message {
	t.Helper()
	if r.Reply == nil {
		t.Fatalf("no reply: %s", r.Reason)
	}
	m, err := ParseMessage(r.Reply)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func (m *Message) status(t *testing.T, i int, pd bool) uint16 {
	t.Helper()
	var st *Status
	if pd {
		st = m.IAPD[i].Status
	} else {
		st = m.IANA[i].Status
	}
	if st == nil {
		return StatusSuccess
	}
	return st.Code
}

// DH6-47, DH6-96, DH6-125, DH6-126, DH6-127, DH6-128, DH6-129: a
// Solicit without Rapid Commit is answered with an Advertise carrying
// Preference 255, both identifiers, the IAs that would be assigned
// with the lifetimes and T1 and T2, the DNS options the ORO asked for;
// nothing is committed, the reservations hold for the offer timeout;
// a hint inside the pool and free is honoured.
func TestSolicitAdvertisesWithPreference255(t *testing.T) {
	r := newRig(t)
	r.d.RapidCommit = false
	m := message(t, TypeSolicit, cid, oro, iaNA(1, net.ParseIP("2001:db8:1::2")), iaPD(2))
	res := r.s.Handle(t0, req("k1", "dual"), m, r.d, r.a)
	if res.Event != EventAdvertise {
		t.Fatalf("event %v %s", res.Event, res.Reason)
	}
	a := decode(t, res)
	if a.Type != TypeAdvertise || a.XID != m.XID || !bytes.Equal(a.ServerID, serverDU) || !bytes.Equal(a.ClientID, clientDU) || !a.HasPreference || a.Preference != 255 {
		t.Fatalf("advertise %+v", a)
	}
	if len(a.IANA) != 1 || a.IANA[0].IAID != 1 || a.IANA[0].T1 != 1800 || a.IANA[0].T2 != 2880 || len(a.IANA[0].Addresses) != 1 || !a.IANA[0].Addresses[0].Address.Equal(net.ParseIP("2001:db8:1::2")) || a.IANA[0].Addresses[0].Preferred != 3600 || a.IANA[0].Addresses[0].Valid != 7200 {
		t.Fatalf("ia_na %+v", a.IANA)
	}
	if len(a.IAPD) != 1 || a.IAPD[0].IAID != 2 || a.IAPD[0].T1 != 1800 || len(a.IAPD[0].Prefixes) != 1 || a.IAPD[0].Prefixes[0].Prefix.String() != "2001:db8:100::/57" {
		t.Fatalf("ia_pd %+v", a.IAPD)
	}
	if len(a.DNS) != 1 || len(a.DomainList) != 1 || a.DomainList[0] != "lab.example" {
		t.Fatalf("parameters %+v", a)
	}
	b, _ := r.a.Lookup("k1")
	if b.NA == nil || b.NA.Bound || b.PD == nil || b.PD.Bound || !b.NA.ReleaseAt.Equal(t0.Add(10*time.Second)) {
		t.Fatalf("reserved %+v %+v", b.NA, b.PD)
	}
	// A Solicit with Rapid Commit against a profile without it is an
	// Advertise too (18.3.1's third condition).
	res = r.s.Handle(t0, req("k1", "dual"), message(t, TypeSolicit, cid, Option(OptRapidCommit, nil), iaNA(1)), r.d, r.a)
	if res.Event != EventAdvertise {
		t.Fatalf("rapid commit honoured on a profile without it: %v", res.Event)
	}
	// Without an ORO nothing beyond the IAs is sent (18.3: options the
	// client did not ask for are not returned).
	a = decode(t, res)
	if a.DNS != nil || a.DomainList != nil {
		t.Fatal("unrequested parameters sent")
	}
}

// DH6-46, DH6-54, DH6-97, DH6-98, DH6-162: a Solicit with Rapid Commit
// on both sides is answered with a Reply carrying the option and the
// IAs committed; a Solicit from the bound client keeps its addresses
// (the client stopped using them, the server reuses the binding); the
// IAID follows the client.
func TestSolicitWithRapidCommitReplies(t *testing.T) {
	r := newRig(t)
	m := message(t, TypeSolicit, cid, oro, Option(OptRapidCommit, nil), iaNA(1), iaPD(2))
	res := r.s.Handle(t0, req("k1", "dual"), m, r.d, r.a)
	if res.Event != EventReply {
		t.Fatalf("event %v %s", res.Event, res.Reason)
	}
	rep := decode(t, res)
	if rep.Type != TypeReply || !rep.RapidCommit || len(rep.IANA) != 1 || len(rep.IAPD) != 1 || rep.status(t, 0, false) != StatusSuccess {
		t.Fatalf("reply %+v", rep)
	}
	if !res.Binding.NA.Bound || !res.Binding.PD.Bound || !res.Binding.NA.ExpiresAt.Equal(t0.Add(7200*time.Second)) || !res.Binding.NA.RenewalAt.Equal(t0.Add(1800*time.Second)) || !res.Binding.NA.PreferredUntil.Equal(t0.Add(3600*time.Second)) {
		t.Fatalf("bound %+v", res.Binding.NA)
	}
	first := res.Binding.NA.Address
	// The same client Solicits again with new IAIDs (bngblaster's
	// counter at T2): the same address and prefix, the IAIDs taken over.
	res = r.s.Handle(t0.Add(time.Hour), req("k1", "dual"), message(t, TypeSolicit, cid, Option(OptRapidCommit, nil), iaNA(7), iaPD(8)), r.d, r.a)
	if res.Event != EventReply || !res.Binding.NA.Address.Equal(first) || res.Binding.NA.IAID != 7 || res.Binding.PD.IAID != 8 {
		t.Fatalf("re-solicit %v %+v", res.Event, res.Binding.NA)
	}
	if rep := decode(t, res); rep.IANA[0].IAID != 7 || rep.IAPD[0].IAID != 8 {
		t.Fatalf("iaids %+v %+v", rep.IANA, rep.IAPD)
	}
	// A Solicit with no IA is dropped.
	if res := r.s.Handle(t0, req("k2", "dual"), message(t, TypeSolicit, cid), r.d, r.a); res.Event != EventDrop {
		t.Fatal("a solicit with no IA was answered")
	}
}

// DH6-101, DH6-102, DH6-129, ADR 0040 point 7: a second IA of a type,
// a type the profile has no pool for and an exhausted pool are
// answered inside the IA with NoAddrsAvail or NoPrefixAvail; a Solicit
// with nothing to give is an Advertise of statuses alone that binds
// nothing (the client ignores it and keeps Soliciting, 18.2.9).
func TestSolicitStatusInsideTheIA(t *testing.T) {
	r := newRig(t)
	r.d.RapidCommit = false
	m := message(t, TypeSolicit, cid, iaNA(1), iaNA(9), iaPD(2), iaPD(10))
	a := decode(t, r.s.Handle(t0, req("k1", "dual"), m, r.d, r.a))
	if len(a.IANA) != 2 || a.status(t, 0, false) != StatusSuccess || a.status(t, 1, false) != StatusNoAddrsAvail || len(a.IANA[1].Addresses) != 0 {
		t.Fatalf("second ia_na %+v", a.IANA)
	}
	if len(a.IAPD) != 2 || a.status(t, 0, true) != StatusSuccess || a.status(t, 1, true) != StatusNoPrefixAvail || a.IAPD[1].T1 != 0 {
		t.Fatalf("second ia_pd %+v", a.IAPD)
	}
	// The PD-only profile: IA_NA NoAddrsAvail, IA_PD served.
	a = decode(t, r.s.Handle(t0, req("k2", "pdonly"), message(t, TypeSolicit, cid, iaNA(1), iaPD(2)), r.d, r.a))
	if a.status(t, 0, false) != StatusNoAddrsAvail || a.status(t, 0, true) != StatusSuccess {
		t.Fatalf("pd-only %+v %+v", a.IANA, a.IAPD)
	}
	// Exhaustion: the /126 has three identifiers, two taken (k1 and
	// the next), the fourth client gets NoAddrsAvail; the pd-pool's two
	// prefixes are gone after k2.
	r.s.Handle(t0, req("k3", "dual"), message(t, TypeSolicit, cid, iaNA(1)), r.d, r.a)
	r.s.Handle(t0, req("k4", "dual"), message(t, TypeSolicit, cid, iaNA(1)), r.d, r.a)
	res := r.s.Handle(t0, req("k5", "dual"), message(t, TypeSolicit, cid, iaNA(1), iaPD(2)), r.d, r.a)
	a = decode(t, res)
	if res.Event != EventReplyOnly || a.Type != TypeAdvertise || a.status(t, 0, false) != StatusNoAddrsAvail || a.status(t, 0, true) != StatusNoPrefixAvail {
		t.Fatalf("exhaustion %v %+v %+v", res.Event, a.IANA, a.IAPD)
	}
	if _, held := r.a.Lookup("k5"); held {
		t.Fatal("an exhausted solicit reserved something")
	}
	// A profile with no IPv6 pools: both statuses.
	a = decode(t, r.s.Handle(t0, req("k6", "none"), message(t, TypeSolicit, cid, iaNA(1), iaPD(2)), r.d, r.a))
	if a.status(t, 0, false) != StatusNoAddrsAvail || a.status(t, 0, true) != StatusNoPrefixAvail {
		t.Fatalf("no pools %+v %+v", a.IANA, a.IAPD)
	}
}

// DH6-99, DH6-103, DH6-104, DH6-106: the Request binds the Advertise's
// reservations with fresh lifetimes, the same T1 and T2 on both IAs,
// both identifiers; a prefix the client names other than the
// reservation is replaced by ours; a repeated Request is answered
// again from the binding, never cached; a Request with nothing
// reserved allocates.
func TestRequestBindsAndInstalls(t *testing.T) {
	r := newRig(t)
	r.d.RapidCommit = false
	a := decode(t, r.s.Handle(t0, req("k1", "dual"), message(t, TypeSolicit, cid, iaNA(1), iaPD(2)), r.d, r.a))
	addr := a.IANA[0].Addresses[0].Address
	res := r.s.Handle(t0.Add(time.Second), req("k1", "dual"), message(t, TypeRequest, cid, sid, oro, iaNA(1, addr), iaPD(2, cidr("2001:db8:ffff::/57"))), r.d, r.a)
	if res.Event != EventReply {
		t.Fatalf("event %v %s", res.Event, res.Reason)
	}
	rep := decode(t, res)
	if rep.Type != TypeReply || rep.RapidCommit || !rep.IANA[0].Addresses[0].Address.Equal(addr) || rep.IAPD[0].Prefixes[0].Prefix.String() != "2001:db8:100::/57" || rep.IANA[0].T1 != rep.IAPD[0].T1 || rep.IANA[0].T2 != rep.IAPD[0].T2 || len(rep.DNS) != 1 {
		t.Fatalf("reply %+v %+v", rep.IANA, rep.IAPD)
	}
	if !res.Binding.NA.Bound || !res.Binding.PD.Bound || !res.Binding.NA.ExpiresAt.Equal(t0.Add(7201*time.Second)) {
		t.Fatalf("bound %+v", res.Binding.NA)
	}
	// Repeated: the same addresses, later lifetimes.
	res2 := r.s.Handle(t0.Add(time.Minute), req("k1", "dual"), message(t, TypeRequest, cid, sid, iaNA(1, addr), iaPD(2)), r.d, r.a)
	if res2.Event != EventReply || !res2.Binding.NA.Address.Equal(addr) || !res2.Binding.NA.ExpiresAt.Equal(t0.Add(7260*time.Second)) {
		t.Fatalf("repeat %v %+v", res2.Event, res2.Binding.NA)
	}
	// A Request with no reservation (the Advertise timed out):
	// allocated now.
	res3 := r.s.Handle(t0, req("k2", "dual"), message(t, TypeRequest, cid, sid, iaNA(1)), r.d, r.a)
	if res3.Event != EventReply || res3.Binding.NA == nil || !res3.Binding.NA.Bound {
		t.Fatalf("request without a reservation %v %+v", res3.Event, res3.Binding)
	}
}

// DH6-100, DH6-101, DH6-102: an IA_NA address outside the link's pool
// is NotOnLink; exhaustion inside the Request's IAs is the status; a
// Request that binds nothing installs nothing.
func TestRequestNotOnLinkAndStatus(t *testing.T) {
	r := newRig(t)
	res := r.s.Handle(t0, req("k1", "dual"), message(t, TypeRequest, cid, sid, iaNA(1, net.ParseIP("2001:db8:9::1")), iaPD(2)), r.d, r.a)
	rep := decode(t, res)
	if rep.status(t, 0, false) != StatusNotOnLink || rep.status(t, 0, true) != StatusSuccess || res.Event != EventReply {
		t.Fatalf("not on link %+v %+v %v", rep.IANA, rep.IAPD, res.Event)
	}
	if b, _ := r.a.Lookup("k1"); b.NA != nil || b.PD == nil || !b.PD.Bound {
		t.Fatalf("binding %+v", b)
	}
	// The pd-pool is two prefixes; after k1 and k2 the third gets
	// NoPrefixAvail and, with no IA_NA served either, binds nothing.
	r.s.Handle(t0, req("k2", "pdonly"), message(t, TypeRequest, cid, sid, iaPD(2)), r.d, r.a)
	res = r.s.Handle(t0, req("k3", "pdonly"), message(t, TypeRequest, cid, sid, iaNA(1), iaPD(2)), r.d, r.a)
	rep = decode(t, res)
	if res.Event != EventReplyOnly || rep.status(t, 0, false) != StatusNoAddrsAvail || rep.status(t, 0, true) != StatusNoPrefixAvail {
		t.Fatalf("exhausted request %v %+v %+v", res.Event, rep.IANA, rep.IAPD)
	}
}

// DH6-107, DH6-108, DH6-109: Confirm is Success when every address is
// on the link, NotOnLink when any is not, silent with no addresses or
// nothing to test against (a profile with no IA_NA pool); the Reply
// carries both identifiers and the status at the top level.
func TestConfirmSuccessNotOnLinkAndSilence(t *testing.T) {
	r := newRig(t)
	res := r.s.Handle(t0, req("k1", "dual"), message(t, TypeConfirm, cid, iaNA(1, net.ParseIP("2001:db8:1::2"))), r.d, r.a)
	rep := decode(t, res)
	if res.Event != EventReplyOnly || rep.Type != TypeReply || rep.Status == nil || rep.Status.Code != StatusSuccess || !bytes.Equal(rep.ClientID, clientDU) || len(rep.IANA) != 0 {
		t.Fatalf("confirm %v %+v", res.Event, rep)
	}
	rep = decode(t, r.s.Handle(t0, req("k1", "dual"), message(t, TypeConfirm, cid, iaNA(1, net.ParseIP("2001:db8:1::2"), net.ParseIP("2001:db8:9::2"))), r.d, r.a))
	if rep.Status.Code != StatusNotOnLink {
		t.Fatalf("confirm off link %+v", rep.Status)
	}
	if res := r.s.Handle(t0, req("k1", "dual"), message(t, TypeConfirm, cid, iaNA(1)), r.d, r.a); res.Event != EventDrop {
		t.Fatal("a confirm with no addresses was answered")
	}
	if res := r.s.Handle(t0, req("k2", "pdonly"), message(t, TypeConfirm, cid, iaNA(1, net.ParseIP("2001:db8:1::2"))), r.d, r.a); res.Event != EventDrop {
		t.Fatal("a confirm with nothing to test against was answered")
	}
}

// DH6-49, DH6-80, DH6-110, DH6-111, DH6-112, DH6-113: a Renew extends
// the bound arms with new lifetimes and the same T1 and T2; an IA the
// key holds no arm for gets NoBinding, so the client Requests (the
// server does not create bindings on Renew, ADR 0040 point 6); an arm
// the server retired is returned with lifetimes 0 and freed, the only
// way a client discards a lease.
func TestRenewExtendsNoBindingAndRetires(t *testing.T) {
	r := newRig(t)
	res := r.s.Handle(t0, req("k1", "dual"), message(t, TypeSolicit, cid, Option(OptRapidCommit, nil), iaNA(1), iaPD(2)), r.d, r.a)
	addr, pfx := res.Binding.NA.Address, res.Binding.PD.Prefix
	res = r.s.Handle(t0.Add(30*time.Minute), req("k1", "dual"), message(t, TypeRenew, cid, sid, oro, iaNA(1, addr), iaPD(2, pfx), iaNA(5)), r.d, r.a)
	rep := decode(t, res)
	if res.Event != EventReply || len(rep.IANA) != 2 || rep.status(t, 0, false) != StatusSuccess || rep.status(t, 1, false) != StatusNoBinding || rep.status(t, 0, true) != StatusSuccess || rep.IANA[0].T1 != rep.IAPD[0].T1 || len(rep.DNS) != 1 {
		t.Fatalf("renew %v %+v %+v", res.Event, rep.IANA, rep.IAPD)
	}
	if !res.Binding.NA.ExpiresAt.Equal(t0.Add(30*time.Minute+7200*time.Second)) || !res.Binding.NA.Address.Equal(addr) {
		t.Fatalf("extended %+v", res.Binding.NA)
	}
	// A Renew for a key with no binding at all: NoBinding per IA.
	rep = decode(t, r.s.Handle(t0, req("k9", "dual"), message(t, TypeRenew, cid, sid, iaNA(1, addr), iaPD(2)), r.d, r.a))
	if rep.status(t, 0, false) != StatusNoBinding || rep.status(t, 0, true) != StatusNoBinding {
		t.Fatalf("no binding %+v %+v", rep.IANA, rep.IAPD)
	}
	// The operator cleared the family: the arms are retired; the next
	// Renew answers lifetimes 0 for both and frees them.
	r.a.RetireArm("k1", pipeline.ArmNA)
	r.a.RetireArm("k1", pipeline.ArmPD)
	res = r.s.Handle(t0.Add(time.Hour), req("k1", "dual"), message(t, TypeRenew, cid, sid, iaNA(1, addr), iaPD(2, pfx)), r.d, r.a)
	rep = decode(t, res)
	if res.Event != EventRelease || len(res.Released) != 2 || rep.IANA[0].Addresses[0].Valid != 0 || rep.IANA[0].Addresses[0].Preferred != 0 || !rep.IANA[0].Addresses[0].Address.Equal(addr) || rep.IAPD[0].Prefixes[0].Valid != 0 || rep.IAPD[0].Prefixes[0].Prefix.String() != pfx.String() {
		t.Fatalf("retired %v %+v %+v", res.Event, rep.IANA, rep.IAPD)
	}
	if _, held := r.a.Lookup("k1"); held {
		t.Fatal("retired arms not freed after the lifetimes-0 reply")
	}
}

// DH6-114 to DH6-118: a Rebind extends a bound key; with no binding, an
// address inside the pool and free is bound again under Rapid Commit
// (the return after a CP failover), one outside the pool is answered
// with lifetimes 0, one another client holds gets NoAddrsAvail, and
// with Rapid Commit off the IA gets NoBinding.
func TestRebindExtendsCreatesAndRefuses(t *testing.T) {
	r := newRig(t)
	res := r.s.Handle(t0, req("k1", "dual"), message(t, TypeSolicit, cid, Option(OptRapidCommit, nil), iaNA(1), iaPD(2)), r.d, r.a)
	addr, pfx := res.Binding.NA.Address, res.Binding.PD.Prefix
	res = r.s.Handle(t0.Add(time.Hour), req("k1", "dual"), message(t, TypeRebind, cid, iaNA(1, addr), iaPD(2, pfx)), r.d, r.a)
	if res.Event != EventReply || !res.Binding.NA.ExpiresAt.Equal(t0.Add(time.Hour+7200*time.Second)) {
		t.Fatalf("rebind extends %v %+v", res.Event, res.Binding.NA)
	}
	// The lease is lost (a CP failover with a lost record): the Rebind
	// recreates both arms in place.
	r.a.Release("k1")
	res = r.s.Handle(t0, req("k1", "dual"), message(t, TypeRebind, cid, iaNA(1, addr), iaPD(2, pfx)), r.d, r.a)
	rep := decode(t, res)
	if res.Event != EventReply || !res.Binding.NA.Address.Equal(addr) || !res.Binding.NA.Bound || res.Binding.PD.Prefix.String() != pfx.String() || rep.status(t, 0, false) != StatusSuccess || rep.IANA[0].Addresses[0].Valid != 7200 {
		t.Fatalf("recreated %v %+v %+v", res.Event, res.Binding, rep.IANA)
	}
	// An address outside the pool: lifetimes 0 for it; one another
	// client holds: NoAddrsAvail.
	rep = decode(t, r.s.Handle(t0, req("k2", "dual"), message(t, TypeRebind, cid, iaNA(1, net.ParseIP("2001:db8:9::5")), iaPD(2, cidr("2001:db8:900::/57"))), r.d, r.a))
	if len(rep.IANA[0].Addresses) != 1 || rep.IANA[0].Addresses[0].Valid != 0 || !rep.IANA[0].Addresses[0].Address.Equal(net.ParseIP("2001:db8:9::5")) || rep.IAPD[0].Prefixes[0].Valid != 0 {
		t.Fatalf("off link %+v %+v", rep.IANA, rep.IAPD)
	}
	rep = decode(t, r.s.Handle(t0, req("k3", "dual"), message(t, TypeRebind, cid, iaNA(1, addr)), r.d, r.a))
	if rep.status(t, 0, false) != StatusNoAddrsAvail {
		t.Fatalf("held address %+v", rep.IANA)
	}
	// Rapid Commit off: NoBinding.
	r.d.RapidCommit = false
	rep = decode(t, r.s.Handle(t0, req("k4", "dual"), message(t, TypeRebind, cid, iaNA(1, net.ParseIP("2001:db8:1::3"))), r.d, r.a))
	if rep.status(t, 0, false) != StatusNoBinding {
		t.Fatalf("no rapid commit %+v", rep.IANA)
	}
}

// DH6-69, DH6-121 to DH6-124, DH6-204, DH6-205: a Release frees the IAs
// named and answers Success with NoBinding inside an IA the key never
// held; a Decline withholds the address, frees the IA_NA arm and
// ignores an IA_PD; a Release of an IA_PD alone keeps the IA_NA.
func TestReleaseAndDecline(t *testing.T) {
	r := newRig(t)
	res := r.s.Handle(t0, req("k1", "dual"), message(t, TypeSolicit, cid, Option(OptRapidCommit, nil), iaNA(1), iaPD(2)), r.d, r.a)
	addr, pfx := res.Binding.NA.Address, res.Binding.PD.Prefix
	res = r.s.Handle(t0, req("k1", "dual"), message(t, TypeRelease, cid, sid, iaPD(2, pfx), iaPD(9)), r.d, r.a)
	rep := decode(t, res)
	if res.Event != EventRelease || len(res.Released) != 1 || res.Released[0] != pipeline.ArmPD || rep.Status.Code != StatusSuccess || len(rep.IAPD) != 1 || rep.IAPD[0].IAID != 9 || rep.status(t, 0, true) != StatusNoBinding {
		t.Fatalf("release %v %+v %+v", res.Event, res.Released, rep)
	}
	if b, _ := r.a.Lookup("k1"); b.PD != nil || b.NA == nil {
		t.Fatalf("after the pd release %+v", b)
	}
	// Decline: the address withheld and the arm gone; the IA_PD in the
	// Decline is ignored (18.2.8); a new client is given another address.
	res = r.s.Handle(t0, req("k1", "dual"), message(t, TypeDecline, cid, sid, iaNA(1, addr), iaPD(2, pfx)), r.d, r.a)
	rep = decode(t, res)
	if res.Event != EventDecline || rep.Status.Code != StatusSuccess || len(rep.IAPD) != 0 {
		t.Fatalf("decline %v %+v", res.Event, rep)
	}
	if _, held := r.a.Lookup("k1"); held {
		t.Fatal("decline left an arm")
	}
	res = r.s.Handle(t0, req("k2", "dual"), message(t, TypeSolicit, cid, Option(OptRapidCommit, nil), iaNA(1, addr)), r.d, r.a)
	if res.Binding.NA.Address.Equal(addr) {
		t.Fatal("the declined address was handed out")
	}
	// A Release for a key with nothing: NoBinding per IA, nothing freed.
	res = r.s.Handle(t0, req("k9", "dual"), message(t, TypeRelease, cid, sid, iaNA(1, addr)), r.d, r.a)
	if res.Event != EventReplyOnly || decode(t, res).status(t, 0, false) != StatusNoBinding {
		t.Fatalf("release of nothing %v", res.Event)
	}
}

// DH6-120, DH6-170: an Information-request is answered with the Server
// Identifier, the Client Identifier when sent, the DNS options and the
// Information Refresh Time when requested (IRT_DEFAULT), no IA; a
// client that sent no Client Identifier gets none back.
func TestInformationRequest(t *testing.T) {
	r := newRig(t)
	m := message(t, TypeInfoRequest, cid, Option(OptORO, append(append(u16(OptDNSServers), u16(OptDomainList)...), u16(OptInfoRefreshTime)...)))
	res := r.s.Handle(t0, req("k1", "dual"), m, r.d, r.a)
	rep := decode(t, res)
	if res.Event != EventReplyOnly || rep.Type != TypeReply || !bytes.Equal(rep.ClientID, clientDU) || len(rep.DNS) != 1 || len(rep.DomainList) != 1 || rep.InfoRefreshTime != IRTDefault || len(rep.IANA) != 0 {
		t.Fatalf("info reply %v %+v", res.Event, rep)
	}
	rep = decode(t, r.s.Handle(t0, req("k1", "dual"), message(t, TypeInfoRequest, Option(OptORO, u16(OptDNSServers))), r.d, r.a))
	if rep.ClientID != nil || rep.InfoRefreshTime != 0 || len(rep.DNS) != 1 {
		t.Fatalf("anonymous info reply %+v", rep)
	}
	if IRTDefault < IRTMinimum {
		t.Fatal("the refresh time is below IRT_MINIMUM")
	}
}

// DH6-21, DH6-26, DH6-28, DH6-30, DH6-32 to DH6-44, DH6-222: the
// receipt rules of rfc9915 16 by message type, a unicast client message
// and a relay message refused before any state is read.
func TestValidationDrops(t *testing.T) {
	foreign := Option(OptServerID, DUID(VeesixEnterprise, "other"))
	cases := []struct {
		name string
		msg  []byte
		want string
	}{
		{"solicit without client id", clientMessage(TypeSolicit, iaNA(1)), "no client identifier"},
		{"solicit with server id", clientMessage(TypeSolicit, cid, sid, iaNA(1)), "server identifier in a message that must not carry one"},
		{"confirm with server id", clientMessage(TypeConfirm, cid, sid), "server identifier in a message that must not carry one"},
		{"rebind with server id", clientMessage(TypeRebind, cid, sid, iaNA(1)), "server identifier in a message that must not carry one"},
		{"request without server id", clientMessage(TypeRequest, cid, iaNA(1)), "no server identifier"},
		{"request foreign server id", clientMessage(TypeRequest, cid, foreign, iaNA(1)), "foreign server identifier"},
		{"renew foreign server id", clientMessage(TypeRenew, cid, foreign, iaNA(1)), "foreign server identifier"},
		{"release without client id", clientMessage(TypeRelease, sid, iaNA(1)), "no client identifier"},
		{"decline foreign server id", clientMessage(TypeDecline, cid, foreign, iaNA(1)), "foreign server identifier"},
		{"info-request with an ia", clientMessage(TypeInfoRequest, cid, iaNA(1)), "ia option in an information-request"},
		{"info-request foreign server id", clientMessage(TypeInfoRequest, cid, foreign), "foreign server identifier"},
		{"advertise from the client side", clientMessage(TypeAdvertise, cid, sid), "server message from the client side"},
		{"reply from the client side", clientMessage(TypeReply, cid, sid), "server message from the client side"},
		{"reconfigure from the client side", clientMessage(TypeReconfigure, cid, sid), "server message from the client side"},
		{"unknown type", clientMessage(99, cid), "unknown message type 99"},
		{"solicit", clientMessage(TypeSolicit, cid, iaNA(1)), ""},
		{"request", clientMessage(TypeRequest, cid, sid, iaNA(1)), ""},
		{"info-request without client id", clientMessage(TypeInfoRequest), ""},
		{"release", clientMessage(TypeRelease, cid, sid, iaNA(1)), ""},
	}
	for _, c := range cases {
		m, err := Parse(multicastFrame(c.msg))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := Validate(m, serverDU); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	// A unicast client message is refused whatever it carries (16).
	u, _ := Parse(frame(clientMessage(TypeSolicit, cid, iaNA(1)), clientLL, gateway, net.HardwareAddr{2, 0, 0x5e, 0, 1, 1}))
	if Validate(u, serverDU) != "unicast client message" {
		t.Fatal("unicast accepted")
	}
	// A chain's innermost message is what is validated (ADR 0040 point
	// 9); a Relay-reply from the client side is a server message there
	// (16.14, DH6-266); a relay forwards a message naming another
	// server (19.1.1, DH6-137) but still wants the identifiers 16.x
	// requires and never a unicast one (16, DH6-223).
	relay, _ := ParseMessage(RelayForward(0, net.IPv6unspecified, clientLL, clientMessage(TypeSolicit, cid, iaNA(1))))
	relay.DstIP = AllRelayAgentsAndServers
	if got := Validate(relay, serverDU); got != "" {
		t.Fatalf("a relayed solicit refused: %q", got)
	}
	repl, _ := ParseMessage(RelayReply(Relay{}, clientMessage(TypeSolicit, cid, iaNA(1)), nil))
	repl.DstIP = AllRelayAgentsAndServers
	if Validate(repl, serverDU) != "relay-reply from the client side" || ValidateRelay(repl, nil) != "relay-reply from the client side" {
		t.Fatal("a relay-reply from the client side accepted")
	}
	other, _ := ParseMessage(clientMessage(TypeRequest, cid, Option(OptServerID, []byte("other")), iaNA(1)))
	other.DstIP = AllRelayAgentsAndServers
	if Validate(other, serverDU) != "foreign server identifier" || ValidateRelay(other, nil) != "" {
		t.Fatal("the relay's foreign-server rule")
	}
	noID, _ := ParseMessage(clientMessage(TypeRequest, cid, iaNA(1)))
	noID.DstIP = AllRelayAgentsAndServers
	if ValidateRelay(noID, nil) != "no server identifier" || ValidateRelay(u, []net.IP{gateway}) != "unicast client message" {
		t.Fatal("the relay's 16.x rules")
	}
	info, _ := ParseMessage(clientMessage(TypeInfoRequest, cid, Option(OptServerID, []byte("other"))))
	info.DstIP = AllRelayAgentsAndServers
	if Validate(info, serverDU) != "foreign server identifier" || ValidateRelay(info, nil) != "" {
		t.Fatal("the information-request's identifier rule")
	}
	// ADR 0145: the four messages rfc8415 21.12 has a client unicast
	// are a relay's to forward when their destination is one of its
	// servers, and nobody's otherwise; a server or a proxy takes none.
	upstream, elsewhere := net.ParseIP("2001:db8:fe::2"), net.ParseIP("2001:db8:fe::9")
	for _, typ := range []uint8{TypeRequest, TypeRenew, TypeRelease, TypeDecline} {
		m, _ := ParseMessage(clientMessage(typ, cid, Option(OptServerID, []byte("other")), iaNA(1)))
		m.DstIP = upstream
		if got := ValidateRelay(m, []net.IP{elsewhere, upstream}); got != "" {
			t.Errorf("type %d unicast to the circuit's server refused by its relay: %q", typ, got)
		}
		if ValidateRelay(m, []net.IP{elsewhere}) != "unicast client message" || ValidateRelay(m, nil) != "unicast client message" {
			t.Errorf("type %d unicast to another address accepted by a relay", typ)
		}
		if Validate(m, []byte("other")) != "unicast client message" {
			t.Errorf("type %d unicast accepted by a server", typ)
		}
	}
	for _, typ := range []uint8{TypeSolicit, TypeConfirm, TypeRebind, TypeInfoRequest} {
		m, _ := ParseMessage(clientMessage(typ, cid, iaNA(1)))
		m.DstIP = upstream
		if ValidateRelay(m, []net.IP{upstream}) != "unicast client message" {
			t.Errorf("type %d unicast to the circuit's server accepted", typ)
		}
	}
	// The engine answers an unhandled type with a drop too.
	if res := (&Server{}).Handle(t0, req("k", "dual"), &Message{Type: TypeAdvertise}, Delivery{}, nil); res.Event != EventDrop {
		t.Fatal("an advertise was handled")
	}
}

// DH6-4, DH6-48, DH6-104, DH6-153, DH6-154, DH6-156, DH6-167, DH6-169:
// the lifetimes and T1, T2: the profile's values, the 0.5 and 0.8
// fractions when the timers are unset, the configured timers when set
// and inside the preferred lifetime, T1 never after T2, preferred
// never above valid, never infinity.
func TestTimersAndLifetimes(t *testing.T) {
	cases := []struct {
		d                   Delivery
		pref, valid, t1, t2 uint32
	}{
		{Delivery{Preferred: 3600, Valid: 7200}, 3600, 7200, 1800, 2880},
		{Delivery{Preferred: 3600, Valid: 7200, RenewalTime: 600, RebindingTime: 1200}, 3600, 7200, 600, 1200},
		{Delivery{Preferred: 3600, Valid: 7200, RenewalTime: 5000}, 3600, 7200, 1800, 2880},
		{Delivery{Preferred: 3600, Valid: 7200, RenewalTime: 3000, RebindingTime: 2000}, 3600, 7200, 3000, 3000},
		{Delivery{Preferred: 300, Valid: 100}, 300, 300, 150, 240},
	}
	for _, c := range cases {
		p, v, t1, t2 := timers(c.d)
		if p != c.pref || v != c.valid || t1 != c.t1 || t2 != c.t2 {
			t.Errorf("%+v: %d %d %d %d", c.d, p, v, t1, t2)
		}
		if t1 > t2 || t2 > p || p > v || v == 0xffffffff {
			t.Errorf("%+v: ordering broken %d %d %d %d", c.d, p, v, t1, t2)
		}
	}
}

// osvbng #1041 (rfc9915 18.3.10): a reply to a client's link-local
// leaves from the group's link-local, which a CPE that accepts DHCPv6
// from fe80::/10 alone takes; to a leased address (ADR 0145), and on a
// port in no group, from the gateway's global address.
func TestAReplyToALinkLocalLeavesFromTheGroupsLinkLocal(t *testing.T) {
	groupLL := net.ParseIP("fe80::5eff:fe00:101")
	leased := net.ParseIP("2001:db8:2::5")
	grouped := Delivery{Gateway: gateway, GatewayLinkLocal: groupLL}
	if got := grouped.ReplySource(clientLL); !got.Equal(groupLL) {
		t.Errorf("to a link-local on a grouped port: from %s", got)
	}
	if got := grouped.ReplySource(leased); !got.Equal(gateway) {
		t.Errorf("to a leased address on a grouped port: from %s", got)
	}
	if got := (Delivery{Gateway: gateway}).ReplySource(clientLL); !got.Equal(gateway) {
		t.Errorf("to a link-local on a port in no group: from %s", got)
	}
}
