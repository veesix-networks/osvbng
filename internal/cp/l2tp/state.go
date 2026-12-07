// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"context"
	"errors"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The module's operational state (ADR 0075 point 13, ADR 0044 point
// 7; design/l2tp.md "The tree"): the component's counters and drops,
// the tunnels, the dead peers, and the l2tp block of a subscriber. No
// secret is in any of it. Nothing here takes a lock a packet path
// waits on: a tunnel is read from the snapshot its goroutine stored,
// the tunnel list and the dead list under the component's mutex for a
// copy, the counters under theirs.

// NewStateProvider fills the l2tp block of the subscribers tree
// (osvbng-l2tp's augment) from the evidence on the session's context:
// the provider's for a LAC's handed-off session, written when the call
// was established, and the frontend's for an LNS's (lns.go, fill). It
// is the same on every member of the group and after a restore (rule
// 5: every value is the CP's or the peer's). Absent for a session with
// no call.
// The leaves with no evidence behind them yet (the access line, the
// peer's LCP options, the disconnect cause) join with vbng #563.
func NewStateProvider(core pipeline.Records) config.StateProvider { return evidenceProvider{core} }

type evidenceProvider struct{ core pipeline.Records }

func (evidenceProvider) Prefix() config.Path { return pipeline.SubscribersPath }

func (ep evidenceProvider) Provide(_ context.Context, prefix config.Path, v *config.View) error {
	return pipeline.Blocks(ep.core, prefix, v, func(r pipeline.Record) map[string]any {
		e := r.Context.GetL2Tp()
		if e == nil {
			return nil
		}
		obj := map[string]any{
			"role":               roleNames[e.GetRole()],
			"tunnel":             e.GetTunnelId(),
			"local-session-id":   e.GetLocalSessionId(),
			"peer-session-id":    e.GetPeerSessionId(),
			"call-serial-number": e.GetCallSerialNumber(),
			"tx-connect-speed":   e.GetTxConnectSpeed(),
		}
		// Rx Connect Speed is sent only when the profile holds it.
		if rx := e.GetRxConnectSpeed(); rx != 0 {
			obj["rx-connect-speed"] = rx
		}
		// Whether our data messages carry Ns is an LNS's to say: it is
		// what the ICCN required (rfc2661 5.4; ADR 0069 point 6). A LAC
		// follows its LNS in the user plane and the CP is not told.
		if e.GetRole() == journalv1.L2TpTunnelRecord_ROLE_LNS {
			obj["sequencing"] = e.GetSendSequence()
		}
		for name, val := range map[string]string{
			"calling-number":   e.GetCallingNumber(),
			"called-number":    e.GetCalledNumber(),
			"sub-address":      e.GetSubAddress(),
			"private-group-id": e.GetPrivateGroupId(),
		} {
			// An AVP that was not sent stays absent.
			if val != "" {
				obj[name] = val
			}
		}
		// A record written before the two leaves existed reads neither.
		if name, ok := proxyNames[e.GetProxyLcp()]; ok {
			obj["proxy-lcp"] = name
		}
		if name, ok := proxyNames[e.GetProxyAuthentication()]; ok {
			obj["proxy-authentication"] = name
		}
		return map[string]any{"l2tp": obj}
	})
}

// roleNames and stateNames are the module's enumerations (yang/osvbng-
// l2tp.yang). A tunnel kept for the retention after a StopCCN is the
// table's idle (rfc2661 7.2.1).
var (
	roleNames = map[journalv1.L2TpTunnelRecord_Role]string{
		journalv1.L2TpTunnelRecord_ROLE_LAC: "LAC",
		journalv1.L2TpTunnelRecord_ROLE_LNS: "LNS",
	}
	stateNames = map[tunnelState]string{
		tunnelWaitReply:   "WAIT_CTL_REPLY",
		tunnelWaitConn:    "WAIT_CTL_CONN",
		tunnelEstablished: "ESTABLISHED",
		tunnelStopped:     "IDLE",
	}
	proxyNames = map[journalv1.L2TpEvidence_Proxy]string{
		journalv1.L2TpEvidence_PROXY_SENT:         "SENT",
		journalv1.L2TpEvidence_PROXY_NOT_SENT:     "NOT_SENT",
		journalv1.L2TpEvidence_PROXY_ADOPTED:      "ADOPTED",
		journalv1.L2TpEvidence_PROXY_RENEGOTIATED: "RENEGOTIATED",
	}
)

var l2tpRoot = config.MustParsePath("/subscriber-management/l2tp")

// StateProvider serves the component's own subtree.
func (c *Component) StateProvider() config.StateProvider { return stateProvider{c} }

type stateProvider struct{ c *Component }

func (stateProvider) Prefix() config.Path { return l2tpRoot }

func (sp stateProvider) Provide(_ context.Context, _ config.Path, v *config.View) error {
	c := sp.c
	c.cmu.Lock()
	counts, drops := make(map[string]uint64, len(c.counts)), make(map[string]uint64, len(c.drops))
	for k, n := range c.counts {
		counts[k] = n
	}
	for k, n := range c.drops {
		drops[k] = n
	}
	c.cmu.Unlock()
	c.mu.Lock()
	held := make([]*heldTunnel, 0, len(c.tunnels))
	for _, ht := range c.tunnels {
		held = append(held, ht)
	}
	dead := c.sel.deadPeers(c.clock())
	c.mu.Unlock()

	errs := []error{
		v.Merge(pipeline.StatisticsPath(l2tpRoot), map[string]any{"counters": pipeline.Counters(counts)}),
		pipeline.MergeDrops(v, l2tpRoot, drops),
	}
	for _, ht := range held {
		p := append(append(config.Path(nil), l2tpRoot...), config.Elem{Name: "tunnels"}, config.Elem{Name: "tunnel", Keys: map[string]string{"id": ht.cfg.id}}, config.Elem{Name: "state"})
		errs = append(errs, v.Merge(p, ht.state()))
	}
	for _, d := range dead {
		p := append(append(config.Path(nil), l2tpRoot...), config.Elem{Name: "dead-peers"},
			config.Elem{Name: "dead-peer", Keys: map[string]string{"network-instance": d.instance, "address": d.address.String()}}, config.Elem{Name: "state"})
		errs = append(errs, v.Merge(p, map[string]any{
			"network-instance": d.instance, "address": d.address.String(), "reason": string(d.reason), "seconds-left": d.secondsLeft,
		}))
	}
	return errors.Join(errs...)
}

// state is one tunnel's state container: what it was made with and
// what its goroutine last stored. The circuit is a tunnel group's,
// absent for a LAC's tunnel; control-dscp-agreed is the rfc3308
// exchange's and joins with it (vbng #563).
func (ht *heldTunnel) state() map[string]any {
	cfg, snap := ht.cfg, ht.t.snapshot()
	// rfc2661 4.4.3: the Host Name we sent (ADR 0074 point 7).
	hostName := cfg.profile.hostName
	if cfg.clientName != "" {
		hostName = cfg.clientName
	}
	obj := map[string]any{
		"id":               cfg.id,
		"role":             roleNames[cfg.role],
		"network-instance": cfg.networkInstance,
		"resilience-group": cfg.resilienceGroup,
		"tunnel-profile":   cfg.profile.name,
		"local-address":    cfg.localAddress.String(),
		"peer-address":     cfg.peerAddress.String(),
		"local-tunnel-id":  snap.localTunnelID,
		"local-host-name":  hostName,
		"authenticated":    snap.authenticated,
		"state":            stateNames[snap.state],
		"sessions":         uint32(snap.sessions),
		"resynchronised":   snap.resynchronised,
		"counters": map[string]any{
			"control-sent":     snap.channel.sent,
			"control-received": snap.channel.received,
			"retransmissions":  snap.channel.retransmissions,
			"duplicates":       snap.channel.duplicates,
			"out-of-order":     snap.channel.outOfOrder,
			"hellos-sent":      snap.hellosSent,
			"hellos-received":  snap.hellosReceived,
		},
	}
	// What the peer's SCCRP or SCCRQ taught: absent until it is read.
	if snap.peerTunnelID != 0 {
		obj["peer-tunnel-id"] = snap.peerTunnelID
		obj["peer-port"] = snap.peerPort
		obj["peer-receive-window"] = snap.peerReceiveWindow
	}
	for name, val := range map[string]string{
		"assignment-id":    cfg.assignmentID,
		"circuit":          cfg.circuit,
		"peer-host-name":   snap.peerHostName,
		"peer-vendor-name": snap.peerVendorName,
	} {
		if val != "" {
			obj[name] = val
		}
	}
	if !snap.establishedAt.IsZero() {
		obj["established-at"] = uint64(snap.establishedAt.UnixNano())
	}
	return obj
}
