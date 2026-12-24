// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// The L2TP entities on bng_l2tp (design/l2tp.md, "The driver"; ADR 0079
// points 5 and 15, ADR 0080 points 5 to 7): an L2tpTunnel, an LNS's
// L2tpSession, a LAC's bridge member of a PppoeSession (pppoe.go) and
// an L2TP-transport AttachmentCircuit are each one upsert, and a
// re-assert that changes nothing is no call (rule 12). Each add returns
// the plugin's index of the object. The driver keeps that index for
// this VPP life only and uses it for three things that never leave it
// (rule 5): naming the tunnel in a session's add, naming one plugin's
// half of a bridged session to the other, and resolving a punt
// descriptor's handle back to the entity id it applied. A handle it
// cannot resolve is dropped and counted, never sent with an empty
// identity.
package vpp

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"path/filepath"
	"strings"
	"time"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/kernelnet"
)

// l2tpPPPDefaultMTU is the MRU of a session whose CP left ppp_mtu unset:
// rfc1661 section 6.1's default Maximum-Receive-Unit.
const l2tpPPPDefaultMTU = 1500

// l2tpMaxPeers is bng_l2tp_circuit_add's bound on a circuit's peers.
const l2tpMaxPeers = 64

// l2tpPeerPrefixSize is bng_punt_l2tp_peer_t (bng_punt_shared.h): the
// sender of an L2TP control message, in front of its L2TP header. A
// circuit arrival has carried it since shm version 3, a tunnel's since
// version 4.
const l2tpPeerPrefixSize = 20

// Egress flags of shm version 3: the descriptor's sw_if_index is the
// handle bng_l2tp's add returned, and the slot holds a control message
// from its L2TP header (tunnel) or a PPP frame from its protocol field
// (session). At most one flag is set.
const (
	egressFlagL2tpTunnel  uint16 = 1 << 1
	egressFlagL2tpSession uint16 = 1 << 2
)

// l2tpTunnel is one programmed tunnel: the entity id, its group and
// the plugin's index of it in this VPP life.
type l2tpTunnel struct {
	ID    string
	Group string
	Index uint32
	l2tpTunnelArgs
}

// l2tpSess is one programmed LNS session. ACID is the tunnel group's
// circuit the entity names (L2tpSession.ac_id), an operator's name that
// means the same on every member (rule 5): the plugin takes no circuit
// for a session, so it is the driver that puts it on the session's
// punts (ADR 0087 point 2). It is never empty on a held session.
//
// RA is the link's Router Advertisement as bng_srg holds it under the
// session's index (ADR 0087 point 6), nil for none, and RAGroup the
// group it was programmed with: bng_srg sources the RA from the group
// it was given, not from the session's own, so a session that moves
// group needs the RA told as well.
type l2tpSess struct {
	ID       string
	TunnelID string
	ACID     string
	Index    uint32
	l2tpSessionArgs
	RA      *raParams
	RAGroup string
}

func (s *l2tpSess) key() l2tpSessionKey { return l2tpSessionKey{s.TunnelIndex, s.LocalID} }

// l2tpCircuit is one programmed L2TP-transport circuit.
type l2tpCircuit struct {
	ACID  string
	Index uint32
	l2tpCircuitArgs
}

// l2tpState is what the driver holds of bng_l2tp for one VPP life: the
// entities by id, the reverse maps the punt path resolves a handle
// with, and what adoption found that no entity has claimed yet.
type l2tpState struct {
	tunnels  map[string]*l2tpTunnel
	sessions map[string]*l2tpSess
	circuits map[string]*l2tpCircuit

	tunnelAt  map[uint32]string
	sessionAt map[uint32]string
	circuitAt map[uint32]string

	orphanTunnels  map[l2tpTunnelKey]*l2tpTunnel
	orphanSessions map[l2tpSessionKey]l2tpHeldSession
	orphanCircuits map[l2tpCircuitKey]*l2tpCircuit

	// cardsAsked: this life has asked the kernel to give the cards
	// L2TP's UDP port (cardsReadL2TP), whatever the answer was.
	cardsAsked bool
}

func newL2tpState() *l2tpState {
	return &l2tpState{
		tunnels: map[string]*l2tpTunnel{}, sessions: map[string]*l2tpSess{}, circuits: map[string]*l2tpCircuit{},
		tunnelAt: map[uint32]string{}, sessionAt: map[uint32]string{}, circuitAt: map[uint32]string{},
		orphanTunnels:  map[l2tpTunnelKey]*l2tpTunnel{},
		orphanSessions: map[l2tpSessionKey]l2tpHeldSession{},
		orphanCircuits: map[l2tpCircuitKey]*l2tpCircuit{},
	}
}

// registerL2TPPort is the kernel's side of a ConnectX card reading the
// L2TP header; a variable so a test proves the driver's part without a
// kernel.
var registerL2TPPort = kernelnet.RegisterL2TPPort

// tunnelPortOffloadOff is the kernel's side of a card that must not take
// it, a variable for the same reason.
var tunnelPortOffloadOff = kernelnet.TunnelPortOffloadOff

// cardNetdevs is the kernel interfaces of every function of the card a
// PCI address is on: its other ports, which one card's tables serve.
func cardNetdevs(pci string) []string {
	card, _, ok := strings.Cut(pci, ".")
	if !ok {
		return nil
	}
	dirs, _ := filepath.Glob(filepath.Join(sysRoot, "sys/bus/pci/devices", card+".*", "net", "*"))
	names := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		names = append(names, filepath.Base(dir))
	}
	return names
}

// cardsReadL2TP has a ConnectX port deliver each call of a tunnel to
// its bucket's worker (ADR 0131): the dataplane's rules for it match
// only once UDP port 1701 is the card's as a VXLAN port, which the
// kernel does for a vxlan device this makes
// (kernelnet.RegisterL2TPPort). Asked once a life, at the first tunnel
// or circuit, and only where a port is a ConnectX: no other card
// needs it. An Intel card with one port here and another on its kernel
// driver would take the port for a tunnel's too and stop matching its
// own rules, so the kernel is told to give such a card none first. A refusal costs the card's part alone: the dataplane then
// hands each call to its worker itself, and the log says so. Callers
// hold l2tpMu.
func (d *Driver) cardsReadL2TP() {
	st := d.l2tpLocked()
	if st.cardsAsked {
		return
	}
	st.cardsAsked = true
	connectx := false
	for _, p := range d.cfg.Launch.DPDK {
		connectx = connectx || p.mlx5()
	}
	if !connectx {
		return
	}
	for _, p := range d.cfg.Launch.DPDK {
		if p.PCI == "" || p.mlx5() {
			continue
		}
		for _, ifname := range cardNetdevs(p.PCI) {
			if err := tunnelPortOffloadOff(ifname); err != nil {
				d.log.Warn("a card keeps L2TP's port as a tunnel's: a tunnel on its other port arrives on one receive queue and is spread by a worker", "port", p.Role, "interface", ifname, "err", err)
			}
		}
	}
	if err := registerL2TPPort(); err != nil {
		d.log.Warn("the cards were not given L2TP's port: a tunnel arrives on one receive queue and its calls are handed to their workers", "err", err)
		return
	}
	d.log.Info("the cards were given L2TP's port: a ConnectX port delivers each call of a tunnel to its worker", "interface", kernelnet.L2TPPortDevice)
}

// l2tpLocked returns the life's state; a driver that never attached
// has an empty one. Callers hold l2tpMu.
func (d *Driver) l2tpLocked() *l2tpState {
	if d.l2tp == nil {
		d.l2tp = newL2tpState()
	}
	return d.l2tp
}

// l2tpCaps is bng_l2tp's answer when it can be programmed: loaded and
// with its control redirected to bng_punt. Without the redirect no
// control message would reach the CP, so nothing L2TP is advertised and
// every L2TP entity is refused by name.
func (d *Driver) l2tpCaps(what string) (*L2tpCapabilities, error) {
	c := d.PuntCapabilities().L2tp
	if c == nil {
		return nil, fmt.Errorf("%s: bng_l2tp is not loaded on this dataplane", what)
	}
	if !c.ControlPunt {
		return nil, fmt.Errorf("%s: bng_l2tp redirects no control here (bng_punt is not loaded)", what)
	}
	return c, nil
}

// l2tpTable is the table of a network instance: "" is the default
// instance, table 0 by VPP's convention, a named one must be programmed.
func (d *Driver) l2tpTable(instance string) (uint32, error) {
	if instance == "" {
		return 0, nil
	}
	t, ok := d.circuits.vrfTable(instance)
	if !ok {
		return 0, fmt.Errorf("vrf %q not programmed", instance)
	}
	return t, nil
}

// l2tpDSCP checks an optional DSCP against the capability (rfc3308;
// Capabilities.l2tp_dscp_marking) and the six bits it has.
func l2tpDSCP(v *uint32, c *L2tpCapabilities) (bool, uint8, error) {
	if v == nil {
		return false, 0, nil
	}
	if !c.DscpMarking {
		return false, 0, errors.New("a dscp on a bng_l2tp that does not mark one")
	}
	if *v > 63 {
		return false, 0, fmt.Errorf("dscp %d is not a six bit codepoint", *v)
	}
	return true, uint8(*v), nil
}

// l2tpRate checks a rate limit pair: both or neither, and only on a
// plugin that limits (ADR 0080 point 8).
func l2tpRate(rate, burst uint32, c *L2tpCapabilities) error {
	if rate == 0 && burst == 0 {
		return nil
	}
	if rate == 0 || burst == 0 {
		return fmt.Errorf("rate %d with burst %d: both or neither", rate, burst)
	}
	if !c.ControlRateLimit {
		return errors.New("a rate limit on a bng_l2tp that does not limit")
	}
	return nil
}

// l2tpGroupHeld checks that a named group is programmed here: the
// punt gate and the echo gate read it.
func (d *Driver) l2tpGroupHeld(id string) error {
	if id == "" {
		return nil
	}
	d.srgMu.RLock()
	_, ok := d.srgs[id]
	d.srgMu.RUnlock()
	if !ok {
		return fmt.Errorf("srg %q not programmed", id)
	}
	return nil
}

// l2tpID checks one of rfc2661 section 3.1's 16 bit ids; zero is
// refused where the id must be assigned.
func l2tpID(what string, v uint32, mayBeZero bool) (uint16, error) {
	if v > 0xffff || (v == 0 && !mayBeZero) {
		return 0, fmt.Errorf("%s %d is not an assigned 16 bit id (rfc2661 section 3.1)", what, v)
	}
	return uint16(v), nil
}

func (d *Driver) applyL2tpTunnel(id string, t *upv1.L2TpTunnel) error {
	if t == nil {
		return fmt.Errorf("l2tp_tunnel %s: empty entity", id)
	}
	c, err := d.l2tpCaps("l2tp_tunnel " + id)
	if err != nil {
		return err
	}
	want, err := d.l2tpTunnelOf(id, t, c)
	if err != nil {
		return fmt.Errorf("l2tp_tunnel %s: %w", id, err)
	}
	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()

	d.l2tpMu.Lock()
	defer d.l2tpMu.Unlock()
	st := d.l2tpLocked()
	d.cardsReadL2TP()
	prev, ok := st.tunnels[id]
	if !ok {
		if o, found := st.orphanTunnels[want.key()]; found {
			delete(st.orphanTunnels, want.key())
			prev = o
		}
	}
	if prev != nil {
		// A tunnel is its table, our address and our id; its peer's
		// address "MUST remain static for the life of the tunnel"
		// (rfc2661 section 8.1). Another value is another tunnel, which
		// the CP names with another entity, and the sessions on this one
		// still name its index.
		if prev.key() != want.key() || prev.Peer != want.Peer {
			if prev.ID == id {
				return fmt.Errorf("l2tp_tunnel %s: the local address, table, local id and peer address of a tunnel do not change (rfc2661 section 8.1)", id)
			}
		}
		if prev.l2tpTunnelArgs == want.l2tpTunnelArgs {
			want.Index = prev.Index
			st.putTunnel(want)
			return nil
		}
	}
	// An add naming a programmed tunnel is its new shape on the same
	// index (bng_l2tp docs/API.md), so the reverse map needs no move.
	idx, err := api.L2tpTunnelAdd(ctx, &want.l2tpTunnelArgs)
	if err != nil {
		return fmt.Errorf("l2tp_tunnel %s: %w", id, err)
	}
	want.Index = idx
	st.putTunnel(want)
	return nil
}

func (st *l2tpState) putTunnel(t *l2tpTunnel) {
	st.tunnels[t.ID] = t
	st.tunnelAt[t.Index] = t.ID
}

// l2tpTunnelOf is the plugin's view of a tunnel entity, or the reason
// this UP refuses it (contract v0.15's capability tests, design/l2tp.md
// "The contract").
func (d *Driver) l2tpTunnelOf(id string, t *upv1.L2TpTunnel, c *L2tpCapabilities) (*l2tpTunnel, error) {
	if !c.Lns && !c.LacBridge {
		return nil, errors.New("bng_l2tp holds neither role here")
	}
	local, err := netip.ParseAddr(t.GetLocalIp())
	if err != nil {
		return nil, fmt.Errorf("local address %q: %w", t.GetLocalIp(), err)
	}
	peer, err := netip.ParseAddr(t.GetPeerIp())
	if err != nil {
		return nil, fmt.Errorf("peer address %q: %w", t.GetPeerIp(), err)
	}
	if local.Is4() != peer.Is4() {
		return nil, fmt.Errorf("local %s and peer %s are of two families", local, peer)
	}
	if (local.Is4() && !c.UnderlayIP4) || (!local.Is4() && !c.UnderlayIP6) {
		return nil, fmt.Errorf("an underlay of %s's family, which bng_l2tp does not carry here", local)
	}
	localID, err := l2tpID("local tunnel id", t.GetLocalTunnelId(), false)
	if err != nil {
		return nil, err
	}
	// Zero until the peer's first message is read (rfc2661 section 3.1;
	// the contract's peer_tunnel_id).
	peerID, err := l2tpID("peer tunnel id", t.GetPeerTunnelId(), true)
	if err != nil {
		return nil, err
	}
	if t.GetPeerPort() > 0xffff {
		return nil, fmt.Errorf("peer port %d is not a port", t.GetPeerPort())
	}
	hasDSCP, dscp, err := l2tpDSCP(t.ControlDscp, c)
	if err != nil {
		return nil, fmt.Errorf("control %w", err)
	}
	if err := l2tpRate(t.GetControlRate(), t.GetControlBurst(), c); err != nil {
		return nil, fmt.Errorf("control %w", err)
	}
	table, err := d.l2tpTable(t.GetVrfId())
	if err != nil {
		return nil, err
	}
	if err := d.l2tpGroupHeld(t.GetSrgId()); err != nil {
		return nil, err
	}
	return &l2tpTunnel{ID: id, Group: t.GetSrgId(), l2tpTunnelArgs: l2tpTunnelArgs{
		Table: table, Local: local.String(), Peer: peer.String(),
		LocalID: localID, PeerID: peerID, PeerPort: uint16(t.GetPeerPort()),
		DF: t.GetDfBit(), DataChecksum: t.GetDataChecksum(), HasDSCP: hasDSCP, DSCP: dscp,
		Rate: t.GetControlRate(), Burst: t.GetControlBurst(),
	}}, nil
}

// The lock order is d.mu before l2tpMu (Inject holds d.mu and resolves
// a target), so each delete takes the client before l2tpMu and reads
// its error only once it knows the entity is held: a delete of what
// is not held succeeds, connected or not.
func (d *Driver) deleteL2tpTunnel(id string) error {
	api, apiErr := d.api()
	d.l2tpMu.Lock()
	defer d.l2tpMu.Unlock()
	st := d.l2tpLocked()
	t, ok := st.tunnels[id]
	if !ok {
		return nil // idempotent on the SCi, like every entity
	}
	if apiErr != nil {
		return apiErr
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	// The plugin refuses a tunnel that still holds sessions (bng_l2tp
	// docs/API.md, "Order": a tunnel's sessions go first); its refusal is
	// passed on by name.
	if err := api.L2tpTunnelDel(ctx, t.key()); err != nil {
		return fmt.Errorf("l2tp_tunnel %s: %w", id, err)
	}
	delete(st.tunnels, id)
	delete(st.tunnelAt, t.Index)
	return nil
}

// tunnelIndex is the plugin's index of a held tunnel. Callers hold
// l2tpMu.
func (st *l2tpState) tunnelIndex(id string) (uint32, bool) {
	t, ok := st.tunnels[id]
	if !ok {
		return 0, false
	}
	return t.Index, true
}

func (d *Driver) applyL2tpSession(id string, s *upv1.L2TpSession) error {
	if s == nil {
		return fmt.Errorf("l2tp_session %s: empty entity", id)
	}
	c, err := d.l2tpCaps("l2tp_session " + id)
	if err != nil {
		return err
	}
	if !c.Lns {
		return fmt.Errorf("l2tp_session %s: bng_l2tp terminates no session here", id)
	}
	want, err := d.l2tpSessionOf(id, s, c)
	if err != nil {
		return fmt.Errorf("l2tp_session %s: %w", id, err)
	}
	ra, err := d.l2tpLinkRAOf(s, want)
	if err != nil {
		return fmt.Errorf("l2tp_session %s: %w", id, err)
	}
	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	// Read before l2tpMu: the capabilities are under d.mu, which comes
	// first in the lock order.
	srg := d.PuntCapabilities().Srg

	d.l2tpMu.Lock()
	defer d.l2tpMu.Unlock()
	st := d.l2tpLocked()
	idx, ok := st.tunnelIndex(s.GetTunnelId())
	if !ok {
		// A session after its tunnel (bng_l2tp docs/API.md, "Order").
		return fmt.Errorf("l2tp_session %s: l2tp_tunnel %q not programmed", id, s.GetTunnelId())
	}
	want.TunnelIndex = idx
	prev, ok := st.sessions[id]
	if !ok {
		if o, found := st.orphanSessions[want.key()]; found && !o.Bridged {
			delete(st.orphanSessions, want.key())
			prev = &l2tpSess{ID: id, Index: o.Index, l2tpSessionArgs: o.Term}
			// What bng_srg holds under an adopted session's index is not
			// known: it dumps no link RA. A PPPoE link's RA is keyed by
			// the circuit, the session id and the peer's MAC, so one left
			// behind can only ever reach that same subscriber. An L2TP
			// link's is keyed by bng_l2tp's index alone, which the plugin
			// hands to the next session once this one is deleted, so an
			// RA left behind there is sent into another subscriber's
			// session. The claim therefore settles it with one call, here
			// only and never on a later re-assert (rule 12): the add when
			// the entity carries ipv6_ra, the delete when it does not,
			// which succeeds and sends nothing where no link is held
			// (bng_srg_ra_config: "Clearing what is not set leaves what
			// was asked"). A bng_srg that takes no L2TP link holds none.
			if srg != nil && srg.RaL2tpLink {
				prev.RA = raUnread
			}
		}
	}
	if prev != nil && prev.key() != want.key() {
		// Another tunnel or another local id is another session
		// (rfc2661 section 3.1): the old one leaves first, since the
		// subscriber's addresses are routed to one session at a time.
		// Its RA goes before it, as in a delete.
		if err := d.applyL2tpLinkRA(ctx, api, prev, nil); err != nil {
			return err
		}
		if err := api.L2tpSessionDel(ctx, prev.key()); err != nil {
			return fmt.Errorf("l2tp_session %s: %w", id, err)
		}
		delete(st.sessionAt, prev.Index)
		delete(st.sessions, id)
		prev = nil
	}
	if prev != nil {
		// The same session keeps its index (bng_l2tp_session_add on the
		// same tunnel and local id), so the RA bng_srg holds under it is
		// still this session's.
		want.RA, want.RAGroup = prev.RA, prev.RAGroup
	}
	if prev != nil && prev.l2tpSessionArgs == want.l2tpSessionArgs {
		want.Index = prev.Index
		st.putSession(want)
		return d.applyL2tpLinkRA(ctx, api, want, ra)
	}
	sidx, err := api.L2tpSessionAdd(ctx, &want.l2tpSessionArgs)
	if err != nil {
		return fmt.Errorf("l2tp_session %s: %w", id, err)
	}
	want.Index = sidx
	st.putSession(want)
	return d.applyL2tpLinkRA(ctx, api, want, ra)
}

// raUnread is the record of a link RA the driver has not read: that of
// a session claimed after an agent restart. It equals no rendered RA
// (renderRA admits no interval of zero) and is not nil, so the first
// apply of the claimed session issues the one call that makes the
// plugin's state known, an add or a delete, and a call that fails
// leaves the record unread for the next apply or the delete to retry.
var raUnread = &raParams{}

// applyL2tpLinkRA brings the RA of a session's link in bng_srg to ra
// (ADR 0087 point 6), after the session's own add, whose index names
// the link: set, or changed in place by the one call, when the
// parameters or the group differ from what the plugin holds, cleared
// when nil, nothing when equal (rule 12). The record keeps what the
// plugin holds, so a failed call is retried by the next re-assert and
// never believed. Callers hold l2tpMu.
func (d *Driver) applyL2tpLinkRA(ctx context.Context, api apiClient, s *l2tpSess, ra *raParams) error {
	if raEqual(s.RA, ra) && (ra == nil || s.RAGroup == s.Group) {
		return nil
	}
	if err := api.SrgRaConfig(ctx, raTarget{l2tp: true, l2tpSession: s.Index, srg: s.Group}, ra, ra != nil); err != nil {
		return fmt.Errorf("l2tp_session %s: link ra: %w", s.ID, err)
	}
	s.RA, s.RAGroup = ra, s.Group
	return nil
}

// l2tpLinkRAOf is the RA bng_srg is to send into a session's link, nil
// when the entity carries none, or the reason this UP refuses it. want
// is the session as l2tpSessionOf read it.
func (d *Driver) l2tpLinkRAOf(s *upv1.L2TpSession, want *l2tpSess) (*raParams, error) {
	if s.GetIpv6Ra() == nil {
		return nil, nil
	}
	// bng_srg's own answer (api 1.7): false from a bng_srg with no
	// bng_l2tp beside it, and an older bng_srg's reply is not read at
	// all, so it is absent here.
	if srg := d.PuntCapabilities().Srg; srg == nil || !srg.RaSender || !srg.RaL2tpLink {
		return nil, errors.New("ipv6_ra needs a bng_srg that sends the RA of an l2tp link (ra_l2tp_link), which this dataplane lacks")
	}
	// A session inside a tunnel has no port whose identity the RA could
	// fall back to: its source is the group's link-local and its gate
	// the group's state, so bng_srg takes no such link without one.
	if want.Group == "" {
		return nil, errors.New("ipv6_ra on a session that names no srg_id: the RA of an l2tp link is sent from its group (ADR 0087 point 6)")
	}
	// A link with IPv6CP Opened and no address yet, or none left, is
	// advertised all the same: the RA with M or O and no prefix is what
	// starts the peer's DHCPv6 on a session addressed by DHCPv6 alone
	// (ADR 0087 point 23; ADR 0040's amendment of 2026-12-06). The
	// install at the ICCN is before IPv6CP and carries no RA.
	// The MTU option (rfc4861 4.6.4). On a circuit or a PPPoE link an
	// ipv6_ra.mtu of 0 is the interface's IPv6 MTU, which the plugin
	// reads; a session inside a tunnel has no interface and bng_srg
	// refuses 0 there, so the driver gives it the session's ppp_mtu: the
	// peer's negotiated MRU, the largest IP packet sent into the link
	// (ADR 0087 point 15). A session that states none has no value to
	// give, and rfc1661's default is not what the peer negotiated.
	if s.GetPppMtu() == 0 {
		return nil, errors.New("ipv6_ra on a session with no ppp_mtu: the RA of an l2tp link carries the peer's MRU as its MTU (ADR 0087 point 15)")
	}
	ra, err := renderRA(s.GetIpv6Ra(), true)
	if err != nil {
		return nil, err
	}
	if ra.MTU == 0 {
		ra.MTU = s.GetPppMtu()
	}
	return ra, nil
}

func (st *l2tpState) putSession(s *l2tpSess) {
	st.sessions[s.ID] = s
	st.sessionAt[s.Index] = s.ID
}

// l2tpSessionOf is the plugin's view of an LNS session entity, the
// tunnel's index left for the caller, or the reason it is refused.
func (d *Driver) l2tpSessionOf(id string, s *upv1.L2TpSession, c *L2tpCapabilities) (*l2tpSess, error) {
	localID, err := l2tpID("local session id", s.GetLocalSessionId(), false)
	if err != nil {
		return nil, err
	}
	// Data cannot be sent without the peer's id (bng_l2tp_session_add).
	peerID, err := l2tpID("peer session id", s.GetPeerSessionId(), false)
	if err != nil {
		return nil, err
	}
	// Every PPP frame the session raises is named to the CP by this
	// circuit (ADR 0087 point 2), and an arrival is never sent with an
	// empty identity (rule 5), so a session that names none is not held.
	if s.GetAcId() == "" {
		return nil, errors.New("no ac_id: a session's punts are named by its tunnel group's circuit (ADR 0087 point 2)")
	}
	a := s.GetAddressing()
	off := s.GetLcpEchoOffload()
	// A session with no address in either family is taken as it stands,
	// with whatever else it carries. It is the install at the ICCN,
	// before LCP and authentication (ADR 0087 point 1), whose entity the
	// CP builds with nothing but the call; or an authenticated link whose
	// last address was released, declined or expired, or whose only NCP
	// closed, which stands with its echo offload, its services and its
	// link's RA until LCP ends it (ADR 0040's amendment of 2026-12-06,
	// rfc1661 3.7). bng_l2tp holds both (bng_l2tp_session_add: 0.0.0.0,
	// unspecified, length 0 and :: for none, the echo and the policers
	// beside them): the session routes nothing and its PPP control is
	// redirected. Refusing the echo here, as this driver did before osvbng
	// #601, left the old entity programmed with addresses the CP had
	// already freed.
	if s.GetSendSequence() && !c.DataSequencing {
		return nil, errors.New("send_sequence on a bng_l2tp that does not sequence data (rfc2661 section 5.4)")
	}
	hasDSCP, dscp, err := l2tpDSCP(s.SessionDscp, c)
	if err != nil {
		return nil, fmt.Errorf("session %w", err)
	}
	// bng_l2tp's own answer, not the Hello's lcp_echo_offload bit, which
	// is bng_pppoe's (driver.go, Capabilities).
	if off.GetEnabled() && !c.LcpEchoOffload {
		return nil, errors.New("lcp echo offload on a bng_l2tp that does not offload it")
	}
	table, err := d.l2tpTable(a.GetVrfId())
	if err != nil {
		return nil, err
	}
	if err := d.l2tpGroupHeld(s.GetSrgId()); err != nil {
		return nil, err
	}
	mtu := s.GetPppMtu()
	if mtu == 0 {
		mtu = l2tpPPPDefaultMTU
	}
	if mtu > 0xffff {
		return nil, fmt.Errorf("ppp mtu %d is not a 16 bit MRU", mtu)
	}
	mss4, mss6, err := mssValues(s.GetServices().GetMssClamp(), true, "bng_l2tp")
	if err != nil {
		return nil, err
	}
	framed, err := framedRoutesText(a.GetFramedRoutes(), true, "bng_l2tp")
	if err != nil {
		return nil, err
	}
	up, err := policerOfEntity(s.GetServices().GetUpstreamPolicer(), c.QosPolicer, "bng_l2tp")
	if err != nil {
		return nil, fmt.Errorf("upstream: %w", err)
	}
	down, err := policerOfEntity(s.GetServices().GetDownstreamPolicer(), c.QosPolicer, "bng_l2tp")
	if err != nil {
		return nil, fmt.Errorf("downstream: %w", err)
	}
	ds := s.GetServices().GetDownstreamScheduler()
	profile, _ := d.circuits.schedulerProfile(ds.GetProfileId())
	sched, err := schedulerOfEntity(ds, profile, c.QosScheduler, "bng_l2tp")
	if err != nil {
		return nil, err
	}
	return &l2tpSess{ID: id, TunnelID: s.GetTunnelId(), ACID: s.GetAcId(), l2tpSessionArgs: l2tpSessionArgs{
		LocalID: localID, PeerID: peerID,
		IPv4: a.GetIpv4Address(), SLAAC: a.GetSlaacPrefix(), Delegated: a.GetDelegatedPrefix(), IPv6: a.GetIpv6Address(),
		Table: table, MTU: uint16(mtu), MSS4: mss4, MSS6: mss6,
		SendSequence: s.GetSendSequence(), HasDSCP: hasDSCP, DSCP: dscp,
		Echo: pppoeEcho{Enabled: off.GetEnabled(), Interval: off.GetIntervalSeconds(),
			MaxMissed: off.GetMaxMissed(), TxMagic: off.GetTxMagic(), RxMagic: off.GetRxMagic()},
		UpPolicer: up, DownPolicer: down, DownScheduler: sched,
		Group: s.GetSrgId(), FramedRoutes: framed,
	}}, nil
}

func (d *Driver) deleteL2tpSession(id string) error {
	api, apiErr := d.api()
	d.l2tpMu.Lock()
	defer d.l2tpMu.Unlock()
	st := d.l2tpLocked()
	s, ok := st.sessions[id]
	if !ok {
		return nil
	}
	if apiErr != nil {
		return apiErr
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	// The link's RA leaves before the session. bng_srg keeps the RA by
	// the session's index and holds no reference to the session, so the
	// order is the driver's to keep: with the session gone first, the RA
	// would be sent into whichever session bng_l2tp gave the index next.
	if err := d.applyL2tpLinkRA(ctx, api, s, nil); err != nil {
		return err
	}
	if err := api.L2tpSessionDel(ctx, s.key()); err != nil {
		return fmt.Errorf("l2tp_session %s: %w", id, err)
	}
	delete(st.sessions, id)
	delete(st.sessionAt, s.Index)
	return nil
}

// applyL2tpCircuit programs an AttachmentCircuit with the l2tp
// transport (ADR 0073 point 4, ADR 0080 point 8): where peers may open
// a tunnel toward a local address of the circuit's group. Such a
// circuit has no port and no sub-interface; bng_l2tp alone holds it.
func (d *Driver) applyL2tpCircuit(id string, tr *upv1.L2TpTransport) error {
	c, err := d.l2tpCaps("attachment_circuit " + id)
	if err != nil {
		return err
	}
	if !c.Lns {
		return fmt.Errorf("attachment_circuit %s: the l2tp transport needs bng_l2tp's lns, which it lacks here", id)
	}
	want, err := d.l2tpCircuitOf(id, tr, c)
	if err != nil {
		return fmt.Errorf("attachment_circuit %s: %w", id, err)
	}
	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()

	d.l2tpMu.Lock()
	defer d.l2tpMu.Unlock()
	st := d.l2tpLocked()
	d.cardsReadL2TP()
	prev, ok := st.circuits[id]
	if !ok {
		if o, found := st.orphanCircuits[want.key()]; found {
			delete(st.orphanCircuits, want.key())
			prev = o
		}
	}
	if prev != nil && prev.key() != want.key() {
		// Another address or instance is another place a peer opens
		// tunnels toward; the old one stops admitting first.
		if err := api.L2tpCircuitDel(ctx, prev.key()); err != nil {
			return fmt.Errorf("attachment_circuit %s: %w", id, err)
		}
		delete(st.circuitAt, prev.Index)
		delete(st.circuits, id)
		prev = nil
	}
	if prev != nil && prev.l2tpCircuitArgs == want.l2tpCircuitArgs {
		want.Index = prev.Index
		st.putCircuit(want)
		return nil
	}
	idx, err := api.L2tpCircuitAdd(ctx, &want.l2tpCircuitArgs)
	if err != nil {
		return fmt.Errorf("attachment_circuit %s: %w", id, err)
	}
	want.Index = idx
	st.putCircuit(want)
	return nil
}

func (st *l2tpState) putCircuit(c *l2tpCircuit) {
	st.circuits[c.ACID] = c
	st.circuitAt[c.Index] = c.ACID
}

func (d *Driver) l2tpCircuitOf(id string, tr *upv1.L2TpTransport, c *L2tpCapabilities) (*l2tpCircuit, error) {
	local, err := netip.ParseAddr(tr.GetLocalAddress())
	if err != nil {
		return nil, fmt.Errorf("local address %q: %w", tr.GetLocalAddress(), err)
	}
	if (local.Is4() && !c.UnderlayIP4) || (!local.Is4() && !c.UnderlayIP6) {
		return nil, fmt.Errorf("an underlay of %s's family, which bng_l2tp does not carry here", local)
	}
	if len(tr.GetPeers()) > l2tpMaxPeers {
		return nil, fmt.Errorf("%d peers, bng_l2tp takes at most %d", len(tr.GetPeers()), l2tpMaxPeers)
	}
	peers := make([]string, 0, len(tr.GetPeers()))
	for _, p := range tr.GetPeers() {
		pfx, err := netip.ParsePrefix(p)
		if err != nil {
			return nil, fmt.Errorf("peer %q: %w", p, err)
		}
		if pfx.Addr().Is4() != local.Is4() {
			return nil, fmt.Errorf("peer %s is not of the local address's family", pfx)
		}
		peers = append(peers, pfx.Masked().String())
	}
	if err := l2tpRate(tr.GetSetupRate(), tr.GetSetupBurst(), c); err != nil {
		return nil, fmt.Errorf("setup %w", err)
	}
	table, err := d.l2tpTable(tr.GetNetworkInstance())
	if err != nil {
		return nil, err
	}
	return &l2tpCircuit{ACID: id, l2tpCircuitArgs: l2tpCircuitArgs{
		Table: table, Local: local.String(), Peers: strings.Join(peers, ","),
		Rate: tr.GetSetupRate(), Burst: tr.GetSetupBurst(),
	}}, nil
}

// deleteL2tpCircuit removes an L2TP-transport circuit; held reports
// whether the id was one, so the caller knows not to look further.
func (d *Driver) deleteL2tpCircuit(id string) (held bool, err error) {
	api, apiErr := d.api()
	d.l2tpMu.Lock()
	defer d.l2tpMu.Unlock()
	st := d.l2tpLocked()
	c, ok := st.circuits[id]
	if !ok {
		return false, nil
	}
	if apiErr != nil {
		return true, apiErr
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	if err := api.L2tpCircuitDel(ctx, c.key()); err != nil {
		return true, fmt.Errorf("attachment_circuit %s: %w", id, err)
	}
	delete(st.circuits, id)
	delete(st.circuitAt, c.Index)
	return true, nil
}

// l2tpUpFrame resolves an arrival inside a tunnel (shm version 4; ADR
// 0080 point 5) to the entity ids it belongs to, and returns the group
// whose state gates it here (point 7): the tunnel's for a control
// message or a session's PPP, the circuit's for a first SCCRQ. A
// session's PPP also carries the circuit its entity names. A
// handle this life did not hand out, or a protocol that does not go
// with its kind, is an error the caller drops and counts.
//
// A control message of either kind says who sent it. For a circuit
// that is all that names the sender. For a held tunnel it is how the
// CP learns the port an LNS answered from (rfc2661 section 8.1, "which
// may or may not be 1701"; L2TP-184, L2TP-SEC-7): peer_port is zero on
// the entity until then (ADR 0073 point 1), bng_l2tp accepts the
// peer's address on any port meanwhile (ADR 0079 point 2), and the CP
// applies the entity again with what the SCCRP's arrival carried. The
// port is the peer's own, not a handle of this node, so it crosses
// (rule 5).
func (d *Driver) l2tpUpFrame(desc puntDesc, frame []byte) (*cpriv1.UpFrame, string, error) {
	protocol, ok := puntProtocolToCPRi[desc.Protocol]
	if !ok {
		return nil, "", fmt.Errorf("unknown punt protocol %d", desc.Protocol)
	}
	d.l2tpMu.Lock()
	defer d.l2tpMu.Unlock()
	st := d.l2tpLocked()
	arrival := &cpriv1.L2TpArrival{}
	ref := &cpriv1.CircuitRef{Arrival: &cpriv1.CircuitRef_L2Tp{L2Tp: arrival}}
	var group string
	switch desc.Kind {
	case puntKindL2tpTunnel:
		id, ok := st.tunnelAt[desc.Handle]
		if !ok || protocol != cpriv1.Protocol_PROTOCOL_L2TP {
			return nil, "", fmt.Errorf("l2tp tunnel handle %d (protocol %v) names no tunnel this driver holds", desc.Handle, protocol)
		}
		addr, port, err := l2tpPeerOf(frame)
		if err != nil {
			return nil, "", err
		}
		frame = frame[l2tpPeerPrefixSize:]
		arrival.TunnelId, group = id, st.tunnels[id].Group
		arrival.PeerAddress, arrival.PeerPort = addr, uint32(port)
	case puntKindL2tpSession:
		id, ok := st.sessionAt[desc.Handle]
		if !ok || protocol != cpriv1.Protocol_PROTOCOL_PPP {
			return nil, "", fmt.Errorf("l2tp session handle %d (protocol %v) names no session this driver holds", desc.Handle, protocol)
		}
		s := st.sessions[id]
		// The circuit beside the ids (ADR 0087 point 2): the pipeline
		// finds the subscriber profile, the key and the group of a
		// frame by its ac_id, as for every other arrival.
		ref.AcId = s.ACID
		arrival.TunnelId, arrival.SessionId = s.TunnelID, id
		if t, ok := st.tunnels[s.TunnelID]; ok {
			group = t.Group
		}
	case puntKindL2tpCircuit:
		acID, ok := st.circuitAt[desc.Handle]
		if !ok || protocol != cpriv1.Protocol_PROTOCOL_L2TP {
			return nil, "", fmt.Errorf("l2tp circuit handle %d (protocol %v) names no circuit this driver holds", desc.Handle, protocol)
		}
		addr, port, err := l2tpPeerOf(frame)
		if err != nil {
			return nil, "", err
		}
		frame = frame[l2tpPeerPrefixSize:]
		ref.AcId = acID
		arrival.PeerAddress, arrival.PeerPort = addr, uint32(port)
		c := st.circuits[acID]
		group = d.groupOfLocal(c.Table, c.Local)
	default:
		return nil, "", fmt.Errorf("punt kind %d is not one this driver knows", desc.Kind)
	}
	payload := make([]byte, len(frame))
	copy(payload, frame)
	return &cpriv1.UpFrame{Circuit: ref, Protocol: protocol, Payload: payload, RxNs: desc.Timestamp}, group, nil
}

// l2tpPeerOf reads bng_punt_l2tp_peer_t: the address in network order
// with an IPv4 one in its first four octets, the port in network
// order, then the family.
func l2tpPeerOf(frame []byte) (string, uint16, error) {
	if len(frame) < l2tpPeerPrefixSize {
		return "", 0, fmt.Errorf("l2tp control arrival of %d bytes has no sender prefix", len(frame))
	}
	port := binary.BigEndian.Uint16(frame[16:18])
	var ip net.IP
	if frame[18] != 0 {
		ip = net.IP(append([]byte(nil), frame[0:16]...))
	} else {
		ip = net.IPv4(frame[0], frame[1], frame[2], frame[3])
	}
	return ip.String(), port, nil
}

// groupOfLocal is the group whose local addresses hold this one in this
// table (the circuit's group: L2tpTransport.local_address is "a local
// address of the circuit's group"), "" when none does.
func (d *Driver) groupOfLocal(table uint32, address string) string {
	d.srgMu.RLock()
	defer d.srgMu.RUnlock()
	for id, s := range d.srgs {
		for _, l := range s.locals {
			if l.table == table && sameAddress(l.address, address) {
				return id
			}
		}
	}
	return ""
}

func sameAddress(a, b string) bool {
	x, errX := netip.ParseAddr(a)
	y, errY := netip.ParseAddr(b)
	return errX == nil && errY == nil && x == y
}

// groupBackupHere reports whether a group is programmed here and held
// backup: the punt gate of ADR 0080 point 7. A group this driver does
// not hold gates nothing.
func (d *Driver) groupBackupHere(id string) bool {
	if id == "" {
		return false
	}
	d.srgMu.RLock()
	defer d.srgMu.RUnlock()
	s, ok := d.srgs[id]
	return ok && !s.active
}

// l2tpInject resolves a CpFrame's tunnel or session target to the
// handle and the egress flag (ADR 0080 point 6). The protocol must be
// the one the target carries: a control message to a tunnel, PPP to a
// session (contract v0.15, CpFrame.target).
func (d *Driver) l2tpInject(frame *cpriv1.CpFrame) (uint32, uint16, error) {
	d.l2tpMu.Lock()
	defer d.l2tpMu.Unlock()
	st := d.l2tpLocked()
	switch t := frame.GetTarget().(type) {
	case *cpriv1.CpFrame_TunnelEntity:
		tun, ok := st.tunnels[t.TunnelEntity]
		if !ok {
			return 0, 0, fmt.Errorf("vpp driver: l2tp_tunnel %q is %w", t.TunnelEntity, errL2tpNotHeld)
		}
		if frame.GetProtocol() != cpriv1.Protocol_PROTOCOL_L2TP {
			return 0, 0, fmt.Errorf("vpp driver: l2tp_tunnel %q takes PROTOCOL_L2TP, not %v", t.TunnelEntity, frame.GetProtocol())
		}
		return tun.Index, egressFlagL2tpTunnel, nil
	case *cpriv1.CpFrame_SessionEntity:
		s, ok := st.sessions[t.SessionEntity]
		if !ok {
			return 0, 0, fmt.Errorf("vpp driver: l2tp_session %q is %w", t.SessionEntity, errL2tpNotHeld)
		}
		if frame.GetProtocol() != cpriv1.Protocol_PROTOCOL_PPP {
			return 0, 0, fmt.Errorf("vpp driver: l2tp_session %q takes PROTOCOL_PPP, not %v", t.SessionEntity, frame.GetProtocol())
		}
		return s.Index, egressFlagL2tpSession, nil
	}
	return 0, 0, errors.New("vpp driver: not an l2tp target")
}

// adoptL2tp reads what bng_l2tp holds after an agent restart (ADR
// 0022) and keeps it as orphans, each claimed without a call by the
// first apply that names the same object. The bridged sessions are
// claimed through their PppoeSession (pppoe.go).
func (d *Driver) adoptL2tp(ctx context.Context, api apiClient, rep *adoptReport) error {
	if d.PuntCapabilities().L2tp == nil {
		return nil
	}
	tunnels, err := api.L2tpTunnelDump(ctx)
	if err != nil {
		return fmt.Errorf("adopt: %w", err)
	}
	sessions, err := api.L2tpSessionDump(ctx)
	if err != nil {
		return fmt.Errorf("adopt: %w", err)
	}
	circuits, err := api.L2tpCircuitDump(ctx)
	if err != nil {
		return fmt.Errorf("adopt: %w", err)
	}
	backup, err := api.L2tpGroupDump(ctx)
	if err != nil {
		return fmt.Errorf("adopt: %w", err)
	}
	d.l2tpMu.Lock()
	st := newL2tpState()
	for idx, a := range tunnels {
		st.orphanTunnels[a.key()] = &l2tpTunnel{Index: idx, l2tpTunnelArgs: a}
	}
	for _, s := range sessions {
		st.orphanSessions[s.key()] = s
	}
	for idx, a := range circuits {
		st.orphanCircuits[a.key()] = &l2tpCircuit{Index: idx, l2tpCircuitArgs: a}
	}
	d.l2tp = st
	d.l2tpMu.Unlock()
	d.groupMu.Lock()
	d.l2tpGated = map[string]bool{}
	for _, g := range backup {
		d.l2tpGated[g] = true
	}
	d.groupMu.Unlock()
	rep.L2tp = len(tunnels) + len(sessions) + len(circuits)
	return nil
}

// takeBridgeOrphan finds what adoption read of a bridged session by
// the plugin's index of it. Callers hold l2tpMu.
func (st *l2tpState) takeBridgeOrphan(index uint32) (l2tpHeldSession, bool) {
	for k, o := range st.orphanSessions {
		if o.Bridged && o.Index == index {
			delete(st.orphanSessions, k)
			return o, true
		}
	}
	return l2tpHeldSession{}, false
}

// gateL2tpGroup marks a group backup or active in bng_l2tp, the echo
// offload's gate (TR-459 R-108), under gateGroup's rule: one call per
// change, none without the plugin. Callers hold groupMu.
func (d *Driver) gateL2tpGroup(ctx context.Context, api apiClient, id string, backup bool) error {
	if d.PuntCapabilities().L2tp == nil {
		return nil
	}
	if d.l2tpGated[id] == backup {
		return nil
	}
	if err := api.L2tpSetGroupBackup(ctx, id, backup); err != nil {
		return fmt.Errorf("l2tp gate on %s: %w", id, err)
	}
	if d.l2tpGated == nil {
		d.l2tpGated = map[string]bool{}
	}
	if backup {
		d.l2tpGated[id] = true
	} else {
		delete(d.l2tpGated, id)
	}
	return nil
}

// watchL2tpKeepalives turns bng_l2tp's timeout reports into the
// contract's SessionEvent, as watchKeepalives does for bng_pppoe's.
func (d *Driver) watchL2tpKeepalives(ctx context.Context, api apiClient) {
	events, err := api.WatchL2tpKeepalives(ctx)
	if err != nil {
		d.log.Error("bng_l2tp keepalive events unavailable, timeouts will not reach the cp", "err", err)
		return
	}
	go func() {
		for ev := range events {
			d.onL2tpKeepalive(ev)
		}
	}()
}

func (d *Driver) onL2tpKeepalive(ev l2tpKeepalive) {
	d.l2tpMu.Lock()
	id, ok := d.l2tpLocked().sessionAt[ev.SessionIndex]
	d.l2tpMu.Unlock()
	if !ok {
		d.eventsUnknown.Add(1)
		d.sample.Warn("l2tp keepalive timeout for a session this driver does not hold, dropped",
			"session_index", ev.SessionIndex)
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
