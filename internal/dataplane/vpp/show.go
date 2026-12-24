// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"go.fd.io/govpp/adapter"
	"go.fd.io/govpp/adapter/statsclient"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// The dataplane's shows (ADR 0044 point 5, OS-39; design/operational-
// state.md "The UP shows"): the plugins' dumps passed through as JSON
// for the osvbng-show origin, keyed by the CP under the UP's logical
// name. Every node-local handle is resolved to the portable name at
// this edge (rule 5): a sw_if_index becomes the port's role name and
// the circuit id, a session index never leaves. The CP interprets none
// of it and nothing here is a control input.

// Show answers one dataplane kind; a kind this dataplane has no plugin
// for, or a dump that fails, is an error by name.
func (d *Driver) Show(ctx context.Context, kind upv1.RoutingShowQuery_Kind) (string, error) {
	var (
		doc any
		err error
	)
	switch kind {
	case upv1.RoutingShowQuery_KIND_SRG:
		doc, err = d.showSrg(ctx)
	case upv1.RoutingShowQuery_KIND_PPPOE_SESSIONS:
		doc, err = d.showPppoeSessions(ctx)
	case upv1.RoutingShowQuery_KIND_PPPOE_GROUPS:
		doc, err = d.showPppoeGroups(ctx)
	case upv1.RoutingShowQuery_KIND_ERRORS:
		doc, err = errorsShow(d.cfg.StatsSocket)
	case upv1.RoutingShowQuery_KIND_PUNT:
		doc = d.Stats()
	case upv1.RoutingShowQuery_KIND_SUPPORT:
		doc = d.showSupport()
	default:
		return "", fmt.Errorf("vpp driver: unknown show %s", kind)
	}
	if err != nil {
		return "", err
	}
	// Not Marshal: it escapes "<" and ">" for HTML, and VPP's error
	// reasons are full of them ("ip4 length > l2 length"); the reader
	// is an operator, not a browser.
	var out strings.Builder
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil { // covskip: the rows are plain structs of strings and integers
		return "", err
	}
	return strings.TrimSuffix(out.String(), "\n"), nil
}

// srgShow is one group as bng_srg holds it, its state and counters
// (the columns of `show bng srg`).
type srgShow struct {
	Name             string `json:"name"`
	VirtualMac       string `json:"virtual_mac"`
	Active           bool   `json:"active"`
	Interfaces       uint32 `json:"interfaces"`
	Gateways         uint32 `json:"gateways"`
	ArpReplied       uint64 `json:"arp_replied"`
	ArpDroppedBackup uint64 `json:"arp_dropped_backup"`
	NaReplied        uint64 `json:"na_replied"`
	NaDroppedBackup  uint64 `json:"na_dropped_backup"`
	Announced        uint64 `json:"announced"`
	NaSent           uint64 `json:"na_sent"`
	AnnounceSkipped  uint64 `json:"announce_skipped"`
	MacAdds          uint64 `json:"mac_adds"`
	MacRemoves       uint64 `json:"mac_removes"`
}

func (d *Driver) showSrg(ctx context.Context) ([]srgShow, error) {
	api, err := d.api()
	if err != nil {
		return nil, err
	}
	if d.PuntCapabilities().Srg == nil {
		return nil, fmt.Errorf("vpp driver: bng_srg is not loaded on this dataplane")
	}
	groups, err := api.SrgDump(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]srgShow, 0, len(groups))
	for _, g := range groups {
		c := g.counters
		out = append(out, srgShow{Name: g.name, VirtualMac: g.vmac.String(), Active: g.active, Interfaces: g.interfaces, Gateways: g.gateways,
			ArpReplied: c.ArpReplied, ArpDroppedBackup: c.ArpDroppedBackup, NaReplied: c.NaReplied, NaDroppedBackup: c.NaDroppedBackup,
			Announced: c.Announced, NaSent: c.NaSent, AnnounceSkipped: c.AnnounceSkipped, MacAdds: c.MacAdds, MacRemoves: c.MacRemoves})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// pppoeSessionShow is one session as bng_pppoe holds it: the wire
// identity, the addressing, the echo offload's state and the counters
// per family; the circuit and the port in place of the plugin's
// interface index.
type pppoeSessionShow struct {
	SessionID       uint16         `json:"session_id"`
	ClientMac       string         `json:"client_mac"`
	LocalMac        string         `json:"local_mac"`
	Circuit         string         `json:"circuit,omitempty"`
	Port            string         `json:"port,omitempty"`
	OuterVlan       uint16         `json:"outer_vlan"`
	InnerVlan       uint16         `json:"inner_vlan"`
	Ipv4            string         `json:"ipv4,omitempty"`
	Ipv6            string         `json:"ipv6,omitempty"`
	SlaacPrefix     string         `json:"slaac_prefix,omitempty"`
	DelegatedPrefix string         `json:"delegated_prefix,omitempty"`
	LinkLocal       string         `json:"link_local,omitempty"`
	Mtu             uint16         `json:"mtu"`
	Mss4            uint16         `json:"mss4"`
	Mss6            uint16         `json:"mss6"`
	Echo            pppoeEchoShow  `json:"echo"`
	Counters        pppoeCountShow `json:"counters"`
}

type pppoeEchoShow struct {
	Enabled          bool   `json:"enabled"`
	Interval         uint32 `json:"interval"`
	MaxMissed        uint32 `json:"max_missed"`
	Missed           uint32 `json:"missed"`
	TimedOut         bool   `json:"timed_out"`
	Sent             uint64 `json:"sent"`
	TimeoutsReported uint64 `json:"timeouts_reported"`
	TxMagic          uint32 `json:"tx_magic"`
	RxMagic          uint32 `json:"rx_magic"`
}

type pppoeCountShow struct {
	RxPackets  uint64 `json:"rx_packets"`
	RxBytes    uint64 `json:"rx_bytes"`
	TxPackets  uint64 `json:"tx_packets"`
	TxBytes    uint64 `json:"tx_bytes"`
	Rx6Packets uint64 `json:"rx6_packets"`
	Rx6Bytes   uint64 `json:"rx6_bytes"`
	Tx6Packets uint64 `json:"tx6_packets"`
	Tx6Bytes   uint64 `json:"tx6_bytes"`
}

func (d *Driver) showPppoeSessions(ctx context.Context) ([]pppoeSessionShow, error) {
	api, err := d.api()
	if err != nil {
		return nil, err
	}
	if d.PuntCapabilities().Pppoe == nil {
		return nil, fmt.Errorf("vpp driver: bng_pppoe is not loaded on this dataplane")
	}
	sessions, err := api.PppoeSessionsShow(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]pppoeSessionShow, 0, len(sessions))
	for _, s := range sessions {
		row := pppoeSessionShow{SessionID: s.SessionID, ClientMac: s.ClientMAC, LocalMac: s.LocalMAC, OuterVlan: s.Outer, InnerVlan: s.Inner,
			Ipv4: s.IPv4, Ipv6: s.IPv6, SlaacPrefix: s.SLAAC, DelegatedPrefix: s.DelegatedPrefix, LinkLocal: s.LinkLocal,
			Mtu: s.MTU, Mss4: s.MSS4, Mss6: s.MSS6,
			Echo: pppoeEchoShow{Enabled: s.Echo.Enabled, Interval: s.Echo.Interval, MaxMissed: s.Echo.MaxMissed, Missed: s.EchoState.Missed,
				TimedOut: s.EchoState.TimedOut, Sent: s.EchoState.Sent, TimeoutsReported: s.EchoState.TimeoutsReported, TxMagic: s.Echo.TxMagic, RxMagic: s.Echo.RxMagic},
			Counters: pppoeCountShow{RxPackets: s.Counters.RxPackets, RxBytes: s.Counters.RxBytes, TxPackets: s.Counters.TxPackets, TxBytes: s.Counters.TxBytes,
				Rx6Packets: s.Counters.Rx6Packets, Rx6Bytes: s.Counters.Rx6Bytes, Tx6Packets: s.Counters.Tx6Packets, Tx6Bytes: s.Counters.Tx6Bytes}}
		row.Circuit, _ = d.circuits.ACID(s.EncapSwIfIndex)
		row.Port, _ = d.circuits.PortName(s.EncapSwIfIndex)
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].SessionID < out[j].SessionID || (out[i].SessionID == out[j].SessionID && out[i].ClientMac < out[j].ClientMac)
	})
	return out, nil
}

// pppoeGroupsShow is the backup gate (ADR 0034 point 4 as ADR 0065
// point 4 keys it by group): the groups bng_pppoe holds backup, by
// resilience group id, and every group it has been told of with its
// session count. Group names are the CP's own, so nothing here needs
// resolving (rule 5).
type pppoeGroupsShow struct {
	Backup []string         `json:"backup"`
	Groups []pppoeGroupShow `json:"groups"`
}

type pppoeGroupShow struct {
	Name     string `json:"name"`
	Backup   bool   `json:"backup"`
	Sessions uint32 `json:"sessions"`
}

func (d *Driver) showPppoeGroups(ctx context.Context) (pppoeGroupsShow, error) {
	api, err := d.api()
	if err != nil {
		return pppoeGroupsShow{}, err
	}
	if d.PuntCapabilities().Pppoe == nil {
		return pppoeGroupsShow{}, fmt.Errorf("vpp driver: bng_pppoe is not loaded on this dataplane")
	}
	groups, err := api.PppoeGroupDump(ctx)
	if err != nil {
		return pppoeGroupsShow{}, err
	}
	out := pppoeGroupsShow{Backup: []string{}, Groups: []pppoeGroupShow{}}
	for _, g := range groups {
		out.Groups = append(out.Groups, pppoeGroupShow{Name: g.Name, Backup: g.Backup, Sessions: g.Sessions})
		if g.Backup {
			out.Backup = append(out.Backup, g.Name)
		}
	}
	sort.Strings(out.Backup)
	sort.Slice(out.Groups, func(i, j int) bool { return out.Groups[i].Name < out.Groups[j].Name })
	return out, nil
}

// errorRow is one node error counter as the stats segment names it,
// summed over the workers.
type errorRow struct {
	Node   string `json:"node"`
	Reason string `json:"reason"`
	Count  uint64 `json:"count"`
}

// statsClient opens VPP's stats segment; a variable so a test can hand
// the show govpp's mock adapter, the real segment existing only under
// a running VPP (the lab's errors case reads it).
var statsClient = func(socket string) adapter.StatsAPI {
	return statsclient.NewStatsClient(socket)
}

// errorsShow reads every /err/<node>/<reason> counter from VPP's stats
// segment, never truncated as `show errors` truncates its column; zero
// rows omitted as the CLI omits them. The reason is what the segment
// publishes: for a node whose error table carries a name beside the
// description (vlib_error_desc_t, every bng plugin node but bng_srg's
// ND node) it is the name ("no_session", "ip6_spoofed"), for a legacy
// table the description text ("l3 mac mismatch"); the lab learned it
// on the first run. The socket is opened per show and closed after it.
func errorsShow(socket string) ([]errorRow, error) {
	sc := statsClient(socket)
	if err := sc.Connect(); err != nil {
		return nil, fmt.Errorf("vpp stats segment %s: %w", socket, err)
	}
	defer sc.Disconnect()
	entries, err := sc.DumpStats("/err/")
	if err != nil {
		return nil, fmt.Errorf("vpp stats segment %s: %w", socket, err)
	}
	return errorRows(entries), nil
}

// errorRows turns the stats entries into rows: the name's node and
// reason, the workers' counters summed, zero rows dropped, sorted by
// node then reason. VPP 26.06 publishes each /err/ name as a symlink
// into the node's counter vector, which govpp resolves to one simple
// counter per worker (found on the first lab run: every row was
// skipped as not an error stat); a stats v1 segment hands the error
// vector itself. Both are summed, anything else is skipped.
func errorRows(entries []adapter.StatEntry) []errorRow {
	out := []errorRow{} // an empty list renders as [], never null
	for _, e := range entries {
		var n uint64
		switch counters := e.Data.(type) {
		case adapter.ErrorStat:
			for _, c := range counters {
				n += uint64(c)
			}
		case adapter.SimpleCounterStat:
			for _, worker := range counters {
				for _, c := range worker {
					n += uint64(c)
				}
			}
		default:
			continue
		}
		rest, found := strings.CutPrefix(string(e.Name), "/err/")
		if !found {
			continue
		}
		node, reason, ok := strings.Cut(rest, "/")
		if !ok || n == 0 {
			continue
		}
		out = append(out, errorRow{Node: node, Reason: reason, Count: n})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Node != out[j].Node {
			return out[i].Node < out[j].Node
		}
		return out[i].Reason < out[j].Reason
	})
	return out
}
