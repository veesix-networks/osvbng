// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// The PppoeSession entity on bng_pppoe (ADR 0034): the driver turns the
// contract's session into the plugin's add, derives what the plugin
// cannot know on its own (the tags from the circuit's shape, the local
// MAC from the port or its group, the table from the VRF), adopts the
// plugin's sessions after an agent restart, gates a group's ports for
// the echo rule (ADR 0032 point 8) and turns the plugin's keepalive
// event into the contract's SessionEvent.
package vpp

import (
	"cmp"
	"context"
	"fmt"
	"net"
	"strings"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/interface_types"
)

// pppoeKey is how the plugin names a session (rfc2516 section 4) and
// how its event names one; the MAC is kept in net's lower-case form.
type pppoeKey struct {
	SessionID uint16
	ClientMAC string
}

// pppoeSess is one programmed PPPoE session: the contract id, where it
// sits, the plugin's view of it, and the link's RA parameters as
// bng_srg holds them (ADR 0041 amendment point 1), nil for none.
type pppoeSess struct {
	ID   string
	ACID string
	Port string
	pppoeDetail
	RA *raParams
	// The scheduler profile the detail's scheduler was resolved from
	// (ADR 0060 point 4), "" for none, so a profile change finds the
	// sessions to re-apply; not part of sameSession, since the shape
	// it resolved to is.
	SchedulerProfile string
	// Index is bng_pppoe's index of the session in this VPP life, what
	// a bridge add names it by (rule 5: never leaves the driver).
	Index uint32
	// Bridge is the tunnel half of a LAC session (ADR 0079 point 5),
	// nil for a session that terminates here.
	Bridge *pppoeBridge
}

// pppoeBridge is the bng_l2tp session a bridged PppoeSession names: the
// tunnel entity it was programmed in ("" when adoption found it and no
// entity has named it since), its key and its arguments.
type pppoeBridge struct {
	TunnelID string
	Key      l2tpSessionKey
	Args     l2tpBridgeArgs
}

func (s *pppoeSess) key() pppoeKey { return pppoeKey{s.SessionID, s.ClientMAC} }

// raTarget is the link as bng_srg's RA sender names it: the circuit,
// the session id and the peer's MAC, with the tags of the frame, and
// the session's group, the identity the link's RA is sourced from
// (ADR 0065 point 4).
func (s *pppoeSess) raTarget() raTarget {
	return raTarget{swIfIndex: s.EncapSwIfIndex, sessionID: s.SessionID, clientMAC: s.ClientMAC,
		outer: s.Outer, inner: s.Inner, outerTPID: s.TPID, srg: s.Group}
}

// sameSession reports whether two records program the same plugin
// line in the same place, the link's RA aside.
func (s *pppoeSess) sameSession(o *pppoeSess) bool {
	return s.pppoeDetail == o.pppoeDetail && s.ACID == o.ACID && s.Port == o.Port
}

// pppoeDefaultMTU is rfc2516 section 7's bound on the MRU, used when the
// CP left ppp_mtu unset.
const pppoeDefaultMTU = 1492

// mssValues is the entity's MssClamp as a session plugin takes it (ADR
// 0043 point 3): both values when the clamp is enabled, 0 and 0 when it
// is absent or disabled. An enabled clamp on a plugin whose capability
// lacks it is refused by name, like an IPv6 member on a plugin that
// says ipv6 false: the CP has no gate for it and the refusal is what
// EntityStatus and the audit show. A value above a u16 is the CP's
// error and is refused too.
func mssValues(c *upv1.MssClamp, supported bool, plugin string) (uint16, uint16, error) {
	if !c.GetEnabled() {
		return 0, 0, nil
	}
	if !supported {
		return 0, 0, fmt.Errorf("tcp mss clamp enabled on a %s that does not clamp the MSS", plugin)
	}
	if c.GetIpv4Mss() > 0xffff || c.GetIpv6Mss() > 0xffff {
		return 0, 0, fmt.Errorf("tcp mss clamp %d/%d is not a 16 bit MSS", c.GetIpv4Mss(), c.GetIpv6Mss())
	}
	return uint16(c.GetIpv4Mss()), uint16(c.GetIpv6Mss()), nil
}

// circuitTags derives the exact encapsulation of a session's frames
// from the circuit it was learnt on, for both session plugins. A
// circuit matching any inner tag has no inner tag to give, so the
// session names its line (contract v0.31 inner_vlan, ADR 0129 point 2);
// one that names none is refused rather than tagged wrongly. On a
// circuit with exact tags the session's is not read: the circuit's are
// the frame's.
func circuitTags(c *circuit, line uint32, capable bool, plugin string) (outer, inner, tpid uint16, err error) {
	if !c.OwnsSubif {
		return 0, 0, 0, nil
	}
	outer, inner = uint16(c.SubID>>12), uint16(c.SubID&0xfff)
	if c.anyInner() {
		switch {
		case !capable:
			return 0, 0, 0, fmt.Errorf("circuit %q matches any inner tag on a %s that holds no session to one", c.ACID, plugin)
		case line == 0 || line > 4094:
			return 0, 0, 0, fmt.Errorf("circuit %q matches any inner tag and the session's inner_vlan is %d", c.ACID, line)
		}
		inner = uint16(line)
	}
	return outer, inner, c.outerTPID(), nil
}

// outerTPID is the type of the circuit's outer tag, on every frame that
// leaves on it, whoever built the frame.
func (c *circuit) outerTPID() uint16 {
	if c.SubifFlags&uint32(interface_types.SUB_IF_API_FLAG_DOT1AD) != 0 {
		// An adopted circuit has the flag alone until its entity is
		// applied again, which is before any session's.
		return cmp.Or(c.STag, tpidDot1ad)
	}
	return tpidDot1q
}

func (d *Driver) applyPppoeSession(id string, sess *upv1.PppoeSession) error {
	if sess == nil {
		return fmt.Errorf("pppoe_session %s: empty entity", id)
	}
	if d.PuntCapabilities().Pppoe == nil {
		// The CP gates PPPoE on the capability (ADR 0032 point 5), so
		// this is a CP that ignored the Hello; refused by name.
		return fmt.Errorf("pppoe_session %s: bng_pppoe is not loaded on this dataplane", id)
	}
	addressing := sess.GetAddressing()
	hasIPv6 := addressing.GetSlaacPrefix() != "" || addressing.GetDelegatedPrefix() != "" ||
		addressing.GetIpv6Address() != "" || addressing.GetIpv6NextHop() != ""
	bridge := sess.GetL2Tp()
	if bridge != nil {
		// A LAC session's PPP goes to the LNS whole (ADR 0071 point 4,
		// ADR 0079 point 5), so nothing of it is terminated here: no
		// address, clamp, echo, framed route or link RA. bng_pppoe
		// refuses each beside the bridge; refused here by name first.
		if addressing.GetIpv4Address() != "" || hasIPv6 || len(addressing.GetFramedRoutes()) > 0 ||
			sess.GetServices().GetMssClamp().GetEnabled() || sess.GetLcpEchoOffload().GetEnabled() || sess.GetIpv6Ra() != nil {
			return fmt.Errorf("pppoe_session %s: a session handed off to l2tp carries no address, clamp, echo, framed route or ipv6_ra", id)
		}
	}
	// A session with no address in either family and no member is
	// taken as it stands: it is the first install of a session being
	// handed off (TR-459 6.4, L2TP-TR-24; ADR 0071 point 4: the session
	// exists here before its tunnel is found, and the member arrives as
	// a change in place, applyPppoeBridged with the session held).
	// bng_pppoe holds "IPv4, IPv6, both, or neither yet" (bng_pppoe.h,
	// the session; bng_pppoe_session_add refuses no addressless add):
	// the session routes nothing and its PPP control is punted.
	// IPv6 members on a bng_pppoe that says ipv6 false are refused by
	// name: the CP gates the family on the capability, so this is a CP
	// that ignored it.
	if hasIPv6 && !d.PuntCapabilities().Pppoe.IPv6 {
		return fmt.Errorf("pppoe_session %s: ipv6 members on a bng_pppoe that does not forward IPv6", id)
	}
	// The link's RA (ADR 0041 amendment point 1) is bng_srg's sender's,
	// framed in the session; a dataplane without it refuses the field
	// by name, as the circuit's RA does.
	var ra *raParams
	if sess.GetIpv6Ra() != nil {
		if srg := d.PuntCapabilities().Srg; srg == nil || !srg.NaResponder || !srg.RaSender {
			return fmt.Errorf("pppoe_session %s: ipv6_ra needs bng_srg's RA sender, which this dataplane lacks", id)
		}
		rendered, err := renderRA(sess.GetIpv6Ra(), true)
		if err != nil {
			return fmt.Errorf("pppoe_session %s: %w", id, err)
		}
		ra = rendered
	}
	if sid := sess.GetPppoeSessionId(); sid == 0 || sid >= 0xffff {
		return fmt.Errorf("pppoe_session %s: session id %d is not a session (rfc2516 section 4)", id, sid)
	}
	// Contract v0.15 (ADR 0073 point 3): a handoff member makes the
	// session a LAC's, which needs bng_l2tp's bridge (both arcs exist
	// only with bng_pppoe loaded beside it); without it the session is
	// refused whole rather than terminated locally.
	var l2tpCaps *L2tpCapabilities
	if bridge != nil {
		c, err := d.l2tpCaps("pppoe_session " + id)
		if err != nil {
			return err
		}
		if !c.LacBridge {
			return fmt.Errorf("pppoe_session %s: bng_l2tp bridges no session to bng_pppoe here", id)
		}
		l2tpCaps = c
	}
	circuit, ok := d.circuits.circuitByAC(sess.GetAcId())
	if !ok {
		return fmt.Errorf("pppoe_session %s: attachment_circuit %q not programmed", id, sess.GetAcId())
	}
	outer, inner, tpid, err := circuitTags(circuit, sess.GetInnerVlan(), d.PuntCapabilities().Pppoe.AnyInnerVlan, "bng_pppoe")
	if err != nil {
		return fmt.Errorf("pppoe_session %s: %w", id, err)
	}
	table := uint32(0)
	if vrfID := addressing.GetVrfId(); vrfID != "" {
		t, ok := d.circuits.vrfTable(vrfID)
		if !ok {
			return fmt.Errorf("pppoe_session %s: vrf %q not programmed", id, vrfID)
		}
		table = t
	}
	// The MAC the session answers from is its group's virtual MAC
	// whatever the group's state here (TR-459 4.4.6: the same on every
	// member), the port's own on an ungrouped port; the group is the
	// entity's or the port's one (sessionGroup). A port that joins a
	// group after its sessions exist keeps them on the port MAC until
	// they are re-applied (ADR 0034, recorded gap).
	group, err := d.sessionGroup(circuit.PortName, sess.GetSrgId())
	if err != nil {
		return fmt.Errorf("pppoe_session %s: %w", id, err)
	}
	groupID := ""
	var localMAC net.HardwareAddr
	if group != nil {
		groupID, localMAC = group.id, group.vmac
	} else if mac, ok := d.circuits.PortMAC(circuit.PortName); ok {
		localMAC = mac
	} else {
		return fmt.Errorf("pppoe_session %s: no local MAC for port %q", id, circuit.PortName)
	}
	mtu := uint16(sess.GetPppMtu())
	if mtu == 0 {
		mtu = pppoeDefaultMTU
	}
	mss4, mss6, err := mssValues(sess.GetServices().GetMssClamp(), d.PuntCapabilities().Pppoe.MssClamp, "bng_pppoe")
	if err != nil {
		return fmt.Errorf("pppoe_session %s: %w", id, err)
	}
	framed, err := framedRoutesText(addressing.GetFramedRoutes(), d.PuntCapabilities().Pppoe.FramedRoutes, "bng_pppoe")
	if err != nil {
		return fmt.Errorf("pppoe_session %s: %w", id, err)
	}
	up, err := policerOfEntity(sess.GetServices().GetUpstreamPolicer(), d.PuntCapabilities().Pppoe.QosPolicer, "bng_pppoe")
	if err != nil {
		return fmt.Errorf("pppoe_session %s: upstream: %w", id, err)
	}
	down, err := policerOfEntity(sess.GetServices().GetDownstreamPolicer(), d.PuntCapabilities().Pppoe.QosPolicer, "bng_pppoe")
	if err != nil {
		return fmt.Errorf("pppoe_session %s: downstream: %w", id, err)
	}
	ds := sess.GetServices().GetDownstreamScheduler()
	profile, _ := d.circuits.schedulerProfile(ds.GetProfileId())
	sched, err := schedulerOfEntity(ds, profile, d.PuntCapabilities().Pppoe.QosScheduler, "bng_pppoe")
	if err != nil {
		return fmt.Errorf("pppoe_session %s: %w", id, err)
	}
	off := sess.GetLcpEchoOffload()
	want := &pppoeSess{
		ID: id, ACID: sess.GetAcId(), Port: circuit.PortName, SchedulerProfile: ds.GetProfileId(),
		pppoeDetail: pppoeDetail{
			SessionID: uint16(sess.GetPppoeSessionId()),
			ClientMAC: strings.ToLower(sess.GetClientMac()), LocalMAC: localMAC.String(),
			EncapSwIfIndex: circuit.SwIfIndex, Outer: outer, Inner: inner, TPID: tpid,
			IPv4: addressing.GetIpv4Address(), SLAAC: addressing.GetSlaacPrefix(),
			DelegatedPrefix: addressing.GetDelegatedPrefix(), IPv6: addressing.GetIpv6Address(),
			LinkLocal: addressing.GetIpv6NextHop(), TableID: table, MTU: mtu, MSS4: mss4, MSS6: mss6,
			Echo: pppoeEcho{Enabled: off.GetEnabled(), Interval: off.GetIntervalSeconds(),
				MaxMissed: off.GetMaxMissed(), TxMagic: off.GetTxMagic(), RxMagic: off.GetRxMagic()},
			FramedRoutes: framed,
			UpPolicer:    up, DownPolicer: down, DownScheduler: sched,
			Group: groupID,
		},
	}

	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()

	if bridge != nil {
		return d.applyPppoeBridged(ctx, api, want, bridge, l2tpCaps)
	}

	// prev is what the add reshapes: the session this entity programmed,
	// or one adoption found in the plugin under the same identity,
	// claimed by the entity that names it (UPS-12). The link's RA is
	// not in the dump, so a claim asserts it; bng_srg holds an
	// identical one already and changes nothing.
	prev, ok := d.circuits.pppoeByID(id)
	if ok && prev.sameSession(want) {
		// Full-sync re-assert, or only the link's RA changed: the RA
		// applies in place and the session line is not rewritten.
		return d.applyLinkRA(ctx, api, prev, ra)
	}
	if !ok {
		if orphan, found := d.circuits.takePppoeOrphan(want.key()); found {
			if orphan.pppoeDetail == want.pppoeDetail {
				want.Index = orphan.Index
				d.circuits.putPppoe(want)
				return d.applyLinkRA(ctx, api, want, ra)
			}
			orphan.ID = id
			prev = orphan
		}
	}
	if prev != nil && (prev.key() != want.key() || prev.EncapSwIfIndex != want.EncapSwIfIndex) {
		// A new session id or peer MAC is another session (rfc2516
		// section 4), and another circuit is another place for it: the
		// plugin refuses the identity on a second circuit (an id
		// collision is what that looks like), and the link's RA is
		// keyed by both, so the old one leaves first.
		if err := d.teardownPppoe(ctx, api, prev); err != nil {
			return err
		}
		prev = nil
	}
	if prev != nil && !d.PuntCapabilities().Pppoe.Replace {
		// A change is the one add (bng_pppoe 1.4's upsert, ADR 0047);
		// the delete and add it replaced left a round trip with the
		// session gone, its upstream dropped and its routes withdrawn.
		return fmt.Errorf("pppoe_session %s: bng_pppoe cannot change a session in place (no replace capability)", id)
	}
	idx, err := api.PppoeSessionAdd(ctx, &want.pppoeDetail)
	if err != nil {
		return fmt.Errorf("pppoe_session %s: %w", id, sessionVerdict(err))
	}
	want.Index = idx
	if prev != nil {
		// Same circuit, same identity: the link RA bng_srg holds is
		// still this session's, and changes only if its parameters do.
		want.RA = prev.RA
	}
	d.circuits.putPppoe(want)
	if prev != nil && prev.Bridge != nil {
		// The handoff member left: the add above cleared it in
		// bng_pppoe, so the access half names nothing bridged before
		// the tunnel half goes (bng_l2tp docs/API.md: "the access
		// session's member is cleared ... before the bridged session
		// is").
		if err := api.L2tpSessionDel(ctx, prev.Bridge.Key); err != nil {
			return fmt.Errorf("pppoe_session %s: the l2tp half: %w", id, err)
		}
	}
	return d.applyLinkRA(ctx, api, want, ra)
}

// applyPppoeBridged programs a LAC session: bng_pppoe's half and
// bng_l2tp's half, each naming the other's index (ADR 0079 point 5).
// The order is the plugins' (design/l2tp.md, "As built (vbng #558)"):
// the PppoeSession, the bridge add with its index, the PppoeSession
// again with the index that returned. A session the driver already
// holds skips the first call, a bridge already as wanted skips the
// second, and an access half already naming that bridge skips the
// third, so a re-assert is no call (rule 12).
func (d *Driver) applyPppoeBridged(ctx context.Context, api apiClient, want *pppoeSess, b *upv1.L2TpBridge, c *L2tpCapabilities) error {
	id := want.ID
	localID, err := l2tpID("local session id", b.GetLocalSessionId(), false)
	if err != nil {
		return fmt.Errorf("pppoe_session %s: %w", id, err)
	}
	peerID, err := l2tpID("peer session id", b.GetPeerSessionId(), false)
	if err != nil {
		return fmt.Errorf("pppoe_session %s: %w", id, err)
	}
	hasDSCP, dscp, err := l2tpDSCP(b.SessionDscp, c)
	if err != nil {
		return fmt.Errorf("pppoe_session %s: session %w", id, err)
	}

	d.l2tpMu.Lock()
	defer d.l2tpMu.Unlock()
	st := d.l2tpLocked()
	tunnelIdx, ok := st.tunnelIndex(b.GetTunnelId())
	if !ok {
		return fmt.Errorf("pppoe_session %s: l2tp_tunnel %q not programmed", id, b.GetTunnelId())
	}
	args := l2tpBridgeArgs{TunnelIndex: tunnelIdx, LocalID: localID, PeerID: peerID, HasDSCP: hasDSCP, DSCP: dscp}
	key := l2tpSessionKey{tunnelIdx, localID}

	prev, ok := d.circuits.pppoeByID(id)
	if !ok {
		if orphan, found := d.circuits.takePppoeOrphan(want.key()); found {
			orphan.ID = id
			prev = orphan
		}
	}
	if prev != nil && (prev.key() != want.key() || prev.EncapSwIfIndex != want.EncapSwIfIndex) {
		// Another PPPoE session (rfc2516 section 4), as in the
		// terminated path: the old one and its bridge leave first.
		if err := d.teardownPppoe(ctx, api, prev); err != nil {
			return err
		}
		prev = nil
	}

	// 1. The access half, for its index.
	if prev == nil {
		unbridged := want.pppoeDetail
		idx, err := api.PppoeSessionAdd(ctx, &unbridged)
		if err != nil {
			return fmt.Errorf("pppoe_session %s: %w", id, err)
		}
		prev = &pppoeSess{ID: id, ACID: want.ACID, Port: want.Port, pppoeDetail: unbridged, Index: idx}
		d.circuits.putPppoe(prev)
	}
	args.Access = prev.Index

	// 2. The tunnel half naming it.
	l2tpIdx := prev.L2tpIndex
	if prev.Bridge == nil || prev.Bridge.Args != args || !prev.L2tpBridged {
		idx, err := api.L2tpBridgeAdd(ctx, &args)
		if err != nil {
			return fmt.Errorf("pppoe_session %s: %w", id, err)
		}
		l2tpIdx = idx
	}

	// 3. The access half naming the tunnel half.
	want.L2tpBridged, want.L2tpIndex = true, l2tpIdx
	want.Index = prev.Index
	if !prev.sameSession(want) {
		idx, err := api.PppoeSessionAdd(ctx, &want.pppoeDetail)
		if err != nil {
			return fmt.Errorf("pppoe_session %s: %w", id, err)
		}
		want.Index = idx
	}
	old := prev.Bridge
	want.Bridge = &pppoeBridge{TunnelID: b.GetTunnelId(), Key: key, Args: args}
	want.RA = prev.RA
	d.circuits.putPppoe(want)
	if old != nil && old.Key != key {
		// Another tunnel or local id is another L2TP session; the access
		// half names the new one already, so the old one goes last.
		if err := api.L2tpSessionDel(ctx, old.Key); err != nil {
			return fmt.Errorf("pppoe_session %s: the old l2tp half: %w", id, err)
		}
	}
	// A terminated session that became a LAC's had a link RA; the
	// bridged session has none (refused above).
	return d.applyLinkRA(ctx, api, want, nil)
}

// applyLinkRA brings the link's RA in bng_srg to ra (ADR 0041
// amendment point 1): set or re-set in place when it differs from
// what the plugin holds, cleared when nil, nothing when equal. The
// record keeps what the plugin holds, so a failed call is retried by
// the next re-assert and never believed.
func (d *Driver) applyLinkRA(ctx context.Context, api apiClient, s *pppoeSess, ra *raParams) error {
	if raEqual(s.RA, ra) {
		return nil
	}
	var err error
	if ra == nil {
		err = api.SrgRaConfig(ctx, s.raTarget(), nil, false)
	} else {
		err = api.SrgRaConfig(ctx, s.raTarget(), ra, true)
	}
	if err != nil {
		return fmt.Errorf("pppoe_session %s: link ra: %w", s.ID, err)
	}
	s.RA = ra
	return nil
}

func (d *Driver) deletePppoeSession(id string) error {
	s, ok := d.circuits.pppoeByID(id)
	if !ok {
		return nil // idempotent on the SCi, like every entity
	}
	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	return d.teardownPppoe(ctx, api, s)
}

func (d *Driver) teardownPppoe(ctx context.Context, api apiClient, s *pppoeSess) error {
	// The link's RA leaves before the session (the plugin sends no
	// final RA on a link delete; the session's teardown is the peer's
	// signal), keyed by the same identity the session is.
	if err := d.applyLinkRA(ctx, api, s, nil); err != nil {
		return err
	}
	if err := api.PppoeSessionDel(ctx, s.SessionID, s.ClientMAC); err != nil {
		return fmt.Errorf("pppoe_session %s: %w", s.ID, err)
	}
	d.circuits.deletePppoe(s.ID)
	// A LAC session's access half goes first, so nothing hands a frame
	// to the tunnel half once it is gone (bng_l2tp docs/API.md).
	if s.Bridge != nil {
		if err := api.L2tpSessionDel(ctx, s.Bridge.Key); err != nil {
			return fmt.Errorf("pppoe_session %s: the l2tp half: %w", s.ID, err)
		}
	}
	return nil
}

// adoptPppoeSessions reads what bng_pppoe holds and keeps it as
// orphans until the mirror's re-apply names each one (ADR 0022). A
// session on an interface the registry does not know as a circuit is
// left alone and counted, like any object that is not ours.
func (d *Driver) adoptPppoeSessions(ctx context.Context, api apiClient, rep *adoptReport) error {
	details, err := api.PppoeSessionDump(ctx)
	if err != nil {
		return fmt.Errorf("adopt: %w", err)
	}
	for _, det := range details {
		acID, ok := d.circuits.ACID(det.EncapSwIfIndex)
		port, okPort := d.circuits.PortName(det.EncapSwIfIndex)
		if !ok || !okPort {
			rep.Unknown++
			d.sample.Warn("pppoe session on an interface that is not a circuit, left alone",
				"session_id", det.SessionID, "client_mac", det.ClientMAC, "sw_if_index", det.EncapSwIfIndex)
			continue
		}
		s := &pppoeSess{ACID: acID, Port: port, pppoeDetail: det.pppoeDetail, Index: det.Index}
		if det.L2tpBridged {
			// The tunnel half adoption read from bng_l2tp (adoptL2tp
			// runs first), so the entity's re-apply claims both halves
			// without a call.
			d.l2tpMu.Lock()
			if o, found := d.l2tpLocked().takeBridgeOrphan(det.L2tpIndex); found {
				s.Bridge = &pppoeBridge{Key: o.key(), Args: o.Bridge}
			}
			d.l2tpMu.Unlock()
		}
		d.circuits.putPppoeOrphan(s)
		rep.Pppoe++
	}
	return nil
}

// gateGroup marks a group backup or active in the plugin (ADR 0032
// point 8; ADR 0034 point 4 as ADR 0065 point 4 moves the gate from
// the port to the group): one call per group whose state changes,
// never one per session and none for a group already where it is
// asked to be (rule 12: a group created active, or torn down while
// active, touches no gate). The plugin's group is the Srg entity id,
// the name the sessions carry. Nothing to do without the plugin; the
// CP admits no PPPoE there anyway. bng_l2tp's gate of its terminated
// sessions follows the same state (gateL2tpGroup). Callers hold
// groupMu.
func (d *Driver) gateGroup(ctx context.Context, api apiClient, id string, backup bool) error {
	if err := d.gateL2tpGroup(ctx, api, id, backup); err != nil {
		return err
	}
	if err := d.gateIpoeGroup(ctx, api, id, backup); err != nil {
		return err
	}
	if d.PuntCapabilities().Pppoe == nil {
		return nil
	}
	if d.gated[id] == backup {
		return nil
	}
	if err := api.PppoeSetGroupBackup(ctx, id, backup); err != nil {
		return fmt.Errorf("pppoe gate on %s: %w", id, err)
	}
	if d.gated == nil {
		d.gated = map[string]bool{}
	}
	if backup {
		d.gated[id] = true
	} else {
		delete(d.gated, id)
	}
	return nil
}

// adoptGates reads the groups bng_pppoe holds backup, so the first
// apply after an agent restart compares against the plugin rather
// than assuming every group active.
func (d *Driver) adoptGates(ctx context.Context, api apiClient) error {
	groups, err := api.PppoeGroupDump(ctx)
	if err != nil {
		return fmt.Errorf("adopt: %w", err)
	}
	d.gated = map[string]bool{}
	for _, g := range groups {
		if g.Backup {
			d.gated[g.Name] = true
		}
	}
	return nil
}

// watchKeepalives turns the plugin's timeout reports into the contract's
// SessionEvent for the agent, for as long as the attachment lives. The
// plugin names a session by its wire identity; a report for a session
// this driver does not hold (deleted since, or never ours) is counted
// and dropped, never guessed (rule 5).
func (d *Driver) watchKeepalives(ctx context.Context, api apiClient) {
	events, err := api.WatchPppoeKeepalives(ctx)
	if err != nil {
		d.log.Error("bng_pppoe keepalive events unavailable, timeouts will not reach the cp", "err", err)
		return
	}
	go func() {
		for ev := range events {
			d.onKeepalive(ev)
		}
	}()
}

func (d *Driver) onKeepalive(ev pppoeKeepalive) {
	id, ok := d.circuits.pppoeIDByKey(pppoeKey{ev.SessionID, strings.ToLower(ev.ClientMAC)})
	if !ok {
		d.eventsUnknown.Add(1)
		d.sample.Warn("keepalive timeout for a session this driver does not hold, dropped",
			"session_id", ev.SessionID, "client_mac", ev.ClientMAC)
		return
	}
	d.eventsForwarded.Add(1)
	if d.cfg.OnSessionEvent == nil {
		return
	}
	d.cfg.OnSessionEvent(&upv1.SessionEvent{
		SessionId:     id,
		Type:          upv1.SessionEvent_TYPE_KEEPALIVE_TIMEOUT,
		Detail:        fmt.Sprintf("%d echo intervals missed", ev.Missed),
		UpLocalTimeNs: uint64(time.Now().UnixNano()),
	})
}
