// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"go.fd.io/govpp/api"

	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_l2tp"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/ip_types"
)

// L2tpCapabilities is bng_l2tp's own capability answer (bng_l2tp.api
// 1.0, osvbng-vpp docs/API.md).
type L2tpCapabilities struct {
	APIVersion uint32
	// Lns: sessions terminate here (bng_l2tp_session_add); LacBridge:
	// sessions are bridged to bng_pppoe (bng_l2tp_bridge_add), false
	// when bng_pppoe, which holds the other end of both arcs, is not
	// loaded.
	Lns, LacBridge bool
	// The tunnel families the plugin carries.
	UnderlayIP4, UnderlayIP6 bool
	DataSequencing           bool
	ControlRateLimit         bool
	DscpMarking              bool
	LcpEchoOffload           bool
	// ControlPunt: control messages and unoffloaded PPP reach bng_punt;
	// without it they are dropped in the plugin, so nothing L2TP is
	// advertised.
	ControlPunt              bool
	QosPolicer, QosScheduler bool
	MaxTunnels, MaxSessions  uint32
}

// queryL2tpCapabilities asks bng_l2tp what it implements, under the
// reading the other plugins get: an error or an answer without a
// version is the plugin's absence.
func queryL2tpCapabilities(ctx context.Context, conn api.Connection) (*L2tpCapabilities, error) {
	reply, err := bng_l2tp.NewServiceClient(conn).BngL2tpCapabilitiesGet(ctx, &bng_l2tp.BngL2tpCapabilitiesGet{})
	if err != nil {
		return nil, fmt.Errorf("bng_l2tp_capabilities_get: %w", err)
	}
	if reply.APIVersion == 0 {
		return nil, fmt.Errorf("bng_l2tp_capabilities_get: answered no api version")
	}
	return &L2tpCapabilities{
		APIVersion: reply.APIVersion, Lns: reply.Lns, LacBridge: reply.LacBridge,
		UnderlayIP4: reply.UnderlayIP4, UnderlayIP6: reply.UnderlayIP6,
		DataSequencing: reply.DataSequencing, ControlRateLimit: reply.ControlRateLimit,
		DscpMarking: reply.DscpMarking, LcpEchoOffload: reply.LcpEchoOffload,
		ControlPunt: reply.ControlPunt, QosPolicer: reply.QosPolicer, QosScheduler: reply.QosScheduler,
		MaxTunnels: reply.MaxTunnels, MaxSessions: reply.MaxSessions,
	}, nil
}

// l2tpTunnelArgs is one tunnel as bng_l2tp takes and dumps it: the
// identity (the table, our address and our id) and its shape. The
// addresses are text in net's canonical form, so a dump compares equal
// to what the entity asked for.
type l2tpTunnelArgs struct {
	Table            uint32
	Local, Peer      string
	LocalID, PeerID  uint16
	PeerPort         uint16
	DF, DataChecksum bool
	HasDSCP          bool
	DSCP             uint8
	Rate, Burst      uint32
}

// l2tpTunnelKey is how the plugin names a tunnel (bng_l2tp_tunnel_del).
type l2tpTunnelKey struct {
	Table   uint32
	Local   string
	LocalID uint16
}

func (a *l2tpTunnelArgs) key() l2tpTunnelKey { return l2tpTunnelKey{a.Table, a.Local, a.LocalID} }

// l2tpSessionArgs is an LNS session as bng_l2tp takes and dumps it.
// The IPv6 members are "" for none, as pppoeDetail's are.
type l2tpSessionArgs struct {
	TunnelIndex                  uint32
	LocalID, PeerID              uint16
	IPv4, SLAAC, Delegated, IPv6 string
	Table                        uint32
	MTU, MSS4, MSS6              uint16
	SendSequence                 bool
	HasDSCP                      bool
	DSCP                         uint8
	Echo                         pppoeEcho
	UpPolicer, DownPolicer       policerArgs
	DownScheduler                schedulerArgs
	Group                        string
	FramedRoutes                 string
}

// l2tpBridgeArgs is a LAC session's tunnel half (bng_l2tp_bridge_add):
// Access is bng_pppoe's index of the other half.
type l2tpBridgeArgs struct {
	TunnelIndex     uint32
	LocalID, PeerID uint16
	Access          uint32
	HasDSCP         bool
	DSCP            uint8
}

// l2tpSessionKey is how the plugin names a session of either kind.
type l2tpSessionKey struct {
	TunnelIndex uint32
	LocalID     uint16
}

// l2tpHeldSession is one session of either kind as the dump shows it:
// the plugin's index, which kind, the kind's arguments and the
// counters of a terminated one.
type l2tpHeldSession struct {
	Index    uint32
	Bridged  bool
	Term     l2tpSessionArgs
	Bridge   l2tpBridgeArgs
	Counters l2tpCounters
}

func (h *l2tpHeldSession) key() l2tpSessionKey {
	if h.Bridged {
		return l2tpSessionKey{h.Bridge.TunnelIndex, h.Bridge.LocalID}
	}
	return l2tpSessionKey{h.Term.TunnelIndex, h.Term.LocalID}
}

// l2tpCounters is a terminated session's counters as the plugin sums
// them over its threads: rx what it decapsulated from the peer, tx
// what it encapsulated toward it, per inner family.
type l2tpCounters struct {
	RxPackets, RxBytes, TxPackets, TxBytes     uint64
	Rx6Packets, Rx6Bytes, Tx6Packets, Tx6Bytes uint64
	Up, Down                                   policerCounters
	Sched                                      schedulerCounters
}

// l2tpCircuitArgs is an L2TP-transport circuit as bng_l2tp takes it:
// where a peer may open a tunnel. Peers is the prefixes in the order
// given, one string so the args compare with ==.
type l2tpCircuitArgs struct {
	Table       uint32
	Local       string
	Peers       string
	Rate, Burst uint32
}

// l2tpCircuitKey is how the plugin names a circuit.
type l2tpCircuitKey struct {
	Table uint32
	Local string
}

func (a *l2tpCircuitArgs) key() l2tpCircuitKey { return l2tpCircuitKey{a.Table, a.Local} }

// l2tpKeepalive is the plugin's timeout report for a terminated
// session, by its index; the driver maps it to the entity id.
type l2tpKeepalive struct {
	SessionIndex uint32
	Missed       uint32
}

// addressText is an API address in net's text form, "" for the zero
// value, so a dump compares with the text an entity carried.
func addressText(a ip_types.Address) string {
	if a == (ip_types.Address{}) {
		return ""
	}
	return a.String()
}

func (c *govppClient) L2tpTunnelAdd(ctx context.Context, a *l2tpTunnelArgs) (uint32, error) {
	local, err := ip_types.ParseAddress(a.Local)
	if err != nil {
		return 0, fmt.Errorf("l2tp tunnel: local address %q: %w", a.Local, err)
	}
	peer, err := ip_types.ParseAddress(a.Peer)
	if err != nil {
		return 0, fmt.Errorf("l2tp tunnel: peer address %q: %w", a.Peer, err)
	}
	reply, err := c.l2tp.BngL2tpTunnelAdd(ctx, &bng_l2tp.BngL2tpTunnelAdd{
		VrfID: a.Table, LocalAddress: local, PeerAddress: peer,
		LocalTunnelID: a.LocalID, PeerTunnelID: a.PeerID, PeerPort: a.PeerPort,
		Df: a.DF, DataChecksum: a.DataChecksum, HasControlDscp: a.HasDSCP, ControlDscp: a.DSCP,
		ControlRate: a.Rate, ControlBurst: a.Burst,
	})
	if err != nil {
		return 0, fmt.Errorf("bng_l2tp_tunnel_add: %w", err)
	}
	return reply.TunnelIndex, nil
}

func (c *govppClient) L2tpTunnelDel(ctx context.Context, k l2tpTunnelKey) error {
	local, err := ip_types.ParseAddress(k.Local)
	if err != nil {
		return fmt.Errorf("l2tp tunnel: local address %q: %w", k.Local, err)
	}
	if _, err := c.l2tp.BngL2tpTunnelDel(ctx, &bng_l2tp.BngL2tpTunnelDel{
		VrfID: k.Table, LocalAddress: local, LocalTunnelID: k.LocalID,
	}); err != nil {
		return fmt.Errorf("bng_l2tp_tunnel_del: %w", err)
	}
	return nil
}

// L2tpTunnelDump returns every tunnel with its index, for adoption.
func (c *govppClient) L2tpTunnelDump(ctx context.Context) (map[uint32]l2tpTunnelArgs, error) {
	stream, err := c.l2tp.BngL2tpTunnelDump(ctx, &bng_l2tp.BngL2tpTunnelDump{})
	if err != nil {
		return nil, fmt.Errorf("bng_l2tp_tunnel_dump: %w", err)
	}
	out := map[uint32]l2tpTunnelArgs{}
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("bng_l2tp_tunnel_dump: %w", err)
		}
		out[d.TunnelIndex] = l2tpTunnelArgs{
			Table: d.VrfID, Local: addressText(d.LocalAddress), Peer: addressText(d.PeerAddress),
			LocalID: d.LocalTunnelID, PeerID: d.PeerTunnelID, PeerPort: d.PeerPort,
			DF: d.Df, DataChecksum: d.DataChecksum, HasDSCP: d.HasControlDscp, DSCP: d.ControlDscp,
			Rate: d.ControlRate, Burst: d.ControlBurst,
		}
	}
}

func (c *govppClient) L2tpSessionAdd(ctx context.Context, a *l2tpSessionArgs) (uint32, error) {
	var ip4 ip_types.IP4Address
	var err error
	if a.IPv4 != "" {
		if ip4, err = ip_types.ParseIP4Address(a.IPv4); err != nil {
			return 0, fmt.Errorf("l2tp session: address %q: %w", a.IPv4, err)
		}
	}
	var slaac, pd ip_types.IP6Prefix
	var ip6 ip_types.IP6Address
	if a.SLAAC != "" {
		if slaac, err = ip_types.ParseIP6Prefix(a.SLAAC); err != nil {
			return 0, fmt.Errorf("l2tp session: slaac prefix %q: %w", a.SLAAC, err)
		}
	}
	if a.Delegated != "" {
		if pd, err = ip_types.ParseIP6Prefix(a.Delegated); err != nil {
			return 0, fmt.Errorf("l2tp session: delegated prefix %q: %w", a.Delegated, err)
		}
	}
	if a.IPv6 != "" {
		if ip6, err = ip_types.ParseIP6Address(a.IPv6); err != nil {
			return 0, fmt.Errorf("l2tp session: ipv6 address %q: %w", a.IPv6, err)
		}
	}
	framed, err := framedRoutesArg(a.FramedRoutes)
	if err != nil {
		return 0, fmt.Errorf("l2tp session: %w", err)
	}
	reply, err := c.l2tp.BngL2tpSessionAdd(ctx, &bng_l2tp.BngL2tpSessionAdd{
		TunnelIndex: a.TunnelIndex, LocalSessionID: a.LocalID, PeerSessionID: a.PeerID,
		ClientIP4: ip4, SlaacPrefix: slaac, DelegatedPrefix: pd, ClientIP6: ip6,
		VrfID: a.Table, PppMtu: a.MTU, Mss4: a.MSS4, Mss6: a.MSS6, SendSequence: a.SendSequence,
		HasSessionDscp: a.HasDSCP, SessionDscp: a.DSCP,
		EchoEnabled: a.Echo.Enabled, EchoInterval: a.Echo.Interval, EchoMaxMissed: a.Echo.MaxMissed,
		TxMagic: a.Echo.TxMagic, RxMagic: a.Echo.RxMagic,
		UpPolicer: policerAPI(a.UpPolicer), DownPolicer: policerAPI(a.DownPolicer),
		DownScheduler: schedulerAPI(a.DownScheduler), Group: a.Group, FramedRoutes: framed,
	})
	if err != nil {
		return 0, fmt.Errorf("bng_l2tp_session_add: %w", err)
	}
	return reply.SessionIndex, nil
}

func (c *govppClient) L2tpBridgeAdd(ctx context.Context, a *l2tpBridgeArgs) (uint32, error) {
	reply, err := c.l2tp.BngL2tpBridgeAdd(ctx, &bng_l2tp.BngL2tpBridgeAdd{
		TunnelIndex: a.TunnelIndex, LocalSessionID: a.LocalID, PeerSessionID: a.PeerID,
		AccessSessionIndex: a.Access, HasSessionDscp: a.HasDSCP, SessionDscp: a.DSCP,
	})
	if err != nil {
		return 0, fmt.Errorf("bng_l2tp_bridge_add: %w", err)
	}
	return reply.SessionIndex, nil
}

func (c *govppClient) L2tpSessionDel(ctx context.Context, k l2tpSessionKey) error {
	if _, err := c.l2tp.BngL2tpSessionDel(ctx, &bng_l2tp.BngL2tpSessionDel{
		TunnelIndex: k.TunnelIndex, LocalSessionID: k.LocalID,
	}); err != nil {
		return fmt.Errorf("bng_l2tp_session_del: %w", err)
	}
	return nil
}

// L2tpSessionCounters reads the counters of the terminated sessions at
// the indexes given, in the one dump that names them (bng_l2tp 1.1,
// ADR 0097), by index. A bridged session at an index has none of its
// own (its access half is counted as its PppoeSession) and is absent
// from the answer, as an index the plugin holds no session at.
func (c *govppClient) L2tpSessionCounters(ctx context.Context, indexes []uint32) (map[uint32]l2tpCounters, error) {
	stream, err := c.l2tp.BngL2tpSessionDump(ctx, &bng_l2tp.BngL2tpSessionDump{ByIndex: true, SessionIndexes: indexes})
	if err != nil {
		return nil, fmt.Errorf("bng_l2tp_session_dump: %w", err)
	}
	out := make(map[uint32]l2tpCounters, len(indexes))
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("bng_l2tp_session_dump: %w", err)
		}
		if h := l2tpHeldOf(d); !h.Bridged {
			out[h.Index] = h.Counters
		}
	}
}

// L2tpSessionDump returns every session of either kind for adoption
// and the shows.
func (c *govppClient) L2tpSessionDump(ctx context.Context) ([]l2tpHeldSession, error) {
	stream, err := c.l2tp.BngL2tpSessionDump(ctx, &bng_l2tp.BngL2tpSessionDump{})
	if err != nil {
		return nil, fmt.Errorf("bng_l2tp_session_dump: %w", err)
	}
	var out []l2tpHeldSession
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("bng_l2tp_session_dump: %w", err)
		}
		out = append(out, l2tpHeldOf(d))
	}
}

func l2tpHeldOf(d *bng_l2tp.BngL2tpSessionDetails) l2tpHeldSession {
	h := l2tpHeldSession{Index: d.SessionIndex, Bridged: d.Bridged}
	if d.Bridged {
		h.Bridge = l2tpBridgeArgs{TunnelIndex: d.TunnelIndex, LocalID: d.LocalSessionID, PeerID: d.PeerSessionID,
			Access: d.AccessSessionIndex, HasDSCP: d.HasSessionDscp, DSCP: d.SessionDscp}
		return h
	}
	t := l2tpSessionArgs{
		TunnelIndex: d.TunnelIndex, LocalID: d.LocalSessionID, PeerID: d.PeerSessionID,
		Table: d.VrfID, MTU: d.PppMtu, MSS4: d.Mss4, MSS6: d.Mss6, SendSequence: d.SendSequence,
		HasDSCP: d.HasSessionDscp, DSCP: d.SessionDscp,
		Echo: pppoeEcho{Enabled: d.EchoEnabled, Interval: d.EchoInterval, MaxMissed: d.EchoMaxMissed,
			TxMagic: d.TxMagic, RxMagic: d.RxMagic},
		UpPolicer: policerOf(d.UpPolicer), DownPolicer: policerOf(d.DownPolicer),
		DownScheduler: schedulerOf(d.DownScheduler), Group: trimAPIString(d.Group),
		FramedRoutes: framedRoutesOf(d.FramedRoutes),
	}
	if d.ClientIP4 != (ip_types.IP4Address{}) {
		t.IPv4 = d.ClientIP4.String()
	}
	if d.SlaacPrefix.Len != 0 {
		t.SLAAC = d.SlaacPrefix.String()
	}
	t.IPv6, t.Delegated = ip6Text(d.ClientIP6, d.DelegatedPrefix)
	h.Term = t
	h.Counters = l2tpCounters{RxPackets: d.RxPackets, RxBytes: d.RxBytes, TxPackets: d.TxPackets, TxBytes: d.TxBytes,
		Rx6Packets: d.Rx6Packets, Rx6Bytes: d.Rx6Bytes, Tx6Packets: d.Tx6Packets, Tx6Bytes: d.Tx6Bytes,
		Up: policerCountersOf(d.UpCounters), Down: policerCountersOf(d.DownCounters),
		Sched: schedulerCountersOf(d.DownSchedCounters)}
	return h
}

func (c *govppClient) L2tpCircuitAdd(ctx context.Context, a *l2tpCircuitArgs) (uint32, error) {
	local, err := ip_types.ParseAddress(a.Local)
	if err != nil {
		return 0, fmt.Errorf("l2tp circuit: local address %q: %w", a.Local, err)
	}
	var peers []ip_types.Prefix
	if a.Peers != "" {
		for _, p := range strings.Split(a.Peers, ",") {
			pfx, err := ip_types.ParsePrefix(p)
			if err != nil {
				return 0, fmt.Errorf("l2tp circuit: peer %q: %w", p, err)
			}
			peers = append(peers, pfx)
		}
	}
	reply, err := c.l2tp.BngL2tpCircuitAdd(ctx, &bng_l2tp.BngL2tpCircuitAdd{
		VrfID: a.Table, LocalAddress: local, SetupRate: a.Rate, SetupBurst: a.Burst,
		NPeers: uint8(len(peers)), Peers: peers,
	})
	if err != nil {
		return 0, fmt.Errorf("bng_l2tp_circuit_add: %w", err)
	}
	return reply.CircuitIndex, nil
}

func (c *govppClient) L2tpCircuitDel(ctx context.Context, k l2tpCircuitKey) error {
	local, err := ip_types.ParseAddress(k.Local)
	if err != nil {
		return fmt.Errorf("l2tp circuit: local address %q: %w", k.Local, err)
	}
	if _, err := c.l2tp.BngL2tpCircuitDel(ctx, &bng_l2tp.BngL2tpCircuitDel{VrfID: k.Table, LocalAddress: local}); err != nil {
		return fmt.Errorf("bng_l2tp_circuit_del: %w", err)
	}
	return nil
}

// L2tpCircuitDump returns every circuit with its index, for adoption.
func (c *govppClient) L2tpCircuitDump(ctx context.Context) (map[uint32]l2tpCircuitArgs, error) {
	stream, err := c.l2tp.BngL2tpCircuitDump(ctx, &bng_l2tp.BngL2tpCircuitDump{})
	if err != nil {
		return nil, fmt.Errorf("bng_l2tp_circuit_dump: %w", err)
	}
	out := map[uint32]l2tpCircuitArgs{}
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("bng_l2tp_circuit_dump: %w", err)
		}
		peers := make([]string, 0, len(d.Peers))
		for _, p := range d.Peers {
			peers = append(peers, p.String())
		}
		out[d.CircuitIndex] = l2tpCircuitArgs{Table: d.VrfID, Local: addressText(d.LocalAddress),
			Peers: strings.Join(peers, ","), Rate: d.SetupRate, Burst: d.SetupBurst}
	}
}

func (c *govppClient) L2tpSetGroupBackup(ctx context.Context, group string, backup bool) error {
	if _, err := c.l2tp.BngL2tpGroupSetBackup(ctx, &bng_l2tp.BngL2tpGroupSetBackup{Group: group, Backup: backup}); err != nil {
		return fmt.Errorf("bng_l2tp_group_set_backup: %w", err)
	}
	return nil
}

// L2tpGroupDump returns the groups bng_l2tp holds backup.
func (c *govppClient) L2tpGroupDump(ctx context.Context) ([]string, error) {
	stream, err := c.l2tp.BngL2tpGroupDump(ctx, &bng_l2tp.BngL2tpGroupDump{})
	if err != nil {
		return nil, fmt.Errorf("bng_l2tp_group_dump: %w", err)
	}
	var out []string
	for {
		d, err := stream.Recv()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("bng_l2tp_group_dump: %w", err)
		}
		if d.Backup {
			out = append(out, trimAPIString(d.Group))
		}
	}
}

// WatchL2tpKeepalives registers for bng_l2tp's keepalive events, as
// WatchPppoeKeepalives does for bng_pppoe's.
func (c *govppClient) WatchL2tpKeepalives(ctx context.Context) (<-chan l2tpKeepalive, error) {
	w, err := c.conn.WatchEvent(ctx, &bng_l2tp.BngL2tpKeepaliveEvent{})
	if err != nil {
		return nil, fmt.Errorf("bng_l2tp_keepalive_event: %w", err)
	}
	if _, err := c.l2tp.WantBngL2tpKeepaliveEvents(ctx, &bng_l2tp.WantBngL2tpKeepaliveEvents{
		EnableDisable: true, PID: uint32(os.Getpid()),
	}); err != nil {
		w.Close()
		return nil, fmt.Errorf("want_bng_l2tp_keepalive_events: %w", err)
	}
	out := make(chan l2tpKeepalive, 64)
	go func() {
		defer close(out)
		for m := range w.Events() {
			e, ok := m.(*bng_l2tp.BngL2tpKeepaliveEvent)
			if !ok {
				continue
			}
			out <- l2tpKeepalive{SessionIndex: e.SessionIndex, Missed: e.Missed}
		}
	}()
	return out, nil
}
