// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"testing"
	"time"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	"github.com/veesix-networks/osvbng/internal/cp/aaa"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/cp/ipam"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The DHCPv6 relay half's edges: the proxy's local answers for a key
// holding nothing, an admission the provider refuses, the key held
// elsewhere, the lease record and the install refused, the endings the
// server refuses, the LDRA under PROXY, a PD-only grant and the
// lifetimes-0 paths.

// ADR 0040 point 10: under PROXY a Renew, Release or Decline for a key
// holding no IPv6 arm is answered by the engine from the record
// (NoBinding), nothing goes upstream; a Renew for a bound key before
// T1 with an LDRA is answered as a Relay-reply; a Request inside an
// LDRA chain has its Server Identifier rewritten inside the chain and
// the chain is rebuilt with its options.
func TestProxy6LocalAnswersAndTheLdraChain(t *testing.T) {
	l := relay6Rig(t)
	l.punt6On(t, "ac-proxy6", "access0", 400, v6Frame{typ: dhcpv6.TypeRenew, mac: subMAC, serverID: serverDU, na: true, naAddr: keaAddr})
	l.punt6On(t, "ac-proxy6", "access0", 400, v6Frame{typ: dhcpv6.TypeRelease, mac: subMAC, serverID: serverDU, na: true, naAddr: keaAddr})
	l.punt6On(t, "ac-proxy6", "access0", 400, v6Frame{typ: dhcpv6.TypeDecline, mac: subMAC, serverID: serverDU, na: true, naAddr: keaAddr})
	rep := l.toClient6(t, 0)
	if len(rep) != 3 || len(l.forwards6(t, 0)) != 0 || iaStatus(rep[0].m.IANA) != dhcpv6.StatusNoBinding || iaStatus(rep[1].m.IANA) != dhcpv6.StatusNoBinding || iaStatus(rep[2].m.IANA) != dhcpv6.StatusNoBinding {
		t.Fatalf("local answers for a key with nothing: %+v", rep)
	}
	// The proxied exchange through an LDRA: the Advertise and the Reply
	// come down as Relay-replies with the LDRA's level rebuilt around
	// the rewritten message; the Request's identifier is swapped inside
	// the chain.
	mark := len(l.inj.frames)
	l.punt6On(t, "ac-proxy6", "access0", 400, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true, ldra: true})
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeAdvertise, na: true, ldra: true, extra: [][]byte{dhcpv6.Option(9999, []byte{1})}})
	adv := l.toClient6(t, mark)
	if len(adv) != 1 || len(adv[0].m.Relays) != 1 || adv[0].m.Relays[0].Type != dhcpv6.TypeRelayRepl || !bytes.Equal(adv[0].m.ServerID, serverDU) || adv[0].m.Preference != 255 || !adv[0].src.Equal(groupLL) || adv[0].dport != 547 {
		t.Fatalf("proxied ldra advertise %+v", adv)
	}
	mark = len(l.inj.frames)
	l.punt6On(t, "ac-proxy6", "access0", 400, v6Frame{typ: dhcpv6.TypeRequest, mac: subMAC, serverID: serverDU, na: true, naAddr: keaAddr, ldra: true, xid: 0x000002})
	fw := l.forwards6(t, mark)
	if len(fw) != 2 || len(fw[0].m.Relays) != 2 || !bytes.Equal(fw[0].m.ServerID, keaDUID) || string(fw[0].m.Relays[1].InterfaceID) != "olt 0/1" || string(fw[0].m.Relays[1].RemoteIDText()) != "DEV-1" {
		t.Fatalf("proxied ldra request %+v", fw)
	}
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, na: true, ldra: true, xid: 0x000002, t1: 60})
	rep = l.toClient6(t, mark)
	if len(rep) != 1 || len(rep[0].m.Relays) != 1 || !bytes.Equal(rep[0].m.ServerID, serverDU) || !sessionUp(l, keyProxy6) {
		t.Fatalf("proxied ldra reply %+v", rep)
	}
	// A local renewal through the chain.
	l.now = t0.Add(20 * time.Second)
	mark = len(l.inj.frames)
	l.punt6On(t, "ac-proxy6", "access0", 400, v6Frame{typ: dhcpv6.TypeRenew, mac: subMAC, serverID: serverDU, na: true, naAddr: keaAddr, ldra: true, xid: 0x000003})
	if rep := l.toClient6(t, mark); len(rep) != 1 || len(rep[0].m.Relays) != 1 || !rep[0].src.Equal(groupLL) || len(l.forwards6(t, mark)) != 0 {
		t.Fatalf("local renew through the ldra %+v", rep)
	}
	// A Renew inside a chain with every relay option set, rebuilt as
	// received when the identifier is swapped.
	l.now = t0.Add(61 * time.Second)
	mark = len(l.inj.frames)
	full := dhcpv6.RelayForward(0, net.IPv6unspecified, clientLL, v6Frame{typ: dhcpv6.TypeRenew, mac: subMAC, serverID: serverDU, na: true, naAddr: keaAddr, xid: 0x000004}.build()[22+48:],
		dhcpv6.Option(dhcpv6.OptInterfaceID, []byte("i")), dhcpv6.RemoteIDOption(1, []byte("r")), dhcpv6.Option(dhcpv6.OptSubscriberID, []byte("s")), dhcpv6.ClientLinkLayerOption(subMAC), dhcpv6.Option(9999, []byte{7}))
	dg := dhcpv6.Datagram(clientLL, dhcpv6.AllRelayAgentsAndServers, dhcpv6.ClientPort, dhcpv6.ServerPort, full)
	l.p.HandlePunt("up", &cpriv1.UpFrame{
		Circuit:  &cpriv1.CircuitRef{AcId: "ac-proxy6", Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0", OuterVlan: 400}}},
		Protocol: cpriv1.Protocol_PROTOCOL_DHCPV6,
		Payload:  append(append(append([]byte{0x33, 0x33, 0, 1, 0, 2}, subMAC...), 0x86, 0xdd), dg...),
	})
	fw = l.forwards6(t, mark)
	if len(fw) != 2 || len(fw[0].m.Relays) != 2 {
		t.Fatalf("renew in a full chain %+v", fw)
	}
	inner := fw[0].m.Relays[1]
	if string(inner.InterfaceID) != "i" || string(inner.RemoteIDText()) != "r" || string(inner.SubscriberID) != "s" || len(inner.ClientLinkLayer) != 8 || !bytes.Equal(inner.Extra, dhcpv6.Option(9999, []byte{7})) || !bytes.Equal(fw[0].m.ServerID, keaDUID) {
		t.Fatalf("the ldra's level was not rebuilt as received: %+v", inner)
	}
	// The Reply comes back through the chain, the LDRA's extra options
	// kept, the lifetimes rewritten.
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, na: true, ldra: true, xid: 0x000004, t1: 60})
	if rep := l.toClient6(t, mark); len(rep) != 1 || len(rep[0].m.Relays) != 1 || !bytes.Equal(rep[0].m.ServerID, serverDU) {
		t.Fatalf("reply through the chain %+v", rep)
	}
	if c := l.fe.counted(); c["dhcpv6-relayed-replies"] != 2 || c["dhcpv6-relayed-advertises"] != 1 {
		t.Fatalf("counters %v", c)
	}
}

// An admission the provider refuses never reaches a server; the key
// held elsewhere refuses the frame and the reply; a forward or a
// delivery the CPRi refuses is counted.
func TestRelay6RefusalsAndTheHeldKey(t *testing.T) {
	l := relay6Rig(t)
	// The LOCAL provider knows no user for this MAC.
	l.punt6On(t, "ac-static6", "access0", 900, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true})
	if len(l.inj.frames) != 0 || l.fe.counted()["refused: authenticate"] != 1 {
		t.Fatalf("a refused subscriber reached the server: %v", l.fe.counted())
	}
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true})
	release, err := l.locker.Lock(context.Background(), keyRelay6)
	if err != nil {
		t.Fatal(err)
	}
	mark := len(l.inj.frames)
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeRequest, mac: subMAC, serverID: keaDUID, na: true, naAddr: keaAddr})
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeAdvertise, na: true})
	release()
	if c := l.fe.counted(); c["refused: lock"] != 2 || len(l.inj.frames) != mark {
		t.Fatalf("the held key was worked on: %v", c)
	}
	// The CPRi refusing: the forward counted, the record written, the
	// delivery counted.
	down := pipeline.New(slog.Default(), l.store, failingInjector{}, l.ds, l.j, l.locker, aaa.New(slog.Default(), l.ds), l.alloc, l.fe)
	other := net.HardwareAddr{2, 0, 0, 0, 0, 8}
	down.HandlePunt("up", &cpriv1.UpFrame{
		Circuit:  &cpriv1.CircuitRef{AcId: "ac-relay6", Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0", OuterVlan: 300}}},
		Protocol: cpriv1.Protocol_PROTOCOL_DHCPV6,
		Payload:  v6Frame{typ: dhcpv6.TypeSolicit, mac: other, na: true}.build(),
	})
	down.HandlePunt("up", &cpriv1.UpFrame{
		Circuit:  &cpriv1.CircuitRef{Arrival: &cpriv1.CircuitRef_CoreInterface{CoreInterface: "ci-core-1"}},
		Protocol: cpriv1.Protocol_PROTOCOL_DHCPV6,
		Payload:  serverFrame6{typ: dhcpv6.TypeAdvertise, na: true, clientID: append([]byte{0, 3, 0, 1}, other...)}.build(),
	})
	if c := l.fe.counted(); c["dhcpv6-forward-failures"] != 2 || c["inject-failures"] != 1 {
		t.Fatalf("cpri refusing: %v", c)
	}
}

// RS-2 on the relay side: the lease record refused at the grant of an
// Advertise or a Reply, or at the bind, announces nothing; the install
// refused leaves the arms bound and the Reply unsent; an ending the
// server refuses is logged and left to the timer.
func TestRelay6RefusesWhenTheLeaseRecordOrTheInstallIsRefused(t *testing.T) {
	l := relay6Rig(t)
	// The grant is the first record after the admission's two: an
	// allowance of two refuses the grant of an Advertise or a Reply,
	// three lets the Reply's grant through and refuses its bind.
	for i, c := range []struct {
		allow   int
		reply   uint8
		counter string
		want    uint64
	}{{2, dhcpv6.TypeAdvertise, "grant-failures", 1}, {2, dhcpv6.TypeReply, "grant-failures", 2}, {3, dhcpv6.TypeReply, "bind-failures", 1}} {
		j := &flakyJournal{Journal: l.j, allow: c.allow}
		alloc := ipam.New(slog.Default(), l.ds, j)
		p := pipeline.New(slog.Default(), l.store, l.inj, l.ds, j, l.locker, aaa.New(slog.Default(), l.ds), alloc, l.fe)
		punt := func(payload []byte, ref *cpriv1.CircuitRef) {
			p.HandlePunt("up", &cpriv1.UpFrame{Circuit: ref, Protocol: cpriv1.Protocol_PROTOCOL_DHCPV6, Payload: payload})
		}
		access := &cpriv1.CircuitRef{AcId: "ac-relay6", Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0", OuterVlan: 300}}}
		core := &cpriv1.CircuitRef{Arrival: &cpriv1.CircuitRef_CoreInterface{CoreInterface: "ci-core-1"}}
		xid := uint32(0x100 + i)
		punt(v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true, xid: xid}.build(), access)
		punt(serverFrame6{typ: c.reply, na: true, xid: xid}.build(), core)
		if l.fe.counted()[c.counter] != c.want {
			t.Fatalf("%s after a %d: %v", c.counter, c.reply, l.fe.counted())
		}
		l.fe.tx6.end(context.Background(), &transaction{Key: keyRelay6, Gateway: gateway6.String(), Peer: clientLL.String(), Xid: xid})
	}
	// The context record refused after the bind (an allowance of four:
	// the admission's two, the grant, the bind): the arms are bound and
	// no session exists; a Reply with lifetimes 0 for them frees the
	// arms and abandons the attempt.
	{
		j := &flakyJournal{Journal: l.j, allow: 4}
		alloc := ipam.New(slog.Default(), l.ds, j)
		p := pipeline.New(slog.Default(), l.store, l.inj, l.ds, j, l.locker, aaa.New(slog.Default(), l.ds), alloc, l.fe)
		punt := func(payload []byte, ref *cpriv1.CircuitRef) {
			p.HandlePunt("up", &cpriv1.UpFrame{Circuit: ref, Protocol: cpriv1.Protocol_PROTOCOL_DHCPV6, Payload: payload})
		}
		access := &cpriv1.CircuitRef{AcId: "ac-relay6", Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0", OuterVlan: 300}}}
		core := &cpriv1.CircuitRef{Arrival: &cpriv1.CircuitRef_CoreInterface{CoreInterface: "ci-core-1"}}
		punt(v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true, xid: 0x000110}.build(), access)
		punt(serverFrame6{typ: dhcpv6.TypeReply, na: true, xid: 0x000110}.build(), core)
		b, held := alloc.Lookup(keyRelay6)
		if l.fe.counted()["install-failures"] != 1 || !held || !b.NA.Bound || len(p.Sessions("IPOE")) != 0 {
			t.Fatalf("context record refused: %v, %+v", l.fe.counted(), b.NA)
		}
		punt(v6Frame{typ: dhcpv6.TypeRenew, mac: subMAC, serverID: keaDUID, na: true, naAddr: keaAddr, xid: 0x000111}.build(), access)
		punt(serverFrame6{typ: dhcpv6.TypeReply, na: true, xid: 0x000111, zero: true}.build(), core)
		if _, held := alloc.Lookup(keyRelay6); held {
			t.Fatal("lifetimes 0 left the uninstalled arms held")
		}
		l.fe.tx6.end(context.Background(), &transaction{Key: keyRelay6, Gateway: gateway6.String(), Peer: clientLL.String(), Xid: 0x000111})
	}
	// The install refused by the server: the arms are bound, the Reply
	// is not relayed, and a later Reply with lifetimes 0 for the bound
	// arms frees them and ends what the server holds.
	l.store.applyErr = errors.New("journal full")
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true, xid: 0x000200})
	mark := len(l.inj.frames)
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, na: true, xid: 0x000200})
	if l.fe.counted()["install-failures"] != 2 || len(l.toClient6(t, mark)) != 0 {
		t.Fatalf("install refused: %v", l.fe.counted())
	}
	b, held := l.alloc.Lookup(keyRelay6)
	if !held || !b.NA.Bound {
		t.Fatalf("arms after the refused install %+v", b.NA)
	}
	l.store.applyErr = nil
	mark = len(l.inj.frames)
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeRenew, mac: subMAC, serverID: keaDUID, na: true, naAddr: keaAddr, xid: 0x000201})
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, na: true, xid: 0x000201, zero: true})
	if _, held := l.alloc.Lookup(keyRelay6); held || len(l.toClient6(t, mark)) != 1 || inFlight(t, l, keyRelay6) {
		t.Fatalf("lifetimes 0 for an uninstalled key: held %v", held)
	}
	// The endings the server refuses: the forward happened, the
	// narrowing is logged.
	bringRelayed6(t, l)
	l.store.applyErr = errors.New("journal full")
	mark = len(l.inj.frames)
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeRelease, mac: subMAC, serverID: keaDUID, na: true, naAddr: keaAddr, xid: 0x000202})
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeDecline, mac: subMAC, serverID: keaDUID, na: true, naAddr: keaAddr, xid: 0x000203})
	if len(l.forwards6(t, mark)) != 4 || l.fe.counted()["dhcpv6-releases"] != 1 || l.fe.counted()["dhcpv6-declines"] != 1 {
		t.Fatalf("endings with the store refusing: %v", l.fe.counted())
	}
	// An upstream Reply with lifetimes 0 for the remaining prefix with
	// the store refusing: logged.
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeRenew, mac: subMAC, serverID: keaDUID, pd: true, pdPrefix: keaPrefix, xid: 0x000204})
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, pd: true, xid: 0x000204, zero: true})
	if _, held := l.alloc.Lookup(keyRelay6); held {
		t.Fatal("the retired prefix is still held")
	}
	l.store.applyErr = nil
}

// A PD-only grant binds with the prefix's instants; a Reply to a Rebind
// for a key the CP holds nothing for (the record lost) is relayed and
// the key installed from the Reply; a Reply to a renewal whose session
// ended meanwhile installs it anew with a minimal admission; the
// lifetimes floors.
func TestRelay6PdOnlyGrantAndTheLostRecord(t *testing.T) {
	l := relay6Rig(t)
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, pd: true})
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeAdvertise, pd: true})
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeRequest, mac: subMAC, serverID: keaDUID, pd: true, pdPrefix: keaPrefix, xid: 0x000002})
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, pd: true, xid: 0x000002, preferred: 100, valid: 200, t1: 50, t2: 80})
	b, held := l.alloc.Lookup(keyRelay6)
	if !held || b.NA != nil || b.PD == nil || !b.PD.Bound || !b.PD.ExpiresAt.Equal(t0.Add(200*time.Second)) || !b.PD.RenewalAt.Equal(t0.Add(50*time.Second)) {
		t.Fatalf("pd-only grant %+v %+v", b.NA, b.PD)
	}
	if !sessionUp(l, keyRelay6) || l.store.entities[len(l.store.entities)-1].GetIpoeSession().GetAddressing().GetIpv6Address() != "" {
		t.Fatalf("pd-only session %+v", l.store.entities)
	}
	// The session ends (the lease expires); the Reply to a Renew
	// forwarded before that installs the session anew.
	l.now = t0.Add(60 * time.Second)
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeRenew, mac: subMAC, serverID: keaDUID, pd: true, pdPrefix: keaPrefix, xid: 0x000003})
	l.p.Tick(t0.Add(201 * time.Second))
	if len(l.store.deletions) != 1 || sessionUp(l, keyRelay6) {
		t.Fatal("the lease did not expire")
	}
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, pd: true, xid: 0x000003, t1: 50})
	if !sessionUp(l, keyRelay6) {
		t.Fatal("the late reply did not reinstall the session")
	}
	// A Rebind for a key with no record on our side: forwarded, the
	// Reply relayed and the arms granted from it.
	other := net.HardwareAddr{2, 0, 0, 0, 0, 8}
	otherDU := append([]byte{0, 3, 0, 1}, other...)
	mark := len(l.inj.frames)
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeRebind, mac: other, na: true, naAddr: net.ParseIP("2001:db8:1::120"), xid: 0x000004})
	if len(l.forwards6(t, mark)) != 2 {
		t.Fatal("rebind not forwarded")
	}
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, na: true, naAddr: net.ParseIP("2001:db8:1::120"), clientID: otherDU, xid: 0x000004})
	if !sessionUp(l, "ac-relay6/02:00:00:00:00:08") {
		t.Fatal("the rebind's reply did not install the session")
	}
	// A Reply granting nothing to a key holding nothing abandons the
	// attempt.
	third := net.HardwareAddr{2, 0, 0, 0, 0, 10}
	mark = len(l.inj.frames)
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeRequest, mac: third, serverID: keaDUID, na: true, naAddr: keaAddr, xid: 0x000005})
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeReply, na: true, naStatus: dhcpv6.StatusNoAddrsAvail, clientID: append([]byte{0, 3, 0, 1}, third...), xid: 0x000005})
	if len(l.toClient6(t, mark)) != 1 || inFlight(t, l, "ac-relay6/02:00:00:00:00:0a") {
		t.Fatal("a reply granting nothing left the attempt in flight")
	}
	// The lifetime floors and the lifetimes-0 pass-through of the
	// proxy's cap.
	d6 := dhcpv6.Delivery{ClientLease: 60, Preferred: 60}
	if p, v := dhcpv6.ProxyLifetimes(d6, 0, 0); p != 1 || v != 1 {
		t.Fatalf("floors %d %d", p, v)
	}
	if p, v := dhcpv6.ProxyLifetimes(d6, -1, -1); p != 60 || v != 60 {
		t.Fatalf("unknown remainders %d %d", p, v)
	}
	if p, v, t1, t2 := dhcpv6.ProxyCaps(d6)(0, 0); p != 0 || v != 0 || t1 != 0 || t2 != 0 {
		t.Fatal("lifetimes 0 were rewritten")
	}
	if ev := relayEvidence(&dhcpv6.Message{Relays: []dhcpv6.Relay{{InterfaceID: []byte("x")}}}); ev.CircuitID != "x" || ev.RemoteID != "" {
		t.Fatalf("evidence without a remote id %+v", ev)
	}
	// The upstream DUID a proxied key names: the IA_NA's, else the
	// IA_PD's, else none (a binding served from the CP's own pools).
	if up := dhcpv6.UpstreamDUID(pipeline.Binding{PD: &pipeline.Lease6{UpstreamDUID: keaDUID}}); !bytes.Equal(up, keaDUID) {
		t.Fatalf("pd-only upstream %x", up)
	}
	if up := dhcpv6.UpstreamDUID(pipeline.Binding{NA: &pipeline.Lease6{}, PD: &pipeline.Lease6{}}); up != nil {
		t.Fatalf("a served binding named an upstream %x", up)
	}
}

// rfc9915 18.2.2 under PROXY (ADR 0040 point 10): the Reply that bound
// the session is lost on the way to the client, which sends its
// Request again. The offers went with the record the Reply ended, so
// the forward names the upstream the bound arms are from. Before, the
// Request was dropped as one no upstream advertised, every time, and
// the client had to solicit again for a lease it already held.
func TestAProxiedRequestSentAgainAfterItsReplyIsForwardedToTheBoundUpstream(t *testing.T) {
	l := relay6Rig(t)
	bringProxied6(t, l)
	mark := len(l.inj.frames)
	l.punt6On(t, "ac-proxy6", "access0", 400, v6Frame{typ: dhcpv6.TypeRequest, mac: subMAC, serverID: serverDU, na: true, naAddr: keaAddr, pd: true, pdPrefix: keaPrefix, xid: 0x000002})
	fw := l.forwards6(t, mark)
	if len(fw) != 2 || l.fe.counted()["dhcpv6 relay dropped: request for an address no upstream advertised"] != 0 {
		t.Fatalf("%d forwards of the request sent again, counters %v", len(fw), l.fe.counted())
	}
	inner, err := dhcpv6.ParseMessage(fw[0].m.Relays[0].Message)
	if err != nil || !bytes.Equal(inner.ServerID, keaDUID) {
		t.Fatalf("the request sent again names %x (%v), want the upstream", inner.ServerID, err)
	}
}

// ADR 0040 point 7 under PROXY: a Rebind for an arm the key does not
// hold is answered here (18.3.5) and creates nothing from the
// subscriber profile's own pools, though the profile has a pd-pool:
// the leases of a proxied key are the upstream's. Before, the local
// answer bound a prefix of the local pool beside the upstream's.
func TestAProxiedRebindForNoArmBindsNothingFromALocalPool(t *testing.T) {
	l := relay6Rig(t)
	if err := commit(t, l.ds, `{"subscriber-management": {"subscriber-profiles": {"subscriber-profile": [{"config": {"name": "relayed", "pd-pool": ["pd"]}}]}}}`); err != nil {
		t.Fatal(err)
	}
	bringProxied6(t, l)
	// The address is the upstream's and bound; the prefix named is one
	// the local pd-pool could hand out and the key holds no such arm.
	l.alloc.ReleaseArm(keyProxy6, pipeline.ArmPD)
	_, local, _ := net.ParseCIDR("2001:db8:100:100::/56")
	l.punt6On(t, "ac-proxy6", "access0", 400, v6Frame{typ: dhcpv6.TypeRebind, mac: subMAC, pd: true, pdPrefix: local, xid: 0x000009})
	if b, _ := l.alloc.Lookup(keyProxy6); b.PD != nil {
		t.Fatalf("a rebind under the proxy bound %+v from a local pool", b.PD)
	}
}
