// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/interface_types"
)

// fakeAPI records programming calls so a test asserts exactly what a
// desired-state change does to the dataplane, in order.
type fakeAPI struct {
	calls   []string
	nextIdx uint32
	// reuseIdx has a deleted sub-interface's index given to the next
	// one created, as VPP's interface pool does; freed is that index.
	reuseIdx bool
	freed    []uint32
	// hostMAC is the address the last af_packet port was created with.
	hostMAC      net.HardwareAddr
	hostRxQueues uint16
	failNext     string // substring; the matching call fails once
	// failWith is what the call failNext names fails with, wrapped as
	// the binapi client wraps a plugin's return value; nil is an error
	// of no kind.
	failWith error
	failDump string // the dump that fails, see dump
	// failDumpSkip is how many times failDump still answers first.
	failDumpSkip int

	// The bonds VPP holds, each one's members by name, and the LACP
	// dump's answer (aggregate_test.go).
	bondMembers map[uint32]map[string]uint32
	lacp        []lacpMember

	// The live dataplane as adoption will read it.
	ifs        []ifDetail
	threads    []threadDetail
	placement  map[uint32][]rxPlacement
	tables     []tableDetail
	ifTables   map[uint32]uint32
	addrs      map[uint32][]string
	unnumbered [][2]uint32
	punts      map[uint32][]uint8
	// Sessions bng_ipoe holds, the circuits its filter runs on, and
	// the counters its dump answers.
	ipoeSessions []ipoeDetail
	// The groups bng_ipoe holds backup, for adoption, and its BFD
	// event channel.
	ipoeBackupGroups []string
	bfdEvents        chan ipoeBfdEvent
	ipoeIfs          []uint32
	ipoeCounters     []ipoeCounters
	// bng_ipoe's index of a session, one per circuit and client MAC
	// (what a change in place keeps), and the addresses each index is
	// held under now, which is how a test stages its counters.
	ipoeIdx   map[string]uint32
	ipoeKeyAt map[uint32]ipoeKey
	// counterReads counts the reads of one session's counters, of
	// either session plugin.
	counterReads int
	// The port trees bng_qos holds, for adoption.
	portTrees []portTreeDetail
	// The circuits bng_srg's ND node runs on, for adoption.
	nd []ndDetail
	// Groups VPP already holds, for adoption.
	srgs        []srgDetail
	srgMembers  map[string][]uint32
	srgGateways map[string][]string
	srgLocals   map[string][]srgLocal
	// Sessions bng_pppoe holds, and its event channel.
	pppoeSessions []pppoeDetail
	keepalives    chan pppoeKeepalive
	unreachable   chan srgUnreachable
	pppoeCounters []pppoeCounters
	// The show's extras: the echo state per staged session and the
	// groups the plugin holds, with their gate.
	pppoeEcho   []pppoeEchoState
	pppoeGroups []pppoeGroup
	watchErr    error
	// linux-cp pairs VPP holds, for adoption.
	pairs []lcpPair
	// The parent of each sub-interface made, and the interfaces paired
	// since: linux-cp's refusal of a sub-interface under an unpaired
	// parent (mirror_test.go LcpPairAdd).
	subOf  map[uint32]uint32
	paired map[uint32]bool
	// The MPLS tables and the interfaces with MPLS enabled, for adoption.
	mplsTables []uint32
	mplsIfs    []uint32
	// VPP's interface events, the DPDK ports' link source.
	ifEvents chan ifEvent
	// cgnat: the pools and mappings it holds for adoption and the
	// status report, the counters per mapping, and its event channel.
	natPools    []natPoolDetail
	natMappings []natMappingArgs
	natCounters map[natKey]natMappingCounters
	// How many mappings each counter read named, in the order made.
	natCounterReads []int
	natEvents       chan natEvent
	// bng_pppoe's index of each session it was given, as the plugin
	// keeps one per identity (l2tp_fake_test.go).
	pppoeIdx map[pppoeKey]uint32
	// bng_l2tp: what adoption reads, the indices its adds hand out per
	// identity, and its event channel (l2tp_fake_test.go).
	l2tpTunnels    map[uint32]l2tpTunnelArgs
	l2tpSessions   []l2tpHeldSession
	l2tpCircuits   map[uint32]l2tpCircuitArgs
	l2tpBackup     []string
	l2tpKeepalives chan l2tpKeepalive
	l2tpIdx        map[string]uint32
	// The vxlan tunnels VPP holds, for adoption and the add's refusal of
	// a key held, and the refused key's tunnel gone by the dump after
	// (vxlan_test.go).
	vxlanTunnels map[uint32]vxlanArgs
	vxlanGone    bool
	// The per-line counters bng_l2gw's dump answers (l2gw_test.go).
	l2gwCounters []l2gwCounters
}

func (f *fakeAPI) NatPoolUpsert(_ context.Context, a natPoolArgs) error {
	return f.record("nat pool upsert id=%d filter=%d out=%d in=%v prefixes=%v ports=%d-%d block=%d blocks/sub=%d sess/sub=%d rate=%d max=%d reuse=%d timeouts=%d/%d/%d/%d key=%x",
		a.PoolID, a.Filtering, a.OutsideTable, a.InsideTables, a.OutsidePrefixes, a.PortRangeStart, a.PortRangeEnd,
		a.BlockSize, a.MaxBlocksPerSubscriber, a.MaxSessionsPerSubscriber, a.SessionRateLimit, a.MaxSessions,
		a.PortReuseTimeout, a.UDPTimeout, a.TCPEstablishedTimeout, a.TCPTransitoryTimeout, a.ICMPTimeout, a.PortKey)
}

func (f *fakeAPI) NatPoolDel(_ context.Context, poolID uint32) error {
	return f.record("nat pool del id=%d", poolID)
}

func (f *fakeAPI) NatPoolDump(context.Context) ([]natPoolDetail, error) {
	return f.natPools, f.dump("nat_pools")
}

func (f *fakeAPI) NatMappingUpsert(_ context.Context, a natMappingArgs) error {
	return f.record("nat mapping upsert pool=%d table=%d inside=%s if=%d blocks=%s rest=%v",
		a.PoolID, a.Table, a.InsideIP, a.SwIfIndex, natBlocksText(a.Blocks), a.RestPorts)
}

// natBlocksText is a block set as the recorded calls print it:
// "ip:start-end,ip:start-end".
func natBlocksText(blocks []natBlock) string {
	var s string
	for i, b := range blocks {
		if i > 0 {
			s += ","
		}
		s += fmt.Sprintf("%s:%d-%d", b.OutsideIP, b.PortStart, b.PortEnd)
	}
	return s
}

func (f *fakeAPI) NatMappingDel(_ context.Context, k natKey) error {
	return f.record("nat mapping del table=%d inside=%s", k.Table, k.InsideIP)
}

func (f *fakeAPI) NatMappingDump(context.Context) ([]natMappingArgs, error) {
	return f.natMappings, f.dump("nat_mappings")
}

func (f *fakeAPI) NatMappingCounters(_ context.Context, keys []natKey) (map[int]natMappingCounters, error) {
	if err := f.dump("nat_counters"); err != nil {
		return nil, err
	}
	f.natCounterReads = append(f.natCounterReads, len(keys))
	out := map[int]natMappingCounters{}
	for i, k := range keys {
		// The plugin answers nothing for a key it holds no mapping at.
		if c, ok := f.natCounters[k]; ok {
			out[i] = c
		}
	}
	return out, nil
}

func (f *fakeAPI) NatInterfaceEnableDisable(_ context.Context, swIfIndex uint32, enable, dropUnmapped bool) error {
	if dropUnmapped {
		return f.record("cgnat if=%d enable=%v drop-unmapped", swIfIndex, enable)
	}
	return f.record("cgnat if=%d enable=%v", swIfIndex, enable)
}

func (f *fakeAPI) NatDestinationsSet(_ context.Context, poolID uint32, dests []natDestination) error {
	var s string
	for i, d := range dests {
		if i > 0 {
			s += ","
		}
		s += fmt.Sprintf("%s:%d-%d", d.Prefix, d.PortStart, d.PortEnd)
	}
	return f.record("nat destinations pool=%d set=%s", poolID, s)
}

func (f *fakeAPI) IP4ShallowReassemblySet(_ context.Context, maxReassemblies, timeoutMs uint32) error {
	return f.record("ip4 sv reass max=%d timeout=%d", maxReassemblies, timeoutMs)
}

func (f *fakeAPI) WatchNatEvents(context.Context) (<-chan natEvent, error) {
	if f.watchErr != nil {
		return nil, f.watchErr
	}
	return f.natEvents, nil
}

func (f *fakeAPI) record(format string, args ...any) error {
	call := fmt.Sprintf(format, args...)
	f.calls = append(f.calls, call)
	if f.failNext != "" && strings.Contains(call, f.failNext) {
		f.failNext = ""
		if f.failWith != nil {
			return fmt.Errorf("injected failure at %s: %w", call, f.failWith)
		}
		return fmt.Errorf("injected failure at %s", call)
	}
	return nil
}

func (f *fakeAPI) CreateSubif(_ context.Context, parent, subID uint32,
	flags interface_types.SubIfFlags, outer, inner uint16) (uint32, error) {
	var idx uint32
	if n := len(f.freed); f.reuseIdx && n > 0 {
		idx, f.freed = f.freed[n-1], f.freed[:n-1]
	} else {
		f.nextIdx++
		idx = 100 + f.nextIdx
	}
	if err := f.record("create_subif parent=%d sub=%d flags=%d %d/%d -> %d",
		parent, subID, flags, outer, inner, idx); err != nil {
		return 0, err
	}
	if f.subOf == nil {
		f.subOf = map[uint32]uint32{}
	}
	f.subOf[idx] = parent
	return idx, nil
}

func (f *fakeAPI) SetInterfaceSTagType(_ context.Context, swIfIndex uint32, tpid uint16) error {
	return f.record("s_tag_type %d 0x%x", swIfIndex, tpid)
}

func (f *fakeAPI) DeleteSubif(_ context.Context, swIfIndex uint32) error {
	if err := f.record("delete_subif %d", swIfIndex); err != nil {
		return err
	}
	f.freed = append(f.freed, swIfIndex)
	return nil
}

func (f *fakeAPI) SetInterfaceUp(_ context.Context, swIfIndex uint32, up bool) error {
	return f.record("set_flags %d up=%v", swIfIndex, up)
}

func (f *fakeAPI) PuntEnableDisable(_ context.Context, swIfIndex uint32,
	protocol uint8, enable bool) error {
	return f.record("punt %d proto=%d enable=%v", swIfIndex, protocol, enable)
}

func (f *fakeAPI) PuntPolicerConfigure(_ context.Context, protocol uint8, rate float64, burst uint32) error {
	return f.record("punt_policer proto=%d rate=%g burst=%d", protocol, rate, burst)
}

func (f *fakeAPI) IPTableAddDel(_ context.Context, tableID uint32, isIP6 bool,
	name string, isAdd bool) error {
	return f.record("ip_table %d ip6=%v add=%v", tableID, isIP6, isAdd)
}

func (f *fakeAPI) SetInterfaceTable(_ context.Context, swIfIndex uint32,
	isIP6 bool, tableID uint32) error {
	return f.record("set_table %d ip6=%v table=%d", swIfIndex, isIP6, tableID)
}

func (f *fakeAPI) CreateLoopback(_ context.Context, mac net.HardwareAddr) (uint32, error) {
	f.nextIdx++
	idx := 100 + f.nextIdx
	with := ""
	if mac != nil {
		with = " mac=" + mac.String()
	}
	if err := f.record("create_loopback%s -> %d", with, idx); err != nil {
		return 0, err
	}
	return idx, nil
}

func (f *fakeAPI) DeleteLoopback(_ context.Context, swIfIndex uint32) error {
	return f.record("delete_loopback %d", swIfIndex)
}

func (f *fakeAPI) AddDelAddress(_ context.Context, swIfIndex uint32,
	cidr string, isAdd bool) error {
	return f.record("addr %d %s add=%v", swIfIndex, cidr, isAdd)
}

func (f *fakeAPI) DelAllAddresses(_ context.Context, swIfIndex uint32) error {
	return f.record("addr %d del_all", swIfIndex)
}

func (f *fakeAPI) SetMTU(_ context.Context, swIfIndex uint32, mtu uint32) error {
	return f.record("mtu %d %d", swIfIndex, mtu)
}

func (f *fakeAPI) SetHwMTU(_ context.Context, swIfIndex uint32, mtu uint32) error {
	return f.record("hw_mtu %d %d", swIfIndex, mtu)
}

func (f *fakeAPI) SetInterfaceName(_ context.Context, swIfIndex uint32, name string) error {
	if err := f.record("rename %d %s", swIfIndex, name); err != nil {
		return err
	}
	for i := range f.ifs {
		if f.ifs[i].Index == swIfIndex {
			f.ifs[i].Name = name
		}
	}
	return nil
}

func (f *fakeAPI) WatchInterfaceEvents(context.Context) (<-chan ifEvent, error) {
	if err := f.dump("interface_events"); err != nil {
		return nil, err
	}
	if f.ifEvents == nil {
		f.ifEvents = make(chan ifEvent)
	}
	return f.ifEvents, nil
}

func (f *fakeAPI) IpoeSessionAdd(_ context.Context, s *ipoeDetail) (uint32, error) {
	v6 := ""
	if s.IPv6 != "" || s.DelegatedPrefix != "" || s.LinkLocal != "" {
		v6 = fmt.Sprintf(" ip6=%s pd=%s ll=%s", s.IPv6, s.DelegatedPrefix, s.LinkLocal)
	}
	if err := f.record("ipoe add client=%s local=%s if=%d tags=%d/%d/%x ip=%s table=%d%s%s%s%s%s%s",
		s.ClientMAC, s.LocalMAC, s.EncapSwIfIndex, s.Outer, s.Inner, s.TPID, s.IPv4, s.TableID, v6, mssText(s.MSS4, s.MSS6), framedText(s.FramedRoutes),
		policerText(s.UpPolicer, s.DownPolicer), schedulerText(s.DownScheduler), bfdText(s)); err != nil {
		return 0, err
	}
	return f.ipoeIndex(s), nil
}

// bfdText is the BFD suffix of an add's record with the group its gate
// goes by, empty for a session without BFD, so the records of every
// other session read as before.
func bfdText(s *ipoeDetail) string {
	if !s.Bfd.Enabled {
		return ""
	}
	reset := ""
	if s.BfdForwardingReset {
		reset = " reset"
	}
	return fmt.Sprintf(" bfd=%d@%s %d/%d/%d group=%s%s", s.Bfd.Discriminator, s.Bfd.LocalAddress,
		s.Bfd.DesiredMinTxMs, s.Bfd.RequiredMinRxMs, s.Bfd.DetectMult, s.Group, reset)
}

func (f *fakeAPI) IpoeSetGroupBackup(_ context.Context, group string, backup bool) error {
	return f.record("ipoe gate %s backup=%v", group, backup)
}

func (f *fakeAPI) IpoeGroupDump(context.Context) ([]string, error) {
	return f.ipoeBackupGroups, f.dump("ipoe_groups")
}

// WatchIpoeBfd hands out the channel a test feeds, or the failure it
// staged.
func (f *fakeAPI) WatchIpoeBfd(context.Context) (<-chan ipoeBfdEvent, error) {
	if f.watchErr != nil {
		return nil, f.watchErr
	}
	return f.bfdEvents, nil
}

// ipoeIndex is bng_ipoe's index of a session: one per circuit and
// client, kept across a change of its addresses as the plugin keeps
// it, starting at 700, and held under the addresses it has now.
func (f *fakeAPI) ipoeIndex(s *ipoeDetail) uint32 {
	if f.ipoeIdx == nil {
		f.ipoeIdx, f.ipoeKeyAt = map[string]uint32{}, map[uint32]ipoeKey{}
	}
	k := fmt.Sprintf("%d %s", s.EncapSwIfIndex, strings.ToLower(s.ClientMAC))
	idx, ok := f.ipoeIdx[k]
	if !ok {
		idx = uint32(700 + len(f.ipoeIdx))
		f.ipoeIdx[k] = idx
	}
	f.ipoeKeyAt[idx] = ipoeKey{SwIfIndex: s.EncapSwIfIndex, IPv4: s.IPv4, IPv6: s.IPv6, DelegatedPrefix: s.DelegatedPrefix}
	return idx
}

// schedulerText is the scheduler as the recorded calls print it:
// nothing for none; "mode:rate/burst/limit:overhead/mpu/atm:target/
// interval" otherwise.
func schedulerText(a schedulerArgs) string {
	if a.Mode == 0 {
		return ""
	}
	return fmt.Sprintf(" sched=%d:%d/%d/%d:%d/%d/%v:%d/%d", a.Mode, a.RateKbps, a.BurstBytes, a.QueueLimit,
		a.Overhead, a.MPU, a.ATM, a.CodelTargetUs, a.CodelIntervalUs)
}

// policerText is the policers as the recorded calls print them:
// nothing for none, so the expectations written before them read as
// they did; "type:cir/pir/cb/eb:actions" per direction otherwise.
func policerText(up, down policerArgs) string {
	one := func(a policerArgs) string {
		if a.Type == 0 {
			return "-"
		}
		return fmt.Sprintf("%d:%d/%d/%d/%d:%d.%d/%d.%d/%d.%d", a.Type, a.CirKbps, a.PirKbps, a.CbBytes, a.EbBytes,
			a.ConformAction, a.ConformDSCP, a.ExceedAction, a.ExceedDSCP, a.ViolateAction, a.ViolateDSCP)
	}
	if up.Type == 0 && down.Type == 0 {
		return ""
	}
	return " police=" + one(up) + "," + one(down)
}

// framedText is the framed routes as the recorded calls print them:
// nothing for none, so the expectations written before them read as
// they did.
func framedText(framed string) string {
	if framed == "" {
		return ""
	}
	return " framed=" + strings.ReplaceAll(framed, " ", ",")
}

// mssText is the clamp as the recorded calls print it: nothing when
// the session has none, so the expectations written before ADR 0043
// read as they did.
func mssText(mss4, mss6 uint16) string {
	if mss4 == 0 && mss6 == 0 {
		return ""
	}
	return fmt.Sprintf(" mss=%d/%d", mss4, mss6)
}

func (f *fakeAPI) IpoeSessionDel(_ context.Context, k ipoeKey) error {
	if k.IPv6 != "" || k.DelegatedPrefix != "" {
		return f.record("ipoe del if=%d ip=%s ip6=%s pd=%s", k.SwIfIndex, k.IPv4, k.IPv6, k.DelegatedPrefix)
	}
	return f.record("ipoe del if=%d ip=%s", k.SwIfIndex, k.IPv4)
}

func (f *fakeAPI) SrgNdEnableDisable(_ context.Context, swIfIndex uint32, enable bool) error {
	return f.record("srg nd %d enable=%v", swIfIndex, enable)
}

func (f *fakeAPI) SrgRaConfig(_ context.Context, t raTarget, ra *raParams, isAdd bool) error {
	where := fmt.Sprintf("%d", t.swIfIndex)
	if t.sessionID != 0 {
		where = fmt.Sprintf("%d sess=%d mac=%s tags=%d/%d/%x%s", t.swIfIndex, t.sessionID, t.clientMAC, t.outer, t.inner, t.outerTPID, srgText(t.srg))
	}
	if t.l2tp {
		where = fmt.Sprintf("l2tp=%d%s", t.l2tpSession, srgText(t.srg))
	}
	if t.ether {
		where = fmt.Sprintf("%d ether mac=%s tags=%d/%d/%x%s", t.swIfIndex, t.clientMAC, t.outer, t.inner, t.outerTPID, srgText(t.srg))
	}
	if !isAdd {
		return f.record("srg ra %s del", where)
	}
	prefixes := ""
	if len(ra.Prefixes) > 0 {
		prefixes = fmt.Sprintf(" prefixes=%+v", ra.Prefixes)
	}
	if ra.ProbeInterval != 0 {
		prefixes += fmt.Sprintf(" probe=%s/%ds/%d", ra.ProbeTarget, ra.ProbeInterval, ra.ProbeMaxMissed)
	}
	return f.record("srg ra %s interval=%d lifetime=%d hop=%d mtu=%d m=%v o=%v dns=%v dnssl=%x%s",
		where, ra.MaxInterval, ra.RouterLifetime, ra.HopLimit, ra.MTU, ra.Managed, ra.Other, ra.DNS, ra.DNSSL, prefixes)
}

func (f *fakeAPI) WatchSrgUnreachable(context.Context) (<-chan srgUnreachable, error) {
	if f.watchErr != nil {
		return nil, f.watchErr
	}
	return f.unreachable, nil
}

func (f *fakeAPI) SrgRaListenerAddDel(_ context.Context, l raListener, isAdd bool) error {
	return f.record("srg ra-listener %d mac=%s ll=%s tags=%d/%d/%x%s add=%v",
		l.swIfIndex, l.clientMAC, l.linkLocal, l.outer, l.inner, l.outerTPID, srgText(l.srg), isAdd)
}

func (f *fakeAPI) SrgNdDump(context.Context) ([]ndDetail, error) {
	return f.nd, f.dump("srg_nd")
}

func (f *fakeAPI) IpoeInterfaceEnableDisable(_ context.Context, swIfIndex uint32, enable bool) error {
	return f.record("ipoe filter %d enable=%v", swIfIndex, enable)
}

func (f *fakeAPI) IpoeInterfaceDump(context.Context) ([]uint32, error) {
	return f.ipoeIfs, f.dump("ipoe_interfaces")
}

func (f *fakeAPI) QosPortSet(_ context.Context, swIfIndex uint32, t portTreeArgs) error {
	return f.record("qos port set if=%d %s", swIfIndex, portTreeText(t))
}

func (f *fakeAPI) QosPortDel(_ context.Context, swIfIndex uint32) error {
	return f.record("qos port del if=%d", swIfIndex)
}

func (f *fakeAPI) QosPortDump(context.Context) ([]portTreeDetail, error) {
	return f.portTrees, f.dump("qos_ports")
}

// portTreeText is a tree as the recorded calls print it:
// "rate/burst[g:rate/burst/weight:lo-hi,lo-hi ...]".
func portTreeText(t portTreeArgs) string {
	s := fmt.Sprintf("rate=%d/%d groups=[", t.RateKbps, t.BurstBytes)
	for i, g := range t.Groups {
		if i > 0 {
			s += " "
		}
		s += fmt.Sprintf("%d/%d/%d:", g.RateKbps, g.BurstBytes, g.Weight)
		for j, r := range g.Ranges {
			if j > 0 {
				s += ","
			}
			s += fmt.Sprintf("%d-%d", r.Low, r.High)
		}
	}
	return s + "]"
}

func (f *fakeAPI) IpoeSessionDump(context.Context) ([]ipoeHeld, error) {
	out := make([]ipoeHeld, 0, len(f.ipoeSessions))
	for i := range f.ipoeSessions {
		out = append(out, ipoeHeld{ipoeDetail: f.ipoeSessions[i], Index: f.ipoeIndex(&f.ipoeSessions[i])})
	}
	return out, f.dump("ipoe_sessions")
}

// IpoeSessionCounters answers for the sessions held at the indexes
// with the counters a test staged under their addresses.
func (f *fakeAPI) IpoeSessionCounters(_ context.Context, indexes []uint32) (map[uint32]ipoeCounters, error) {
	f.counterReads++
	if err := f.dump("ipoe_counters"); err != nil {
		return nil, err
	}
	out := map[uint32]ipoeCounters{}
	for _, index := range indexes {
		k, held := f.ipoeKeyAt[index]
		for _, c := range f.ipoeCounters {
			if held && c.ipoeKey == k {
				out[index] = c
			}
		}
	}
	return out, nil
}

func (f *fakeAPI) InterfaceMAC(_ context.Context, swIfIndex uint32) (net.HardwareAddr, error) {
	// Deterministic per-interface MAC so inject tests can assert the
	// source identity.
	if err := f.dump("interface_mac"); err != nil {
		return nil, err
	}
	return net.HardwareAddr{0x02, 0xfe, 0, 0, 0, byte(swIfIndex)}, nil
}

func (f *fakeAPI) SetUnnumbered(_ context.Context, numbered, borrower uint32, isAdd bool) error {
	return f.record("unnumbered %d borrows-from %d add=%v", borrower, numbered, isAdd)
}

func (f *fakeAPI) CreateHostInterface(_ context.Context, hostIfName string, mac net.HardwareAddr, rxQueues uint16) (uint32, error) {
	f.hostRxQueues = rxQueues
	f.nextIdx++
	idx := 100 + f.nextIdx
	f.hostMAC = mac
	if err := f.record("host_if %s -> %d", hostIfName, idx); err != nil {
		return 0, err
	}
	return idx, nil
}

func (f *fakeAPI) SetInterfaceTag(_ context.Context, swIfIndex uint32, tag string) error {
	return f.record("tag %d %s", swIfIndex, tag)
}

func (f *fakeAPI) SrgAddDel(_ context.Context, name string, vmac net.HardwareAddr, members []uint32, isAdd bool) error {
	return f.record("srg %s vmac=%s members=%v add=%v", name, vmac, members, isAdd)
}

func (f *fakeAPI) SrgSetState(_ context.Context, name string, active bool) error {
	return f.record("srg %s active=%v", name, active)
}

func (f *fakeAPI) SrgGatewayAddDel(_ context.Context, name, address string, isAdd bool) error {
	return f.record("srg %s gateway %s add=%v", name, address, isAdd)
}

func (f *fakeAPI) SrgLocalAddressAddDel(_ context.Context, name string, local srgLocal, isAdd bool) error {
	return f.record("srg %s local %s table=%d add=%v", name, local.address, local.table, isAdd)
}

func (f *fakeAPI) SrgLocalAddresses(_ context.Context, name string) ([]srgLocal, error) {
	return f.srgLocals[name], f.dump("srg_locals")
}

func (f *fakeAPI) SrgAnnounce(_ context.Context, name string, entries []srgAnnounceEntry) error {
	parts := make([]string, 0, len(entries))
	for _, e := range entries {
		parts = append(parts, fmt.Sprintf("%d:%d/%d/%x:%s", e.swIfIndex, e.outer, e.inner, e.outerTPID, e.address))
	}
	return f.record("srg %s announce %s", name, strings.Join(parts, ","))
}

func (f *fakeAPI) PppoeSessionAdd(_ context.Context, s *pppoeDetail) (uint32, error) {
	v6 := ""
	if s.SLAAC != "" || s.DelegatedPrefix != "" || s.IPv6 != "" || s.LinkLocal != "" {
		v6 = fmt.Sprintf(" slaac=%s pd=%s ip6=%s ll=%s", s.SLAAC, s.DelegatedPrefix, s.IPv6, s.LinkLocal)
	}
	bridge := ""
	if s.L2tpBridged {
		bridge = fmt.Sprintf(" l2tp=%d", s.L2tpIndex)
	}
	if err := f.record("pppoe add id=%d client=%s local=%s if=%d tags=%d/%d/%x ip=%s%s table=%d mtu=%d%s echo=%+v%s%s%s%s%s",
		s.SessionID, s.ClientMAC, s.LocalMAC, s.EncapSwIfIndex, s.Outer, s.Inner, s.TPID, s.IPv4, v6, s.TableID, s.MTU, mssText(s.MSS4, s.MSS6), s.Echo, framedText(s.FramedRoutes),
		policerText(s.UpPolicer, s.DownPolicer), schedulerText(s.DownScheduler), srgText(s.Group), bridge); err != nil {
		return 0, err
	}
	return f.pppoeIndex(pppoeKey{s.SessionID, s.ClientMAC}), nil
}

func (f *fakeAPI) PppoeSessionDel(_ context.Context, sessionID uint16, clientMAC string) error {
	return f.record("pppoe del id=%d client=%s", sessionID, clientMAC)
}

func (f *fakeAPI) PppoeSetGroupBackup(_ context.Context, group string, backup bool) error {
	return f.record("pppoe gate %s backup=%v", group, backup)
}

func (f *fakeAPI) PppoeGroupAnnounce(_ context.Context, group string) error {
	return f.record("pppoe announce %s", group)
}

// PppoeSessionDump answers the staged sessions with the index the
// plugin would have given each.
func (f *fakeAPI) PppoeSessionDump(context.Context) ([]pppoeHeld, error) {
	out := make([]pppoeHeld, 0, len(f.pppoeSessions))
	for _, s := range f.pppoeSessions {
		out = append(out, pppoeHeld{pppoeDetail: s, Index: f.pppoeIndex(pppoeKey{s.SessionID, s.ClientMAC})})
	}
	return out, f.dump("pppoe_sessions")
}

// PppoeSessionCounters answers for the sessions held at the indexes
// with the counters a test staged under their wire identities.
func (f *fakeAPI) PppoeSessionCounters(_ context.Context, indexes []uint32) (map[uint32]pppoeCounters, error) {
	f.counterReads++
	if err := f.dump("pppoe_counters"); err != nil {
		return nil, err
	}
	out := map[uint32]pppoeCounters{}
	for _, c := range f.pppoeCounters {
		if idx, held := f.pppoeIdx[pppoeKey{c.SessionID, c.ClientMAC}]; held && slices.Contains(indexes, idx) {
			out[idx] = c
		}
	}
	return out, nil
}

// PppoeSessionsShow joins the staged sessions with the staged counters
// by wire identity, the echo state as staged per session index.
func (f *fakeAPI) PppoeSessionsShow(context.Context) ([]pppoeShown, error) {
	var out []pppoeShown
	for i, s := range f.pppoeSessions {
		row := pppoeShown{pppoeDetail: s}
		for _, c := range f.pppoeCounters {
			if c.SessionID == s.SessionID && strings.EqualFold(c.ClientMAC, s.ClientMAC) {
				row.Counters = c
			}
		}
		if i < len(f.pppoeEcho) {
			row.EchoState = f.pppoeEcho[i]
		}
		out = append(out, row)
	}
	return out, f.dump("pppoe_sessions")
}

func (f *fakeAPI) PppoeGroupDump(context.Context) ([]pppoeGroup, error) {
	return f.pppoeGroups, f.dump("pppoe_groups")
}

// srgText is the group suffix of a record, empty for none, so the
// records of ungrouped sessions read as before.
func srgText(srg string) string {
	if srg == "" {
		return ""
	}
	return " srg=" + srg
}

// WatchPppoeKeepalives hands out the channel a test feeds, or the
// failure it staged.
func (f *fakeAPI) WatchPppoeKeepalives(context.Context) (<-chan pppoeKeepalive, error) {
	if f.watchErr != nil {
		return nil, f.watchErr
	}
	return f.keepalives, nil
}

func (f *fakeAPI) SrgDump(context.Context) ([]srgDetail, error) {
	return f.srgs, f.dump("srg_dump")
}
func (f *fakeAPI) SrgMembers(_ context.Context, name string) ([]uint32, error) {
	return f.srgMembers[name], f.dump("srg_members")
}
func (f *fakeAPI) SrgGateways(_ context.Context, name string) ([]string, error) {
	return f.srgGateways[name], f.dump("srg_gateways")
}

// The read side returns whatever a test staged as the live dataplane;
// dumps are not recorded because they are not programming. failDump
// names the one dump that fails, the VPP that dies mid-adoption.
func (f *fakeAPI) dump(name string) error {
	if f.failDump == name {
		if f.failDumpSkip > 0 {
			f.failDumpSkip--
			return nil
		}
		return fmt.Errorf("injected failure at %s", name)
	}
	return nil
}

// failDumpAfter fails the dump named once it has answered n times.
func (f *fakeAPI) failDumpAfter(name string, n int) { f.failDump, f.failDumpSkip = name, n }

func (f *fakeAPI) DumpInterfaces(context.Context) ([]ifDetail, error) {
	return f.ifs, f.dump("interfaces")
}
func (f *fakeAPI) DumpTables(context.Context) ([]tableDetail, error) {
	return f.tables, f.dump("tables")
}
func (f *fakeAPI) InterfaceTable(_ context.Context, idx uint32) (uint32, error) {
	return f.ifTables[idx], f.dump("interface_table")
}
func (f *fakeAPI) DumpAddresses(_ context.Context, idx uint32) ([]string, error) {
	return f.addrs[idx], f.dump("addresses")
}
func (f *fakeAPI) DumpUnnumbered(context.Context) ([][2]uint32, error) {
	return f.unnumbered, f.dump("unnumbered")
}
func (f *fakeAPI) DumpPuntRegistrations(_ context.Context, idx uint32) ([]uint8, error) {
	return f.punts[idx], f.dump("punt_registrations")
}

func newEntityDriver(t *testing.T) (*Driver, *fakeAPI) {
	t.Helper()
	d := New(slog.Default(), Config{}, map[uint32]string{1: "access0"})
	api := &fakeAPI{}
	d.mu.Lock()
	d.client = api
	d.mu.Unlock()
	// Tests bypass Run, so establish the epoch's ports the way Run
	// would.
	if err := d.establishPorts(context.Background(), api); err != nil {
		t.Fatal(err)
	}
	// bng_srg 1.3 changes a group's circuits in place and 1.5 holds a
	// circuit in several groups; the responders a test needs it stages
	// itself.
	d.caps.Srg = &SrgCapabilities{APIVersion: 1<<16 | 5, Replace: true, MultiGroup: true}
	return d, api
}

// ipoeCaps is bng_ipoe's capability answer as a test stages it.
func ipoeCaps() *IpoeCapabilities {
	return &IpoeCapabilities{APIVersion: 1<<16 | 4, IPv4: true, AntiSpoof: true, Replace: true, MaxSessions: 65536, FramedRoutes: true}
}

// withIpoe is an entity driver whose VPP answered the bng_ipoe
// capability query: every circuit it programs runs the filter and
// IpoeSession lands in the plugin (ADR 0036).
func withIpoe(t *testing.T) (*Driver, *fakeAPI) {
	t.Helper()
	d, api := newEntityDriver(t)
	d.mu.Lock()
	d.caps.Ipoe = ipoeCaps()
	d.mu.Unlock()
	return d, api
}

func qinqAC(punts ...upv1.PuntProtocol) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_AttachmentCircuit{
		AttachmentCircuit: &upv1.AttachmentCircuit{
			Id: "ac-1",
			Transport: &upv1.AttachmentCircuit_Vlan{Vlan: &upv1.VlanTransport{
				Port: "access0", OuterVlan: 100, InnerVlan: 200,
			}},
			PuntProtocols: punts,
			Enabled:       true,
		},
	}}
}

func TestApplyQinqCircuitProgramsSubifAndPunts(t *testing.T) {
	d, api := newEntityDriver(t)

	err := d.ApplyEntity("attachment_circuit", "ac-1",
		qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4))
	if err != nil {
		t.Fatal(err)
	}

	want := []string{
		// exact match (16) | two tags (4) = 20; sub id 100<<12|200
		fmt.Sprintf("create_subif parent=1 sub=%d flags=20 100/200 -> 101", 100<<12|200),
		"tag 101 osvbng:attachment_circuit:ac-1",
		"set_flags 101 up=true",
		"punt 101 proto=0 enable=true",
	}
	assertCalls(t, api.calls, want)

	// The registry resolves the new handle to portable identity.
	if port, _ := d.circuits.PortName(101); port != "access0" {
		t.Errorf("subif resolves to %q, want access0", port)
	}
	if acID, _ := d.circuits.ACID(101); acID != "ac-1" {
		t.Errorf("subif ac = %q, want ac-1", acID)
	}
}

// Full sync re-asserts everything (mark and sweep); a re-apply of
// unchanged state must not reprogram anything, admin state included,
// because the registry tracks what it last set (ADR 0022: a mirror
// re-apply after an agent restart must be free).
func TestReapplyIsIdempotent(t *testing.T) {
	d, api := newEntityDriver(t)
	ac := qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)

	if err := d.ApplyEntity("attachment_circuit", "ac-1", ac); err != nil {
		t.Fatal(err)
	}
	api.calls = nil

	if err := d.ApplyEntity("attachment_circuit", "ac-1", ac); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)

	// A changed admin state is the one thing a same-shape re-apply
	// programs.
	ac.GetAttachmentCircuit().Enabled = false
	if err := d.ApplyEntity("attachment_circuit", "ac-1", ac); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"set_flags 101 up=false"})
}

func TestPuntSetUpdateAppliesTheDelta(t *testing.T) {
	d, api := newEntityDriver(t)

	if err := d.ApplyEntity("attachment_circuit", "ac-1",
		qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)); err != nil {
		t.Fatal(err)
	}
	api.calls = nil

	// DHCPv4 out, PPPoE discovery in.
	if err := d.ApplyEntity("attachment_circuit", "ac-1",
		qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_DISCOVERY)); err != nil {
		t.Fatal(err)
	}

	assertCalls(t, api.calls, []string{
		"punt 101 proto=2 enable=true",
		"punt 101 proto=0 enable=false",
	})
}

func TestUntaggedCircuitRidesTheParent(t *testing.T) {
	d, api := newEntityDriver(t)

	e := &upv1.Entity{Kind: &upv1.Entity_AttachmentCircuit{
		AttachmentCircuit: &upv1.AttachmentCircuit{
			Id: "ac-flat",
			Transport: &upv1.AttachmentCircuit_Vlan{Vlan: &upv1.VlanTransport{
				Port: "access0",
			}},
			PuntProtocols: []upv1.PuntProtocol{upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4},
			Enabled:       true,
		},
	}}
	if err := d.ApplyEntity("attachment_circuit", "ac-flat", e); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{
		"set_flags 1 up=true",
		"punt 1 proto=0 enable=true",
	})

	// Deleting it must clear punts but never delete the parent port.
	api.calls = nil
	if err := d.DeleteEntity("attachment_circuit", "ac-flat"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"punt 1 proto=0 enable=false"})
}

// Punts must be disabled BEFORE the subif goes: the plugin's bitmap is
// keyed by sw_if_index and VPP reuses indices.
func TestDeleteDisablesPuntsThenSubif(t *testing.T) {
	d, api := newEntityDriver(t)

	if err := d.ApplyEntity("attachment_circuit", "ac-1",
		qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)); err != nil {
		t.Fatal(err)
	}
	api.calls = nil

	if err := d.DeleteEntity("attachment_circuit", "ac-1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{
		"punt 101 proto=0 enable=false",
		"delete_subif 101",
	})

	if _, ok := d.circuits.ACID(101); ok {
		t.Error("registry still knows the deleted circuit")
	}

	// Idempotent: deleting again is success, not an error.
	if err := d.DeleteEntity("attachment_circuit", "ac-1"); err != nil {
		t.Fatal(err)
	}
}

// A failure mid-programming must roll the circuit back out, or VPP
// holds state the CP was told failed.
func TestApplyFailureRollsBack(t *testing.T) {
	d, api := newEntityDriver(t)
	api.failNext = "punt 101 proto=0 enable=true"

	err := d.ApplyEntity("attachment_circuit", "ac-1",
		qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4))
	if err == nil {
		t.Fatal("expected the injected failure")
	}

	last := api.calls[len(api.calls)-1]
	if last != "delete_subif 101" {
		t.Errorf("last call = %q, want the rollback delete_subif", last)
	}
	if _, ok := d.circuits.ACID(101); ok {
		t.Error("failed circuit left in the registry")
	}
}

func TestSubifSpecShapes(t *testing.T) {
	cases := []struct {
		name  string
		vlan  *upv1.VlanTransport
		flags interface_types.SubIfFlags
		subID uint32
	}{
		{"qinq exact", &upv1.VlanTransport{OuterVlan: 100, InnerVlan: 200},
			interface_types.SUB_IF_API_FLAG_EXACT_MATCH |
				interface_types.SUB_IF_API_FLAG_TWO_TAGS, 100<<12 | 200},
		{"single tag", &upv1.VlanTransport{OuterVlan: 100},
			interface_types.SUB_IF_API_FLAG_EXACT_MATCH |
				interface_types.SUB_IF_API_FLAG_ONE_TAG, 100 << 12},
		{"inner any", &upv1.VlanTransport{OuterVlan: 100, InnerVlanAny: true},
			interface_types.SUB_IF_API_FLAG_TWO_TAGS |
				interface_types.SUB_IF_API_FLAG_INNER_VLAN_ID_ANY, 100 << 12},
		{"dot1ad", &upv1.VlanTransport{OuterVlan: 100, InnerVlan: 200, Tpid: 0x88a8},
			interface_types.SUB_IF_API_FLAG_EXACT_MATCH |
				interface_types.SUB_IF_API_FLAG_TWO_TAGS |
				interface_types.SUB_IF_API_FLAG_DOT1AD, 100<<12 | 200},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			flags, subID := subifSpec(fromVlan("ac-1", tc.vlan))
			if flags != tc.flags || subID != tc.subID {
				t.Fatalf("got flags=%d sub=%d, want flags=%d sub=%d",
					flags, subID, tc.flags, tc.subID)
			}
		})
	}
}

func TestRejectsWhatItCannotProgram(t *testing.T) {
	d, _ := newEntityDriver(t)

	vxlan := &upv1.Entity{Kind: &upv1.Entity_AttachmentCircuit{
		AttachmentCircuit: &upv1.AttachmentCircuit{
			Id:        "ac-vx",
			Transport: &upv1.AttachmentCircuit_Vxlan{Vxlan: &upv1.VxlanTransport{Vni: 100}},
		},
	}}
	if err := d.ApplyEntity("attachment_circuit", "ac-vx", vxlan); err == nil {
		t.Fatal("vxlan transport must be refused, not faked")
	}

	unknownPort := &upv1.Entity{Kind: &upv1.Entity_AttachmentCircuit{
		AttachmentCircuit: &upv1.AttachmentCircuit{
			Id: "ac-nop",
			Transport: &upv1.AttachmentCircuit_Vlan{Vlan: &upv1.VlanTransport{
				Port: "access9", OuterVlan: 10,
			}},
		},
	}}
	if err := d.ApplyEntity("attachment_circuit", "ac-nop", unknownPort); err == nil {
		t.Fatal("unknown port must be refused")
	}

	if err := d.ApplyEntity("vrf", "vrf-1", &upv1.Entity{}); err == nil {
		t.Fatal("unimplemented entity types must fail loudly")
	}
}

func assertCalls(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("calls:\n  got  %q\n  want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("call %d:\n  got  %q\n  want %q", i, got[i], want[i])
		}
	}
}

// A retune (same AC id, new VLAN shape) must rebuild the circuit, not
// reconcile punts onto the stale sub-interface.
func TestVlanRetuneRebuildsTheCircuit(t *testing.T) {
	d, api := newEntityDriver(t)

	if err := d.ApplyEntity("attachment_circuit", "ac-1",
		qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)); err != nil {
		t.Fatal(err)
	}
	api.calls = nil

	retuned := &upv1.Entity{Kind: &upv1.Entity_AttachmentCircuit{
		AttachmentCircuit: &upv1.AttachmentCircuit{
			Id: "ac-1",
			Transport: &upv1.AttachmentCircuit_Vlan{Vlan: &upv1.VlanTransport{
				Port: "access0", OuterVlan: 100, InnerVlan: 300,
			}},
			PuntProtocols: []upv1.PuntProtocol{upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4},
			Enabled:       true,
		},
	}}
	if err := d.ApplyEntity("attachment_circuit", "ac-1", retuned); err != nil {
		t.Fatal(err)
	}

	assertCalls(t, api.calls, []string{
		"punt 101 proto=0 enable=false",
		"delete_subif 101",
		fmt.Sprintf("create_subif parent=1 sub=%d flags=20 100/300 -> 102", 100<<12|300),
		"tag 102 osvbng:attachment_circuit:ac-1",
		"set_flags 102 up=true",
		"punt 102 proto=0 enable=true",
	})
	if acID, _ := d.circuits.ACID(102); acID != "ac-1" {
		t.Errorf("new subif ac = %q", acID)
	}
	if _, ok := d.circuits.ACID(101); ok {
		t.Error("old subif still in the registry")
	}
}

func loopbackCI(vrfID string, addrs ...string) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_CoreInterface{
		CoreInterface: &upv1.CoreInterface{
			Id:            "ci-lo0",
			Name:          "lo0",
			Kind:          &upv1.CoreInterface_Loopback{Loopback: &upv1.CoreLoopback{}},
			VrfId:         vrfID,
			Ipv4Addresses: addrs,
			Enabled:       true,
		},
	}}
}

func TestVrfAllocatesBothTables(t *testing.T) {
	d, api := newEntityDriver(t)

	e := &upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "vrf-1", Name: "internet"}}}
	if err := d.ApplyEntity("vrf", "vrf-1", e); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{
		"ip_table 1 ip6=false add=true",
		"ip_table 1 ip6=true add=true",
	})

	// Idempotent re-apply programs nothing.
	api.calls = nil
	if err := d.ApplyEntity("vrf", "vrf-1", e); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)
}

func TestLoopbackInVrfProgramsInOrder(t *testing.T) {
	d, api := newEntityDriver(t)

	if err := d.ApplyEntity("vrf", "vrf-1",
		&upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "vrf-1"}}}); err != nil {
		t.Fatal(err)
	}
	api.calls = nil

	if err := d.ApplyEntity("core_interface", "ci-lo0",
		loopbackCI("vrf-1", "10.255.0.1/32")); err != nil {
		t.Fatal(err)
	}
	// Table binding strictly before the address that lives in it.
	assertCalls(t, api.calls, []string{
		"create_loopback -> 101",
		"tag 101 osvbng:core_interface:ci-lo0",
		"set_table 101 ip6=false table=1",
		"set_table 101 ip6=true table=1",
		"set_flags 101 up=true",
		"addr 101 10.255.0.1/32 add=true",
	})
}

func TestCoreIfAddressDiff(t *testing.T) {
	d, api := newEntityDriver(t)

	if err := d.ApplyEntity("core_interface", "ci-lo0",
		loopbackCI("", "10.255.0.1/32", "10.255.0.2/32")); err != nil {
		t.Fatal(err)
	}
	api.calls = nil

	// .2 out, .3 in; .1 untouched.
	if err := d.ApplyEntity("core_interface", "ci-lo0",
		loopbackCI("", "10.255.0.1/32", "10.255.0.3/32")); err != nil {
		t.Fatal(err)
	}
	var adds, dels int
	for _, call := range api.calls {
		if strings.Contains(call, "10.255.0.3/32 add=true") {
			adds++
		}
		if strings.Contains(call, "10.255.0.2/32 add=false") {
			dels++
		}
		if strings.Contains(call, "10.255.0.1/32") {
			t.Errorf("unchanged address reprogrammed: %s", call)
		}
	}
	if adds != 1 || dels != 1 {
		t.Fatalf("adds=%d dels=%d, want 1/1: %q", adds, dels, api.calls)
	}
}

func TestVrfDeleteRefusedWhileBound(t *testing.T) {
	d, _ := newEntityDriver(t)

	if err := d.ApplyEntity("vrf", "vrf-1",
		&upv1.Entity{Kind: &upv1.Entity_Vrf{Vrf: &upv1.Vrf{Id: "vrf-1"}}}); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyEntity("core_interface", "ci-lo0", loopbackCI("vrf-1")); err != nil {
		t.Fatal(err)
	}

	if err := d.DeleteEntity("vrf", "vrf-1"); err == nil {
		t.Fatal("deleting a bound vrf must be refused")
	}
	if err := d.DeleteEntity("core_interface", "ci-lo0"); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteEntity("vrf", "vrf-1"); err != nil {
		t.Fatal(err)
	}
}

func TestUplinkVlanOwnsSubifAndTeardownUsesDeleteSubif(t *testing.T) {
	d, api := newEntityDriver(t)

	e := &upv1.Entity{Kind: &upv1.Entity_CoreInterface{
		CoreInterface: &upv1.CoreInterface{
			Id:            "ci-up0",
			Kind:          &upv1.CoreInterface_Uplink{Uplink: &upv1.CoreUplink{Port: "access0", Vlan: 50}},
			Ipv4Addresses: []string{"192.0.2.1/30"},
			Enabled:       true,
		},
	}}
	if err := d.ApplyEntity("core_interface", "ci-up0", e); err != nil {
		t.Fatal(err)
	}
	if api.calls[0] != fmt.Sprintf("create_subif parent=1 sub=%d flags=18 50/0 -> 101", 50<<12) {
		t.Fatalf("first call = %q", api.calls[0])
	}

	api.calls = nil
	if err := d.DeleteEntity("core_interface", "ci-up0"); err != nil {
		t.Fatal(err)
	}
	// Every address in one call (rule 12).
	assertCalls(t, api.calls, []string{
		"addr 101 del_all",
		"delete_subif 101",
	})
}

func TestUntaggedUplinkNeverDeletesThePort(t *testing.T) {
	d, api := newEntityDriver(t)

	e := &upv1.Entity{Kind: &upv1.Entity_CoreInterface{
		CoreInterface: &upv1.CoreInterface{
			Id:            "ci-up0",
			Kind:          &upv1.CoreInterface_Uplink{Uplink: &upv1.CoreUplink{Port: "access0"}},
			Ipv4Addresses: []string{"192.0.2.1/30"},
			Enabled:       true,
		},
	}}
	if err := d.ApplyEntity("core_interface", "ci-up0", e); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	if err := d.DeleteEntity("core_interface", "ci-up0"); err != nil {
		t.Fatal(err)
	}
	// The port stays up: it is still named (ADR 0052 point 5), and its
	// admin state is no longer the uplink's to give.
	assertCalls(t, api.calls, []string{
		"addr 1 del_all",
	})
}

func TestCoreIfHonestRefusals(t *testing.T) {
	d, _ := newEntityDriver(t)

	// Without the namespace there is no label table to size and no
	// mirror to carry the labels (ADR 0057 point 4): refused by name.
	mpls := loopbackCI("")
	mpls.GetCoreInterface().MplsEnabled = true
	if err := d.ApplyEntity("core_interface", "ci-lo0", mpls); err == nil || !strings.Contains(err.Error(), "netns") {
		t.Fatalf("mpls_enabled without a namespace: %v", err)
	}

	mirror := &upv1.Entity{Kind: &upv1.Entity_CoreInterface{
		CoreInterface: &upv1.CoreInterface{
			Id:   "ci-up0",
			Kind: &upv1.CoreInterface_Uplink{Uplink: &upv1.CoreUplink{Port: "access0", KernelMirror: true}},
		},
	}}
	// Without the namespace setting linux-cp is not loaded, so the
	// mirror is refused by name rather than half made.
	if err := d.ApplyEntity("core_interface", "ci-up0", mirror); err == nil || !strings.Contains(err.Error(), "netns") {
		t.Fatalf("kernel_mirror without a namespace: %v", err)
	}

	if err := d.ApplyEntity("core_interface", "ci-x",
		loopbackCI("vrf-missing")); err == nil {
		t.Fatal("unknown vrf must be refused")
	}
}

// The unnumbered borrow is what lets a discover reach the punt before
// any session exists (found live: blaster discovers died at
// ip4-not-enabled until the AC borrowed L3 from a loopback).
func TestCircuitBorrowsAndReturnsUnnumbered(t *testing.T) {
	d, api := newEntityDriver(t)

	if err := d.ApplyEntity("core_interface", "ci-lo0",
		loopbackCI("", "10.255.0.1/32")); err != nil {
		t.Fatal(err)
	}
	loop, _ := d.circuits.coreIfByID("ci-lo0")
	api.calls = nil

	ac := qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)
	ac.GetAttachmentCircuit().UnnumberedCoreInterfaceId = "ci-lo0"
	if err := d.ApplyEntity("attachment_circuit", "ac-1", ac); err != nil {
		t.Fatal(err)
	}
	borrowed := fmt.Sprintf("unnumbered 102 borrows-from %d add=true", loop.SwIfIndex)
	found := false
	for _, call := range api.calls {
		if call == borrowed {
			found = true
		}
	}
	if !found {
		t.Fatalf("no borrow call in %q", api.calls)
	}

	// A lender in the default instance borrows in one call: the new
	// sub-interface is in the default tables already (rule 12).
	assertCalls(t, filterCalls(api.calls, "set_table", "unnumbered"), []string{borrowed})

	// Removing the reference unborrows without touching the rest; the
	// circuit never left the default tables, so none are bound.
	api.calls = nil
	ac.GetAttachmentCircuit().UnnumberedCoreInterfaceId = ""
	if err := d.ApplyEntity("attachment_circuit", "ac-1", ac); err != nil {
		t.Fatal(err)
	}
	unborrowed := fmt.Sprintf("unnumbered 102 borrows-from %d add=false", loop.SwIfIndex)
	assertCalls(t, api.calls, []string{unborrowed})

	// Unknown lender is refused, not guessed.
	ac.GetAttachmentCircuit().UnnumberedCoreInterfaceId = "ci-missing"
	if err := d.ApplyEntity("attachment_circuit", "ac-1", ac); err == nil {
		t.Fatal("unknown core interface must be refused")
	}
}

func TestCircuitJoinsItsLendersTablesBeforeBorrowing(t *testing.T) {
	// A loopback in an L3VRF lends its VRF: VPP refuses the borrow
	// across tables, so the circuit is moved into the lender's tables
	// first, both families, and back to the default ones on unborrow.
	d, api := newEntityDriver(t)
	if err := d.ApplyEntity("vrf", "customer-a", vrfEntity("customer-a")); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyEntity("core_interface", "ci-lo-a",
		loopbackCI("customer-a", "192.168.123.1/24")); err != nil {
		t.Fatal(err)
	}
	loop, _ := d.circuits.coreIfByID("ci-lo-a")
	table, _ := d.circuits.vrfTable("customer-a")
	api.calls = nil

	ac := qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)
	ac.GetAttachmentCircuit().UnnumberedCoreInterfaceId = "ci-lo-a"
	if err := d.ApplyEntity("attachment_circuit", "ac-1", ac); err != nil {
		t.Fatal(err)
	}
	want := []string{
		fmt.Sprintf("set_table 102 ip6=false table=%d", table),
		fmt.Sprintf("set_table 102 ip6=true table=%d", table),
		fmt.Sprintf("unnumbered 102 borrows-from %d add=true", loop.SwIfIndex),
	}
	got := make([]string, 0, 3)
	for _, call := range api.calls {
		if strings.HasPrefix(call, "set_table") || strings.HasPrefix(call, "unnumbered") {
			got = append(got, call)
		}
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("table and borrow calls = %q, want %q", got, want)
	}

	// Another lender in the same VRF: the borrow repoints in one call,
	// no unborrow and no table bind (rule 12; it was six calls).
	if err := d.ApplyEntity("core_interface", "ci-lo-a2",
		loopbackCI("customer-a", "192.168.124.1/24")); err != nil {
		t.Fatal(err)
	}
	loop2, _ := d.circuits.coreIfByID("ci-lo-a2")
	api.calls = nil
	ac.GetAttachmentCircuit().UnnumberedCoreInterfaceId = "ci-lo-a2"
	if err := d.ApplyEntity("attachment_circuit", "ac-1", ac); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{fmt.Sprintf("unnumbered 102 borrows-from %d add=true", loop2.SwIfIndex)})

	// A lender in the default instance: the borrow drops (VPP refuses a
	// table bind while it holds), the tables move, the new borrow lands.
	if err := d.ApplyEntity("core_interface", "ci-lo0", loopbackCI("", "10.255.0.1/32")); err != nil {
		t.Fatal(err)
	}
	loop0, _ := d.circuits.coreIfByID("ci-lo0")
	api.calls = nil
	ac.GetAttachmentCircuit().UnnumberedCoreInterfaceId = "ci-lo0"
	if err := d.ApplyEntity("attachment_circuit", "ac-1", ac); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{
		fmt.Sprintf("unnumbered 102 borrows-from %d add=false", loop2.SwIfIndex),
		"set_table 102 ip6=false table=0",
		"set_table 102 ip6=true table=0",
		fmt.Sprintf("unnumbered 102 borrows-from %d add=true", loop0.SwIfIndex),
	})

	// Back to the VRF, then the teardown returns the circuit to the
	// default tables.
	ac.GetAttachmentCircuit().UnnumberedCoreInterfaceId = "ci-lo-a"
	if err := d.ApplyEntity("attachment_circuit", "ac-1", ac); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	if err := d.DeleteEntity("attachment_circuit", "ac-1"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fmt.Sprint(api.calls), "set_table 102 ip6=false table=0") {
		t.Fatalf("teardown left the circuit in the VRF: %q", api.calls)
	}
}

// filterCalls keeps the calls that start with one of the prefixes.
func filterCalls(calls []string, prefixes ...string) []string {
	var out []string
	for _, c := range calls {
		for _, p := range prefixes {
			if strings.HasPrefix(c, p) {
				out = append(out, c)
				break
			}
		}
	}
	return out
}

func TestTeardownUnborrowsBeforeDeleting(t *testing.T) {
	d, api := newEntityDriver(t)

	if err := d.ApplyEntity("core_interface", "ci-lo0",
		loopbackCI("", "10.255.0.1/32")); err != nil {
		t.Fatal(err)
	}
	ac := qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)
	ac.GetAttachmentCircuit().UnnumberedCoreInterfaceId = "ci-lo0"
	if err := d.ApplyEntity("attachment_circuit", "ac-1", ac); err != nil {
		t.Fatal(err)
	}
	api.calls = nil

	if err := d.DeleteEntity("attachment_circuit", "ac-1"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(api.calls[0], "add=false") ||
		!strings.Contains(api.calls[0], "unnumbered") {
		t.Fatalf("first teardown call = %q, want the unborrow", api.calls[0])
	}
}

// ADR 0036 points 2, 4 and 5 at the driver: a circuit runs the filter
// from its creation, the entity becomes one plugin add carrying the
// circuit's exact tags and the port's MAC as the local identity, a
// re-assert programs nothing, a delete is the plugin's delete by
// circuit and address, and a changed MAC is a delete and an add.
func TestIpoeSessionProgramsThePlugin(t *testing.T) {
	d, api := withIpoe(t)
	if err := d.ApplyEntity("attachment_circuit", "ac-1",
		qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(api.calls, "ipoe filter 101 enable=true") {
		t.Fatalf("the circuit does not run the filter: %v", api.calls)
	}
	api.calls = nil

	sess := &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: "sess-1", AcId: "ac-1", ClientMac: "02:00:00:00:00:07",
		Addressing: &upv1.SubscriberAddressing{Ipv4Address: "10.1.1.10"},
	}}}
	if err := d.ApplyEntity("ipoe_session", "sess-1", sess); err != nil {
		t.Fatal(err)
	}
	const add = "ipoe add client=02:00:00:00:00:07 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=10.1.1.10 table=0"
	assertCalls(t, api.calls, []string{add})

	// Re-assert: nothing reprogrammed.
	api.calls = nil
	if err := d.ApplyEntity("ipoe_session", "sess-1", sess); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)

	// A changed MAC: the one add changes the session in place (bng_ipoe
	// 1.3's upsert), no delete before it.
	sess.GetIpoeSession().ClientMac = "02:00:00:00:00:08"
	if err := d.ApplyEntity("ipoe_session", "sess-1", sess); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{
		"ipoe add client=02:00:00:00:00:08 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=10.1.1.10 table=0"})

	// A new IPv4 address names nothing of the old session, so the add
	// would program a second one beside it: the old one leaves first.
	api.calls = nil
	sess.GetIpoeSession().GetAddressing().Ipv4Address = "10.1.1.20"
	mustApply(t, d, "ipoe_session", "sess-1", sess)
	assertCalls(t, api.calls, []string{"ipoe del if=101 ip=10.1.1.10",
		"ipoe add client=02:00:00:00:00:08 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=10.1.1.20 table=0"})
	sess.GetIpoeSession().GetAddressing().Ipv4Address = "10.1.1.10"
	mustApply(t, d, "ipoe_session", "sess-1", sess)

	api.calls = nil
	if err := d.DeleteEntity("ipoe_session", "sess-1"); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"ipoe del if=101 ip=10.1.1.10"})

	// The circuit's teardown clears the filter before the index can be
	// reused, as it clears the punts.
	api.calls = nil
	if err := d.DeleteEntity("attachment_circuit", "ac-1"); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(api.calls, "ipoe filter 101 enable=false") {
		t.Fatalf("the filter outlived the circuit: %v", api.calls)
	}
}

// Without bng_ipoe a circuit is programmed without the filter and an
// IpoeSession is refused by name: the Hello does not advertise IPoE,
// so the CP never sends one (ADR 0036 point 6).
func TestIpoeSessionRefusedWithoutThePlugin(t *testing.T) {
	d, api := newEntityDriver(t)
	if err := d.ApplyEntity("attachment_circuit", "ac-1",
		qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)); err != nil {
		t.Fatal(err)
	}
	for _, c := range api.calls {
		if strings.HasPrefix(c, "ipoe filter") {
			t.Fatalf("filter programmed without the plugin: %v", api.calls)
		}
	}
	sess := &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: "sess-1", AcId: "ac-1", ClientMac: "02:00:00:00:00:07",
		Addressing: &upv1.SubscriberAddressing{Ipv4Address: "10.1.1.10"},
	}}}
	if err := d.ApplyEntity("ipoe_session", "sess-1", sess); err == nil || !strings.Contains(err.Error(), "bng_ipoe is not loaded") {
		t.Fatalf("err = %v, want the plugin's absence named", err)
	}
}

func TestIpoeSessionRefusedUntilCircuitExists(t *testing.T) {
	d, _ := withIpoe(t)
	sess := &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: "sess-1", AcId: "ac-none", ClientMac: "02:00:00:00:00:07",
		Addressing: &upv1.SubscriberAddressing{Ipv4Address: "10.1.1.10"},
	}}}
	if err := d.ApplyEntity("ipoe_session", "sess-1", sess); err == nil {
		t.Fatal("session before its circuit must be refused (agent retry converges it)")
	}
}
