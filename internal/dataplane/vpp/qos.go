// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"fmt"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_qos_types"
)

// The entity's Policer as the session plugins take it (ADR 0060 points
// 2, 6 and 8; context/design/qos.md "The capability gate and the
// driver's refusal"): bng_qos_types.api's vocabulary, kbps and bytes.
// The one conversion from the contract's bits per second happens in
// policerArgs below and nowhere else (research/qos.md option 7, v0
// defect 4: bps handed to a kbps API). Comparable, so an unchanged
// re-assert of a session compares equal and sends nothing (rule 12).
type policerArgs struct {
	Type                                       uint8
	CirKbps, PirKbps                           uint32
	CbBytes, EbBytes                           uint32
	ConformAction, ExceedAction, ViolateAction uint8
	ConformDSCP, ExceedDSCP, ViolateDSCP       uint8
}

// policerCounters is one policer's packets and IP bytes per color as
// the plugin sums them across its threads.
type policerCounters struct {
	ConformPackets, ConformBytes uint64
	ExceedPackets, ExceedBytes   uint64
	ViolatePackets, ViolateBytes uint64
}

// kbpsOf is the contract's bits per second as the plugin's kbps: the
// nearest whole kbps, never below 1 (a policer with a zero rate
// conforms nothing, which the verifier refuses upstream; a rate under
// 500 bit/s is this driver's floor). Above the plugin's u32 it is
// refused by name rather than wrapped.
func kbpsOf(bps uint64) (uint32, error) {
	kbps := (bps + 500) / 1000
	if kbps == 0 {
		kbps = 1
	}
	if kbps > 0xffffffff {
		return 0, fmt.Errorf("rate %d bit/s exceeds the plugin's %d kbit/s", bps, uint32(0xffffffff))
	}
	return uint32(kbps), nil
}

func actionOf(a *upv1.PolicerAction) (uint8, uint8, error) {
	switch a.GetType() {
	case upv1.PolicerAction_TYPE_TRANSMIT, upv1.PolicerAction_TYPE_UNSPECIFIED:
		return uint8(bng_qos_types.BNG_QOS_POLICER_ACTION_TRANSMIT), 0, nil
	case upv1.PolicerAction_TYPE_DROP:
		return uint8(bng_qos_types.BNG_QOS_POLICER_ACTION_DROP), 0, nil
	case upv1.PolicerAction_TYPE_MARK_DSCP:
		if a.GetDscp() > 63 {
			return 0, 0, fmt.Errorf("dscp %d is not a 6 bit value", a.GetDscp())
		}
		return uint8(bng_qos_types.BNG_QOS_POLICER_ACTION_MARK_DSCP), uint8(a.GetDscp()), nil
	}
	return 0, 0, fmt.Errorf("policer action %v is not one this driver knows", a.GetType())
}

// policerOfEntity is the entity's Policer as a session plugin takes
// it: the zero value (type NONE) for an absent one. A policer on a
// plugin whose capability lacks it is refused by name, like an MSS
// clamp on a plugin that does not clamp: the CP gates on
// Capabilities.qos_policer and this is the last line behind the gate.
func policerOfEntity(p *upv1.Policer, supported bool, plugin string) (policerArgs, error) {
	var a policerArgs
	if p == nil {
		return a, nil
	}
	if !supported {
		return a, fmt.Errorf("a policer on a %s that does not police", plugin)
	}
	switch p.GetType() {
	case upv1.Policer_TYPE_ONE_RATE_TWO_COLOR:
		a.Type = uint8(bng_qos_types.BNG_QOS_POLICER_TYPE_ONE_RATE_TWO_COLOR)
	case upv1.Policer_TYPE_TWO_RATE_THREE_COLOR:
		a.Type = uint8(bng_qos_types.BNG_QOS_POLICER_TYPE_TWO_RATE_THREE_COLOR)
	default:
		return a, fmt.Errorf("policer type %v is not one this driver knows", p.GetType())
	}
	var err error
	if a.CirKbps, err = kbpsOf(p.GetCirBps()); err != nil {
		return a, fmt.Errorf("policer cir: %w", err)
	}
	if p.GetType() == upv1.Policer_TYPE_TWO_RATE_THREE_COLOR {
		if a.PirKbps, err = kbpsOf(p.GetPirBps()); err != nil {
			return a, fmt.Errorf("policer pir: %w", err)
		}
		a.EbBytes = p.GetBeBytes()
	}
	a.CbBytes = p.GetBcBytes()
	if a.ConformAction, a.ConformDSCP, err = actionOf(p.GetConform()); err != nil {
		return a, fmt.Errorf("policer conform: %w", err)
	}
	if a.ExceedAction, a.ExceedDSCP, err = actionOf(p.GetExceed()); err != nil {
		return a, fmt.Errorf("policer exceed: %w", err)
	}
	if a.ViolateAction, a.ViolateDSCP, err = actionOf(p.GetViolate()); err != nil {
		return a, fmt.Errorf("policer violate: %w", err)
	}
	return a, nil
}

// policerAPI is the wire form of the plugin's add.
func policerAPI(a policerArgs) bng_qos_types.BngQosPolicer {
	return bng_qos_types.BngQosPolicer{
		Type: bng_qos_types.BngQosPolicerType(a.Type), CirKbps: a.CirKbps, PirKbps: a.PirKbps,
		CbBytes: a.CbBytes, EbBytes: a.EbBytes,
		ConformAction: bng_qos_types.BngQosPolicerAction(a.ConformAction), ConformDscp: a.ConformDSCP,
		ExceedAction: bng_qos_types.BngQosPolicerAction(a.ExceedAction), ExceedDscp: a.ExceedDSCP,
		ViolateAction: bng_qos_types.BngQosPolicerAction(a.ViolateAction), ViolateDscp: a.ViolateDSCP,
	}
}

// policerOf is the dump's side of policerAPI, so an adopted session
// compares equal to the entity that names it.
func policerOf(p bng_qos_types.BngQosPolicer) policerArgs {
	if p.Type == bng_qos_types.BNG_QOS_POLICER_TYPE_NONE {
		return policerArgs{}
	}
	return policerArgs{
		Type: uint8(p.Type), CirKbps: p.CirKbps, PirKbps: p.PirKbps, CbBytes: p.CbBytes, EbBytes: p.EbBytes,
		ConformAction: uint8(p.ConformAction), ConformDSCP: p.ConformDscp,
		ExceedAction: uint8(p.ExceedAction), ExceedDSCP: p.ExceedDscp,
		ViolateAction: uint8(p.ViolateAction), ViolateDSCP: p.ViolateDscp,
	}
}

func policerCountersOf(c bng_qos_types.BngQosPolicerCounters) policerCounters {
	return policerCounters{ConformPackets: c.ConformPackets, ConformBytes: c.ConformBytes,
		ExceedPackets: c.ExceedPackets, ExceedBytes: c.ExceedBytes,
		ViolatePackets: c.ViolatePackets, ViolateBytes: c.ViolateBytes}
}

// policerCountersProto is the report's block for a policed direction;
// nil for an unpoliced one (QOS-43: absent, never zeros standing in).
func policerCountersProto(a policerArgs, c policerCounters) *upv1.PolicerCounters {
	if a.Type == uint8(bng_qos_types.BNG_QOS_POLICER_TYPE_NONE) {
		return nil
	}
	return &upv1.PolicerCounters{ConformPackets: c.ConformPackets, ConformBytes: c.ConformBytes,
		ExceedPackets: c.ExceedPackets, ExceedBytes: c.ExceedBytes,
		ViolatePackets: c.ViolatePackets, ViolateBytes: c.ViolateBytes}
}

// The entity's DownstreamScheduler as the session plugins take it (ADR
// 0060 points 4, 6 and 8; context/design/qos.md "The capability gate
// and the driver" of the scheduling section): bng_qos_types.api's
// vocabulary, kbps, bytes and microseconds. The profile is resolved
// through the SchedulerProfile entities this UP holds (the registry's
// schedulers) and the rate converted once by kbpsOf. Comparable, so an
// unchanged re-assert compares equal and sends nothing (rule 12), and a
// profile change re-applies the sessions naming it from the mirror
// alone.
type schedulerArgs struct {
	Mode                             uint8
	RateKbps, BurstBytes, QueueLimit uint32
	Overhead                         int16
	MPU                              uint16
	ATM                              bool
	CodelTargetUs, CodelIntervalUs   uint32
}

// classCounters is one class queue's counters as the plugin holds
// them; schedulerCounters the four in priority order.
type classCounters struct {
	EnqueuedPackets, EnqueuedBytes uint64
	DequeuedPackets, DequeuedBytes uint64
	OverflowPackets, OverflowBytes uint64
	CodelPackets, CodelBytes       uint64
}

type schedulerCounters struct {
	Voice, Video, BestEffort, Bulk classCounters
}

// schedulerOfProfile is the profile's shape at the session's rate in
// the plugin's units: the one conversion from the contract's bits per
// second (kbpsOf), bytes and microseconds as given.
func schedulerOfProfile(p *upv1.SchedulerProfile, rateBps uint64) (schedulerArgs, error) {
	var a schedulerArgs
	switch p.GetClassMode() {
	case upv1.SchedulerProfile_CLASS_MODE_BEST_EFFORT:
		a.Mode = uint8(bng_qos_types.BNG_QOS_CLASS_MODE_BEST_EFFORT)
	case upv1.SchedulerProfile_CLASS_MODE_DIFFSERV3:
		a.Mode = uint8(bng_qos_types.BNG_QOS_CLASS_MODE_DIFFSERV3)
	case upv1.SchedulerProfile_CLASS_MODE_DIFFSERV4:
		a.Mode = uint8(bng_qos_types.BNG_QOS_CLASS_MODE_DIFFSERV4)
	default:
		return a, fmt.Errorf("scheduler profile %s: class mode %v is not one this driver knows", p.GetId(), p.GetClassMode())
	}
	if p.GetOverheadBytes() < -64 || p.GetOverheadBytes() > 256 || p.GetMpuBytes() > 256 {
		return a, fmt.Errorf("scheduler profile %s: overhead %d or mpu %d outside the plugin's range", p.GetId(), p.GetOverheadBytes(), p.GetMpuBytes())
	}
	var err error
	if a.RateKbps, err = kbpsOf(rateBps); err != nil {
		return a, fmt.Errorf("scheduler rate: %w", err)
	}
	a.BurstBytes, a.QueueLimit = p.GetBurstBytes(), p.GetQueueLimitBytes()
	a.Overhead, a.MPU, a.ATM = int16(p.GetOverheadBytes()), uint16(p.GetMpuBytes()), p.GetAtm()
	a.CodelTargetUs, a.CodelIntervalUs = p.GetCodelTargetUs(), p.GetCodelIntervalUs()
	return a, nil
}

// schedulerOfEntity is the entity's DownstreamScheduler as a session
// plugin takes it: the zero value (mode NONE) for an absent one. A
// scheduler on a plugin whose capability lacks it is refused by name
// (the CP gates on Capabilities.qos_scheduler; this is the last line),
// and one naming a profile this UP does not hold is refused by name
// too, to converge on the agent's retry once the profile lands, the
// ordering every reference has.
func schedulerOfEntity(ds *upv1.DownstreamScheduler, profile *upv1.SchedulerProfile, supported bool, plugin string) (schedulerArgs, error) {
	var a schedulerArgs
	if ds == nil {
		return a, nil
	}
	if !supported {
		return a, fmt.Errorf("a scheduler on a %s that does not shape", plugin)
	}
	if profile == nil {
		return a, fmt.Errorf("scheduler profile %q not programmed", ds.GetProfileId())
	}
	return schedulerOfProfile(profile, ds.GetRateBps())
}

// schedulerAPI is the wire form of the plugin's add.
func schedulerAPI(a schedulerArgs) bng_qos_types.BngQosScheduler {
	return bng_qos_types.BngQosScheduler{
		Mode: bng_qos_types.BngQosClassMode(a.Mode), Atm: a.ATM, OverheadBytes: a.Overhead, MpuBytes: a.MPU,
		RateKbps: a.RateKbps, BurstBytes: a.BurstBytes, QueueLimitBytes: a.QueueLimit,
		CodelTargetUs: a.CodelTargetUs, CodelIntervalUs: a.CodelIntervalUs,
	}
}

// schedulerOf is the dump's side of schedulerAPI, so an adopted session
// compares equal to the entity that names it.
func schedulerOf(s bng_qos_types.BngQosScheduler) schedulerArgs {
	if s.Mode == bng_qos_types.BNG_QOS_CLASS_MODE_NONE {
		return schedulerArgs{}
	}
	return schedulerArgs{Mode: uint8(s.Mode), ATM: s.Atm, Overhead: s.OverheadBytes, MPU: s.MpuBytes,
		RateKbps: s.RateKbps, BurstBytes: s.BurstBytes, QueueLimit: s.QueueLimitBytes,
		CodelTargetUs: s.CodelTargetUs, CodelIntervalUs: s.CodelIntervalUs}
}

func classCountersOf(c bng_qos_types.BngQosClassCounters) classCounters {
	return classCounters{EnqueuedPackets: c.EnqueuedPackets, EnqueuedBytes: c.EnqueuedBytes,
		DequeuedPackets: c.DequeuedPackets, DequeuedBytes: c.DequeuedBytes,
		OverflowPackets: c.OverflowPackets, OverflowBytes: c.OverflowBytes,
		CodelPackets: c.CodelPackets, CodelBytes: c.CodelBytes}
}

func schedulerCountersOf(c bng_qos_types.BngQosSchedulerCounters) schedulerCounters {
	return schedulerCounters{Voice: classCountersOf(c.Voice), Video: classCountersOf(c.Video),
		BestEffort: classCountersOf(c.BestEffort), Bulk: classCountersOf(c.Bulk)}
}

// schedulerCountersProto is the report's block for a shaped session,
// the four classes in priority order; nil for an unshaped one (QOS-43:
// absent, never zeros standing in).
func schedulerCountersProto(a schedulerArgs, c schedulerCounters) *upv1.SchedulerCounters {
	if a.Mode == uint8(bng_qos_types.BNG_QOS_CLASS_MODE_NONE) {
		return nil
	}
	one := func(class upv1.ClassCounters_Class, k classCounters) *upv1.ClassCounters {
		return &upv1.ClassCounters{Class: class,
			EnqueuedPackets: k.EnqueuedPackets, EnqueuedBytes: k.EnqueuedBytes,
			DequeuedPackets: k.DequeuedPackets, DequeuedBytes: k.DequeuedBytes,
			OverflowPackets: k.OverflowPackets, OverflowBytes: k.OverflowBytes,
			CodelPackets: k.CodelPackets, CodelBytes: k.CodelBytes}
	}
	return &upv1.SchedulerCounters{Classes: []*upv1.ClassCounters{
		one(upv1.ClassCounters_CLASS_VOICE, c.Voice), one(upv1.ClassCounters_CLASS_VIDEO, c.Video),
		one(upv1.ClassCounters_CLASS_BEST_EFFORT, c.BestEffort), one(upv1.ClassCounters_CLASS_BULK, c.Bulk)}}
}
