// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"

	"go.fd.io/govpp/api"

	afpacket "github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/af_packet"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_ipoe"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_l2gw"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_l2tp"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_pppoe"
	bngpunt "github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_punt"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_qos"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_srg"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bond"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/cgnat"
	interfaces "github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/interface"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/interface_types"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/ip"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/ip_types"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/lacp"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/lcp"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/mpls"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/vlib"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/vxlan"
)

// apiClient is the slice of VPP's binary API the entity layer uses.
// Reconcile logic is written against this, not against govpp, so its
// tests run without a VPP and record exactly which programming calls a
// desired-state change produces.
type apiClient interface {
	CreateSubif(ctx context.Context, parent uint32, subID uint32,
		flags interface_types.SubIfFlags, outer, inner uint16) (uint32, error)
	DeleteSubif(ctx context.Context, swIfIndex uint32) error
	// SetInterfaceSTagType gives a port the type of the outer tag its
	// dot1ad sub-interfaces have, 0x88a8 until told (ADR 0133).
	SetInterfaceSTagType(ctx context.Context, swIfIndex uint32, tpid uint16) error
	SetInterfaceUp(ctx context.Context, swIfIndex uint32, up bool) error
	PuntEnableDisable(ctx context.Context, swIfIndex uint32, protocol uint8,
		enable bool) error
	// PuntPolicerConfigure sets one protocol's node-wide punt rate and
	// burst; a negative rate restores the plugin's default.
	PuntPolicerConfigure(ctx context.Context, protocol uint8, rate float64, burst uint32) error

	IPTableAddDel(ctx context.Context, tableID uint32, isIP6 bool, name string,
		isAdd bool) error
	SetInterfaceTable(ctx context.Context, swIfIndex uint32, isIP6 bool,
		tableID uint32) error
	// CreateLoopback makes a loopback with the address, or with one of
	// VPP's choosing when mac is nil.
	CreateLoopback(ctx context.Context, mac net.HardwareAddr) (uint32, error)
	DeleteLoopback(ctx context.Context, swIfIndex uint32) error
	AddDelAddress(ctx context.Context, swIfIndex uint32, cidr string,
		isAdd bool) error
	DelAllAddresses(ctx context.Context, swIfIndex uint32) error
	SetMTU(ctx context.Context, swIfIndex uint32, mtu uint32) error
	// The DPDK port's device side (dpdk.go): its hardware MTU
	// (rte_eth_dev_set_mtu through the dpdk plugin), its name, and
	// VPP's interface events, where its link changes arrive.
	SetHwMTU(ctx context.Context, swIfIndex uint32, mtu uint32) error
	SetInterfaceName(ctx context.Context, swIfIndex uint32, name string) error
	WatchInterfaceEvents(ctx context.Context) (<-chan ifEvent, error)
	CreateHostInterface(ctx context.Context, hostIfName string, mac net.HardwareAddr, rxQueues uint16) (uint32, error)
	InterfaceMAC(ctx context.Context, swIfIndex uint32) (net.HardwareAddr, error)
	// A port carried by several devices (client_bond.go, ADR 0111).
	CreateBond(ctx context.Context, s aggSettings, mac net.HardwareAddr) (uint32, error)
	AddBondMember(ctx context.Context, bondIdx, member uint32, passive, longTimeout bool) error
	DumpBondMembers(ctx context.Context, bondIdx uint32) (map[string]uint32, error)
	DumpLACP(ctx context.Context) ([]lacpMember, error)
	SetUnnumbered(ctx context.Context, numbered, borrower uint32, isAdd bool) error
	SetInterfaceTag(ctx context.Context, swIfIndex uint32, tag string) error

	// The counters of the sessions named, from their plugin (TR-459
	// 4.5.46), by the indexes the plugin gave them at their adds: a
	// read costs those sessions and one call, never a dump of every
	// session and never a call per session (ADR 0097). An index the
	// plugin holds no session at is absent from the answer.
	PppoeSessionCounters(ctx context.Context, indexes []uint32) (map[uint32]pppoeCounters, error)
	IpoeSessionCounters(ctx context.Context, indexes []uint32) (map[uint32]ipoeCounters, error)
	// The pppoe shows (ADR 0044 point 5): every session with its echo
	// state and counters, and the backup gate's interfaces.
	PppoeSessionsShow(ctx context.Context) ([]pppoeShown, error)
	PppoeGroupDump(ctx context.Context) ([]pppoeGroup, error)

	// bng_ipoe (ADR 0036): a session by its circuit and address, the
	// anti-spoof filter per circuit, and the dumps for adoption.
	IpoeSessionAdd(ctx context.Context, s *ipoeDetail) (uint32, error)
	IpoeSessionDel(ctx context.Context, k ipoeKey) error
	IpoeInterfaceEnableDisable(ctx context.Context, swIfIndex uint32, enable bool) error
	IpoeInterfaceDump(ctx context.Context) ([]uint32, error)
	IpoeSessionDump(ctx context.Context) ([]ipoeHeld, error)
	// bng_ipoe 1.10 (ADR 0109): the gate of a group's BFD sessions, the
	// groups it holds backup, and the BFD state events.
	IpoeSetGroupBackup(ctx context.Context, group string, backup bool) error
	IpoeGroupDump(ctx context.Context) ([]string, error)
	WatchIpoeBfd(ctx context.Context) (<-chan ipoeBfdEvent, error)

	// bng_qos's own binapi (ADR 0060 point 5): a port's tree, set in
	// place or removed, and the dump for adoption. The policers and the
	// schedulers ride the session plugins' adds above.
	QosPortSet(ctx context.Context, swIfIndex uint32, t portTreeArgs) error
	QosPortDel(ctx context.Context, swIfIndex uint32) error
	QosPortDump(ctx context.Context) ([]portTreeDetail, error)

	// bng_srg (ADR 0028, TR-459 4.4): the group is named by its
	// contract id inside the plugin too, so a dump reads like the
	// entity. Interface indices are resolved here and never leave.
	SrgAddDel(ctx context.Context, name string, virtualMAC net.HardwareAddr,
		swIfIndices []uint32, isAdd bool) error
	SrgSetState(ctx context.Context, name string, active bool) error
	SrgGatewayAddDel(ctx context.Context, name, address string, isAdd bool) error
	SrgAnnounce(ctx context.Context, name string, entries []srgAnnounceEntry) error
	// Read side for adoption (ADR 0022): the groups VPP holds with
	// their members and gateways, so a restarted agent claims them
	// exactly instead of recreating them.
	SrgDump(ctx context.Context) ([]srgDetail, error)
	SrgMembers(ctx context.Context, name string) ([]uint32, error)
	SrgGateways(ctx context.Context, name string) ([]string, error)
	// A group's local addresses (bng_srg 1.6; ADR 0069 point 2): one
	// idempotent call per address, and the dump adoption reads.
	SrgLocalAddressAddDel(ctx context.Context, name string, local srgLocal, isAdd bool) error
	SrgLocalAddresses(ctx context.Context, name string) ([]srgLocal, error)
	// bng_srg's ND half (ADR 0041): the ND node per circuit, the RA
	// parameters of a circuit or of a PPP link on it (the amendment's
	// point 1), the listeners the RA sender counts, and the dump for
	// adoption.
	SrgNdEnableDisable(ctx context.Context, swIfIndex uint32, enable bool) error
	SrgRaConfig(ctx context.Context, t raTarget, ra *raParams, isAdd bool) error
	SrgRaListenerAddDel(ctx context.Context, l raListener, isAdd bool) error
	WatchSrgUnreachable(ctx context.Context) (<-chan srgUnreachable, error)
	SrgNdDump(ctx context.Context) ([]ndDetail, error)

	// bng_pppoe (ADR 0034): a session by its wire identity, the per
	// port backup gate, the dump for adoption and the keepalive events.
	// The add returns the plugin's index of the session, which a LAC
	// session's bridge names (bng_l2tp_bridge_add) and nothing else
	// reads.
	PppoeSessionAdd(ctx context.Context, s *pppoeDetail) (uint32, error)
	PppoeSessionDel(ctx context.Context, sessionID uint16, clientMAC string) error
	PppoeSetGroupBackup(ctx context.Context, group string, backup bool) error
	// PppoeGroupAnnounce has an active group's sessions announced
	// again, each with its Echo-Request (bng_pppoe 2.1, ADR 0083).
	PppoeGroupAnnounce(ctx context.Context, group string) error
	PppoeSessionDump(ctx context.Context) ([]pppoeHeld, error)
	WatchPppoeKeepalives(ctx context.Context) (<-chan pppoeKeepalive, error)

	// bng_l2tp (design/l2tp.md, "The driver"; ADR 0079 points 5 and
	// 15): a tunnel, a terminated session, a bridged session and a
	// circuit, each one upsert returning the plugin's index, their
	// deletes, the dumps for adoption, the group gate of the echo
	// offload and the keepalive events. The indices are this VPP's own
	// and never leave the driver (rule 5).
	L2tpTunnelAdd(ctx context.Context, a *l2tpTunnelArgs) (uint32, error)
	L2tpTunnelDel(ctx context.Context, k l2tpTunnelKey) error
	L2tpTunnelDump(ctx context.Context) (map[uint32]l2tpTunnelArgs, error)
	L2tpSessionAdd(ctx context.Context, a *l2tpSessionArgs) (uint32, error)
	L2tpBridgeAdd(ctx context.Context, a *l2tpBridgeArgs) (uint32, error)
	L2tpSessionDel(ctx context.Context, k l2tpSessionKey) error
	L2tpSessionDump(ctx context.Context) ([]l2tpHeldSession, error)
	L2tpSessionCounters(ctx context.Context, indexes []uint32) (map[uint32]l2tpCounters, error)
	L2tpCircuitAdd(ctx context.Context, a *l2tpCircuitArgs) (uint32, error)
	L2tpCircuitDel(ctx context.Context, k l2tpCircuitKey) error
	L2tpCircuitDump(ctx context.Context) (map[uint32]l2tpCircuitArgs, error)
	L2tpSetGroupBackup(ctx context.Context, group string, backup bool) error
	L2tpGroupDump(ctx context.Context) ([]string, error)
	WatchL2tpKeepalives(ctx context.Context) (<-chan l2tpKeepalive, error)

	// cgnat (ADR 0062): the pool and the mapping, each one upsert the
	// plugin takes as its new shape in place (rule 12), their deletes,
	// the dumps for adoption and the status report, the per-mapping
	// counters for the stats report, the in2out feature per circuit and
	// the ports-exhausted events. Tables and interface indices are
	// resolved here and never leave.
	NatPoolUpsert(ctx context.Context, a natPoolArgs) error
	NatPoolDel(ctx context.Context, poolID uint32) error
	NatPoolDump(ctx context.Context) ([]natPoolDetail, error)
	NatMappingUpsert(ctx context.Context, a natMappingArgs) error
	NatMappingDel(ctx context.Context, k natKey) error
	NatMappingDump(ctx context.Context) ([]natMappingArgs, error)
	// NatMappingCounters reads the counters of the mappings named in
	// one call (cgnat 1.4), answered by each key's position in keys; a
	// key the plugin holds no mapping for is absent.
	NatMappingCounters(ctx context.Context, keys []natKey) (map[int]natMappingCounters, error)
	// NatInterfaceEnableDisable runs cgnat-in2out on an interface or
	// stops it; dropUnmapped makes a source with no mapping a drop
	// rather than a pass, the routed inside interface's rule.
	NatInterfaceEnableDisable(ctx context.Context, swIfIndex uint32, enable, dropUnmapped bool) error
	NatDestinationsSet(ctx context.Context, poolID uint32, dests []natDestination) error
	WatchNatEvents(ctx context.Context) (<-chan natEvent, error)
	// IP4ShallowReassemblySet states the bound of VPP's shallow virtual
	// reassembly, which cgnat sends fragments through (rfc4787 REQ-14;
	// design/cgnat.md "Fragments"): the reassemblies held per worker and
	// how long an incomplete one waits. Idempotent, once per pool apply
	// so a restarted dataplane carries it again.
	IP4ShallowReassemblySet(ctx context.Context, maxReassemblies, timeoutMs uint32) error

	// linux-cp (ADR 0038 point 7): the kernel mirror of a
	// CoreInterface, and the pairs a live VPP holds for adoption.
	LcpPairAdd(ctx context.Context, swIfIndex uint32, name string) error
	LcpPairDel(ctx context.Context, swIfIndex uint32) error
	LcpPairDump(ctx context.Context) ([]lcpPair, error)
	// The kernel's state read again by linux-cp (osvbng-vpp patch
	// 0011), after a restore.
	LcpKernelResync(ctx context.Context) error

	// The vxlan plugin on osvbng-vpp's patch (ADR 0091 point 1,
	// design/vxlan.md "The UP"): a terminator's tunnel (errTunnelExists
	// when a tunnel holds its key), its delete by the same key (success
	// when VPP holds none), the patch's in-place update of its unicast
	// key, and the dump adoption reads, by the tunnel's index. The index
	// is this VPP's and never leaves the driver (rule 5).
	VxlanTunnelAdd(ctx context.Context, a vxlanArgs) (uint32, error)
	VxlanTunnelDel(ctx context.Context, a vxlanArgs) error
	VxlanTunnelUpdate(ctx context.Context, swIfIndex uint32, a vxlanArgs) error
	VxlanTunnelDump(ctx context.Context) (map[uint32]vxlanArgs, error)

	// bng_l2gw (ADR 0091 point 5, design/l2gw.md "The UP"): an L2GW
	// circuit's arming, a line's add (its new shape when its access
	// tuple is held) and delete by that tuple (absent succeeds), a
	// group's state as the line gate reads it, one line's counters by
	// its access tuple (false for a tuple that names no line).
	L2gwArm(ctx context.Context, a l2gwArmArgs, isAdd bool) error
	L2gwLineAdd(ctx context.Context, a l2gwLineArgs) error
	L2gwLineDel(ctx context.Context, swIfIndex uint32, outer, inner uint16, transparent bool) error
	L2gwGroupSet(ctx context.Context, name string, active bool) error
	L2gwLineCounters(ctx context.Context, k l2gwKey) (l2gwCounters, bool, error)

	// MPLS on a core interface (ADR 0057 point 5): the default MPLS
	// table once per dataplane life, the one enable call per interface
	// change, and the dumps of both for adoption.
	MplsTableAdd(ctx context.Context) error
	MplsTableDump(ctx context.Context) ([]uint32, error)
	SetMplsEnable(ctx context.Context, swIfIndex uint32, enable bool) error
	MplsInterfaceDump(ctx context.Context) ([]uint32, error)

	// The read side, used by adoption only (dump.go). Dumps are never
	// mutations: a test that asserts "nothing was programmed" counts
	// none of these.
	DumpInterfaces(ctx context.Context) ([]ifDetail, error)
	// ShowThreads and RxPlacement hold the workers while VPP answers, so
	// load.go asks for them once in a dataplane life.
	ShowThreads(ctx context.Context) ([]threadDetail, error)
	RxPlacement(ctx context.Context, swIfIndex uint32) ([]rxPlacement, error)
	DumpTables(ctx context.Context) ([]tableDetail, error)
	InterfaceTable(ctx context.Context, swIfIndex uint32) (uint32, error)
	DumpAddresses(ctx context.Context, swIfIndex uint32) ([]string, error)
	DumpUnnumbered(ctx context.Context) ([][2]uint32, error)
	DumpPuntRegistrations(ctx context.Context, swIfIndex uint32) ([]uint8, error)
}

// govppClient is the real implementation over one API connection.
type govppClient struct {
	conn  api.Connection // kept for event watches
	ifc   interfaces.RPCService
	ips   ip.RPCService
	afp   afpacket.RPCService
	punt  bngpunt.RPCService
	srg   bng_srg.RPCService
	pppoe bng_pppoe.RPCService
	ipoe  bng_ipoe.RPCService
	qos   bng_qos.RPCService
	lcp   lcp.RPCService
	mpls  mpls.RPCService
	nat   cgnat.RPCService
	l2tp  bng_l2tp.RPCService
	vxlan vxlan.RPCService
	l2gw  bng_l2gw.RPCService
	bond  bond.RPCService
	lacp  lacp.RPCService
	vlib  vlib.RPCService
}

func newGovppClient(conn api.Connection) *govppClient {
	return &govppClient{
		conn:  conn,
		ifc:   interfaces.NewServiceClient(conn),
		ips:   ip.NewServiceClient(conn),
		afp:   afpacket.NewServiceClient(conn),
		punt:  bngpunt.NewServiceClient(conn),
		srg:   bng_srg.NewServiceClient(conn),
		pppoe: bng_pppoe.NewServiceClient(conn),
		ipoe:  bng_ipoe.NewServiceClient(conn),
		qos:   bng_qos.NewServiceClient(conn),
		lcp:   lcp.NewServiceClient(conn),
		mpls:  mpls.NewServiceClient(conn),
		nat:   cgnat.NewServiceClient(conn),
		l2tp:  bng_l2tp.NewServiceClient(conn),
		vxlan: vxlan.NewServiceClient(conn),
		l2gw:  bng_l2gw.NewServiceClient(conn),
		bond:  bond.NewServiceClient(conn),
		lacp:  lacp.NewServiceClient(conn),
		vlib:  vlib.NewServiceClient(conn),
	}
}

func (c *govppClient) CreateSubif(ctx context.Context, parent, subID uint32,
	flags interface_types.SubIfFlags, outer, inner uint16) (uint32, error) {
	reply, err := c.ifc.CreateSubif(ctx, &interfaces.CreateSubif{
		SwIfIndex:   interface_types.InterfaceIndex(parent),
		SubID:       subID,
		SubIfFlags:  flags,
		OuterVlanID: outer,
		InnerVlanID: inner,
	})
	if err != nil {
		return 0, fmt.Errorf("create_subif: %w", err)
	}
	return uint32(reply.SwIfIndex), nil
}

func (c *govppClient) SetInterfaceSTagType(ctx context.Context, swIfIndex uint32, tpid uint16) error {
	if _, err := c.ifc.SwInterfaceSetSTagType(ctx, &interfaces.SwInterfaceSetSTagType{
		SwIfIndex: interface_types.InterfaceIndex(swIfIndex),
		STagType:  tpid,
	}); err != nil {
		return fmt.Errorf("sw_interface_set_s_tag_type 0x%x: %w", tpid, err)
	}
	return nil
}

func (c *govppClient) DeleteSubif(ctx context.Context, swIfIndex uint32) error {
	if _, err := c.ifc.DeleteSubif(ctx, &interfaces.DeleteSubif{
		SwIfIndex: interface_types.InterfaceIndex(swIfIndex),
	}); err != nil {
		return fmt.Errorf("delete_subif: %w", err)
	}
	return nil
}

func (c *govppClient) SetInterfaceUp(ctx context.Context, swIfIndex uint32, up bool) error {
	var flags interface_types.IfStatusFlags
	if up {
		flags = interface_types.IF_STATUS_API_FLAG_ADMIN_UP
	}
	if _, err := c.ifc.SwInterfaceSetFlags(ctx, &interfaces.SwInterfaceSetFlags{
		SwIfIndex: interface_types.InterfaceIndex(swIfIndex),
		Flags:     flags,
	}); err != nil {
		return fmt.Errorf("sw_interface_set_flags: %w", err)
	}
	return nil
}

func (c *govppClient) PuntEnableDisable(ctx context.Context, swIfIndex uint32,
	protocol uint8, enable bool) error {
	if _, err := c.punt.BngPuntEnableDisable(ctx, &bngpunt.BngPuntEnableDisable{
		SwIfIndex: interface_types.InterfaceIndex(swIfIndex),
		Protocol:  protocol,
		Enable:    enable,
	}); err != nil {
		return fmt.Errorf("bng_punt_enable_disable: %w", err)
	}
	return nil
}

func (c *govppClient) PuntPolicerConfigure(ctx context.Context, protocol uint8, rate float64, burst uint32) error {
	if _, err := c.punt.BngPuntPolicerConfigure(ctx, &bngpunt.BngPuntPolicerConfigure{
		Protocol: protocol,
		Rate:     rate,
		Burst:    burst,
	}); err != nil {
		return fmt.Errorf("bng_punt_policer_configure: %w", err)
	}
	return nil
}

func (c *govppClient) IPTableAddDel(ctx context.Context, tableID uint32,
	isIP6 bool, name string, isAdd bool) error {
	if _, err := c.ips.IPTableAddDel(ctx, &ip.IPTableAddDel{
		IsAdd: isAdd,
		Table: ip.IPTable{TableID: tableID, IsIP6: isIP6, Name: name},
	}); err != nil {
		return fmt.Errorf("ip_table_add_del: %w", err)
	}
	return nil
}

func (c *govppClient) SetInterfaceTable(ctx context.Context, swIfIndex uint32,
	isIP6 bool, tableID uint32) error {
	if _, err := c.ifc.SwInterfaceSetTable(ctx, &interfaces.SwInterfaceSetTable{
		SwIfIndex: interface_types.InterfaceIndex(swIfIndex),
		IsIPv6:    isIP6,
		VrfID:     tableID,
	}); err != nil {
		return fmt.Errorf("sw_interface_set_table: %w", err)
	}
	return nil
}

func (c *govppClient) CreateLoopback(ctx context.Context, mac net.HardwareAddr) (uint32, error) {
	req := &interfaces.CreateLoopback{}
	if len(mac) == len(req.MacAddress) {
		copy(req.MacAddress[:], mac)
	}
	reply, err := c.ifc.CreateLoopback(ctx, req)
	if err != nil {
		return 0, fmt.Errorf("create_loopback: %w", err)
	}
	return uint32(reply.SwIfIndex), nil
}

func (c *govppClient) DeleteLoopback(ctx context.Context, swIfIndex uint32) error {
	if _, err := c.ifc.DeleteLoopback(ctx, &interfaces.DeleteLoopback{
		SwIfIndex: interface_types.InterfaceIndex(swIfIndex),
	}); err != nil {
		return fmt.Errorf("delete_loopback: %w", err)
	}
	return nil
}

func (c *govppClient) AddDelAddress(ctx context.Context, swIfIndex uint32,
	cidr string, isAdd bool) error {
	prefix, err := ip_types.ParseAddressWithPrefix(cidr)
	if err != nil {
		return fmt.Errorf("address %q: %w", cidr, err)
	}
	if _, err := c.ifc.SwInterfaceAddDelAddress(ctx, &interfaces.SwInterfaceAddDelAddress{
		SwIfIndex: interface_types.InterfaceIndex(swIfIndex),
		IsAdd:     isAdd,
		Prefix:    prefix,
	}); err != nil {
		return fmt.Errorf("sw_interface_add_del_address: %w", err)
	}
	return nil
}

// DelAllAddresses strips every address of both families from the
// interface in one call (sw_interface_add_del_address's del_all), for
// the paths that must leave it bare: a VRF move, which VPP refuses on
// an addressed interface, and a teardown (rule 12).
func (c *govppClient) DelAllAddresses(ctx context.Context, swIfIndex uint32) error {
	if _, err := c.ifc.SwInterfaceAddDelAddress(ctx, &interfaces.SwInterfaceAddDelAddress{
		SwIfIndex: interface_types.InterfaceIndex(swIfIndex),
		DelAll:    true,
	}); err != nil {
		return fmt.Errorf("sw_interface_add_del_address del_all: %w", err)
	}
	return nil
}

func (c *govppClient) SetMTU(ctx context.Context, swIfIndex uint32, mtu uint32) error {
	// Slot 0 is the L3 payload MTU; per-protocol slots stay 0 (inherit).
	if _, err := c.ifc.SwInterfaceSetMtu(ctx, &interfaces.SwInterfaceSetMtu{
		SwIfIndex: interface_types.InterfaceIndex(swIfIndex),
		Mtu:       []uint32{mtu, 0, 0, 0},
	}); err != nil {
		return fmt.Errorf("sw_interface_set_mtu: %w", err)
	}
	return nil
}

func (c *govppClient) SetHwMTU(ctx context.Context, swIfIndex uint32, mtu uint32) error {
	if _, err := c.ifc.HwInterfaceSetMtu(ctx, &interfaces.HwInterfaceSetMtu{
		SwIfIndex: interface_types.InterfaceIndex(swIfIndex),
		Mtu:       uint16(mtu),
	}); err != nil {
		return fmt.Errorf("hw_interface_set_mtu: %w", err)
	}
	return nil
}

func (c *govppClient) SetInterfaceName(ctx context.Context, swIfIndex uint32, name string) error {
	if _, err := c.ifc.SwInterfaceSetInterfaceName(ctx, &interfaces.SwInterfaceSetInterfaceName{
		SwIfIndex: interface_types.InterfaceIndex(swIfIndex),
		Name:      name,
	}); err != nil {
		return fmt.Errorf("sw_interface_set_interface_name: %w", err)
	}
	return nil
}

// ifEvent is an interface whose admin or link flag moved, with its
// hardware link as VPP holds it after the move.
type ifEvent struct {
	SwIfIndex uint32
	LinkUp    bool
}

// WatchInterfaceEvents registers for VPP's interface events and hands
// them over until ctx ends; the channel closes with the watch.
// Registration follows the watch so no event is lost between the two.
// An event's flags are the changes VPP coalesced since its last send,
// not the interface's state (interface_api.c send_sw_interface_event:
// an admin-up event carries no link bit), so each is answered with the
// interface's flags as a dump reads them; reading the event's own bit
// reported every port down the moment the CP named it (suite 22).
func (c *govppClient) WatchInterfaceEvents(ctx context.Context) (<-chan ifEvent, error) {
	w, err := c.conn.WatchEvent(ctx, &interfaces.SwInterfaceEvent{})
	if err != nil {
		return nil, fmt.Errorf("sw_interface_event: %w", err)
	}
	if _, err := c.ifc.WantInterfaceEvents(ctx, &interfaces.WantInterfaceEvents{
		EnableDisable: 1, PID: uint32(os.Getpid()),
	}); err != nil {
		w.Close()
		return nil, fmt.Errorf("want_interface_events: %w", err)
	}
	out := make(chan ifEvent, 64)
	go func() {
		defer close(out)
		for m := range w.Events() {
			e, ok := m.(*interfaces.SwInterfaceEvent)
			if !ok || e.Deleted {
				continue
			}
			up, err := c.interfaceLinkUp(ctx, uint32(e.SwIfIndex))
			if err != nil {
				continue // gone since, or the attachment is ending
			}
			out <- ifEvent{SwIfIndex: uint32(e.SwIfIndex), LinkUp: up}
		}
	}()
	return out, nil
}

// interfaceLinkUp reads one interface's hardware link flag.
func (c *govppClient) interfaceLinkUp(ctx context.Context, swIfIndex uint32) (bool, error) {
	stream, err := c.ifc.SwInterfaceDump(ctx, &interfaces.SwInterfaceDump{
		SwIfIndex: interface_types.InterfaceIndex(swIfIndex),
	})
	if err != nil {
		return false, err
	}
	found, up := false, false
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return false, err
		}
		if uint32(d.SwIfIndex) == swIfIndex {
			found, up = true, d.Flags&interface_types.IF_STATUS_API_FLAG_LINK_UP != 0
		}
	}
	if !found {
		return false, fmt.Errorf("no interface %d", swIfIndex)
	}
	return up, nil
}

// CreateHostInterface makes the af_packet interface over a kernel
// interface with the MAC the caller names, which is the kernel
// interface's own (adopt.go createHostPort): VPP's random address
// would be a new one in every VPP life. Several receive queues are a
// kernel fanout group, whose program shares the interface's frames over
// them (osvbng-vpp patch 0022).
func (c *govppClient) CreateHostInterface(ctx context.Context, hostIfName string, mac net.HardwareAddr, rxQueues uint16) (uint32, error) {
	req := &afpacket.AfPacketCreateV3{
		Mode:       afpacket.AF_PACKET_API_MODE_ETHERNET,
		HostIfName: hostIfName,
		// The message's own defaults do not reach a Go struct.
		NumRxQueues: rxQueues,
		NumTxQueues: 1,
	}
	copy(req.HwAddr[:], mac)
	reply, err := c.afp.AfPacketCreateV3(ctx, req)
	if err != nil {
		return 0, fmt.Errorf("af_packet_create_v3 %s: %w", hostIfName, err)
	}
	return uint32(reply.SwIfIndex), nil
}

func (c *govppClient) SetUnnumbered(ctx context.Context, numbered, borrower uint32, isAdd bool) error {
	if _, err := c.ifc.SwInterfaceSetUnnumbered(ctx, &interfaces.SwInterfaceSetUnnumbered{
		SwIfIndex:           interface_types.InterfaceIndex(numbered),
		UnnumberedSwIfIndex: interface_types.InterfaceIndex(borrower),
		IsAdd:               isAdd,
	}); err != nil {
		return fmt.Errorf("sw_interface_set_unnumbered: %w", err)
	}
	return nil
}

// InterfaceMAC reads an interface's L2 address: the driver needs its
// ports' own MACs to build Ethernet headers at inject (the CP is
// L2-ignorant; the UP owns local identity).
func (c *govppClient) InterfaceMAC(ctx context.Context, swIfIndex uint32) (net.HardwareAddr, error) {
	stream, err := c.ifc.SwInterfaceDump(ctx, &interfaces.SwInterfaceDump{
		SwIfIndex: interface_types.InterfaceIndex(swIfIndex),
	})
	if err != nil {
		return nil, fmt.Errorf("sw_interface_dump: %w", err)
	}
	for {
		details, err := stream.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("sw_interface_dump: %w", err)
		}
		if uint32(details.SwIfIndex) == swIfIndex {
			mac := make(net.HardwareAddr, 6)
			copy(mac, details.L2Address[:])
			return mac, nil
		}
	}
	return nil, fmt.Errorf("no interface %d in dump", swIfIndex)
}
