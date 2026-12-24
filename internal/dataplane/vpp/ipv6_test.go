// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"bytes"
	"context"
	"net"
	"strings"
	"testing"

	"go.fd.io/govpp/api"
	"google.golang.org/protobuf/proto"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_ipoe"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_srg"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/ethernet_types"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/ip_types"
)

// withIPv6 is an entity driver whose VPP answered bng_ipoe with ipv6
// true and bng_srg with the NA responder and the RA sender (ADR 0041,
// ADR 0042): the circuits run the ND node and IPv6 sessions land in
// the plugin.
func withIPv6(t *testing.T) (*Driver, *fakeAPI) {
	t.Helper()
	d, api := withIpoe(t)
	d.mu.Lock()
	d.caps.Ipoe.IPv6 = true
	d.caps.Srg = &SrgCapabilities{APIVersion: 1<<16 | 1, ArpResponder: true, NaResponder: true, RaSender: true, MaxGroups: 4096}
	d.mu.Unlock()
	return d, api
}

func raCircuit(ra *upv1.Ipv6Ra) *upv1.Entity {
	e := qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4, upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV6)
	e.GetAttachmentCircuit().Ipv6Ra = ra
	return e
}

func labRA() *upv1.Ipv6Ra {
	return &upv1.Ipv6Ra{MaxIntervalSeconds: 600, RouterLifetimeSeconds: 1800, HopLimit: 64,
		Managed: true, Other: true, DnsServers: []string{"2001:db8::53"}, DnsSearch: []string{"lab.example"}}
}

// TestCapabilitiesAdvertiseIPv6AndNdOffload: the two contract v0.5 bits
// follow the plugins' answers (ADR 0040 point 11): ipv6 from bng_ipoe,
// nd_offload from bng_srg's responder and sender together, neither
// before the queries.
func TestCapabilitiesAdvertiseIPv6AndNdOffload(t *testing.T) {
	d, _ := withIpoe(t)
	if c := d.Capabilities(); c.GetIpv6() || c.GetNdOffload() {
		t.Fatalf("advertised ipv6=%v nd_offload=%v with ipv6 false and no bng_srg", c.GetIpv6(), c.GetNdOffload())
	}
	d.mu.Lock()
	d.caps.Ipoe.IPv6 = true
	d.caps.Srg = &SrgCapabilities{APIVersion: 1<<16 | 1, NaResponder: true, RaSender: false}
	d.mu.Unlock()
	if c := d.Capabilities(); !c.GetIpv6() || c.GetNdOffload() || c.GetPluginVersions()["bng_srg"] != "1.1" {
		t.Fatalf("ipv6=%v nd_offload=%v versions=%v, want ipv6 without nd_offload until the sender answers", c.GetIpv6(), c.GetNdOffload(), c.GetPluginVersions())
	}
	d.mu.Lock()
	d.caps.Srg.RaSender = true
	d.mu.Unlock()
	if c := d.Capabilities(); !c.GetNdOffload() {
		t.Fatal("nd_offload not advertised with the responder and the sender")
	}
}

// TestIpoeSessionProgramsIPv6Members: the circuit runs the ND node and
// carries its RA parameters (ADR 0041 points 3 and 7), a dual-stack
// session is one plugin entry with the IA_NA address, the delegated
// prefix and the link-local (ADR 0042 point 1) and a listener of its
// circuit's RA (ADR 0041 point 2); the teardown removes the listener
// before the session; a v6-only session is accepted; a session with
// IPv6 members on a plugin that says ipv6 false is refused by name.
func TestIpoeSessionProgramsIPv6Members(t *testing.T) {
	d, api := withIPv6(t)
	if err := d.ApplyEntity("attachment_circuit", "ac-1", raCircuit(labRA())); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"srg nd 101 enable=true",
		"srg ra 101 interval=600 lifetime=1800 hop=64 mtu=0 m=true o=true dns=[2001:db8::53] dnssl=" + "036c61620765" + "78616d706c6500",
	} {
		if !containsCall(api.calls, want) {
			t.Fatalf("missing %q in %q", want, api.calls)
		}
	}
	api.calls = nil

	sess := &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: "sess-1", AcId: "ac-1", ClientMac: "02:00:00:00:00:07",
		Addressing: &upv1.SubscriberAddressing{Ipv4Address: "10.1.1.10", Ipv6Address: "2001:db8:1::10",
			DelegatedPrefix: "2001:db8:100::/56", Ipv6NextHop: "fe80::1"},
	}}}
	mustApply(t, d, "ipoe_session", "sess-1", sess)
	assertCalls(t, api.calls, []string{
		"ipoe add client=02:00:00:00:00:07 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=10.1.1.10 table=0 ip6=2001:db8:1::10 pd=2001:db8:100::/56 ll=fe80::1",
		"srg ra-listener 101 mac=02:00:00:00:00:07 ll=fe80::1 tags=100/200/8100 add=true",
	})
	if c, ok := sessionCounters(d, "ipoe_session", "sess-1"); ok || c != nil {
		t.Fatal("counters before any dump")
	}

	// Re-assert: nothing reprogrammed.
	api.calls = nil
	mustApply(t, d, "ipoe_session", "sess-1", sess)
	assertCalls(t, api.calls, nil)

	// A release's narrow (vbng #304): the IPv6 family leaves in the one
	// add, so the IPv4 family never finds the session absent and the
	// subscriber's DHCPv4 RELEASE passes the filter; the listener leaves
	// with the family. The family joining again is the add and the
	// listener back.
	narrow := proto.Clone(sess).(*upv1.Entity)
	a := narrow.GetIpoeSession().GetAddressing()
	a.Ipv6Address, a.DelegatedPrefix = "", ""
	api.calls = nil
	mustApply(t, d, "ipoe_session", "sess-1", narrow)
	assertCalls(t, api.calls, []string{
		"ipoe add client=02:00:00:00:00:07 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=10.1.1.10 table=0 ip6= pd= ll=fe80::1",
		"srg ra-listener 101 mac=02:00:00:00:00:07 ll=fe80::1 tags=100/200/8100 add=false",
	})
	api.calls = nil
	mustApply(t, d, "ipoe_session", "sess-1", sess)
	assertCalls(t, api.calls, []string{
		"ipoe add client=02:00:00:00:00:07 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=10.1.1.10 table=0 ip6=2001:db8:1::10 pd=2001:db8:100::/56 ll=fe80::1",
		"srg ra-listener 101 mac=02:00:00:00:00:07 ll=fe80::1 tags=100/200/8100 add=true",
	})

	// The teardown: the listener leaves before the session, which is
	// deleted by its full identity.
	api.calls = nil
	if err := d.DeleteEntity("ipoe_session", "sess-1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{
		"srg ra-listener 101 mac=02:00:00:00:00:07 ll=fe80::1 tags=100/200/8100 add=false",
		"ipoe del if=101 ip=10.1.1.10 ip6=2001:db8:1::10 pd=2001:db8:100::/56",
	})

	// v6-only, PD-only: accepted, keyed by what it has.
	api.calls = nil
	pdOnly := &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: "sess-2", AcId: "ac-1", ClientMac: "02:00:00:00:00:08",
		Addressing: &upv1.SubscriberAddressing{DelegatedPrefix: "2001:db8:200::/56", Ipv6NextHop: "fe80::2"},
	}}}
	mustApply(t, d, "ipoe_session", "sess-2", pdOnly)
	assertCalls(t, api.calls, []string{
		"ipoe add client=02:00:00:00:00:08 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip= table=0 ip6= pd=2001:db8:200::/56 ll=fe80::2",
		"srg ra-listener 101 mac=02:00:00:00:00:08 ll=fe80::2 tags=100/200/8100 add=true",
	})

	// A plugin without IPv6: refused by name, nothing programmed.
	d.mu.Lock()
	d.caps.Ipoe.IPv6 = false
	d.mu.Unlock()
	api.calls = nil
	mustFail(t, d.ApplyEntity("ipoe_session", "sess-3", sessionEntityV6("sess-3", "02:00:00:00:00:09")), "does not forward IPv6")
	assertCalls(t, api.calls, nil)
}

func sessionEntityV6(id, mac string) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: id, AcId: "ac-1", ClientMac: mac,
		Addressing: &upv1.SubscriberAddressing{Ipv6Address: "2001:db8:1::99", Ipv6NextHop: "fe80::9"},
	}}}
}

// TestRaConfigRemovalSendsTheFinal: a circuit that loses ipv6_ra clears
// its RA parameters (the plugin's final RA, rfc4861 6.2.5); a changed
// parameter is re-applied in place; a circuit's teardown clears the RA
// and the ND node before the sub-interface goes; a circuit with
// ipv6_ra on a dataplane without the sender is refused by name.
func TestRaConfigRemovalSendsTheFinal(t *testing.T) {
	d, api := withIPv6(t)
	mustApply(t, d, "attachment_circuit", "ac-1", raCircuit(labRA()))
	api.calls = nil
	mustApply(t, d, "attachment_circuit", "ac-1", raCircuit(labRA()))
	assertCalls(t, api.calls, nil)

	changed := labRA()
	changed.MaxIntervalSeconds = 300
	mustApply(t, d, "attachment_circuit", "ac-1", raCircuit(changed))
	if !containsCall(api.calls, "srg ra 101 interval=300 lifetime=1800 hop=64 mtu=0 m=true o=true dns=[2001:db8::53] dnssl=036c6162076578616d706c6500") {
		t.Fatalf("changed parameters not re-applied: %q", api.calls)
	}
	api.calls = nil
	mustApply(t, d, "attachment_circuit", "ac-1", raCircuit(nil))
	assertCalls(t, api.calls, []string{"srg ra 101 del"})

	mustApply(t, d, "attachment_circuit", "ac-1", raCircuit(labRA()))
	api.calls = nil
	if err := d.DeleteEntity("attachment_circuit", "ac-1"); err != nil {
		t.Fatal(err)
	}
	order := strings.Join(api.calls, "\n")
	ra, nd, del := strings.Index(order, "srg ra 101 del"), strings.Index(order, "srg nd 101 enable=false"), strings.Index(order, "delete_subif")
	if ra < 0 || nd < 0 || del < 0 || !(ra < nd && nd < del) {
		t.Fatalf("teardown order: %q", api.calls)
	}

	plain, _ := withIpoe(t)
	mustFail(t, plain.ApplyEntity("attachment_circuit", "ac-1", raCircuit(labRA())), "RA sender")
}

// TestRaPrefixesAreRefusedUntilSlaac: a Prefix Information option is
// the PPPoE SLAAC step's; an IPoE circuit that carries one is refused
// by name rather than advertised without it (rule 8a). The rest of the
// renderer's ranges are the last line behind the CP's verifier.
func TestRaPrefixesAreRefusedUntilSlaac(t *testing.T) {
	d, _ := withIPv6(t)
	ra := labRA()
	ra.Prefixes = []*upv1.Ipv6RaPrefix{{Prefix: "2001:db8:1::/64", OnLink: true}}
	mustFail(t, d.ApplyEntity("attachment_circuit", "ac-1", raCircuit(ra)), "prefix information")
	for _, c := range []struct {
		edit func(*upv1.Ipv6Ra)
		want string
	}{
		{func(r *upv1.Ipv6Ra) { r.MaxIntervalSeconds = 3 }, "outside 4 to 1800"},
		{func(r *upv1.Ipv6Ra) { r.RouterLifetimeSeconds = 100 }, "neither zero nor between"},
		{func(r *upv1.Ipv6Ra) { r.HopLimit = 300 }, "exceeds 255"},
		{func(r *upv1.Ipv6Ra) { r.DnsServers = []string{"10.1.1.1"} }, "not an IPv6 address"},
		{func(r *upv1.Ipv6Ra) { r.DnsServers = make([]string, 9) }, "at most 8"},
		{func(r *upv1.Ipv6Ra) { r.DnsSearch = []string{""} }, "empty dns search name"},
	} {
		r := labRA()
		c.edit(r)
		mustFail(t, d.ApplyEntity("attachment_circuit", "ac-1", raCircuit(r)), c.want)
	}
}

// TestSrgProgramsIPv6Gateways: the group's IPv6 gateways reach bng_srg
// beside the IPv4 ones (ADR 0041 point 5) and the announce lists them
// with the group's link-local; a dataplane without the NA responder
// refuses them by name.
func TestSrgProgramsIPv6Gateways(t *testing.T) {
	d, api := withIPv6(t)
	mustApply(t, d, "attachment_circuit", "ac-1", raCircuit(labRA()))
	api.calls = nil
	// The group before its session (ADR 0065 point 4: the announce is
	// the group's sessions'), backup first so the activation announces.
	srg := srgEntity(upv1.Srg_REQUESTED_STATE_BACKUP, "10.1.1.1")
	srg.GetSrg().GatewayIpv6Addresses = []string{"2001:db8:1::1"}
	mustApply(t, d, "srg", "srg-1", srg)
	mustApply(t, d, "ipoe_session", "sess-1", sessionEntityV6("sess-1", "02:00:00:00:00:07"))
	srg = srgEntity(upv1.Srg_REQUESTED_STATE_ACTIVE, "10.1.1.1")
	srg.GetSrg().GatewayIpv6Addresses = []string{"2001:db8:1::1"}
	mustApply(t, d, "srg", "srg-1", srg)
	for _, want := range []string{
		"srg srg-1 gateway 10.1.1.1 add=true",
		"srg srg-1 gateway 2001:db8:1::1 add=true",
		"srg srg-1 announce 101:100/200/8100:10.1.1.1,101:100/200/8100:2001:db8:1::1,101:100/200/8100:fe80::5eff:fe00:101",
	} {
		if !containsCall(api.calls, want) {
			t.Fatalf("missing %q in %q", want, api.calls)
		}
	}

	plain, _ := withIpoe(t)
	mustApply(t, plain, "attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4))
	mustFail(t, plain.ApplyEntity("srg", "srg-1", srg), "NA responder")
}

// TestIPv6ProgrammingFailuresSurface: a plugin refusal on the ND node,
// the RA parameters or their removal is the circuit's error; a refused
// listener is logged and the session stands (the circuit may have no
// RA parameters yet); a refused listener removal does not block the
// teardown.
func TestIPv6ProgrammingFailuresSurface(t *testing.T) {
	// A failed apply tears the sub-interface down and the next one is
	// numbered afresh, so each refusal has its own driver.
	d1, api1 := withIPv6(t)
	api1.failNext = "srg nd 101 enable=true"
	mustFail(t, d1.ApplyEntity("attachment_circuit", "ac-1", raCircuit(labRA())), "srg nd 101")
	d2, api2 := withIPv6(t)
	api2.failNext = "srg ra 101 interval"
	mustFail(t, d2.ApplyEntity("attachment_circuit", "ac-1", raCircuit(labRA())), "srg ra 101")

	d, api := withIPv6(t)
	mustApply(t, d, "attachment_circuit", "ac-1", raCircuit(labRA()))
	api.failNext = "srg ra 101 del"
	mustFail(t, d.ApplyEntity("attachment_circuit", "ac-1", raCircuit(nil)), "srg ra 101 del")
	mustApply(t, d, "attachment_circuit", "ac-1", raCircuit(labRA()))

	api.failNext = "srg ra-listener 101 mac=02:00:00:00:00:09 ll=fe80::9 tags=100/200/8100 add=true"
	mustApply(t, d, "ipoe_session", "sess-3", sessionEntityV6("sess-3", "02:00:00:00:00:09"))
	api.calls = nil
	api.failNext = "srg ra-listener 101 mac=02:00:00:00:00:09 ll=fe80::9 tags=100/200/8100 add=false"
	if err := d.DeleteEntity("ipoe_session", "sess-3"); err != nil {
		t.Fatal(err)
	}
	if !containsCall(api.calls, "ipoe del if=101 ip= ip6=2001:db8:1::99 pd=") {
		t.Fatalf("the session was not deleted after the listener refusal: %q", api.calls)
	}

	api.failNext = "srg ra 101 del"
	mustFail(t, d.DeleteEntity("attachment_circuit", "ac-1"), "srg ra 101 del")
	api.failNext = "srg nd 101 enable=false"
	mustFail(t, d.DeleteEntity("attachment_circuit", "ac-1"), "srg nd 101")
	if err := d.DeleteEntity("attachment_circuit", "ac-1"); err != nil {
		t.Fatal(err)
	}
}

// TestIPv6DumpsDecode: the IPv6 members and counters of a session dump,
// the circuits of the ND dump with their RA parameters, and bng_srg's
// capability answer, through the fake connection.
func TestIPv6DumpsDecode(t *testing.T) {
	ctx := context.Background()
	stream := func(msgs ...api.Message) *govppClient {
		return newGovppClient(&fakeConn{stream: fakeStream{msgs: msgs}})
	}
	addr, _ := ip_types.ParseIP6Address("2001:db8:1::10")
	ll, _ := ip_types.ParseIP6Address("fe80::1")
	pd, _ := ip_types.ParseIP6Prefix("2001:db8:100::/56")
	ip4, _ := ip_types.ParseIP4Address("10.1.1.10")
	det := &bng_ipoe.BngIpoeSessionDetails{EncapSwIfIndex: 5, ClientMac: ethernet_types.MacAddress{2, 0, 0, 0, 0, 7},
		LocalMac: ethernet_types.MacAddress{2, 0xfe, 0, 0, 0, 1}, ClientIP4: ip4, ClientIP6: addr, DelegatedPrefix: pd, ClientLl: ll,
		RxPackets: 1, Rx6Packets: 2, Tx6Bytes: 300}
	sessions, err := stream(det).IpoeSessionDump(ctx)
	if err != nil || len(sessions) != 1 || sessions[0].IPv4 != "10.1.1.10" || sessions[0].IPv6 != "2001:db8:1::10" ||
		sessions[0].DelegatedPrefix != "2001:db8:100::/56" || sessions[0].LinkLocal != "fe80::1" {
		t.Fatalf("sessions %+v, %v", sessions, err)
	}
	counters, err := stream(det).IpoeSessionCounters(ctx, []uint32{0})
	want := ipoeKey{SwIfIndex: 5, IPv4: "10.1.1.10", IPv6: "2001:db8:1::10", DelegatedPrefix: "2001:db8:100::/56"}
	if err != nil || len(counters) != 1 || counters[0].ipoeKey != want || counters[0].Rx6Packets != 2 || counters[0].Tx6Bytes != 300 {
		t.Fatalf("counters %+v, %v", counters, err)
	}

	dns, _ := ip_types.ParseIP6Address("2001:db8::53")
	nd := &bng_srg.BngSrgNdDetails{SwIfIndex: 5, RaConfigured: true, MaxInterval: 600, RouterLifetime: 1800, HopLimit: 64,
		Managed: true, Other: true, NDNS: 1, DnsslLen: 5, Listeners: 2}
	nd.DNS[0] = dns
	nd.Dnssl = append([]byte{3, 'l', 'a', 'b', 0}, make([]byte, 235)...)
	plain := &bng_srg.BngSrgNdDetails{SwIfIndex: 6}
	nds, err := stream(nd, plain).SrgNdDump(ctx)
	if err != nil || len(nds) != 2 || nds[0].swIfIndex != 5 || nds[0].listeners != 2 || nds[0].ra == nil ||
		nds[0].ra.MaxInterval != 600 || len(nds[0].ra.DNS) != 1 || nds[0].ra.DNS[0] != "2001:db8::53" ||
		string(nds[0].ra.DNSSL) != string([]byte{3, 'l', 'a', 'b', 0}) || nds[1].ra != nil {
		t.Fatalf("nd dump %+v, %v", nds, err)
	}
	if _, err := newGovppClient(&fakeConn{stream: fakeStream{recvErr: errVPP}}).SrgNdDump(ctx); err == nil {
		t.Fatal("a failing nd dump succeeded")
	}
	if _, err := newGovppClient(&fakeConn{streamErr: errVPP}).SrgNdDump(ctx); err == nil {
		t.Fatal("an nd dump that could not open succeeded")
	}

	// The unary calls succeed against a VPP that answers, and the RA
	// parameters are bounded by the message's arrays.
	ok := newGovppClient(&fakeConn{})
	if err := ok.SrgNdEnableDisable(ctx, 5, true); err != nil {
		t.Fatal(err)
	}
	if err := ok.SrgRaConfig(ctx, raTarget{swIfIndex: 5}, &raParams{MaxInterval: 600, DNS: []string{"2001:db8::53"}}, true); err != nil {
		t.Fatal(err)
	}
	if err := ok.SrgRaListenerAddDel(ctx, raListener{swIfIndex: 5, clientMAC: "02:00:00:00:00:07", linkLocal: "fe80::1"}, true); err != nil {
		t.Fatal(err)
	}
	if err := ok.SrgRaConfig(ctx, raTarget{swIfIndex: 5}, &raParams{MaxInterval: 600, DNS: make([]string, 9)}, true); err == nil || !strings.Contains(err.Error(), "exceed") {
		t.Fatalf("nine dns servers accepted: %v", err)
	}
	if err := ok.SrgRaConfig(ctx, raTarget{swIfIndex: 5}, &raParams{MaxInterval: 600, Prefixes: make([]raPrefix, 5)}, true); err == nil || !strings.Contains(err.Error(), "exceed") {
		t.Fatalf("five prefixes accepted: %v", err)
	}

	if _, err := querySrgCapabilities(ctx, &fakeConn{}); err == nil || !strings.Contains(err.Error(), "no api version") {
		t.Fatalf("an empty bng_srg answer accepted: %v", err)
	}
	caps, err := querySrgCapabilities(ctx, &fakeConn{reply: func(_, reply api.Message) {
		r := reply.(*bng_srg.BngSrgCapabilitiesGetReply)
		r.APIVersion, r.ArpResponder, r.NaResponder, r.RaSender, r.MaxGroups = 1<<16|1, true, true, true, 4096
	}})
	if err != nil || !caps.NaResponder || !caps.RaSender || caps.MaxGroups != 4096 {
		t.Fatalf("srg caps %+v, %v", caps, err)
	}
}

// TestIPv6RegistryEdges: an orphan is claimed by any shared address
// when the shape changed (the caller replaces it), RA parameters
// compare field by field, and an injected IPv6 multicast goes to the
// 33:33 address of rfc2464 7.
func TestIPv6RegistryEdges(t *testing.T) {
	r := newCircuitRegistry()
	r.putOrphan(&ipoeSess{SwIfIndex: 5, IPv4: "10.1.1.10", IPv6: "2001:db8::10", MAC: "02:00:00:00:00:07"})
	if _, ok := r.takeOrphan(ipoeKey{SwIfIndex: 6, IPv6: "2001:db8::10"}); ok {
		t.Fatal("an orphan on another circuit was claimed")
	}
	if s, ok := r.takeOrphan(ipoeKey{SwIfIndex: 5, IPv6: "2001:db8::10"}); !ok || s.MAC != "02:00:00:00:00:07" {
		t.Fatal("the orphan sharing the IPv6 address was not claimed")
	}
	r.putOrphan(&ipoeSess{SwIfIndex: 5, DelegatedPrefix: "2001:db8:100::/56"})
	if _, ok := r.takeOrphan(ipoeKey{SwIfIndex: 5, IPv6: "2001:db8::11", DelegatedPrefix: "2001:db8:100::/56"}); !ok {
		t.Fatal("the orphan sharing the delegated prefix was not claimed")
	}
	if _, ok := r.takeOrphan(ipoeKey{SwIfIndex: 5, IPv4: "10.1.1.11"}); ok {
		t.Fatal("an orphan was claimed with nothing in common")
	}

	a := &raParams{MaxInterval: 600, DNS: []string{"2001:db8::53"}}
	b := &raParams{MaxInterval: 600, DNS: []string{"2001:db8::54"}}
	if raEqual(a, b) || !raEqual(a, a) || raEqual(a, nil) || !raEqual(nil, nil) {
		t.Fatal("raEqual")
	}

	src := net.HardwareAddr{2, 0xfe, 0, 0, 0, 1}
	v6 := make([]byte, 48)
	v6[0] = 0x60
	copy(v6[24:40], net.ParseIP("ff02::1:2"))
	f, err := buildEthernet(cpriv1.Protocol_PROTOCOL_DHCPV6, "02:00:00:00:00:02", src, tpidDot1q, 100, 0, v6)
	if err != nil || !bytes.Equal(f[:6], []byte{0x33, 0x33, 0, 1, 0, 2}) {
		t.Fatalf("multicast frame %x, %v", f[:14], err)
	}
	if _, err := buildEthernet(cpriv1.Protocol_PROTOCOL_DHCPV6, "02:00:00:00:00:02", src, tpidDot1q, 0, 0, append([]byte{0x60}, make([]byte, 30)...)); err == nil || !strings.Contains(err.Error(), "too short for ipv6") {
		t.Fatalf("short ipv6 inject: %v", err)
	}
}

// TestAdoptionReadsTheNdNodeAndRaParameters: a restarted agent adopts
// the circuits bng_srg's ND node runs on and their RA parameters from
// the dump (ADR 0022 applied to ADR 0041), so a re-assert of the same
// circuit programs nothing; a dump that fails is adoption's failure.
func TestAdoptionReadsTheNdNodeAndRaParameters(t *testing.T) {
	d := adoptingDriver(map[string]string{"eth1": "access0"})
	d.caps.Ipoe.IPv6 = true
	d.caps.Srg = &SrgCapabilities{APIVersion: 1<<16 | 1, NaResponder: true, RaSender: true}
	api := stagedDataplane(t)
	ra, err := renderRA(labRA(), false)
	if err != nil {
		t.Fatal(err)
	}
	api.nd = []ndDetail{{swIfIndex: 5, ra: ra, listeners: 1}}
	d.mu.Lock()
	d.client = api
	d.mu.Unlock()
	if _, err := d.adopt(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	c, ok := d.circuits.circuitByAC("ac-1")
	if !ok || !c.NdEnabled || !raEqual(c.RA, ra) {
		t.Fatalf("adopted circuit %+v", c)
	}
	api.calls = nil
	mustApply(t, d, "attachment_circuit", "ac-1", raCircuit(labRA()))
	for _, call := range api.calls {
		if strings.HasPrefix(call, "srg nd") || strings.HasPrefix(call, "srg ra") {
			t.Fatalf("adopted ND state reprogrammed: %q", api.calls)
		}
	}

	failing := stagedDataplane(t)
	failing.failDump = "srg_nd"
	d2 := adoptingDriver(map[string]string{"eth1": "access0"})
	d2.caps.Srg = d.caps.Srg
	if _, err := d2.adopt(context.Background(), failing); err == nil {
		t.Fatal("adoption succeeded with the nd dump failing")
	}
}

// TestDnsslEncodesRfc1035Labels: the DNSSL field byte for byte
// (rfc8106 5.2, rfc1035 3.1): a length octet per label, a zero octet
// per name, the names concatenated, never compressed; a trailing dot
// is tolerated, an empty or over-long label is not, and the field is
// bounded by what the plugin carries.
func TestDnsslEncodesRfc1035Labels(t *testing.T) {
	got, err := encodeDNSSL([]string{"lab.example", "corp.example.net."})
	if err != nil {
		t.Fatal(err)
	}
	want := []byte{3, 'l', 'a', 'b', 7, 'e', 'x', 'a', 'm', 'p', 'l', 'e', 0,
		4, 'c', 'o', 'r', 'p', 7, 'e', 'x', 'a', 'm', 'p', 'l', 'e', 3, 'n', 'e', 't', 0}
	if !bytes.Equal(got, want) {
		t.Fatalf("encoded %x, want %x", got, want)
	}
	if _, err := encodeDNSSL([]string{"a..b"}); err == nil {
		t.Fatal("an empty label encoded")
	}
	if _, err := encodeDNSSL([]string{strings.Repeat("x", 64) + ".example"}); err == nil {
		t.Fatal("a 64 octet label encoded")
	}
	long := make([]string, 30)
	for i := range long {
		long[i] = strings.Repeat("y", 8)
	}
	if _, err := encodeDNSSL(long); err == nil || !strings.Contains(err.Error(), "at most 240") {
		t.Fatalf("300 octets encoded: %v", err)
	}
}

// TestIpoeChangeIsOneAddByIdentity (ADR 0047): an IPv6-only session is
// found by its IA_NA, so a new MAC is the one add with no delete; the
// listener moves to the new MAC, and a refused removal of the old one
// is a log line, not a failed apply. A session on another circuit, or
// one whose circuit has no ND node, shares nothing of that.
func TestIpoeChangeIsOneAddByIdentity(t *testing.T) {
	d, api := withIPv6(t)
	mustApply(t, d, "attachment_circuit", "ac-1", raCircuit(labRA()))
	mustApply(t, d, "ipoe_session", "sess-3", sessionEntityV6("sess-3", "02:00:00:00:00:09"))
	api.calls = nil
	api.failNext = "srg ra-listener 101 mac=02:00:00:00:00:09 ll=fe80::9 tags=100/200/8100 add=false"
	mustApply(t, d, "ipoe_session", "sess-3", sessionEntityV6("sess-3", "02:00:00:00:00:0a"))
	assertCalls(t, api.calls, []string{
		"ipoe add client=02:00:00:00:00:0a local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip= table=0 ip6=2001:db8:1::99 pd= ll=fe80::9",
		"srg ra-listener 101 mac=02:00:00:00:00:09 ll=fe80::9 tags=100/200/8100 add=false",
		"srg ra-listener 101 mac=02:00:00:00:00:0a ll=fe80::9 tags=100/200/8100 add=true",
	})

	if sameIpoeIdentity(&ipoeSess{SwIfIndex: 101, IPv4: "10.1.1.10"}, &ipoeSess{SwIfIndex: 102, IPv4: "10.1.1.10"}) {
		t.Fatal("a session on another circuit taken as the same")
	}
	if _, ok := d.raListenerOf(&ipoeSess{ACID: "ac-gone", IPv6: "2001:db8:1::5", LinkLocal: "fe80::5"}); ok {
		t.Fatal("a listener on a circuit that is not programmed")
	}
}
