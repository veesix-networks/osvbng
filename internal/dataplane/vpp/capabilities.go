// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"fmt"
	"strings"

	"go.fd.io/govpp/api"

	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_ipoe"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_pppoe"
	bngpunt "github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_punt"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_qos"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_srg"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/cgnat"
)

// Capabilities is what bng_punt says about itself. The driver asks
// before it maps anything: the plugin owns the region's geometry and
// paths, so taking them from local flags would be two sources of truth
// for one layout (see up/vpp/plugins/bng_punt/docs/API.md).
type Capabilities struct {
	// APIVersion is bng_punt's binapi major.minor, 0 from a plugin
	// before 1.1 (which answered none).
	APIVersion         uint32
	ShmVersion         uint32
	SupportedProtocols uint32
	NPuntRings         uint32
	PuntRingSize       uint32
	EgressRingSize     uint32
	SlotSize           uint32
	Ready              bool
	Attached           bool
	ShmPath            string
	EventSocket        string

	// Pppoe is what bng_pppoe answered, nil when the plugin is not
	// loaded: a CGNAT-only box runs without it and PPPoE is then
	// refused at the CP by the capability gate (ADR 0032 point 5).
	Pppoe *PppoeCapabilities
	// Ipoe is what bng_ipoe answered, nil when the plugin is not
	// loaded: IPoE is then not advertised and the CP refuses it at the
	// DISCOVER (ADR 0036 point 6).
	Ipoe *IpoeCapabilities
	// Srg is what bng_srg answered, nil when the plugin is not loaded:
	// nd_offload is then not advertised and the CP refuses a DHCPv6
	// admission on the group (ADR 0041, ADR 0040 point 11).
	Srg *SrgCapabilities
	// Qos is what bng_qos answered, nil when the plugin is not loaded:
	// qos_policer is then not advertised and the CP refuses an
	// admission under a profile that names a policer (ADR 0060 point
	// 8).
	Qos *QosCapabilities
	// Nat is what cgnat answered, nil when the plugin is not loaded:
	// nat_modes is then empty and the CP refuses a profile that names a
	// pool on this UP (ADR 0062; design/cgnat.md "The capability gate
	// and the driver").
	Nat *NatCapabilities
	// L2tp is what bng_l2tp answered, nil when the plugin is not
	// loaded: every L2TP capability is then false and the entities are
	// refused (design/l2tp.md, "The driver").
	L2tp *L2tpCapabilities
	// Vxlan: the vxlan plugin answers with osvbng-vpp's patch (queryVxlan),
	// so the Hello advertises TRANSPORT_VXLAN and a VxlanTerminator is
	// programmed; false, the entity is refused by name (ADR 0091 point
	// 2).
	Vxlan bool
	// L2gw is what bng_l2gw answered, nil when the plugin is not loaded:
	// ACCESS_TECHNOLOGY_L2GW is then not advertised and an L2GW circuit
	// or line is refused (ADR 0091 point 5).
	L2gw *L2gwCapabilities
	// Aggregation: VPP's lacp plugin answers (queryAggregation), so a
	// role the node binds to several devices can be bonded with LACP
	// and the Hello advertises port_aggregation (ADR 0111, AGG-12).
	Aggregation bool
}

// queryAggregation asks the lacp plugin for its members: an answer,
// empty on a dataplane with no bond yet, says the plugin is loaded.
// Bonding itself is VPP's core and always there.
func queryAggregation(ctx context.Context, conn api.Connection) (bool, error) {
	if _, err := newGovppClient(conn).DumpLACP(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// NatCapabilities is cgnat's own capability answer (cgnat.api 1.0).
type NatCapabilities struct {
	APIVersion uint32
	// CpCentric: the plugin translates on explicit mappings the CP
	// allocates (TR-459.2 3.3.1); false without bng_qos (the owner
	// rule), and then every upsert is refused, so the Hello advertises
	// no nat mode.
	CpCentric   bool
	MaxPools    uint32
	MaxMappings uint32
	// FilteringEif and FilteringAdf: the behaviours of rfc4787 5 the
	// plugin implements; a pool naming one it does not is refused by
	// name.
	FilteringEif bool
	FilteringAdf bool
	// Replace: an upsert naming a programmed pool or mapping is its new
	// shape in that one call (rule 12).
	Replace bool
	// ExhaustedEvent: want_cgnat_events delivers the ports-exhausted
	// event; without it the watch is not opened.
	ExhaustedEvent bool
	// cgnat.api 1.1 (ADR 0062 issue 2): ICMP errors translated by their
	// inner packet, hairpinning between two subscribers of a pool,
	// fragments keyed through the shallow reassembly (the driver states
	// its bound when Fragments is true), and the portless refusal with
	// ICMP 3,2. Advertised, never gated: a pool is translation in the
	// RFCs' vocabulary whatever the member's minor.
	IcmpErrors      bool
	Hairpinning     bool
	Fragments       bool
	PortlessRefusal bool
	// cgnat.api 1.2 (ADR 0062 issue 3): a mapping's block may span
	// several whole block sizes (a deterministic pool's range; without
	// it an entity carrying one is refused by name), and the pool's
	// no-translate destinations are matched (without it a NatBypass with
	// destinations is refused by name, since a pool that promised a
	// bypass would silently translate).
	BlockRanges       bool
	DestinationBypass bool
}

// SrgCapabilities is bng_srg's own capability answer.
type SrgCapabilities struct {
	APIVersion   uint32
	ArpResponder bool
	NaResponder  bool
	RaSender     bool
	MaxGroups    uint32
	// Replace: a group add over an existing group changes its member
	// set in the one call (api 1.3), the circuits that stay keeping the
	// virtual MAC; without it a membership change is refused by name
	// rather than realized as the delete and add that dropped the MAC
	// of an active group (ADR 0047).
	Replace bool
	// MultiGroup: a circuit may belong to several groups whose
	// responders resolve by target and whose RAs are sourced per group
	// (api 1.5, TR-459 4.4.8, ADR 0065 point 4); without it a second
	// group on a port is refused by name.
	MultiGroup bool
	// LocalAddress: a group owns addresses in a table as receive
	// entries whatever its state (api 1.6; contract v0.15, ADR 0069
	// point 2); without it a group with a local address is refused by
	// name and Capabilities.srg_local_addresses is false.
	LocalAddress bool
	// RaL2tpLink: bng_srg_ra_config takes a session bng_l2tp terminates
	// as a link (api 1.7; ADR 0087 point 6), false when bng_l2tp is not
	// loaded beside it; without it ipv6_ra on an L2tpSession is refused
	// by name. No Hello bit follows it: bng_srg answers it whenever
	// bng_l2tp is loaded, so an LNS member without it is a broken build.
	RaL2tpLink bool
	// RaEtherLink: bng_srg_ra_config takes one IPoE subscriber of a
	// circuit as a link with a prefix of its own (api 1.9; ADR 0104,
	// rfc8273); Capabilities.ipoe_slaac follows it, and without it a
	// SLAAC prefix on an IpoeSession is refused by name.
	RaEtherLink bool
	// RsPunt and NdProbe (api 1.10; ADR 0105): a Router Solicitation
	// is copied toward bng_punt, and an Ethernet link takes a
	// neighbour probe whose misses are reported as events;
	// Capabilities.ipoe_rs_trigger follows both.
	RsPunt, NdProbe bool
	// RaLinkInnerVlan: the inner tag is part of what names a link (api
	// 1.11; ADR 0129), so the lines of a circuit that matches any inner
	// tag are told apart; Capabilities.any_inner_vlan follows it.
	RaLinkInnerVlan bool
}

// PppoeCapabilities is bng_pppoe's own capability answer.
type PppoeCapabilities struct {
	APIVersion     uint32
	LcpEchoOffload bool
	IPv4, IPv6     bool
	// MssClamp: the plugin lowers a SYN's MSS option to the per-session
	// values the entity carries (ADR 0043); without it an entity whose
	// clamp is enabled is refused by name.
	MssClamp    bool
	MaxSessions uint32
	// Replace: the session add is an upsert on the session's own
	// circuit (api 1.4); without it a change is refused by name rather
	// than realized as the delete and add whose gap dropped the
	// session's traffic (ADR 0047).
	Replace bool
	// FramedRoutes: the add takes prefixes routed to the session and
	// admitted as its sources (api 1.5; ADR 0038 point 4); without it an
	// entity carrying framed routes is refused by name.
	FramedRoutes bool
	// QosPolicer: the add takes a policer per direction the plugin
	// applies in its own nodes on bng_qos's objects (api 1.6; ADR
	// 0060); without it an entity carrying one is refused by name.
	QosPolicer bool
	// QosScheduler: the add takes a downstream scheduler the encap
	// nodes queue into on bng_qos's objects (api 1.7; ADR 0060 point
	// 4); without it an entity carrying one is refused by name.
	QosScheduler bool
	// QosHierarchy: the encap nodes send a shaped session on a port
	// with a bng_qos tree to the tree's owner (api 1.8; ADR 0060 point
	// 5); without it a PortScheduler is refused by name.
	QosHierarchy bool
	// OwnerByAddress: a session with an IPv4 address is owned by the
	// worker its table and address hash to, the cgnat plugin's seed for
	// the mapping of that address, and a re-add that gives a session
	// its address moves it there (api 1.9; ADR 0062 point 5). Shown,
	// never gated.
	OwnerByAddress bool
	// Fragments: a downstream packet over the MRU with DF clear is
	// fragmented (api 1.9; rfc1812 4.2.2.7).
	Fragments bool
	// GroupGate: the session names its group at the add and the backup
	// gate is per group (api 2.0; TR-459 4.4.8, ADR 0065 point 4). The
	// bindings are 2.0's, so a plugin without it cannot be programmed
	// at all; shown, never gated.
	GroupGate bool
	// AnyInnerVlan: a session on a circuit that matches any inner tag is
	// held to the tag of its add (api 2.4; ADR 0129);
	// Capabilities.any_inner_vlan follows it, and without it such a
	// session is refused by name.
	AnyInnerVlan bool
}

// QosCapabilities is bng_qos's own capability answer (ADR 0060).
type QosCapabilities struct {
	APIVersion uint32
	// Policer: the pool and the inline are usable, VPP's policer plugin
	// being loaded for the conversion; the Hello's qos_policer.
	Policer     bool
	MaxPolicers uint32
	// Scheduler: the scheduler pool, the enqueue inline and the dequeue
	// node (api 1.1; ADR 0060 point 4); the Hello's qos_scheduler.
	Scheduler     bool
	MaxSchedulers uint32
	// Hierarchy: the port trees (api 1.2; ADR 0060 point 5), with the
	// groups one port and the ranges one group may hold; the Hello's
	// qos_hierarchy.
	Hierarchy      bool
	MaxSvlanGroups uint32
	MaxSvlanRanges uint32
}

// IpoeCapabilities is bng_ipoe's own capability answer.
type IpoeCapabilities struct {
	APIVersion uint32
	IPv4, IPv6 bool
	AntiSpoof  bool
	MssClamp   bool
	// Replace: the add is an upsert that changes a programmed session in
	// one call (api 1.3); without it a change is refused by name rather
	// than realized as the delete and add whose gap dropped a RELEASE
	// (vbng #304).
	Replace     bool
	MaxSessions uint32
	// FramedRoutes: the add takes prefixes routed to the session and
	// admitted as its sources (api 1.4; ADR 0038 point 4); without it an
	// entity carrying framed routes is refused by name.
	FramedRoutes bool
	// QosPolicer: as bng_pppoe's (api 1.5).
	QosPolicer bool
	// QosScheduler: as bng_pppoe's (api 1.6).
	QosScheduler bool
	// QosHierarchy: as bng_pppoe's (api 1.7).
	QosHierarchy bool
	// OwnerByAddress: as bng_pppoe's (api 1.8).
	OwnerByAddress bool
	// GroupGate and Bfd (api 1.10; ADR 0109): a session names its group
	// at the add and the plugin runs its BFD session, gated per group.
	// Capabilities.ipoe_bfd needs both; without them an entity carrying
	// bfd is refused by name.
	GroupGate bool
	Bfd       bool
	// AnyInnerVlan: as bng_pppoe's (api 1.12).
	AnyInnerVlan bool
}

// Supports reports whether the plugin punts a protocol at all. A CP
// asking for something this dataplane cannot punt should be refused at
// capability time, not discovered as silence on the CPRi.
func (c Capabilities) Supports(protocol uint8) bool {
	return protocol < protoCount && c.SupportedProtocols&(1<<protocol) != 0
}

// capabilityTimeout bounds one plugin's capability query. A reply
// this build's bindings cannot read never arrives as a reply: govpp
// drops the message it has no id for and the call waits. That is a
// VPP running a plugin older or newer than this agent whose capability
// reply changed shape (an agent upgraded under a running VPP; found
// when bng_srg's reply gained local_address, vbng #556), and without
// the bound the attachment hung there for good, with no error and no
// relaunch of a VPP that then died. Past the bound the plugin is
// reported not available, which is the honest state: its reply could
// not be read.
var capabilityTimeout = applyTimeout

// queryBounded runs one capability query under capabilityTimeout.
func queryBounded[T any](ctx context.Context, conn api.Connection, query func(context.Context, api.Connection) (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(ctx, capabilityTimeout)
	defer cancel()
	return query(ctx, conn)
}

// queryCapabilities asks bng_punt over an already-open API connection;
// the caller owns the connection because entity programming keeps
// using it after the query.
func queryCapabilities(ctx context.Context, conn api.Connection) (Capabilities, error) {
	var caps Capabilities

	reply, err := bngpunt.NewServiceClient(conn).BngPuntCapabilitiesGet(ctx,
		&bngpunt.BngPuntCapabilitiesGet{})
	if err != nil {
		return caps, fmt.Errorf("bng_punt_capabilities_get: %w", err)
	}

	caps = Capabilities{
		APIVersion:         reply.APIVersion,
		ShmVersion:         reply.ShmVersion,
		SupportedProtocols: reply.SupportedProtocols,
		NPuntRings:         reply.NPuntRings,
		PuntRingSize:       reply.PuntRingSize,
		EgressRingSize:     reply.EgressRingSize,
		SlotSize:           reply.SlotSize,
		Ready:              reply.Ready,
		Attached:           reply.Attached,
		// Fixed-width API strings arrive NUL padded.
		ShmPath:     trimAPIString(reply.ShmPath),
		EventSocket: trimAPIString(reply.EventSocket),
	}

	if caps.ShmVersion != shmVersion {
		return caps, fmt.Errorf(
			"bng_punt speaks shm protocol v%d, this agent speaks v%d: "+
				"plugin and agent were built apart", caps.ShmVersion, shmVersion)
	}
	if !caps.Ready {
		return caps, fmt.Errorf("bng_punt is not ready to be attached to: VPP's log says why (vppctl show logging)")
	}
	return caps, nil
}

// queryPppoeCapabilities asks bng_pppoe what it implements. An error
// is the plugin's absence as govpp reports it (no such message in this
// VPP), or an answer with no version, which no build of the plugin
// gives; either way the caller treats PPPoE as unavailable.
func queryPppoeCapabilities(ctx context.Context, conn api.Connection) (*PppoeCapabilities, error) {
	reply, err := bng_pppoe.NewServiceClient(conn).BngPppoeCapabilitiesGet(ctx,
		&bng_pppoe.BngPppoeCapabilitiesGet{})
	if err != nil {
		return nil, fmt.Errorf("bng_pppoe_capabilities_get: %w", err)
	}
	if reply.APIVersion == 0 {
		return nil, fmt.Errorf("bng_pppoe_capabilities_get: answered no api version")
	}
	return &PppoeCapabilities{
		APIVersion:     reply.APIVersion,
		LcpEchoOffload: reply.LcpEchoOffload,
		IPv4:           reply.IPv4,
		IPv6:           reply.IPv6,
		MssClamp:       reply.MssClamp,
		Replace:        reply.Replace,
		MaxSessions:    reply.MaxSessions,
		FramedRoutes:   reply.FramedRoutes,
		QosPolicer:     reply.QosPolicer,
		QosScheduler:   reply.QosScheduler,
		QosHierarchy:   reply.QosHierarchy,
		OwnerByAddress: reply.OwnerByAddress,
		Fragments:      reply.Fragments,
		GroupGate:      reply.GroupGate,
		AnyInnerVlan:   reply.AnyInnerVlan,
	}, nil
}

// queryIpoeCapabilities asks bng_ipoe what it implements, under the
// same reading as bng_pppoe's: an error or an answer without a version
// is the plugin's absence.
func queryIpoeCapabilities(ctx context.Context, conn api.Connection) (*IpoeCapabilities, error) {
	reply, err := bng_ipoe.NewServiceClient(conn).BngIpoeCapabilitiesGet(ctx,
		&bng_ipoe.BngIpoeCapabilitiesGet{})
	if err != nil {
		return nil, fmt.Errorf("bng_ipoe_capabilities_get: %w", err)
	}
	if reply.APIVersion == 0 {
		return nil, fmt.Errorf("bng_ipoe_capabilities_get: answered no api version")
	}
	return &IpoeCapabilities{
		APIVersion:     reply.APIVersion,
		IPv4:           reply.IPv4,
		IPv6:           reply.IPv6,
		AntiSpoof:      reply.AntiSpoof,
		MssClamp:       reply.MssClamp,
		Replace:        reply.Replace,
		MaxSessions:    reply.MaxSessions,
		FramedRoutes:   reply.FramedRoutes,
		QosPolicer:     reply.QosPolicer,
		QosScheduler:   reply.QosScheduler,
		QosHierarchy:   reply.QosHierarchy,
		OwnerByAddress: reply.OwnerByAddress,
		GroupGate:      reply.GroupGate,
		Bfd:            reply.Bfd,
		AnyInnerVlan:   reply.AnyInnerVlan,
	}, nil
}

// queryQosCapabilities asks bng_qos what it implements, under the same
// reading: an error or an answer without a version is the plugin's
// absence.
func queryQosCapabilities(ctx context.Context, conn api.Connection) (*QosCapabilities, error) {
	reply, err := bng_qos.NewServiceClient(conn).BngQosCapabilitiesGet(ctx,
		&bng_qos.BngQosCapabilitiesGet{})
	if err != nil {
		return nil, fmt.Errorf("bng_qos_capabilities_get: %w", err)
	}
	if reply.APIVersion == 0 {
		return nil, fmt.Errorf("bng_qos_capabilities_get: answered no api version")
	}
	return &QosCapabilities{APIVersion: reply.APIVersion, Policer: reply.Policer, MaxPolicers: reply.MaxPolicers,
		Scheduler: reply.Scheduler, MaxSchedulers: reply.MaxSchedulers,
		Hierarchy: reply.Hierarchy, MaxSvlanGroups: reply.MaxSvlanGroups, MaxSvlanRanges: reply.MaxSvlanRanges}, nil
}

// queryNatCapabilities asks cgnat what it implements, under the same
// reading: an error or an answer without a version is the plugin's
// absence.
func queryNatCapabilities(ctx context.Context, conn api.Connection) (*NatCapabilities, error) {
	reply, err := cgnat.NewServiceClient(conn).CgnatCapabilitiesGet(ctx, &cgnat.CgnatCapabilitiesGet{})
	if err != nil {
		return nil, fmt.Errorf("cgnat_capabilities_get: %w", err)
	}
	if reply.APIVersion == 0 {
		return nil, fmt.Errorf("cgnat_capabilities_get: answered no api version")
	}
	return &NatCapabilities{APIVersion: reply.APIVersion, CpCentric: reply.CpCentric,
		MaxPools: reply.MaxPools, MaxMappings: reply.MaxMappings,
		FilteringEif: reply.FilteringEif, FilteringAdf: reply.FilteringAdf,
		Replace: reply.Replace, ExhaustedEvent: reply.ExhaustedEvent,
		IcmpErrors: reply.ICMPErrors, Hairpinning: reply.Hairpinning,
		Fragments: reply.Fragments, PortlessRefusal: reply.PortlessRefusal,
		BlockRanges: reply.BlockRanges, DestinationBypass: reply.DestinationBypass}, nil
}

// querySrgCapabilities asks bng_srg what it implements, under the same
// reading as the session plugins': an error or an answer without a
// version is the plugin's absence.
func querySrgCapabilities(ctx context.Context, conn api.Connection) (*SrgCapabilities, error) {
	reply, err := bng_srg.NewServiceClient(conn).BngSrgCapabilitiesGet(ctx,
		&bng_srg.BngSrgCapabilitiesGet{})
	if err != nil {
		return nil, fmt.Errorf("bng_srg_capabilities_get: %w", err)
	}
	if reply.APIVersion == 0 {
		return nil, fmt.Errorf("bng_srg_capabilities_get: answered no api version")
	}
	return &SrgCapabilities{
		APIVersion:   reply.APIVersion,
		ArpResponder: reply.ArpResponder,
		NaResponder:  reply.NaResponder,
		RaSender:     reply.RaSender,
		MaxGroups:    reply.MaxGroups,
		Replace:      reply.Replace,
		MultiGroup:   reply.MultiGroup,
		LocalAddress: reply.LocalAddress,
		RaL2tpLink:   reply.RaL2tpLink,
		RaEtherLink:  reply.RaEtherLink,
		RsPunt:       reply.RsPunt,
		NdProbe:      reply.NdProbe,

		RaLinkInnerVlan: reply.RaLinkInnerVlan,
	}, nil
}

func trimAPIString(s string) string {
	return strings.TrimRight(s, "\x00")
}
