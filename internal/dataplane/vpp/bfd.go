// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"fmt"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// An IPoE subscriber's BFD session on this dataplane (contract v0.23,
// ADR 0109). bng_ipoe 1.10 runs the whole session; what the driver
// does is carry the entity's BFD member into the session's add
// (entities.go, one add per change and none for an unchanged
// re-assert), keep the plugin's per-group gate where the group's state
// is, and turn the plugin's reports into the contract's.
//
// Resilience (rule 10; ADR 0109 point 4): a group that is backup here
// is marked backup in bng_ipoe, where its sessions then send nothing,
// time nothing and report nothing; a group becoming active is unmarked
// and the plugin resumes each session from the gateway's next packet.
// That is the same one call per group the PPPoE and L2TP echo gates
// take (gateGroup), and nothing here is per session or per protocol
// state. A status or an event leaves this driver only for a session of
// a group that is active here.

// ipoeBfd reports whether this dataplane runs subscriber BFD: bng_ipoe
// with both the session and the gate it is held by.
func (d *Driver) ipoeBfd() bool {
	c := d.PuntCapabilities().Ipoe
	return c != nil && c.Bfd && c.GroupGate
}

// gateIpoeGroup marks a group backup or active in bng_ipoe, the gate
// of its sessions' BFD (ADR 0109 point 4), under gateGroup's rule: one
// call per change, none for a group already where it is asked to be,
// none without the plugin. Callers hold groupMu.
func (d *Driver) gateIpoeGroup(ctx context.Context, api apiClient, id string, backup bool) error {
	if !d.ipoeBfd() {
		return nil
	}
	if d.ipoeGated[id] == backup {
		return nil
	}
	if err := api.IpoeSetGroupBackup(ctx, id, backup); err != nil {
		return fmt.Errorf("ipoe gate on %s: %w", id, err)
	}
	if d.ipoeGated == nil {
		d.ipoeGated = map[string]bool{}
	}
	if backup {
		d.ipoeGated[id] = true
	} else {
		delete(d.ipoeGated, id)
	}
	return nil
}

// adoptIpoeGates reads the groups bng_ipoe holds backup, so the first
// apply after an agent restart compares against the plugin rather than
// assuming every group active (adoptGates' reason).
func (d *Driver) adoptIpoeGates(ctx context.Context, api apiClient) error {
	groups, err := api.IpoeGroupDump(ctx)
	if err != nil {
		return fmt.Errorf("adopt: %w", err)
	}
	d.ipoeGated = map[string]bool{}
	for _, g := range groups {
		d.ipoeGated[g] = true
	}
	return nil
}

// watchIpoeBfd turns the plugin's BFD state reports into the contract's
// SessionEvent for the agent, for as long as the attachment lives
// (watchKeepalives' shape).
func (d *Driver) watchIpoeBfd(ctx context.Context, api apiClient) {
	events, err := api.WatchIpoeBfd(ctx)
	if err != nil {
		d.log.Error("bng_ipoe bfd events unavailable, bfd state changes will not reach the cp", "err", err)
		return
	}
	go func() {
		for ev := range events {
			d.onIpoeBfd(ev)
		}
	}()
}

// onIpoeBfd forwards one state change. The plugin names the session by
// its interface and address; one this driver does not hold (deleted
// since, or never ours) is counted and dropped, never guessed (rule
// 5). The event says what changed; the rest of the status (the
// gateway's discriminator, the negotiated intervals, the counters) is
// read from the session there and then, one call for the one session,
// so the control plane shows the whole session at each change whether
// or not the session's profile has a statistics interval. A read that
// fails leaves the event with what the plugin said.
func (d *Driver) onIpoeBfd(ev ipoeBfdEvent) {
	id, ok := d.circuits.ipoeIDByBfd(bfdKey{ev.SwIfIndex, ev.IPv4})
	if !ok {
		d.eventsUnknown.Add(1)
		d.sample.Warn("bfd state change for a session this driver does not hold, dropped",
			"sw_if_index", ev.SwIfIndex, "address", ev.IPv4)
		return
	}
	d.eventsForwarded.Add(1)
	if d.cfg.OnSessionEvent == nil {
		return
	}
	read := time.Now()
	now := uint64(read.UnixNano())
	var st *upv1.BfdStatus
	if s, ok := d.circuits.sessionByID(id); ok {
		if api, err := d.api(); err == nil {
			if c, ok := readCounters(d, "ipoe", []uint32{s.Index}, api.IpoeSessionCounters)[s.Index]; ok {
				st = bfdStatusProto(c.Bfd, false, read)
			}
		}
		if st == nil {
			st = &upv1.BfdStatus{LocalDiscriminator: s.Bfd.Discriminator, DetectMultiplier: uint32(s.Bfd.DetectMult)}
		}
	} else {
		st = &upv1.BfdStatus{}
	}
	// The change is the event's own: a read a moment later may already
	// show the next state.
	st.State, st.PreviousState = bfdStateProto(ev.State), bfdStateProto(ev.PreviousState)
	st.RemoteState = bfdStateProto(ev.RemoteState)
	st.LocalDiagnostic, st.RemoteDiagnostic = uint32(ev.LocalDiag), uint32(ev.RemoteDiag)
	st.LastChangeNs = now
	d.cfg.OnSessionEvent(&upv1.SessionEvent{
		SessionId:     id,
		Type:          upv1.SessionEvent_TYPE_BFD_STATE,
		Detail:        fmt.Sprintf("bfd %s to %s, diagnostic %d", bfdStateName(ev.PreviousState), bfdStateName(ev.State), ev.LocalDiag),
		UpLocalTimeNs: now,
		Bfd:           st,
	})
}

// reportBfdInstalled tells the agent a BFD session was just installed:
// Down, with the discriminator it will answer to and nothing heard yet,
// which is where rfc5880 6.8.1 starts every session. The plugin reports
// changes only, and a session waiting for its gateway to speak has not
// changed, so without this the control plane would show nothing until
// the gateway did. No call is made for it (rule 12). A session of a
// group that is backup here is idle and reports nothing (ADR 0109
// point 4). reset says the add put the session back after the
// dataplane lost its forwarding state: the plugin started it with Diag
// 4 (rfc5880 6.8.15) and the report says the same.
func (d *Driver) reportBfdInstalled(s *ipoeSess, reset bool) {
	if d.cfg.OnSessionEvent == nil {
		return
	}
	d.groupMu.Lock()
	backup := d.ipoeGated[s.Srg]
	d.groupMu.Unlock()
	if backup {
		return
	}
	now := uint64(time.Now().UnixNano())
	detail, diag := "bfd installed, waiting for the gateway", uint32(0)
	if reset {
		detail, diag = "bfd installed after a dataplane restart, waiting for the gateway", bfdDiagForwardingPlaneReset
	}
	d.cfg.OnSessionEvent(&upv1.SessionEvent{
		SessionId:     s.ID,
		Type:          upv1.SessionEvent_TYPE_BFD_STATE,
		Detail:        detail,
		UpLocalTimeNs: now,
		Bfd: &upv1.BfdStatus{State: upv1.BfdStatus_STATE_DOWN, RemoteState: upv1.BfdStatus_STATE_DOWN, LocalDiagnostic: diag,
			LocalDiscriminator: s.Bfd.Discriminator, DetectMultiplier: uint32(s.Bfd.DetectMult), LastChangeNs: now},
	})
}

// bfdDiagForwardingPlaneReset is rfc5880 4.1's diagnostic 4.
const bfdDiagForwardingPlaneReset = 4

// bfdStateProto is rfc5880 4.1's state number as the contract names it
// (its enumeration is the wire's moved up by one, zero being "not
// reported").
func bfdStateProto(wire uint8) upv1.BfdStatus_State {
	if wire > 3 {
		return upv1.BfdStatus_STATE_UNSPECIFIED
	}
	return upv1.BfdStatus_State(wire + 1)
}

// bfdStateName is rfc5880 4.1's name for a state number.
func bfdStateName(wire uint8) string {
	switch wire {
	case 0:
		return "AdminDown"
	case 1:
		return "Down"
	case 2:
		return "Init"
	case 3:
		return "Up"
	}
	return fmt.Sprintf("state %d", wire)
}

// bfdStatusProto is a session's BFD session as the plugin held it at a
// counter read, for the statistics report; nil for a session without
// one, and for one whose group is backup here: its session is idle and
// what it holds says nothing of the subscriber (ADR 0109 point 4).
func bfdStatusProto(h bfdHeld, backup bool, read time.Time) *upv1.BfdStatus {
	if !h.Enabled || backup {
		return nil
	}
	return &upv1.BfdStatus{
		State: bfdStateProto(h.State), RemoteState: bfdStateProto(h.RemoteState),
		LocalDiagnostic: uint32(h.LocalDiag), RemoteDiagnostic: uint32(h.RemoteDiag),
		LocalDiscriminator: h.LocalDiscr, RemoteDiscriminator: h.RemoteDiscr,
		TransmitIntervalUs: h.TxIntervalUs, DetectionTimeUs: h.DetectionTimeUs,
		DetectMultiplier: uint32(h.DetectMult), RemoteDetectMultiplier: uint32(h.RemoteDetectMult),
		LastChangeNs: uint64(read.Add(-time.Duration(h.LastChangeSecondsAgo) * time.Second).UnixNano()),
		RxPackets:    h.RxPackets, TxPackets: h.TxPackets, RxDropped: h.RxDropped,
		DownCount: h.DownCount,
	}
}
