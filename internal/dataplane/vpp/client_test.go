// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"errors"
	"net"
	"reflect"
	"strings"
	"testing"

	"go.fd.io/govpp/api"

	afpacket "github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/af_packet"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_ipoe"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_l2gw"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_l2tp"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_pppoe"
	bngpunt "github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_punt"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_qos"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_qos_types"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_srg"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/cgnat"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/ethernet_types"
	interfaces "github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/interface"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/interface_types"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/ip"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/ip_types"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/memclnt"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/mpls"
)

// fakeConn is a scripted api.Connection: the govpp client layer is
// wrapping and decoding, and a VPP that refuses or a stream that
// breaks is the only way to reach those branches (ADR 0027). Invoke
// answers with reply, or fails; NewStream hands out a copy of stream,
// or fails, so a dump that opens twice (DumpAddresses) sees the
// script twice.
type fakeConn struct {
	invokeErr error
	reply     func(req, reply api.Message)
	streamErr error
	stream    fakeStream
	// streams, when set, are handed out in order instead of stream: a
	// paged dump opens one per page.
	streams  []fakeStream
	requests []api.Message
	watcher  *fakeWatcher
}

func (c *fakeConn) Invoke(_ context.Context, req, reply api.Message) error {
	c.requests = append(c.requests, req)
	if c.invokeErr != nil {
		return c.invokeErr
	}
	if c.reply != nil {
		c.reply(req, reply)
	}
	return nil
}

func (c *fakeConn) NewStream(context.Context, ...api.StreamOption) (api.Stream, error) {
	if c.streamErr != nil {
		return nil, c.streamErr
	}
	if len(c.streams) > 0 {
		s := c.streams[0]
		c.streams = c.streams[1:]
		return &s, nil
	}
	s := c.stream
	return &s, nil
}

func (c *fakeConn) WatchEvent(context.Context, api.Message) (api.Watcher, error) {
	if c.watcher == nil {
		return nil, errors.New("not watched")
	}
	return c.watcher, nil
}

// fakeWatcher is govpp's event watch as a test drives it.
type fakeWatcher struct {
	events chan api.Message
	closed bool
}

func (w *fakeWatcher) Events() <-chan api.Message { return w.events }
func (w *fakeWatcher) Close()                     { w.closed = true }

// fakeStream replays msgs, then fails with recvErr or ends the dump
// the way VPP does, with the control ping reply.
type fakeStream struct {
	msgs    []api.Message
	recvErr error
	next    int
	// sent collects what the client sent on the stream, for a test
	// that reads the request.
	sent *[]api.Message
}

func (s *fakeStream) Context() context.Context { return context.Background() }
func (s *fakeStream) SendMsg(m api.Message) error {
	if s.sent != nil {
		*s.sent = append(*s.sent, m)
	}
	return nil
}
func (s *fakeStream) Close() error { return nil }
func (s *fakeStream) RecvMsg() (api.Message, error) {
	if s.next < len(s.msgs) {
		m := s.msgs[s.next]
		s.next++
		return m, nil
	}
	if s.recvErr != nil {
		return nil, s.recvErr
	}
	return &memclnt.ControlPingReply{}, nil
}

var errVPP = errors.New("vpp said no")

// ADR 0097: a counter read asks the plugin for the sessions it is
// about, by the indexes their adds returned (a line by its access
// tuple), in one request, and the dumps adoption and the shows read
// still ask for every session. A request that named no session would
// be answered with all of them, which is the cost the read exists to
// avoid.
func TestCounterReadsNameTheirSessions(t *testing.T) {
	ctx := context.Background()
	var sent []api.Message
	c := newGovppClient(&fakeConn{stream: fakeStream{sent: &sent}})
	for _, read := range []func() error{
		func() error { _, err := c.IpoeSessionCounters(ctx, []uint32{7, 17}); return err },
		func() error { _, err := c.PppoeSessionCounters(ctx, []uint32{8}); return err },
		func() error { _, err := c.L2tpSessionCounters(ctx, []uint32{9}); return err },
		func() error {
			_, _, err := c.L2gwLineCounters(ctx, l2gwKey{SwIfIndex: 1, Outer: 150, Inner: 42, Transparent: true})
			return err
		},
		func() error { _, err := c.IpoeSessionDump(ctx); return err },
		func() error { _, err := c.PppoeSessionDump(ctx); return err },
		func() error { _, err := c.PppoeSessionsShow(ctx); return err },
		func() error { _, err := c.L2tpSessionDump(ctx); return err },
	} {
		if err := read(); err != nil {
			t.Fatal(err)
		}
	}
	// Each dump is its request and the control ping that ends it.
	var reqs []api.Message
	for _, m := range sent {
		if _, ping := m.(*memclnt.ControlPing); !ping {
			reqs = append(reqs, m)
		}
	}
	want := []api.Message{
		&bng_ipoe.BngIpoeSessionDump{ByIndex: true, SessionIndexes: []uint32{7, 17}},
		&bng_pppoe.BngPppoeSessionDump{ByIndex: true, SessionIndexes: []uint32{8}},
		&bng_l2tp.BngL2tpSessionDump{ByIndex: true, SessionIndexes: []uint32{9}},
		&bng_l2gw.BngL2gwLineCountersDump{ByLine: true, SwIfIndex: 1, Outer: 150, Inner: 42, Transparent: true},
		&bng_ipoe.BngIpoeSessionDump{},
		&bng_pppoe.BngPppoeSessionDump{},
		&bng_pppoe.BngPppoeSessionDump{},
		&bng_l2tp.BngL2tpSessionDump{},
	}
	if !reflect.DeepEqual(reqs, want) {
		t.Fatalf("requests\n got %+v\nwant %+v", reqs, want)
	}
}

// addIpoe is IpoeSessionAdd's error alone, for the tables of calls.
func addIpoe(ctx context.Context, c *govppClient, s *ipoeDetail) error {
	_, err := c.IpoeSessionAdd(ctx, s)
	return err
}

// Every unary call wraps VPP's refusal with the message name, so a
// failed apply names what VPP refused, not just that it did.
func TestGovppClientWrapsEveryUnaryFailure(t *testing.T) {
	c := newGovppClient(&fakeConn{invokeErr: errVPP})
	ctx := context.Background()
	mac := net.HardwareAddr{2, 0, 0, 0, 0, 1}
	calls := []struct {
		name string
		call func() error
	}{
		{"create_subif", func() error { _, err := c.CreateSubif(ctx, 1, 2, 0, 100, 0); return err }},
		{"delete_subif", func() error { return c.DeleteSubif(ctx, 5) }},
		{"sw_interface_set_flags", func() error { return c.SetInterfaceUp(ctx, 5, true) }},
		{"bng_punt_enable_disable", func() error { return c.PuntEnableDisable(ctx, 5, 0, true) }},
		{"ip_table_add_del", func() error { return c.IPTableAddDel(ctx, 7, false, "vrf", true) }},
		{"sw_interface_set_table", func() error { return c.SetInterfaceTable(ctx, 5, false, 7) }},
		{"create_loopback", func() error { _, err := c.CreateLoopback(ctx, nil); return err }},
		{"delete_loopback", func() error { return c.DeleteLoopback(ctx, 3) }},
		{"sw_interface_add_del_address", func() error { return c.AddDelAddress(ctx, 3, "10.1.1.1/24", true) }},
		{"sw_interface_add_del_address del_all", func() error { return c.DelAllAddresses(ctx, 3) }},
		{"sw_interface_set_mtu", func() error { return c.SetMTU(ctx, 3, 1500) }},
		{"hw_interface_set_mtu", func() error { return c.SetHwMTU(ctx, 3, 1500) }},
		{"sw_interface_set_interface_name", func() error { return c.SetInterfaceName(ctx, 3, "access0") }},
		{"af_packet_create_v3", func() error { _, err := c.CreateHostInterface(ctx, "eth1", testKernelMAC, 8); return err }},
		{"sw_interface_set_unnumbered", func() error { return c.SetUnnumbered(ctx, 3, 5, true) }},
		{"bng_ipoe_session_add", func() error {
			return addIpoe(ctx, c, &ipoeDetail{ClientMAC: "02:00:00:00:00:07", LocalMAC: "02:fe:00:00:00:01", EncapSwIfIndex: 5, IPv4: "10.1.1.10",
				FramedRoutes: "10.1.3.0/26 2001:db8:3::/48"})
		}},
		{"bng_ipoe_session_del", func() error { return c.IpoeSessionDel(ctx, ipoeKey{SwIfIndex: 5, IPv4: "10.1.1.10"}) }},
		{"bng_srg_nd_enable_disable", func() error { return c.SrgNdEnableDisable(ctx, 5, true) }},
		{"bng_srg_ra_config", func() error {
			return c.SrgRaConfig(ctx, raTarget{swIfIndex: 5, sessionID: 42, clientMAC: "02:00:00:00:00:07", outer: 100, inner: 200, outerTPID: 0x8100},
				&raParams{MaxInterval: 600, RouterLifetime: 1800, HopLimit: 64, Managed: true, Other: true,
					DNS: []string{"2001:db8::53"}, DNSSL: []byte{3, 'l', 'a', 'b', 0},
					Prefixes: []raPrefix{{Prefix: "2001:db8:3:1::/64", Autonomous: true, Valid: 120, Preferred: 60}}}, true)
		}},
		{"bng_srg_ra_config", func() error {
			return c.SrgRaConfig(ctx, raTarget{l2tp: true, l2tpSession: 20, srg: "srg-1"}, &raParams{MaxInterval: 600, MTU: 1400}, true)
		}},
		{"bng_srg_ra_config", func() error {
			return c.SrgRaConfig(ctx, raTarget{l2tp: true, l2tpSession: 20, srg: "srg-1"}, nil, false)
		}},
		{"bng_srg_ra_listener_add_del", func() error {
			return c.SrgRaListenerAddDel(ctx, raListener{swIfIndex: 5, clientMAC: "02:00:00:00:00:07", linkLocal: "fe80::1"}, true)
		}},
		{"bng_srg_capabilities_get", func() error { _, err := querySrgCapabilities(ctx, c.conn); return err }},
		{"bng_l2tp_capabilities_get", func() error { _, err := queryL2tpCapabilities(ctx, c.conn); return err }},
		{"bng_l2tp_tunnel_add", func() error {
			_, err := c.L2tpTunnelAdd(ctx, &l2tpTunnelArgs{Local: "192.0.2.1", Peer: "198.51.100.7", LocalID: 1})
			return err
		}},
		{"bng_l2tp_tunnel_del", func() error { return c.L2tpTunnelDel(ctx, l2tpTunnelKey{Local: "192.0.2.1", LocalID: 1}) }},
		{"bng_l2tp_session_add", func() error {
			_, err := c.L2tpSessionAdd(ctx, &l2tpSessionArgs{IPv4: "10.9.0.5", SLAAC: "2001:db8:9::/64",
				Delegated: "2001:db8:900::/56", IPv6: "2001:db8:9::5", FramedRoutes: "10.9.1.0/24"})
			return err
		}},
		{"bng_l2tp_bridge_add", func() error { _, err := c.L2tpBridgeAdd(ctx, &l2tpBridgeArgs{TunnelIndex: 1, LocalID: 7}); return err }},
		{"bng_l2tp_session_del", func() error { return c.L2tpSessionDel(ctx, l2tpSessionKey{1, 7}) }},
		{"bng_l2tp_circuit_add", func() error {
			_, err := c.L2tpCircuitAdd(ctx, &l2tpCircuitArgs{Local: "192.0.2.1", Peers: "198.51.100.0/24"})
			return err
		}},
		{"bng_l2tp_circuit_del", func() error { return c.L2tpCircuitDel(ctx, l2tpCircuitKey{Local: "192.0.2.1"}) }},
		{"bng_l2tp_group_set_backup", func() error { return c.L2tpSetGroupBackup(ctx, "g", true) }},
		{"bng_ipoe_interface_enable_disable", func() error { return c.IpoeInterfaceEnableDisable(ctx, 5, true) }},
		{"bng_ipoe_capabilities_get", func() error { _, err := queryIpoeCapabilities(ctx, c.conn); return err }},
		{"sw_interface_tag_add_del", func() error { return c.SetInterfaceTag(ctx, 5, "osvbng:x:y") }},
		{"sw_interface_get_table", func() error { _, err := c.InterfaceTable(ctx, 5); return err }},
		{"bng_srg_add_del", func() error { return c.SrgAddDel(ctx, "g", mac, []uint32{5}, true) }},
		{"bng_srg_set_state", func() error { return c.SrgSetState(ctx, "g", true) }},
		{"bng_srg_gateway_add_del", func() error { return c.SrgGatewayAddDel(ctx, "g", "10.1.1.1", true) }},
		{"bng_srg_local_address_add_del", func() error {
			return c.SrgLocalAddressAddDel(ctx, "g", srgLocal{table: 7, address: "192.0.2.1"}, true)
		}},
		{"bng_srg_announce", func() error {
			return c.SrgAnnounce(ctx, "g", []srgAnnounceEntry{{swIfIndex: 5, address: "10.1.1.10"}})
		}},
		{"bng_pppoe_session_add", func() error {
			_, err := c.PppoeSessionAdd(ctx, &pppoeDetail{ClientMAC: "02:00:00:00:00:07", LocalMAC: "02:fe:00:00:00:01", IPv4: "10.1.1.10",
				FramedRoutes: "10.1.3.0/26"})
			return err
		}},
		{"bng_pppoe_session_del", func() error { return c.PppoeSessionDel(ctx, 42, "02:00:00:00:00:07") }},
		{"bng_pppoe_group_set_backup", func() error { return c.PppoeSetGroupBackup(ctx, "g", true) }},
		{"bng_pppoe_group_announce", func() error { return c.PppoeGroupAnnounce(ctx, "g") }},
		{"sw_interface_set_mpls_enable", func() error { return c.SetMplsEnable(ctx, 5, true) }},
		{"mpls_table_add_del", func() error { return c.MplsTableAdd(ctx) }},
		{"bng_pppoe_capabilities_get", func() error { _, err := queryPppoeCapabilities(ctx, c.conn); return err }},
		{"bng_qos_port_set", func() error {
			return c.QosPortSet(ctx, 1, portTreeArgs{RateKbps: 8000, BurstBytes: 16000, Groups: []svlanGroupArgs{{Weight: 1, Ranges: []vlanRange{{100, 100}}}}})
		}},
		{"bng_qos_port_del", func() error { return c.QosPortDel(ctx, 1) }},
		{"cgnat_pool_upsert", func() error {
			return c.NatPoolUpsert(ctx, natPoolArgs{PoolID: 7, InsideTables: []uint32{1}, OutsidePrefixes: []string{"203.0.113.0/24"}})
		}},
		{"cgnat_pool_del", func() error { return c.NatPoolDel(ctx, 7) }},
		{"cgnat_mapping_upsert", func() error {
			return c.NatMappingUpsert(ctx, natMappingArgs{PoolID: 7, InsideIP: "100.64.0.10", Blocks: []natBlock{{"203.0.113.5", 1024, 1535}}})
		}},
		{"cgnat_mapping_del", func() error { return c.NatMappingDel(ctx, natKey{1, "100.64.0.10"}) }},
		{"cgnat_interface_enable_disable", func() error { return c.NatInterfaceEnableDisable(ctx, 5, true, false) }},
		{"ip_reassembly_set", func() error { return c.IP4ShallowReassemblySet(ctx, 1024, 100) }},
		{"cgnat_capabilities_get", func() error { _, err := queryNatCapabilities(ctx, c.conn); return err }},
		{"bng_punt_policer_configure", func() error { return c.PuntPolicerConfigure(ctx, protoPPP, 15000, 0) }},
		{"bng_l2gw_capabilities_get", func() error { _, err := queryL2gwCapabilities(ctx, c.conn); return err }},
		{"bng_l2gw_arm_add_del", func() error { return c.L2gwArm(ctx, l2gwArmArgs{SwIfIndex: 1, OuterFirst: 100, OuterLast: 199}, true) }},
		{"bng_l2gw_line_add", func() error { return c.L2gwLineAdd(ctx, l2gwLineArgs{SwIfIndex: 1, OuterFirst: 100, OuterLast: 100}) }},
		{"bng_l2gw_line_del", func() error { return c.L2gwLineDel(ctx, 1, 100, 42, false) }},
		{"bng_l2gw_group_set", func() error { return c.L2gwGroupSet(ctx, "g", true) }},
	}
	for _, tc := range calls {
		err := tc.call()
		if err == nil || !errors.Is(err, errVPP) || !strings.Contains(err.Error(), tc.name) {
			t.Errorf("%s: err = %v, want the refusal wrapped under its message name", tc.name, err)
		}
	}
}

// The replies' handles come back as plain indices, and the IPv6 next
// hop selects the IPv6 path protocol in the route request.
func TestGovppClientDecodesRepliesAndRouteProtocols(t *testing.T) {
	conn := &fakeConn{reply: func(_, reply api.Message) {
		switch r := reply.(type) {
		case *interfaces.CreateSubifReply:
			r.SwIfIndex = 11
		case *interfaces.CreateLoopbackReply:
			r.SwIfIndex = 12
		case *afpacket.AfPacketCreateV3Reply:
			r.SwIfIndex = 13
		case *interfaces.SwInterfaceGetTableReply:
			r.VrfID = 7
		}
	}}
	c := newGovppClient(conn)
	ctx := context.Background()
	if idx, err := c.CreateSubif(ctx, 1, 2, 0, 100, 0); err != nil || idx != 11 {
		t.Fatalf("CreateSubif = %d, %v", idx, err)
	}
	if idx, err := c.CreateLoopback(ctx, net.HardwareAddr{0xde, 0xad, 0, 0, 0, 7}); err != nil || idx != 12 {
		t.Fatalf("CreateLoopback = %d, %v", idx, err)
	}
	if idx, err := c.CreateHostInterface(ctx, "eth1", testKernelMAC, 8); err != nil || idx != 13 {
		t.Fatalf("CreateHostInterface = %d, %v", idx, err)
	}
	// vbng #608: the port is asked for with the MAC it was given,
	// never a random one.
	if req, ok := conn.requests[len(conn.requests)-1].(*afpacket.AfPacketCreateV3); !ok ||
		req.UseRandomHwAddr || req.NumRxQueues != 8 || req.NumTxQueues != 1 || net.HardwareAddr(req.HwAddr[:]).String() != testKernelMAC.String() {
		t.Fatalf("af_packet_create_v3 request = %+v", conn.requests[len(conn.requests)-1])
	}
	if table, err := c.InterfaceTable(ctx, 5); err != nil || table != 7 {
		t.Fatalf("InterfaceTable = %d, %v", table, err)
	}
	for _, tc := range []struct {
		name string
		call func() error
	}{
		{"ip_table_add_del", func() error { return c.IPTableAddDel(ctx, 7, true, "vrf", true) }},
		{"sw_interface_set_table", func() error { return c.SetInterfaceTable(ctx, 5, true, 7) }},
		{"delete_loopback", func() error { return c.DeleteLoopback(ctx, 12) }},
		{"sw_interface_set_mtu", func() error { return c.SetMTU(ctx, 5, 9000) }},
	} {
		if err := tc.call(); err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

// An address the contract carries that VPP's types cannot parse is
// refused before any message is sent.
func TestGovppClientRefusesMalformedAddresses(t *testing.T) {
	conn := &fakeConn{}
	c := newGovppClient(conn)
	ctx := context.Background()
	for name, tc := range map[string]struct {
		bad  string
		call func() error
	}{
		"address": {"nope", func() error { return c.AddDelAddress(ctx, 3, "nope", true) }},
		"ipoe client mac": {"nope", func() error {
			return addIpoe(ctx, c, &ipoeDetail{ClientMAC: "nope", LocalMAC: "02:fe:00:00:00:01", IPv4: "10.1.1.10"})
		}},
		"ipoe local mac": {"nope", func() error {
			return addIpoe(ctx, c, &ipoeDetail{ClientMAC: "02:00:00:00:00:07", LocalMAC: "nope", IPv4: "10.1.1.10"})
		}},
		"ipoe address": {"nope", func() error {
			return addIpoe(ctx, c, &ipoeDetail{ClientMAC: "02:00:00:00:00:07", LocalMAC: "02:fe:00:00:00:01", IPv4: "nope"})
		}},
		"ipoe del address": {"nope", func() error { return c.IpoeSessionDel(ctx, ipoeKey{SwIfIndex: 5, IPv4: "nope"}) }},
		"ipoe del ipv6":    {"nope6", func() error { return c.IpoeSessionDel(ctx, ipoeKey{SwIfIndex: 5, IPv6: "nope6"}) }},
		"ipoe add ipv6": {"nope6", func() error {
			return addIpoe(ctx, c, &ipoeDetail{ClientMAC: "02:00:00:00:00:07", LocalMAC: "02:fe:00:00:00:01", IPv6: "nope6"})
		}},
		"ipoe add prefix": {"nope/56", func() error {
			return addIpoe(ctx, c, &ipoeDetail{ClientMAC: "02:00:00:00:00:07", LocalMAC: "02:fe:00:00:00:01", DelegatedPrefix: "nope/56"})
		}},
		"ipoe add ll": {"nopell", func() error {
			return addIpoe(ctx, c, &ipoeDetail{ClientMAC: "02:00:00:00:00:07", LocalMAC: "02:fe:00:00:00:01", LinkLocal: "nopell"})
		}},
		"ra dns": {"nopedns", func() error {
			return c.SrgRaConfig(ctx, raTarget{swIfIndex: 5}, &raParams{DNS: []string{"nopedns"}}, true)
		}},
		"ra prefix": {"nopepfx", func() error {
			return c.SrgRaConfig(ctx, raTarget{swIfIndex: 5}, &raParams{Prefixes: []raPrefix{{Prefix: "nopepfx"}}}, true)
		}},
		"ra link mac": {"nopemac", func() error {
			return c.SrgRaConfig(ctx, raTarget{swIfIndex: 5, sessionID: 42, clientMAC: "nopemac"}, &raParams{}, true)
		}},
		"pppoe slaac": {"nope/64", func() error {
			_, err := c.PppoeSessionAdd(ctx, &pppoeDetail{ClientMAC: "02:00:00:00:00:07", LocalMAC: "02:fe:00:00:00:01", SLAAC: "nope/64"})
			return err
		}},
		"pppoe framed route": {"nope/99", func() error {
			_, err := c.PppoeSessionAdd(ctx, &pppoeDetail{ClientMAC: "02:00:00:00:00:07", LocalMAC: "02:fe:00:00:00:01", IPv4: "10.1.1.10", FramedRoutes: "nope/99"})
			return err
		}},
		"ipoe framed route": {"nope/99", func() error {
			return addIpoe(ctx, c, &ipoeDetail{ClientMAC: "02:00:00:00:00:07", LocalMAC: "02:fe:00:00:00:01", IPv4: "10.1.1.10", FramedRoutes: "nope/99"})
		}},
		"pppoe pd": {"nope/56", func() error {
			_, err := c.PppoeSessionAdd(ctx, &pppoeDetail{ClientMAC: "02:00:00:00:00:07", LocalMAC: "02:fe:00:00:00:01", DelegatedPrefix: "nope/56"})
			return err
		}},
		"pppoe ipv6": {"nope6", func() error {
			_, err := c.PppoeSessionAdd(ctx, &pppoeDetail{ClientMAC: "02:00:00:00:00:07", LocalMAC: "02:fe:00:00:00:01", IPv6: "nope6"})
			return err
		}},
		"pppoe ll": {"nopell", func() error {
			_, err := c.PppoeSessionAdd(ctx, &pppoeDetail{ClientMAC: "02:00:00:00:00:07", LocalMAC: "02:fe:00:00:00:01", LinkLocal: "nopell"})
			return err
		}},
		"ra listener mac": {"nopemac", func() error { return c.SrgRaListenerAddDel(ctx, raListener{clientMAC: "nopemac"}, true) }},
		"ra listener ll": {"nopell", func() error {
			return c.SrgRaListenerAddDel(ctx, raListener{clientMAC: "02:00:00:00:00:07", linkLocal: "nopell"}, true)
		}},
		"pppoe client mac": {"nope", func() error {
			_, err := c.PppoeSessionAdd(ctx, &pppoeDetail{ClientMAC: "nope", LocalMAC: "02:fe:00:00:00:01", IPv4: "10.1.1.10"})
			return err
		}},
		"pppoe local mac": {"nope", func() error {
			_, err := c.PppoeSessionAdd(ctx, &pppoeDetail{ClientMAC: "02:00:00:00:00:07", LocalMAC: "nope", IPv4: "10.1.1.10"})
			return err
		}},
		"pppoe address": {"nope", func() error {
			_, err := c.PppoeSessionAdd(ctx, &pppoeDetail{ClientMAC: "02:00:00:00:00:07", LocalMAC: "02:fe:00:00:00:01", IPv4: "nope"})
			return err
		}},
		"pppoe del mac": {"nope", func() error { return c.PppoeSessionDel(ctx, 42, "nope") }},
		"virtual mac":   {"01:02", func() error { return c.SrgAddDel(ctx, "g", net.HardwareAddr{1, 2}, nil, true) }},
		"gateway":       {"nope", func() error { return c.SrgGatewayAddDel(ctx, "g", "nope", true) }},
		"local address": {"nope", func() error { return c.SrgLocalAddressAddDel(ctx, "g", srgLocal{address: "nope"}, true) }},
		"announce":      {"nope", func() error { return c.SrgAnnounce(ctx, "g", []srgAnnounceEntry{{address: "nope"}}) }},
		"l2tp tunnel local": {"nope", func() error {
			_, err := c.L2tpTunnelAdd(ctx, &l2tpTunnelArgs{Local: "nope", Peer: "198.51.100.7"})
			return err
		}},
		"l2tp tunnel peer": {"nope", func() error {
			_, err := c.L2tpTunnelAdd(ctx, &l2tpTunnelArgs{Local: "192.0.2.1", Peer: "nope"})
			return err
		}},
		"l2tp tunnel del": {"nope", func() error { return c.L2tpTunnelDel(ctx, l2tpTunnelKey{Local: "nope"}) }},
		"l2tp session ip4": {"nope", func() error {
			_, err := c.L2tpSessionAdd(ctx, &l2tpSessionArgs{IPv4: "nope"})
			return err
		}},
		"l2tp session slaac": {"nope/64", func() error {
			_, err := c.L2tpSessionAdd(ctx, &l2tpSessionArgs{SLAAC: "nope/64"})
			return err
		}},
		"l2tp session pd": {"nope/56", func() error {
			_, err := c.L2tpSessionAdd(ctx, &l2tpSessionArgs{Delegated: "nope/56"})
			return err
		}},
		"l2tp session ip6": {"nope6", func() error {
			_, err := c.L2tpSessionAdd(ctx, &l2tpSessionArgs{IPv6: "nope6"})
			return err
		}},
		"l2tp session framed": {"nope/99", func() error {
			_, err := c.L2tpSessionAdd(ctx, &l2tpSessionArgs{IPv4: "10.9.0.5", FramedRoutes: "nope/99"})
			return err
		}},
		"l2tp circuit local": {"nope", func() error {
			_, err := c.L2tpCircuitAdd(ctx, &l2tpCircuitArgs{Local: "nope"})
			return err
		}},
		"l2tp circuit peer": {"nope/8", func() error {
			_, err := c.L2tpCircuitAdd(ctx, &l2tpCircuitArgs{Local: "192.0.2.1", Peers: "198.51.100.0/24,nope/8"})
			return err
		}},
		"l2tp circuit del": {"nope", func() error { return c.L2tpCircuitDel(ctx, l2tpCircuitKey{Local: "nope"}) }},
	} {
		if err := tc.call(); err == nil || !strings.Contains(err.Error(), tc.bad) {
			t.Errorf("%s: err = %v, want the malformed value named", name, err)
		}
	}
	if len(conn.requests) != 0 {
		t.Fatalf("malformed input reached VPP: %v", conn.requests)
	}
}

// dumps is every stream reader, each failing at the open and at the
// receive, and each named after the message so the error is traceable.
func dumps(c *govppClient) map[string]func() error {
	ctx := context.Background()
	return map[string]func() error{
		"sw_interface_dump":               func() error { _, err := c.DumpInterfaces(ctx); return err },
		"ip_table_dump":                   func() error { _, err := c.DumpTables(ctx); return err },
		"ip_address_dump":                 func() error { _, err := c.DumpAddresses(ctx, 3); return err },
		"ip_unnumbered_dump":              func() error { _, err := c.DumpUnnumbered(ctx); return err },
		"bng_punt_registration_dump":      func() error { _, err := c.DumpPuntRegistrations(ctx, 5); return err },
		"bng_pppoe_session_dump":          func() error { _, err := c.PppoeSessionDump(ctx); return err },
		"bng_pppoe_session_dump counters": func() error { _, err := c.PppoeSessionCounters(ctx, []uint32{3}); return err },
		"bng_pppoe_session_dump show":     func() error { _, err := c.PppoeSessionsShow(ctx); return err },
		"bng_pppoe_group_dump":            func() error { _, err := c.PppoeGroupDump(ctx); return err },
		"bng_ipoe_session_dump":           func() error { _, err := c.IpoeSessionDump(ctx); return err },
		"bng_ipoe_session_dump counters":  func() error { _, err := c.IpoeSessionCounters(ctx, []uint32{2}); return err },
		"bng_ipoe_interface_dump":         func() error { _, err := c.IpoeInterfaceDump(ctx); return err },
		"bng_srg_dump":                    func() error { _, err := c.SrgDump(ctx); return err },
		"bng_srg_member_dump":             func() error { _, err := c.SrgMembers(ctx, "g"); return err },
		"bng_srg_gateway_dump":            func() error { _, err := c.SrgGateways(ctx, "g"); return err },
		"bng_srg_local_address_dump":      func() error { _, err := c.SrgLocalAddresses(ctx, "g"); return err },
		"sw_interface_dump mac":           func() error { _, err := c.InterfaceMAC(ctx, 1); return err },
		"mpls_interface_dump":             func() error { _, err := c.MplsInterfaceDump(ctx); return err },
		"mpls_table_dump":                 func() error { _, err := c.MplsTableDump(ctx); return err },
		"bng_qos_port_dump":               func() error { _, err := c.QosPortDump(ctx); return err },
		"cgnat_pool_dump":                 func() error { _, err := c.NatPoolDump(ctx); return err },
		"cgnat_mapping_dump":              func() error { _, err := c.NatMappingDump(ctx); return err },
		"cgnat_mapping_counters_dump":     func() error { _, err := c.NatMappingCounters(ctx, []natKey{{1, "100.64.0.10"}}); return err },
		"bng_l2tp_tunnel_dump":            func() error { _, err := c.L2tpTunnelDump(ctx); return err },
		"bng_l2tp_session_dump":           func() error { _, err := c.L2tpSessionDump(ctx); return err },
		"bng_l2tp_session_dump counters":  func() error { _, err := c.L2tpSessionCounters(ctx, []uint32{8}); return err },
		"bng_l2tp_circuit_dump":           func() error { _, err := c.L2tpCircuitDump(ctx); return err },
		"bng_l2tp_group_dump":             func() error { _, err := c.L2tpGroupDump(ctx); return err },
		"bng_l2gw_line_counters_dump":     func() error { _, _, err := c.L2gwLineCounters(ctx, l2gwKey{SwIfIndex: 1}); return err },
	}
}

// cgnat's wire forms (ADR 0062): a pool's tables and prefixes in the
// fixed arrays with their counts, a mapping's blocks the same, each
// back from its dump as the same args so an adopted object compares
// equal to its entity; a count past the array clamped; an address or
// prefix that does not parse refused before anything is sent; the
// counters decoded; the per-interface enable naming the binding it
// still lacks.
func TestGovppClientCgnat(t *testing.T) {
	ctx := context.Background()
	pool := natPoolArgs{PoolID: 7, Filtering: 2, OutsideTable: 3, InsideTables: []uint32{1, 4}, OutsidePrefixes: []string{"203.0.113.0/24", "198.51.100.0/25"},
		PortRangeStart: 1024, PortRangeEnd: 65535, BlockSize: 512, MaxBlocksPerSubscriber: 4, MaxSessionsPerSubscriber: 2000,
		SessionRateLimit: 100, MaxSessions: 1000000, PortReuseTimeout: 120, UDPTimeout: 300, TCPEstablishedTimeout: 7440,
		TCPTransitoryTimeout: 240, ICMPTimeout: 60, PortKey: 0xfeed}
	req, err := natPoolUpsertAPI(pool)
	if err != nil || req.NInsideVrfs != 2 || req.NOutsidePrefixes != 2 || req.OutsidePrefixes[1].String() != "198.51.100.0/25" || req.Filtering != 2 {
		t.Fatalf("pool wire %+v %v", req, err)
	}
	details := &cgnat.CgnatPoolDetails{PoolID: req.PoolID, Filtering: req.Filtering, OutsideVrfID: req.OutsideVrfID,
		NInsideVrfs: 2, InsideVrfIds: append(req.InsideVrfIds, 0, 0), NOutsidePrefixes: 2, OutsidePrefixes: req.OutsidePrefixes,
		PortRangeStart: req.PortRangeStart, PortRangeEnd: req.PortRangeEnd, BlockSize: req.BlockSize,
		MaxBlocksPerSubscriber: req.MaxBlocksPerSubscriber, MaxSessionsPerSubscriber: req.MaxSessionsPerSubscriber,
		SessionRateLimit: req.SessionRateLimit, MaxSessions: req.MaxSessions, PortReuseTimeout: req.PortReuseTimeout,
		UDPTimeout: req.UDPTimeout, TCPEstablishedTimeout: req.TCPEstablishedTimeout, TCPTransitoryTimeout: req.TCPTransitoryTimeout,
		ICMPTimeout: req.ICMPTimeout, PortKey: req.PortKey, Sessions: 42, Mappings: 3}
	if got := natPoolArgsOf(details); !got.equal(pool) {
		t.Fatalf("pool round trip %+v", got)
	}
	details.NInsideVrfs, details.NOutsidePrefixes = 40, 40
	if got := natPoolArgsOf(details); len(got.InsideTables) != 4 || len(got.OutsidePrefixes) != 16 {
		t.Fatalf("clamp %d %d", len(got.InsideTables), len(got.OutsidePrefixes))
	}
	if _, err := natPoolUpsertAPI(natPoolArgs{InsideTables: make([]uint32, 17)}); err == nil {
		t.Fatal("17 tables accepted")
	}
	if _, err := natPoolUpsertAPI(natPoolArgs{OutsidePrefixes: []string{"nope"}}); err == nil {
		t.Fatal("bad prefix accepted")
	}
	mapping := natMappingArgs{PoolID: 7, Table: 1, InsideIP: "100.64.0.10", SwIfIndex: 5,
		Blocks: []natBlock{{"203.0.113.5", 1024, 1535}, {"203.0.113.9", 2048, 2559}}}
	mreq, err := natMappingUpsertAPI(mapping)
	if err != nil || mreq.NBlocks != 2 || mreq.SwIfIndex != 5 || mreq.Blocks[1].OutsideAddress.String() != "203.0.113.9" || mreq.Blocks[1].PortEnd != 2559 {
		t.Fatalf("mapping wire %+v %v", mreq, err)
	}
	for _, bad := range []natMappingArgs{{InsideIP: "x"}, {InsideIP: "100.64.0.10", Blocks: []natBlock{{"x", 1, 2}}},
		{InsideIP: "100.64.0.10", Blocks: make([]natBlock, 17)}} {
		if _, err := natMappingUpsertAPI(bad); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	c := newGovppClient(&fakeConn{})
	if err := c.NatMappingDel(ctx, natKey{1, "x"}); err == nil || !strings.Contains(err.Error(), "cgnat_mapping_del") {
		t.Fatalf("bad key del: %v", err)
	}
	if _, err := c.NatMappingCounters(ctx, []natKey{{1, "x"}}); err == nil || !strings.Contains(err.Error(), "cgnat_mapping_counters_dump") {
		t.Fatalf("bad key counters: %v", err)
	}
	if err := c.NatPoolUpsert(ctx, natPoolArgs{OutsidePrefixes: []string{"nope"}}); err == nil || !strings.Contains(err.Error(), "cgnat_pool_upsert") {
		t.Fatalf("bad pool: %v", err)
	}
	if err := c.NatMappingUpsert(ctx, natMappingArgs{InsideIP: "x"}); err == nil || !strings.Contains(err.Error(), "cgnat_mapping_upsert") {
		t.Fatalf("bad mapping: %v", err)
	}

	// The dumps and the counters decode into the driver's types.
	var counterRequest []api.Message
	conn := &fakeConn{
		streams: []fakeStream{{msgs: []api.Message{details}}, {msgs: []api.Message{&cgnat.CgnatMappingDetails{PoolID: 7, VrfID: 1,
			InsideAddress: mreq.InsideAddress, NBlocks: 2, Blocks: mreq.Blocks, OwnerThread: 3, Installed: true}}},
			// The counters of three mappings named: the plugin answers
			// the third and the first by their positions, nothing for
			// the second, and one position outside the request.
			{sent: &counterRequest, msgs: []api.Message{
				&cgnat.CgnatMappingCountersDetails{Index: 2, ActiveSessions: 7},
				&cgnat.CgnatMappingCountersDetails{Index: 0, ActiveSessions: 3, PortsInUse: 5, In2outPackets: 100, Out2inPackets: 90, PortExhaustionDrops: 2, SessionLimitDrops: 1},
				&cgnat.CgnatMappingCountersDetails{Index: 9, ActiveSessions: 99}}}},
		reply: func(_, reply api.Message) {
			switch r := reply.(type) {
			case *cgnat.CgnatCapabilitiesGetReply:
				r.APIVersion, r.CpCentric, r.MaxPools, r.MaxMappings, r.FilteringEif, r.FilteringAdf, r.Replace, r.ExhaustedEvent = 1<<16, true, 64, 1<<20, true, true, true, true
			}
		},
	}
	// The destination set rides on the details (api 1.2), clamped to
	// the count the plugin reports.
	dest, _ := ip_types.ParsePrefix("198.51.100.0/24")
	details.NDestinations, details.Destinations[0], details.Bypassed = 1, cgnat.CgnatDestination{Prefix: dest, PortStart: 80, PortEnd: 443}, 9
	c = newGovppClient(conn)
	pools, err := c.NatPoolDump(ctx)
	if err != nil || len(pools) != 1 || !pools[0].equal(natPoolArgsOf(details)) || pools[0].Sessions != 42 || pools[0].Mappings != 3 || pools[0].Bypassed != 9 ||
		len(pools[0].Destinations) != 1 || pools[0].Destinations[0] != (natDestination{"198.51.100.0/24", 80, 443}) {
		t.Fatalf("pool dump %+v %v", pools, err)
	}
	mappings, err := c.NatMappingDump(ctx)
	if err != nil || len(mappings) != 1 || !mappings[0].equal(natMappingArgs{PoolID: 7, Table: 1, InsideIP: "100.64.0.10", Blocks: mapping.Blocks}) {
		t.Fatalf("mapping dump %+v %v", mappings, err)
	}
	counters, err := c.NatMappingCounters(ctx, []natKey{{1, "100.64.0.10"}, {1, "100.64.0.11"}, {2, "100.64.0.12"}})
	if err != nil || len(counters) != 2 || counters[2].ActiveSessions != 7 ||
		counters[0] != (natMappingCounters{ActiveSessions: 3, PortsInUse: 5, In2outPackets: 100, Out2inPackets: 90, PortExhaustionDrops: 2, SessionLimitDrops: 1}) {
		t.Fatalf("counters %+v %v", counters, err)
	}
	// The request names each mapping by its table and inside address.
	if len(counterRequest) == 0 {
		t.Fatal("no counters request was sent")
	}
	if req, ok := counterRequest[0].(*cgnat.CgnatMappingCountersDump); !ok || len(req.Mappings) != 3 ||
		req.Mappings[2].VrfID != 2 || req.Mappings[2].InsideAddress.String() != "100.64.0.12" {
		t.Fatalf("counters request %+v", counterRequest[0])
	}
	caps, err := queryNatCapabilities(ctx, conn)
	if err != nil || *caps != (NatCapabilities{APIVersion: 1 << 16, CpCentric: true, MaxPools: 64, MaxMappings: 1 << 20,
		FilteringEif: true, FilteringAdf: true, Replace: true, ExhaustedEvent: true}) {
		t.Fatalf("capabilities %+v %v", caps, err)
	}
	if _, err := queryNatCapabilities(ctx, &fakeConn{}); err == nil || !strings.Contains(err.Error(), "no api version") {
		t.Fatalf("versionless: %v", err)
	}
}

// The ports-exhausted watch (ADR 0062): registers after the watch is
// open, decodes the event into the driver's own type, drops other
// messages, closes with the watch and is refused when either half
// fails.
func TestWatchNatEvents(t *testing.T) {
	ctx := context.Background()
	if _, err := newGovppClient(&fakeConn{}).WatchNatEvents(ctx); err == nil || !strings.Contains(err.Error(), "cgnat_ports_exhausted_event") {
		t.Fatalf("watch refused: %v", err)
	}
	w := &fakeWatcher{events: make(chan api.Message, 4)}
	if _, err := newGovppClient(&fakeConn{watcher: w, invokeErr: errVPP}).WatchNatEvents(ctx); err == nil || !strings.Contains(err.Error(), "want_cgnat_events") || !w.closed {
		t.Fatalf("registration refused: %v, watcher closed %v", err, w.closed)
	}
	w = &fakeWatcher{events: make(chan api.Message, 4)}
	conn := &fakeConn{watcher: w}
	out, err := newGovppClient(conn).WatchNatEvents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if reg, ok := conn.requests[0].(*cgnat.WantCgnatEvents); !ok || !reg.EnableDisable || reg.PID == 0 {
		t.Fatalf("registration %v", conn.requests)
	}
	w.events <- &cgnat.CgnatMappingDetails{}
	w.events <- &cgnat.CgnatPortsExhaustedEvent{PoolID: 7, VrfID: 1, InsideAddress: ip_types.IP4Address{100, 64, 0, 10}}
	close(w.events)
	ev, ok := <-out
	if !ok || ev != (natEvent{PoolID: 7, Table: 1, InsideIP: "100.64.0.10"}) {
		t.Fatalf("event %+v %v", ev, ok)
	}
	if _, ok := <-out; ok {
		t.Fatal("channel open after the watch closed")
	}
}

// The port tree's wire form (ADR 0060 point 5): the groups' ranges in
// the fixed array with their count, back from the dump as the same
// args so an adopted tree compares equal to its entity, a count past
// the array clamped both ways.
func TestGovppClientPortTrees(t *testing.T) {
	ctx := context.Background()
	tree := portTreeArgs{RateKbps: 8000, BurstBytes: 16000, Groups: []svlanGroupArgs{
		{RateKbps: 6000, BurstBytes: 16000, Weight: 2, Ranges: []vlanRange{{100, 100}, {110, 119}}},
		{Weight: 1, Ranges: []vlanRange{{200, 200}}}}}
	conn := &fakeConn{}
	if err := newGovppClient(conn).QosPortSet(ctx, 1, tree); err != nil || len(conn.requests) != 1 {
		t.Fatalf("set: %v %d", err, len(conn.requests))
	}
	if err := newGovppClient(conn).QosPortDel(ctx, 1); err != nil || len(conn.requests) != 2 {
		t.Fatalf("del: %v %d", err, len(conn.requests))
	}
	req := conn.requests[0].(*bng_qos.BngQosPortSet)
	if req.SwIfIndex != 1 || req.RateKbps != 8000 || len(req.Groups) != 2 || req.Groups[0].NRanges != 2 || req.Groups[0].Ranges[1] != (bng_qos_types.BngQosVlanRange{Low: 110, High: 119}) || req.Groups[1].Weight != 1 {
		t.Fatalf("request %+v", req)
	}
	details := &bng_qos.BngQosPortDetails{SwIfIndex: 1, OwnerThread: 1, RateKbps: 8000, BurstBytes: 16000, Attached: 3,
		Groups: []bng_qos.BngQosSvlanGroupDetails{{Config: req.Groups[0], Attached: 2}, {Config: req.Groups[1], Attached: 1}}}
	got, err := newGovppClient(&fakeConn{stream: fakeStream{msgs: []api.Message{details}}}).QosPortDump(ctx)
	if err != nil || len(got) != 1 || got[0].SwIfIndex != 1 || !got[0].Tree.equal(tree) {
		t.Fatalf("dump: %+v %v", got, err)
	}
	many := svlanGroupArgs{Weight: 1}
	for v := uint16(1); v <= 17; v++ {
		many.Ranges = append(many.Ranges, vlanRange{v, v})
	}
	wire := svlanGroupAPI(many)
	if wire.NRanges != 17 || wire.Ranges[15] != (bng_qos_types.BngQosVlanRange{Low: 16, High: 16}) {
		t.Fatalf("wire %+v", wire)
	}
	if back := svlanGroupOf(wire); len(back.Ranges) != 16 {
		t.Fatalf("back %+v", back)
	}
}

func TestGovppClientDumpsFailAtOpenAndAtReceive(t *testing.T) {
	for stage, conn := range map[string]*fakeConn{
		"open":    {streamErr: errVPP},
		"receive": {stream: fakeStream{recvErr: errVPP}},
	} {
		for name, call := range dumps(newGovppClient(conn)) {
			err := call()
			want := strings.Fields(name)[0]
			if err == nil || !errors.Is(err, errVPP) || !strings.Contains(err.Error(), want) {
				t.Errorf("%s at %s: err = %v", name, stage, err)
			}
		}
	}
}

// Details decode into the driver's own types: NUL padding stripped,
// handles widened, the first MTU slot, punts filtered to the asked
// interface, the plugins' sessions by their own identities.
func TestGovppClientDecodesDumpDetails(t *testing.T) {
	ctx := context.Background()
	mac := ethernet_types.MacAddress{2, 0, 0, 0, 0, 1}
	addr, _ := ip_types.ParseAddressWithPrefix("10.1.1.1/24")
	gw, _ := ip_types.ParseAddress("10.1.1.1")

	stream := func(msgs ...api.Message) *govppClient {
		return newGovppClient(&fakeConn{stream: fakeStream{msgs: msgs}})
	}

	ifs, err := stream(&interfaces.SwInterfaceDetails{
		SwIfIndex: 5, SupSwIfIndex: 1, L2Address: mac, Flags: interface_types.IF_STATUS_API_FLAG_ADMIN_UP,
		InterfaceName: "host-eth1.100\x00\x00", Tag: "osvbng:attachment_circuit:ac-1\x00", Mtu: []uint32{1500, 0, 0, 0},
		SubID: 100<<12 | 200, SubNumberOfTags: 2, SubOuterVlanID: 100, SubInnerVlanID: 200,
	}).DumpInterfaces(ctx)
	if err != nil || len(ifs) != 1 {
		t.Fatalf("DumpInterfaces = %v, %v", ifs, err)
	}
	if d := ifs[0]; d.Index != 5 || d.Sup != 1 || d.Name != "host-eth1.100" || d.Tag != "osvbng:attachment_circuit:ac-1" ||
		!d.AdminUp || d.MAC.String() != "02:00:00:00:00:01" || d.MTU != 1500 || d.Outer != 100 || d.Inner != 200 || d.NTags != 2 {
		t.Fatalf("interface detail %+v", d)
	}

	mplsIfs, err := stream(&mpls.MplsInterfaceDetails{SwIfIndex: 7}, &mpls.MplsInterfaceDetails{SwIfIndex: 9}).MplsInterfaceDump(ctx)
	if err != nil || len(mplsIfs) != 2 || mplsIfs[0] != 7 || mplsIfs[1] != 9 {
		t.Fatalf("MplsInterfaceDump = %v, %v", mplsIfs, err)
	}
	if err := stream().SetMplsEnable(ctx, 7, true); err != nil {
		t.Fatalf("SetMplsEnable: %v", err)
	}
	if err := stream().MplsTableAdd(ctx); err != nil {
		t.Fatalf("MplsTableAdd: %v", err)
	}
	mplsTables, err := stream(&mpls.MplsTableDetails{MtTable: mpls.MplsTable{MtTableID: 0, MtName: "osvbng:mpls"}}).MplsTableDump(ctx)
	if err != nil || len(mplsTables) != 1 || mplsTables[0] != 0 {
		t.Fatalf("MplsTableDump = %v, %v", mplsTables, err)
	}

	tables, err := stream(&ip.IPTableDetails{Table: ip.IPTable{TableID: 7, IsIP6: true, Name: "osvbng:vrf:vrf-1\x00"}}).DumpTables(ctx)
	if err != nil || len(tables) != 1 || tables[0].ID != 7 || !tables[0].IP6 || tables[0].Name != "osvbng:vrf:vrf-1" {
		t.Fatalf("DumpTables = %+v, %v", tables, err)
	}

	// The address dump opens once per family and the script replays
	// for each, so one detail arrives twice.
	addrs, err := stream(&ip.IPAddressDetails{SwIfIndex: 3, Prefix: addr}).DumpAddresses(ctx, 3)
	if err != nil || len(addrs) != 2 || addrs[0] != "10.1.1.1/24" {
		t.Fatalf("DumpAddresses = %v, %v", addrs, err)
	}

	pairs, err := stream(&ip.IPUnnumberedDetails{SwIfIndex: 5, IPSwIfIndex: 3}).DumpUnnumbered(ctx)
	if err != nil || len(pairs) != 1 || pairs[0] != [2]uint32{5, 3} {
		t.Fatalf("DumpUnnumbered = %v, %v", pairs, err)
	}

	punts, err := stream(
		&bngpunt.BngPuntRegistrationDetails{SwIfIndex: 5, Protocol: 0},
		&bngpunt.BngPuntRegistrationDetails{SwIfIndex: 6, Protocol: 1},
	).DumpPuntRegistrations(ctx, 5)
	if err != nil || len(punts) != 1 || punts[0] != 0 {
		t.Fatalf("DumpPuntRegistrations = %v, %v", punts, err)
	}

	groups, err := stream(&bng_srg.BngSrgDetails{Name: "g\x00\x00", VirtualMac: mac, IsActive: true}).SrgDump(ctx)
	if err != nil || len(groups) != 1 || groups[0].name != "g" || !groups[0].active || groups[0].vmac.String() != "02:00:00:00:00:01" {
		t.Fatalf("SrgDump = %+v, %v", groups, err)
	}
	members, err := stream(&bng_srg.BngSrgMemberDetails{Name: "g", SwIfIndex: 5}).SrgMembers(ctx, "g")
	if err != nil || len(members) != 1 || members[0] != 5 {
		t.Fatalf("SrgMembers = %v, %v", members, err)
	}
	gws, err := stream(&bng_srg.BngSrgGatewayDetails{Name: "g", Address: gw}).SrgGateways(ctx, "g")
	if err != nil || len(gws) != 1 || gws[0] != "10.1.1.1" {
		t.Fatalf("SrgGateways = %v, %v", gws, err)
	}
	locals, err := stream(&bng_srg.BngSrgLocalAddressDetails{Name: "g", TableID: 7, Address: gw}).SrgLocalAddresses(ctx, "g")
	if err != nil || len(locals) != 1 || locals[0] != (srgLocal{table: 7, address: "10.1.1.1"}) {
		t.Fatalf("SrgLocalAddresses = %v, %v", locals, err)
	}

	sessions, err := stream(&bng_pppoe.BngPppoeSessionDetails{
		SessionIndex: 3, SessionID: 42, ClientMac: mac, LocalMac: ethernet_types.MacAddress{2, 0xfe, 0, 0, 0, 1},
		EncapSwIfIndex: 5, OuterVlan: 100, InnerVlan: 200, OuterTpid: 0x8100, ClientIP4: ip_types.IP4Address{10, 1, 1, 10},
		VrfID: 7, PppMtu: 1492, EchoEnabled: true, EchoInterval: 30, EchoMaxMissed: 3, TxMagic: 7, RxMagic: 9,
	}).PppoeSessionDump(ctx)
	want := pppoeDetail{SessionID: 42, ClientMAC: "02:00:00:00:00:01", LocalMAC: "02:fe:00:00:00:01",
		EncapSwIfIndex: 5, Outer: 100, Inner: 200, TPID: 0x8100, IPv4: "10.1.1.10", TableID: 7, MTU: 1492,
		Echo: pppoeEcho{Enabled: true, Interval: 30, MaxMissed: 3, TxMagic: 7, RxMagic: 9}}
	if err != nil || len(sessions) != 1 || sessions[0].pppoeDetail != want || sessions[0].Index != 3 {
		t.Fatalf("PppoeSessionDump = %+v, %v", sessions, err)
	}
	// The sessions' counters are the dump that names their indexes
	// (ADR 0097), answered by index; an index the plugin holds no
	// session at is absent.
	stats, err := stream(&bng_pppoe.BngPppoeSessionDetails{SessionIndex: 3, SessionID: 42, ClientMac: mac, RxPackets: 10, RxBytes: 1000, TxPackets: 20, TxBytes: 2000}).PppoeSessionCounters(ctx, []uint32{3, 4})
	if err != nil || len(stats) != 1 || stats[3] != (pppoeCounters{SessionID: 42, ClientMAC: "02:00:00:00:00:01", RxPackets: 10, RxBytes: 1000, TxPackets: 20, TxBytes: 2000}) {
		t.Fatalf("PppoeSessionCounters = %+v, %v", stats, err)
	}
	// The show's row is the three together, the echo state from api 1.3.
	shown, err := stream(&bng_pppoe.BngPppoeSessionDetails{
		SessionID: 42, ClientMac: mac, LocalMac: ethernet_types.MacAddress{2, 0xfe, 0, 0, 0, 1}, EncapSwIfIndex: 5,
		ClientIP4: ip_types.IP4Address{10, 1, 1, 10}, PppMtu: 1492, RxPackets: 10, RxBytes: 1000,
		EchoEnabled: true, EchoInterval: 30, EchoMaxMissed: 3, EchoMissed: 2, EchoTimedOut: true, EchoSent: 40, EchoTimeoutsReported: 1,
	}).PppoeSessionsShow(ctx)
	if err != nil || len(shown) != 1 || shown[0].IPv4 != "10.1.1.10" || shown[0].Echo.Interval != 30 || shown[0].Counters.RxBytes != 1000 ||
		shown[0].EchoState != (pppoeEchoState{Missed: 2, TimedOut: true, Sent: 40, TimeoutsReported: 1}) {
		t.Fatalf("PppoeSessionsShow = %+v, %v", shown, err)
	}
	pgroups, err := stream(&bng_pppoe.BngPppoeGroupDetails{Group: "srg-1", Backup: true, Sessions: 2}, &bng_pppoe.BngPppoeGroupDetails{Group: "srg-2"}).PppoeGroupDump(ctx)
	if err != nil || len(pgroups) != 2 || pgroups[0] != (pppoeGroup{Name: "srg-1", Backup: true, Sessions: 2}) || pgroups[1] != (pppoeGroup{Name: "srg-2"}) {
		t.Fatalf("PppoeGroupDump = %v, %v", pgroups, err)
	}

	ipoeDetails := &bng_ipoe.BngIpoeSessionDetails{
		SessionIndex: 2, ClientMac: mac, LocalMac: ethernet_types.MacAddress{2, 0xfe, 0, 0, 0, 1},
		EncapSwIfIndex: 5, OuterVlan: 100, InnerVlan: 200, OuterTpid: 0x8100, ClientIP4: ip_types.IP4Address{10, 1, 1, 10},
		VrfID: 7, RxPackets: 10, RxBytes: 1000, TxPackets: 20, TxBytes: 2000,
	}
	ipoeSessions, err := stream(ipoeDetails).IpoeSessionDump(ctx)
	wantIpoe := ipoeDetail{ClientMAC: "02:00:00:00:00:01", LocalMAC: "02:fe:00:00:00:01",
		EncapSwIfIndex: 5, Outer: 100, Inner: 200, TPID: 0x8100, IPv4: "10.1.1.10", TableID: 7}
	if err != nil || len(ipoeSessions) != 1 || ipoeSessions[0] != (ipoeHeld{ipoeDetail: wantIpoe, Index: 2}) {
		t.Fatalf("IpoeSessionDump = %+v, %v", ipoeSessions, err)
	}
	ipoeStats, err := stream(ipoeDetails).IpoeSessionCounters(ctx, []uint32{2, 9})
	if err != nil || len(ipoeStats) != 1 || ipoeStats[2] != (ipoeCounters{ipoeKey: ipoeKey{SwIfIndex: 5, IPv4: "10.1.1.10"}, RxPackets: 10, RxBytes: 1000, TxPackets: 20, TxBytes: 2000}) {
		t.Fatalf("IpoeSessionCounters = %+v, %v", ipoeStats, err)
	}
	filtered, err := stream(&bng_ipoe.BngIpoeInterfaceDetails{SwIfIndex: 5}, &bng_ipoe.BngIpoeInterfaceDetails{SwIfIndex: 6}).IpoeInterfaceDump(ctx)
	if err != nil || len(filtered) != 2 || filtered[0] != 5 || filtered[1] != 6 {
		t.Fatalf("IpoeInterfaceDump = %v, %v", filtered, err)
	}

	// InterfaceMAC reads one interface's L2 address out of a filtered
	// dump, and a dump without it is a refusal, never an empty MAC.
	got, err := stream(&interfaces.SwInterfaceDetails{SwIfIndex: 1, L2Address: mac}).InterfaceMAC(ctx, 1)
	if err != nil || got.String() != "02:00:00:00:00:01" {
		t.Fatalf("InterfaceMAC = %v, %v", got, err)
	}
	if _, err := stream(&interfaces.SwInterfaceDetails{SwIfIndex: 2, L2Address: mac}).InterfaceMAC(ctx, 1); err == nil || !strings.Contains(err.Error(), "no interface 1") {
		t.Fatalf("InterfaceMAC of an absent interface: %v", err)
	}
}

// bng_pppoe's query answers its version and the offload; a VPP whose
// plugin is absent errors (govpp has no such message), and an answer
// with no version is treated the same way.
func TestQueryPppoeCapabilities(t *testing.T) {
	ctx := context.Background()
	if _, err := queryPppoeCapabilities(ctx, &fakeConn{}); err == nil || !strings.Contains(err.Error(), "no api version") {
		t.Fatalf("zero answer: %v", err)
	}
	caps, err := queryPppoeCapabilities(ctx, &fakeConn{reply: func(_, reply api.Message) {
		r := reply.(*bng_pppoe.BngPppoeCapabilitiesGetReply)
		r.APIVersion, r.LcpEchoOffload, r.IPv4, r.MaxSessions = 1<<16, true, true, 65536
	}})
	if err != nil || *caps != (PppoeCapabilities{APIVersion: 1 << 16, LcpEchoOffload: true, IPv4: true, MaxSessions: 65536}) {
		t.Fatalf("capabilities = %+v, %v", caps, err)
	}
}

// bng_ipoe's query the same way (ADR 0036 point 6).
func TestQueryIpoeCapabilities(t *testing.T) {
	ctx := context.Background()
	if _, err := queryIpoeCapabilities(ctx, &fakeConn{}); err == nil || !strings.Contains(err.Error(), "no api version") {
		t.Fatalf("zero answer: %v", err)
	}
	caps, err := queryIpoeCapabilities(ctx, &fakeConn{reply: func(_, reply api.Message) {
		r := reply.(*bng_ipoe.BngIpoeCapabilitiesGetReply)
		r.APIVersion, r.IPv4, r.AntiSpoof, r.MaxSessions = 1<<16, true, true, 65536
	}})
	if err != nil || *caps != (IpoeCapabilities{APIVersion: 1 << 16, IPv4: true, AntiSpoof: true, MaxSessions: 65536}) {
		t.Fatalf("capabilities = %+v, %v", caps, err)
	}
}

// The keepalive watch registers after the watch is open, hands over
// the plugin's events typed and drops anything else, closes with the
// watch, and is refused when either half fails.
func TestWatchPppoeKeepalives(t *testing.T) {
	ctx := context.Background()
	if _, err := newGovppClient(&fakeConn{}).WatchPppoeKeepalives(ctx); err == nil || !strings.Contains(err.Error(), "bng_pppoe_keepalive_event") {
		t.Fatalf("watch refused: %v", err)
	}
	w := &fakeWatcher{events: make(chan api.Message, 4)}
	if _, err := newGovppClient(&fakeConn{watcher: w, invokeErr: errVPP}).WatchPppoeKeepalives(ctx); err == nil || !strings.Contains(err.Error(), "want_bng_pppoe_keepalive_events") || !w.closed {
		t.Fatalf("registration refused: %v, watcher closed %v", err, w.closed)
	}
	w = &fakeWatcher{events: make(chan api.Message, 4)}
	conn := &fakeConn{watcher: w}
	out, err := newGovppClient(conn).WatchPppoeKeepalives(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if reg, ok := conn.requests[0].(*bng_pppoe.WantBngPppoeKeepaliveEvents); !ok || !reg.EnableDisable || reg.PID == 0 {
		t.Fatalf("registration %v", conn.requests)
	}
	w.events <- &bng_pppoe.BngPppoeSessionDetails{}
	w.events <- &bng_pppoe.BngPppoeKeepaliveEvent{SessionID: 42, ClientMac: ethernet_types.MacAddress{2, 0, 0, 0, 0, 7}, EncapSwIfIndex: 5, Missed: 3}
	close(w.events)
	ev, ok := <-out
	if !ok || ev != (pppoeKeepalive{SessionID: 42, ClientMAC: "02:00:00:00:00:07", EncapSwIfIndex: 5, Missed: 3}) {
		t.Fatalf("event %+v %v", ev, ok)
	}
	if _, ok := <-out; ok {
		t.Fatal("channel open after the watch closed")
	}
}

// DPP-18: the interface watch registers after the watch is open, and
// answers each event with the interface's link as dumped, never the
// event's own bits (an admin-up event carries no link bit); a deleted
// interface, one the dump no longer has, a dump that fails and any
// other message are dropped; it closes with the watch and is refused
// when either half fails.
func TestWatchInterfaceEvents(t *testing.T) {
	ctx := context.Background()
	if _, err := newGovppClient(&fakeConn{}).WatchInterfaceEvents(ctx); err == nil || !strings.Contains(err.Error(), "sw_interface_event") {
		t.Fatalf("watch refused: %v", err)
	}
	w := &fakeWatcher{events: make(chan api.Message, 8)}
	if _, err := newGovppClient(&fakeConn{watcher: w, invokeErr: errVPP}).WatchInterfaceEvents(ctx); err == nil || !strings.Contains(err.Error(), "want_interface_events") || !w.closed {
		t.Fatalf("registration refused: %v, watcher closed %v", err, w.closed)
	}
	w = &fakeWatcher{events: make(chan api.Message, 8)}
	conn := &fakeConn{watcher: w, streams: []fakeStream{
		{msgs: []api.Message{&interfaces.SwInterfaceDetails{SwIfIndex: 1,
			Flags: interface_types.IF_STATUS_API_FLAG_ADMIN_UP | interface_types.IF_STATUS_API_FLAG_LINK_UP}}},
		{msgs: []api.Message{&interfaces.SwInterfaceDetails{SwIfIndex: 9}}},
		{recvErr: errVPP},
		{msgs: []api.Message{&interfaces.SwInterfaceDetails{SwIfIndex: 1, Flags: interface_types.IF_STATUS_API_FLAG_ADMIN_UP}}},
	}}
	out, err := newGovppClient(conn).WatchInterfaceEvents(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if reg, ok := conn.requests[0].(*interfaces.WantInterfaceEvents); !ok || reg.EnableDisable != 1 || reg.PID == 0 {
		t.Fatalf("registration %v", conn.requests)
	}
	w.events <- &interfaces.SwInterfaceDetails{}
	w.events <- &interfaces.SwInterfaceEvent{SwIfIndex: 2, Deleted: true}
	w.events <- &interfaces.SwInterfaceEvent{SwIfIndex: 1, Flags: interface_types.IF_STATUS_API_FLAG_ADMIN_UP}
	w.events <- &interfaces.SwInterfaceEvent{SwIfIndex: 1}
	w.events <- &interfaces.SwInterfaceEvent{SwIfIndex: 1}
	w.events <- &interfaces.SwInterfaceEvent{SwIfIndex: 1, Flags: interface_types.IF_STATUS_API_FLAG_LINK_UP}
	close(w.events)
	if ev := <-out; ev != (ifEvent{SwIfIndex: 1, LinkUp: true}) {
		t.Fatalf("an admin-up event with the link up dumped: %+v", ev)
	}
	if ev := <-out; ev != (ifEvent{SwIfIndex: 1, LinkUp: false}) {
		t.Fatalf("a link-up event with the link down dumped: %+v", ev)
	}
	if _, ok := <-out; ok {
		t.Fatal("channel open after the watch closed")
	}
	if _, err := newGovppClient(&fakeConn{streamErr: errVPP}).interfaceLinkUp(ctx, 1); err == nil {
		t.Fatal("a dump that cannot open read a link")
	}
	ok := newGovppClient(&fakeConn{})
	if err := ok.SetHwMTU(ctx, 1, 1600); err != nil {
		t.Fatal(err)
	}
	if err := ok.SetInterfaceName(ctx, 1, "access0"); err != nil {
		t.Fatal(err)
	}
}

// The capability query refuses a VPP that cannot answer, a plugin
// built against another shm protocol, and a plugin that is not ready.
func TestQueryCapabilitiesRefusals(t *testing.T) {
	ctx := context.Background()
	if _, err := queryCapabilities(ctx, &fakeConn{invokeErr: errVPP}); err == nil || !strings.Contains(err.Error(), "bng_punt_capabilities_get") {
		t.Fatalf("unanswered query: %v", err)
	}
	answer := func(version uint32, ready bool) *fakeConn {
		return &fakeConn{reply: func(_, reply api.Message) {
			if r, ok := reply.(*bngpunt.BngPuntCapabilitiesGetReply); ok {
				r.ShmVersion, r.Ready, r.ShmPath, r.EventSocket = version, ready, "/dev/shm/x\x00", "/run/x.evt\x00"
			}
		}}
	}
	if _, err := queryCapabilities(ctx, answer(shmVersion+1, true)); err == nil || !strings.Contains(err.Error(), "built apart") {
		t.Fatalf("version mismatch: %v", err)
	}
	if _, err := queryCapabilities(ctx, answer(shmVersion, false)); err == nil || !strings.Contains(err.Error(), "not ready") {
		t.Fatalf("not ready: %v", err)
	}
	caps, err := queryCapabilities(ctx, answer(shmVersion, true))
	if err != nil || caps.ShmPath != "/dev/shm/x" || caps.EventSocket != "/run/x.evt" {
		t.Fatalf("capabilities = %+v, %v", caps, err)
	}
}
