// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"errors"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	"github.com/veesix-networks/osvbng/internal/cp/aaa"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv4"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// ADR 0105: a circuit that punts Router Solicitations starts sessions
// on a SLAAC prefix, which a profile that serves no IPv6 never
// advertises: the two together are refused at the commit.
func TestACircuitThatPuntsRouterSolicitationsNeedsAnIPv6Profile(t *testing.T) {
	l := rigDoc(t, dualDocument)
	err := commit(t, l.ds, `{"access": {"circuits": {"circuit": [{"config": {"id": "ac-off", "punt-protocol": ["DHCPV4", "DHCPV6", "ND_RS"]}}]}}}`)
	if err == nil || !strings.Contains(err.Error(), "circuit ac-off: punt-protocol lists ND_RS but ipoe profile v6-off serves no ipv6") {
		t.Fatalf("err %v", err)
	}
}

// A Router Solicitation is admitted under its subscriber key's lock,
// and placed on a group that can serve it: with Redis away, or with no
// member of the circuit's groups able to serve, nothing is started and
// the refusal is counted.
func TestARouterSolicitationNeedsTheLockAndAGroupThatCanServe(t *testing.T) {
	l := slaacRig(t)
	l.redisSrv.SetError("redis away")
	l.puntRS("ac-1", subMAC, rsLL)
	if sessionUp(l, key7) || l.fe.counted()["refused: lock"] != 1 {
		t.Fatalf("redis away: %v", l.fe.counted())
	}

	l = slaacRig(t)
	secondMember(t, l, "srg-g")
	accessDown(l)
	l.puntRS("ac-1", subMAC, rsLL)
	if sessionUp(l, key7) || l.fe.counted()["refused: placement"] != 1 {
		t.Fatalf("no member can serve: %v", l.fe.counted())
	}
}

// The SLAAC arm is a session's own /64. No arm is made for a commit
// with no admission behind it, no RA option without a prefix or on a
// profile that serves no IPv6, and a source the AAA result names on
// such a profile is counted and never honoured as something else
// (rule 8a).
func TestTheSlaacArmIsMadeOnlyWhereTheProfileServesIPv6(t *testing.T) {
	if slaacRA(Delivery{IPv6Enabled: true}, "") != nil || slaacRA(Delivery{}, "2001:db8:6400::/64") != nil {
		t.Fatal("an RA option without a prefix, or on a profile with no IPv6")
	}
	if ra := slaacRA(Delivery{IPv6Enabled: true}, "2001:db8:6400::/64"); ra.GetPrefix() != "2001:db8:6400::/64" || !ra.GetAutonomous() {
		t.Fatalf("the option: %v", ra)
	}
	l := rigDoc(t, dualDocument)
	bind := pipeline.Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}
	if got := l.fe.slaacArm(nil, key7, "ac-1", nil, Delivery{IPv6Enabled: true}, bind); got.SLAAC != nil || !got.Address.Equal(bind.Address) {
		t.Fatalf("an arm with no admission: %+v", got)
	}

	// The local user of 02:00:00:00:00:09 is given a slaac-prefix; on
	// the IPv4-only circuit it is not advertised.
	if err := commit(t, l.ds, `{"access": {"circuits": {"circuit": [{"config": {"id": "ac-v4", "subscriber-profile": "locals"}}]}}}`); err != nil {
		t.Fatal(err)
	}
	mac := net.HardwareAddr{2, 0, 0, 0, 0, 9}
	l.punt(t, "ac-v4", clientFrame{msgType: dhcpv4.TypeDiscover, mac: mac})
	offered := l.inj.last(t).yiaddr
	l.punt(t, "ac-v4", clientFrame{msgType: dhcpv4.TypeRequest, mac: mac, requested: offered, serverID: serverIP})
	if !sessionUp(l, "ac-v4/"+mac.String()) || l.fe.counted()["slaac from aaa ignored: the ipoe profile serves no ipv6"] == 0 {
		t.Fatalf("session up %v, counted %v", sessionUp(l, "ac-v4/"+mac.String()), l.fe.counted())
	}
	if a := l.lastSession(t).GetAddressing(); a.GetSlaacPrefix() != "" {
		t.Fatalf("a prefix on a profile that serves no IPv6: %+v", a)
	}
}

// noSlaacOffer and noSlaacBind are the allocator with its journal
// refusing the SLAAC arm's offer, or its bound record.
type noSlaacOffer struct{ pipeline.Allocator }

func (noSlaacOffer) OfferSLAAC(pipeline.AddressRequest, time.Time) (pipeline.Binding, error) {
	return pipeline.Binding{}, errors.New("slaac pool exhausted")
}

type noSlaacBind struct{ pipeline.Allocator }

func (noSlaacBind) BindSLAAC(string) (pipeline.Binding, error) {
	return pipeline.Binding{}, errors.New("lease record: disk full")
}

// A prefix that cannot be had does not refuse the DHCP exchange that
// is being answered: the session installs without it and the reason
// is counted, whether the offer or the bound record was refused.
func TestASessionInstallsWithoutASlaacPrefixThatCannotBeHad(t *testing.T) {
	for name, wrap := range map[string]func(pipeline.Allocator) pipeline.Allocator{
		"the offer":        func(a pipeline.Allocator) pipeline.Allocator { return noSlaacOffer{a} },
		"the bound record": func(a pipeline.Allocator) pipeline.Allocator { return noSlaacBind{a} },
	} {
		l := slaacRig(t)
		p := pipeline.New(slog.Default(), l.store, l.inj, l.ds, l.j, l.locker, aaa.New(slog.Default(), l.ds), wrap(l.alloc), l.fe)
		punt := func(c clientFrame) {
			p.HandlePunt("up", &cpriv1.UpFrame{
				Circuit:  &cpriv1.CircuitRef{AcId: "ac-1", Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0", OuterVlan: 100, InnerVlan: 7}}},
				Protocol: cpriv1.Protocol_PROTOCOL_DHCPV4, Payload: c.build(t)})
		}
		punt(clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
		punt(clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: l.inj.last(t).yiaddr, serverID: serverIP})
		if l.inj.lastType(t) != dhcpv4.TypeAck || l.fe.counted()["slaac prefix refused"] == 0 {
			t.Fatalf("%s refused: last reply %d, counted %v", name, l.inj.lastType(t), l.fe.counted())
		}
		if a := l.lastSession(t).GetAddressing(); a.GetIpv4Address() == "" || a.GetSlaacPrefix() != "" {
			t.Fatalf("%s refused: the session's addressing %+v", name, a)
		}
	}
}

// ADR 0105 point 4: a session a Router Solicitation started ends when
// its profile stops serving IPv6. An ending the store refuses leaves
// it, and the next commit ends it.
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

// DH6-271: a server's reply that arrives after the transaction's
// timeout is dropped, though the record is still there to be read as
// timed out.
func TestARelayedReplyAfterTheTransactionsTimeoutIsDropped(t *testing.T) {
	l := relay6Rig(t)
	l.punt6On(t, "ac-relay6", "access0", 300, v6Frame{typ: dhcpv6.TypeSolicit, mac: subMAC, na: true})
	mark := len(l.inj.frames)
	l.pass(11 * time.Second)
	l.reply6(t, serverFrame6{typ: dhcpv6.TypeAdvertise, na: true})
	if n := len(l.toClient6(t, mark)); n != 0 || l.fe.counted()["dhcpv6 relay dropped: reply after the transaction's timeout"] != 1 {
		t.Fatalf("%d frames to the client, counted %v", n, l.fe.counted())
	}
}
