// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/hostprep"
)

// The NAT entities (ADR 0062; context/design/cgnat.md, "The capability
// gate and the driver"): a NatPool is one cgnat_pool_upsert with the
// network instances resolved to this node's tables, a NatMapping one
// cgnat_mapping_upsert keyed by (table, inside address) with the
// circuit's port for the owner's NUMA set, a NatBypass is held for
// vbng #457. The mirror keeps each as sent, so an unchanged re-assert
// compares equal and sends nothing and a change is the one upsert the
// plugin applies in place (rule 12, CGN-99). Table ids, interface
// indices and the plugin's pool id stay here (rule 5): the contract
// names instances, circuits and pools by their ids, the mirror maps
// them, and the stats report and the exhaustion event go back out under
// the session id the mapping carries.

// natKey is the plugin's identity of a mapping: the inside table and
// the inside address.
type natKey struct {
	Table    uint32
	InsideIP string
}

// natBlock is one block of outside ports as cgnat_block takes it.
type natBlock struct {
	OutsideIP          string
	PortStart, PortEnd uint16
}

// natPoolArgs is a pool as cgnat_pool_upsert takes it, the compare of
// a re-assert and the shape adoption reads back.
type natPoolArgs struct {
	PoolID                   uint32 // the entity's nat_instance_id
	Filtering                uint8
	OutsideTable             uint32
	InsideTables             []uint32 // distinct, ascending
	OutsidePrefixes          []string
	PortRangeStart           uint16
	PortRangeEnd             uint16
	BlockSize                uint16
	MaxBlocksPerSubscriber   uint8
	MaxSessionsPerSubscriber uint32
	SessionRateLimit         uint32
	MaxSessions              uint32
	PortReuseTimeout         uint32
	UDPTimeout               uint32
	TCPEstablishedTimeout    uint32
	TCPTransitoryTimeout     uint32
	ICMPTimeout              uint32
	PortKey                  uint64
}

func (a natPoolArgs) equal(b natPoolArgs) bool {
	return a.PoolID == b.PoolID && a.Filtering == b.Filtering && a.OutsideTable == b.OutsideTable &&
		slices.Equal(a.InsideTables, b.InsideTables) && slices.Equal(a.OutsidePrefixes, b.OutsidePrefixes) &&
		a.PortRangeStart == b.PortRangeStart && a.PortRangeEnd == b.PortRangeEnd && a.BlockSize == b.BlockSize &&
		a.MaxBlocksPerSubscriber == b.MaxBlocksPerSubscriber && a.MaxSessionsPerSubscriber == b.MaxSessionsPerSubscriber &&
		a.SessionRateLimit == b.SessionRateLimit && a.MaxSessions == b.MaxSessions &&
		a.PortReuseTimeout == b.PortReuseTimeout && a.UDPTimeout == b.UDPTimeout &&
		a.TCPEstablishedTimeout == b.TCPEstablishedTimeout && a.TCPTransitoryTimeout == b.TCPTransitoryTimeout &&
		a.ICMPTimeout == b.ICMPTimeout && a.PortKey == b.PortKey
}

// natDestination is one no-translate destination as
// cgnat_destinations_set takes it and the pool dump returns it.
type natDestination struct {
	Prefix             string
	PortStart, PortEnd uint16
}

// natPoolDetail is one pool as cgnat_pool_dump answers it: the shape,
// and the counters summed over the workers for NatPoolStatus.
type natPoolDetail struct {
	natPoolArgs
	// SessionCapacity is what the pool was made for: MaxSessions, or fewer
	// for want of memory, or the plugin's own choice (cgnat.api 1.5).
	SessionCapacity                        uint32
	Sessions, Mappings                     uint64
	In2outPackets, Out2inPackets           uint64
	SessionsCreated, SessionsExpired       uint64
	PortExhaustionDrops, SessionLimitDrops uint64
	RateLimitDrops                         uint64
	Handoffs, HandoffCongestionDrops       uint64
	NoMappingDrops                         uint64
	// cgnat.api 1.1: the ICMP, hairpin and fragment paths.
	IcmpUnsupportedDrops, IcmpErrorNoMappingDrops uint64
	IcmpErrorsTranslated, Hairpinned, Fragments   uint64
	// cgnat.api 1.2: the destination bypass and the set as programmed.
	Bypassed     uint64
	Destinations []natDestination
}

// natMappingArgs is a mapping as cgnat_mapping_upsert takes it.
type natMappingArgs struct {
	PoolID   uint32
	Table    uint32
	InsideIP string
	// SwIfIndex is the access port the subscriber is behind, for the
	// owner's NUMA set at the add; the dump does not return it (the
	// owner never moves), so an adopted mapping takes the entity's.
	SwIfIndex uint32
	Blocks    []natBlock
	// RestPorts asks the plugin to rest every port of the blocks this
	// call installs for port_reuse_timeout (rfc6888 REQ-8), the answer
	// for a mapping re-asserted after a dataplane restart. The driver
	// cannot tell that re-assert from a new mapping (the registry is
	// reset with the epoch and the agent's re-apply carries no flag),
	// and the mirror holds no record of the last life; false is the
	// plugin's documented default for a block new to the instance. The
	// restart case is a gap for Brandon or an ADR (rule 8a), not a
	// derivation invented here.
	RestPorts bool
}

func (a natMappingArgs) key() natKey { return natKey{a.Table, a.InsideIP} }

func (a natMappingArgs) equal(b natMappingArgs) bool {
	return a.PoolID == b.PoolID && a.Table == b.Table && a.InsideIP == b.InsideIP &&
		a.SwIfIndex == b.SwIfIndex && slices.Equal(a.Blocks, b.Blocks) && a.RestPorts == b.RestPorts
}

// natMappingCounters is cgnat_mapping_counters' answer, the fields the
// contract's NatCounters carries.
type natMappingCounters struct {
	ActiveSessions, PortsInUse             uint32
	In2outPackets, Out2inPackets           uint64
	PortExhaustionDrops, SessionLimitDrops uint64
	PortlessDrops                          uint64
}

// natEvent is cgnat_ports_exhausted_event as the client hands it over.
type natEvent struct {
	PoolID   uint32
	Table    uint32
	InsideIP string
	// Reason is cgnat.api 1.3's cgnat_event_reason (0 ports exhausted,
	// 1 the session limit; a 1.2 plugin sends none, which reads as 0)
	// and Protocol the refused flow's IP protocol.
	Reason   uint8
	Protocol uint8
}

const natEventReasonSessionLimit = 1

// natMapping is one programmed mapping: the entity, the session it
// serves (observability only, NatMapping.session_id), the pool entity
// it draws from and the shape as sent.
type natMapping struct {
	ID         string
	SessionID  string
	PoolEntity string
	// ACID is the circuit the mapping is placed by: the circuit whose
	// sub-interface runs cgnat-in2out while it holds a mapping.
	ACID string
	natMappingArgs
}

// natFilteringOf maps the contract's filtering to the plugin's enum,
// refusing a behaviour the plugin did not advertise; the CP gates on
// the capability, this is the last line.
func natFilteringOf(f upv1.NatPool_Filtering, caps *NatCapabilities) (uint8, error) {
	switch f {
	case upv1.NatPool_FILTERING_ENDPOINT_INDEPENDENT:
		if !caps.FilteringEif {
			return 0, fmt.Errorf("endpoint-independent filtering is not implemented by this cgnat")
		}
		return 1, nil
	case upv1.NatPool_FILTERING_ADDRESS_DEPENDENT:
		if !caps.FilteringAdf {
			return 0, fmt.Errorf("address-dependent filtering is not implemented by this cgnat")
		}
		return 2, nil
	}
	return 0, fmt.Errorf("no filtering behaviour set")
}

// natPoolOfEntity is the entity in the plugin's units, every network
// instance resolved to this node's table ("" and the default instance
// are table 0; one not yet programmed is refused by name and the
// agent's retry converges it), refused by name for what the plugin
// cannot take.
func natPoolOfEntity(p *upv1.NatPool, caps *NatCapabilities, reg *circuitRegistry) (natPoolArgs, error) {
	var a natPoolArgs
	// The mode is the CP's allocator's (ADR 0062 point 2): a
	// deterministic pool is programmed exactly as a PBA one, and its
	// subscribers' ranges arrive as blocks of several block sizes, which
	// applyNatMapping gates on the block_ranges capability.
	var err error
	if a.Filtering, err = natFilteringOf(p.GetFiltering(), caps); err != nil {
		return a, err
	}
	a.PoolID = p.GetNatInstanceId()
	if a.OutsideTable, err = natTableOf(p.GetOutsideNetworkInstance(), reg); err != nil {
		return a, err
	}
	for _, ip := range p.GetInsidePrefixesV2() {
		t, err := natTableOf(ip.GetNetworkInstance(), reg)
		if err != nil {
			return a, err
		}
		if !slices.Contains(a.InsideTables, t) {
			a.InsideTables = append(a.InsideTables, t)
		}
	}
	slices.Sort(a.InsideTables)
	if len(a.InsideTables) == 0 {
		return a, fmt.Errorf("no inside prefix")
	}
	if len(a.InsideTables) > 16 {
		return a, fmt.Errorf("%d inside network instances, the plugin holds 16 per pool", len(a.InsideTables))
	}
	if len(p.GetOutsidePrefixes()) == 0 {
		return a, fmt.Errorf("no outside prefix")
	}
	if n := len(p.GetOutsidePrefixes()); n > 16 {
		return a, fmt.Errorf("%d outside prefixes, the plugin holds 16 per pool", n)
	}
	for _, pfx := range p.GetOutsidePrefixes() {
		ip, n, err := net.ParseCIDR(pfx)
		if err != nil || ip.To4() == nil {
			return a, fmt.Errorf("outside prefix %q is not an IPv4 prefix", pfx)
		}
		a.OutsidePrefixes = append(a.OutsidePrefixes, n.String())
	}
	// Their order says nothing, and the plugin keeps one that joined a
	// programmed pool at the end.
	slices.Sort(a.OutsidePrefixes)
	if p.GetPortRangeStart() > 65535 || p.GetPortRangeEnd() > 65535 || p.GetPortRangeStart() > p.GetPortRangeEnd() {
		return a, fmt.Errorf("port range %d-%d is not a range within 0 to 65535 in order", p.GetPortRangeStart(), p.GetPortRangeEnd())
	}
	a.PortRangeStart, a.PortRangeEnd = uint16(p.GetPortRangeStart()), uint16(p.GetPortRangeEnd())
	if p.GetBlockSize() == 0 || p.GetBlockSize() > 65535 {
		return a, fmt.Errorf("block size %d is not within 1 to 65535", p.GetBlockSize())
	}
	a.BlockSize = uint16(p.GetBlockSize())
	if p.GetMaxBlocksPerSubscriber() == 0 || p.GetMaxBlocksPerSubscriber() > 16 {
		return a, fmt.Errorf("max blocks per subscriber %d is not within 1 to 16", p.GetMaxBlocksPerSubscriber())
	}
	a.MaxBlocksPerSubscriber = uint8(p.GetMaxBlocksPerSubscriber())
	a.MaxSessionsPerSubscriber = p.GetMaxSessionsPerSubscriber()
	a.SessionRateLimit = p.GetSessionRateLimit()
	a.MaxSessions = p.GetMaxSessions()
	a.PortReuseTimeout = p.GetPortReuseTimeoutSeconds()
	t := p.GetTimeouts()
	a.UDPTimeout, a.TCPEstablishedTimeout = t.GetUdpSeconds(), t.GetTcpEstablishedSeconds()
	a.TCPTransitoryTimeout, a.ICMPTimeout = t.GetTcpTransitorySeconds(), t.GetIcmpSeconds()
	a.PortKey = p.GetPortKey()
	return a, nil
}

// natTableOf resolves a network instance to this node's table.
func natTableOf(instance string, reg *circuitRegistry) (uint32, error) {
	if instance == "" {
		return 0, nil
	}
	t, ok := reg.vrfTable(instance)
	if !ok {
		return 0, fmt.Errorf("network instance %q not programmed", instance)
	}
	return t, nil
}

// natGate is the capability gate every NAT entity passes: the plugin
// answered, and it runs CP-centric (bng_qos resolved, the owner rule),
// else every upsert is refused with FEATURE_DISABLED anyway.
func (d *Driver) natGate(typeName, id string) (*NatCapabilities, error) {
	caps := d.PuntCapabilities().Nat
	if caps == nil {
		return nil, fmt.Errorf("%s %s: a %s on a dataplane without cgnat", typeName, id, strings.ReplaceAll(typeName, "_", " "))
	}
	if !caps.CpCentric {
		return nil, fmt.Errorf("%s %s: cgnat on this dataplane does not run cp-centric (bng_qos is not loaded)", typeName, id)
	}
	return caps, nil
}

// natPoolTimeout is the ceiling on a pool's upsert: the plugin writes every
// page of its memory before it answers (ADR 0138), 5.8 s for 40 million
// sessions on a 2.2 GHz machine from 2017, so a second is given for each
// million beside every call's own.
func natPoolTimeout(sessions uint32) time.Duration {
	if sessions == 0 {
		sessions = 8_000_000 // the most the plugin makes one for unasked
	}
	return applyTimeout + time.Duration(sessions/1_000_000)*time.Second
}

func (d *Driver) applyNatPool(id string, p *upv1.NatPool) error {
	if p == nil {
		return fmt.Errorf("nat_pool %s: empty entity", id)
	}
	if p.GetId() != id {
		return fmt.Errorf("nat_pool %s: the entity names itself %q", id, p.GetId())
	}
	caps, err := d.natGate("nat_pool", id)
	if err != nil {
		return err
	}
	want, err := natPoolOfEntity(p, caps, d.circuits)
	if err != nil {
		return fmt.Errorf("nat_pool %s: %w", id, err)
	}
	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), natPoolTimeout(want.MaxSessions))
	defer cancel()

	// prev is what the upsert reshapes: the pool this entity sent, or
	// the one adoption found under the same plugin id, claimed by the
	// entity that names it. Unchanged, nothing is called; the circuits'
	// feature is still synced, so an enable the plugin refused after the
	// pool committed is retried on the re-assert.
	prev, had := d.circuits.natPool(id)
	if !had {
		if orphan, found := d.circuits.takeNatPoolOrphan(want.PoolID); found {
			prev, had = orphan, true
		}
	}
	if had && prev.PoolID != want.PoolID {
		// The plugin keys the pool by its id, so the upsert would make
		// a second pool beside the first; the tree's id is the key on
		// both sides and never changes in place.
		return fmt.Errorf("nat_pool %s: nat_instance_id changed from %d to %d; delete the pool and create it again", id, prev.PoolID, want.PoolID)
	}
	if !had || !prev.equal(want) {
		if err := api.NatPoolUpsert(ctx, want); err != nil {
			return fmt.Errorf("nat_pool %s: %w", id, err)
		}
	}
	// A bypass that arrived ahead of its pool, or one the plugin lost
	// with the pool (a pool delete drops the set), is programmed once the
	// pool is: the mirror's held set against what was last sent.
	if !had {
		if err := d.syncNatBypass(ctx, api, id, want.PoolID, caps); err != nil {
			return fmt.Errorf("nat_pool %s: %w", id, err)
		}
	}
	// The first pool of a dataplane epoch states the shallow
	// reassembly's bound (design/cgnat.md "Fragments": a fragment flood
	// fills a per-worker table of this size and drops there, never the
	// unfragmented path; rfc4787 REQ-14 a). VPP's defaults, said out
	// loud by the driver so a restarted dataplane carries them again and
	// the number is in one place; a plugin without the fragment path has
	// nothing to bound.
	if !had && caps.Fragments {
		if err := api.IP4ShallowReassemblySet(ctx, ip4ReassMaxPerWorker, ip4ReassTimeoutMs); err != nil {
			return fmt.Errorf("nat_pool %s: %w", id, err)
		}
	}
	d.circuits.putNatPool(id, want)
	return nil
}

// The shallow reassembly's bound: reassemblies held per worker and the
// milliseconds an incomplete datagram's fragments wait for its first
// (VPP's own defaults, IP4_SV_REASS_MAX_REASSEMBLIES_DEFAULT and
// IP4_SV_REASS_TIMEOUT_DEFAULT_MS).
const (
	ip4ReassMaxPerWorker = 1024
	ip4ReassTimeoutMs    = 100
)

// deleteNatPool removes the pool and every translation session on it;
// one a mapping still draws from is refused by name (the CP deletes
// mappings first and a pool a profile names cannot leave the tree).
// Deleting an absent pool succeeds.
func (d *Driver) deleteNatPool(id string) error {
	pool, ok := d.circuits.natPool(id)
	if !ok {
		return nil
	}
	if n := d.circuits.natMappingsOnPool(id); n > 0 {
		return fmt.Errorf("nat_pool %s: %d mappings still draw from it", id, n)
	}
	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	if err := api.NatPoolDel(ctx, pool.PoolID); err != nil {
		return fmt.Errorf("nat_pool %s: %w", id, err)
	}
	d.circuits.deleteNatPool(id)
	// The plugin drops the destination set with the pool; the mirror
	// forgets what was sent so a re-created pool gets it again.
	d.circuits.forgetNatDestinationsSent(id)
	return nil
}

// syncNatCircuit runs cgnat-in2out on a circuit's sub-interface while a
// mapping names the circuit and stops it when the last leaves (Brandon,
// 2026-11-21, against the design doc's enable on every circuit while a
// pool exists: a circuit with no NAT subscriber then pays nothing for
// the plugin, an N:1 circuit with one pays the node's pass cost for
// all its subscribers, measured at 43 clocks on the hardware hosts).
// One call when the state differs, none otherwise (rule 12); a circuit
// that is not programmed yet is enabled by its own reconcile
// (entities.go reconcileCircuit) once it is.
func (d *Driver) syncNatCircuit(ctx context.Context, api apiClient, acID string) error {
	c, ok := d.circuits.circuitByAC(acID)
	if !ok {
		return nil
	}
	want := d.circuits.natMappingsOnCircuit(acID) > 0
	if c.NatEnabled == want {
		return nil
	}
	if err := api.NatInterfaceEnableDisable(ctx, c.SwIfIndex, want, false); err != nil {
		return fmt.Errorf("attachment_circuit %s: %w", acID, err)
	}
	c.NatEnabled = want
	return nil
}

func (d *Driver) applyNatMapping(id string, m *upv1.NatMapping) error {
	if m == nil {
		return fmt.Errorf("nat_mapping %s: empty entity", id)
	}
	if m.GetId() != id {
		return fmt.Errorf("nat_mapping %s: the entity names itself %q", id, m.GetId())
	}
	caps, err := d.natGate("nat_mapping", id)
	if err != nil {
		return err
	}
	// Every reference is resolved here and refused by name when it is
	// not programmed yet; the agent's retry converges it once the pool,
	// the instance or the circuit lands.
	pool, ok := d.circuits.natPool(m.GetPoolId())
	if !ok {
		return fmt.Errorf("nat_mapping %s: nat_pool %q not programmed", id, m.GetPoolId())
	}
	table, err := natTableOf(m.GetNetworkInstance(), d.circuits)
	if err != nil {
		return fmt.Errorf("nat_mapping %s: %w", id, err)
	}
	var portIdx uint32
	if m.GetAcId() == "" {
		// A static mapping (ADR 0062 point 13; design/cgnat.md, the
		// fourth section's reading 1): no circuit, so the owner's NUMA
		// set is the inside instance's first routed interface and the
		// feature runs on every routed interface of the instance
		// (syncNatInstance). Refused by name until one is programmed;
		// the agent's retry converges it when the interface lands.
		ifs := d.circuits.routedIfsInTable(table)
		if len(ifs) == 0 {
			return fmt.Errorf("nat_mapping %s: no routed interface in network instance %q on this user plane yet", id, m.GetNetworkInstance())
		}
		portIdx = ifs[0].SwIfIndex
	} else {
		circuit, ok := d.circuits.circuitByAC(m.GetAcId())
		if !ok {
			return fmt.Errorf("nat_mapping %s: attachment_circuit %q not programmed", id, m.GetAcId())
		}
		portIdx, ok = d.circuits.PortIndex(circuit.PortName)
		if !ok { // covskip: a programmed circuit's port is in the registry for as long as the circuit is
			return fmt.Errorf("nat_mapping %s: port %q of attachment_circuit %q unresolved", id, circuit.PortName, m.GetAcId())
		}
	}
	inside := net.ParseIP(m.GetInsideIp())
	if inside == nil || inside.To4() == nil {
		return fmt.Errorf("nat_mapping %s: inside_ip %q is not an IPv4 address", id, m.GetInsideIp())
	}
	if n := len(m.GetBlocks()); n == 0 || n > 16 {
		return fmt.Errorf("nat_mapping %s: %d blocks, the plugin takes 1 to 16", id, n)
	}
	want := natMappingArgs{PoolID: pool.PoolID, Table: table, InsideIP: inside.To4().String(), SwIfIndex: portIdx}
	for _, b := range m.GetBlocks() {
		out := net.ParseIP(b.GetOutsideIp())
		if out == nil || out.To4() == nil {
			return fmt.Errorf("nat_mapping %s: block outside_ip %q is not an IPv4 address", id, b.GetOutsideIp())
		}
		if b.GetPortStart() > 65535 || b.GetPortEnd() > 65535 || b.GetPortStart() > b.GetPortEnd() {
			return fmt.Errorf("nat_mapping %s: block ports %d-%d is not a range within 0 to 65535 in order", id, b.GetPortStart(), b.GetPortEnd())
		}
		// A deterministic pool's range is a block of several block sizes
		// (cgnat.api 1.2); a plugin without block_ranges would refuse it
		// as misaligned, and this names why.
		if n := b.GetPortEnd() - b.GetPortStart() + 1; n != uint32(pool.BlockSize) && !caps.BlockRanges {
			return fmt.Errorf("nat_mapping %s: block %s:%d-%d spans %d ports, several block sizes, and this cgnat does not implement block ranges (api 1.2)", id, b.GetOutsideIp(), b.GetPortStart(), b.GetPortEnd(), n)
		}
		want.Blocks = append(want.Blocks, natBlock{OutsideIP: out.To4().String(), PortStart: uint16(b.GetPortStart()), PortEnd: uint16(b.GetPortEnd())})
	}
	if other, held := d.circuits.natMappingIDByKey(want.key()); held && other != id {
		// The plugin holds one mapping per (table, inside address); two
		// entities naming it would reshape each other's.
		return fmt.Errorf("nat_mapping %s: %s in %q is already mapped by nat_mapping %s", id, want.InsideIP, m.GetNetworkInstance(), other)
	}

	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()

	next := &natMapping{ID: id, SessionID: m.GetSessionId(), PoolEntity: m.GetPoolId(), ACID: m.GetAcId(), natMappingArgs: want}
	// prev is what the upsert reshapes: the mapping this entity sent, or
	// one adoption found at the same key, claimed by the entity that
	// names it (the id, the session and the port are the mirror's to
	// supply). Unchanged, nothing is called; a block change is the one
	// upsert the plugin applies on the mapping's owner, never a delete
	// and an add (CGN-99).
	prev, had := d.circuits.natMappingByID(id)
	// The rest (rfc6888 REQ-8, the entity's rest_ports): a mapping this
	// driver programmed in an earlier dataplane life and the plugin does
	// not hold now is a re-assert after a state loss, and its ports rest
	// except to their first-choice flows; a mapping never seen is a
	// block new to the instance and its ports are free at once (ADR 0062
	// point 14; design/cgnat.md). A reshape keeps what the install set.
	if had {
		want.RestPorts = prev.RestPorts
	} else {
		want.RestPorts = d.circuits.natEverProgrammed(id)
	}
	if had && prev.equal(want) {
		if prev.SessionID != next.SessionID || prev.PoolEntity != next.PoolEntity || prev.ACID != next.ACID {
			d.circuits.putNatMapping(next)
		}
		return d.syncNat(ctx, api, next)
	}
	if !had {
		if orphan, found := d.circuits.takeNatOrphan(want.key()); found {
			orphan.SwIfIndex = want.SwIfIndex
			if orphan.equal(want) {
				d.circuits.putNatMapping(next)
				return d.syncNat(ctx, api, next)
			}
		}
	}
	if had && (prev.key() != want.key() || prev.PoolID != want.PoolID) {
		// The plugin keys the mapping by (table, inside address): a
		// changed key is a different mapping, so the old one leaves
		// first or the add would program a second beside it. A changed
		// pool is the same to the plugin (a mapping's blocks and
		// sessions belong to one pool; it refuses the upsert rather
		// than guess), so a CoA that moves the session to another pool
		// is the delete and the add here, the entity still one upsert
		// from the CP (design/cgnat.md, the CoA). The only changes with
		// a gap, as a session's identity change is.
		if err := api.NatMappingDel(ctx, prev.key()); err != nil {
			return fmt.Errorf("nat_mapping %s: %w", id, err)
		}
		d.circuits.deleteNatMapping(id)
		if prev.PoolID != want.PoolID {
			// The new pool's block is new to the instance: free at once.
			want.RestPorts = false
		}
	}
	if err := api.NatMappingUpsert(ctx, want); err != nil {
		return fmt.Errorf("nat_mapping %s: %w", id, err)
	}
	d.circuits.putNatMapping(next)
	return d.syncNat(ctx, api, next)
}

// deleteNatMapping ends the mapping and its sessions on the owner; an
// absent one succeeds.
func (d *Driver) deleteNatMapping(id string) error {
	m, ok := d.circuits.natMappingByID(id)
	if !ok {
		return nil
	}
	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	if err := api.NatMappingDel(ctx, m.key()); err != nil {
		return fmt.Errorf("nat_mapping %s: %w", id, err)
	}
	d.circuits.deleteNatMapping(id)
	return d.syncNat(ctx, api, m)
}

// syncNat follows a mapping's change onto the interfaces it rides: a
// session's circuit, or a static mapping's inside instance.
func (d *Driver) syncNat(ctx context.Context, api apiClient, m *natMapping) error {
	d.natSyncMu.Lock()
	defer d.natSyncMu.Unlock()
	if m.ACID != "" {
		return d.syncNatCircuit(ctx, api, m.ACID)
	}
	return d.syncNatInstance(ctx, api, m.Table)
}

// syncNatInstance runs cgnat-in2out on every routed interface of a table
// while a static mapping names the instance and stops it when the last
// leaves (ADR 0062 point 13; design/cgnat.md, the fourth section's
// reading 1), the per-circuit rule's shape: one idempotent call per
// interface per change, none for an unchanged re-assert. A loopback
// is never enabled (nothing arrives on it). An interface joining the
// instance while mappings exist is enabled by applyCoreInterface's
// call here.
func (d *Driver) syncNatInstance(ctx context.Context, api apiClient, table uint32) error {
	if d.PuntCapabilities().Nat == nil {
		return nil
	}
	want := d.circuits.natStaticMappingsInTable(table) > 0
	for _, c := range d.circuits.routedIfsInTable(table) {
		if c.NatEnabled == want {
			continue
		}
		// A routed interface drops a source with no mapping: the
		// translator's inside, where nothing private may pass.
		if err := api.NatInterfaceEnableDisable(ctx, c.SwIfIndex, want, want); err != nil {
			return fmt.Errorf("core_interface %s: %w", c.ID, err)
		}
		c.NatEnabled = want
	}
	return nil
}

// applyNatBypass programs the pool's no-translate destinations (rfc6888
// REQ-6; ADR 0062 point 9; design/cgnat.md "The destination bypass"):
// one cgnat_destinations_set with the whole set when it differs from
// the set last sent for the pool, none for an unchanged re-assert (rule
// 12). The entity is the pool's by id, so it may arrive before the
// pool is programmed; it is held and programmed by applyNatPool then.
// A plugin without destination_bypass is refused by name when the set
// is not empty: a pool that promised a bypass would translate silently.
func (d *Driver) applyNatBypass(id string, b *upv1.NatBypass) error {
	if b == nil {
		return fmt.Errorf("nat_bypass %s: empty entity", id)
	}
	if b.GetId() != id {
		return fmt.Errorf("nat_bypass %s: the entity names itself %q", id, b.GetId())
	}
	caps, err := d.natGate("nat_bypass", id)
	if err != nil {
		return err
	}
	if len(b.GetDestinations()) > 0 && !caps.DestinationBypass {
		return fmt.Errorf("nat_bypass %s: this cgnat does not implement the destination bypass (api 1.2)", id)
	}
	if n := len(b.GetDestinations()); n > 32 {
		return fmt.Errorf("nat_bypass %s: %d destinations, the plugin holds 32", id, n)
	}
	for _, x := range b.GetDestinations() {
		ip, _, err := net.ParseCIDR(x.GetPrefix())
		if err != nil || ip.To4() == nil {
			return fmt.Errorf("nat_bypass %s: destination %q is not an IPv4 prefix", id, x.GetPrefix())
		}
		if x.GetPortStart() > 65535 || x.GetPortEnd() > 65535 || x.GetPortStart() > x.GetPortEnd() {
			return fmt.Errorf("nat_bypass %s: destination %s ports %d-%d is not a range within 0 to 65535 in order", id, x.GetPrefix(), x.GetPortStart(), x.GetPortEnd())
		}
	}
	d.circuits.putNatBypass(b)
	pool, ok := d.circuits.natPool(b.GetPoolId())
	if !ok {
		// Held: applyNatPool programs it when the pool lands.
		return nil
	}
	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	return d.syncNatBypass(ctx, api, b.GetPoolId(), pool.PoolID, caps)
}

// deleteNatBypass clears the pool's set on the plugin when the pool is
// still programmed (an empty set is the clear), and forgets it. A clear
// the plugin refused, or one the api was not there for, keeps the
// bypass held so the delete's retry clears it: the mirror is left as it
// was, like every other refused call.
func (d *Driver) deleteNatBypass(id string) error {
	b, held := d.circuits.natBypass(id)
	if !held {
		return nil
	}
	pool, ok := d.circuits.natPool(b.GetPoolId())
	if !ok {
		d.circuits.deleteNatBypass(id)
		return nil
	}
	api, err := d.api()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	// The sync reads the held set, so the bypass leaves the mirror
	// first and comes back if the clear did not land.
	d.circuits.deleteNatBypass(id)
	if err := d.syncNatBypass(ctx, api, b.GetPoolId(), pool.PoolID, d.PuntCapabilities().Nat); err != nil {
		d.circuits.putNatBypass(b)
		return err
	}
	return nil
}

// syncNatBypass sends the pool's held set when it differs from the set
// last sent (or nothing was sent since the pool was programmed); the
// plugin takes the whole set each time, so the compare is the whole
// set too. A plugin without the capability is sent nothing: a held
// empty set needs no call and a held non-empty one was refused at
// apply.
func (d *Driver) syncNatBypass(ctx context.Context, api apiClient, poolEntity string, poolID uint32, caps *NatCapabilities) error {
	var want []natDestination
	if b, ok := d.circuits.natBypass(poolEntity); ok {
		for _, x := range b.GetDestinations() {
			_, n, _ := net.ParseCIDR(x.GetPrefix())
			want = append(want, natDestination{Prefix: n.String(), PortStart: uint16(x.GetPortStart()), PortEnd: uint16(x.GetPortEnd())})
		}
	}
	sent, had := d.circuits.natDestinationsSent(poolEntity)
	if had && slices.Equal(sent, want) {
		return nil
	}
	if !had && len(want) == 0 {
		return nil
	}
	if caps == nil || !caps.DestinationBypass {
		return nil
	}
	if err := api.NatDestinationsSet(ctx, poolID, want); err != nil {
		return fmt.Errorf("nat_bypass %s: %w", poolEntity, err)
	}
	d.circuits.putNatDestinationsSent(poolEntity, want)
	return nil
}

// adoptNat reads the pools and mappings a live cgnat holds (ADR 0022):
// pools by the plugin's id and mappings by their key, as orphans the
// mirror's re-apply claims without a call when the shape matches and
// reshapes with the one upsert when it does not. A pool or mapping no
// entity claims stays as found; the plugin is not this driver's to
// clean, and the CP's view of the pool is the tree's.
func (d *Driver) adoptNat(ctx context.Context, api apiClient, rep *adoptReport) error {
	if d.PuntCapabilities().Nat == nil {
		return nil
	}
	pools, err := api.NatPoolDump(ctx)
	if err != nil {
		return fmt.Errorf("adopt: %w", err)
	}
	for _, p := range pools {
		d.circuits.putNatPoolOrphan(p.natPoolArgs)
		rep.NatPools++
	}
	mappings, err := api.NatMappingDump(ctx)
	if err != nil {
		return fmt.Errorf("adopt: %w", err)
	}
	for _, m := range mappings {
		d.circuits.putNatOrphan(m)
		rep.NatMappings++
	}
	return nil
}

// NatPoolStatuses is every pool this driver holds as cgnat_pool_dump
// counts it, under the entity's id (StatusReport.nat_pools); a pool
// the dump lists that no entity of ours names has no name to report
// under and is left out (rule 5). Nil without the plugin or a client.
func (d *Driver) NatPoolStatuses() []*upv1.NatPoolStatus {
	if d.PuntCapabilities().Nat == nil {
		return nil
	}
	api, err := d.api()
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
	defer cancel()
	pools, err := api.NatPoolDump(ctx)
	if err != nil {
		d.log.Debug("nat pool status unavailable", "err", err)
		return nil
	}
	var out []*upv1.NatPoolStatus
	short := map[string]bool{}
	for _, p := range pools {
		id, ok := d.circuits.natPoolEntity(p.PoolID)
		if !ok {
			continue
		}
		if p.SessionCapacity < p.MaxSessions {
			short[id] = true
			if !d.natIsShort(id) {
				d.log.Warn("fewer nat sessions than configured", "finding", hostprep.FewerNATSessions, "pool", id, "configured", p.MaxSessions, "capacity", p.SessionCapacity,
					"fix", "lower the pool's max-sessions, leave it unset, or give the user plane more memory")
			}
		}
		out = append(out, &upv1.NatPoolStatus{
			PoolId: id, Sessions: p.Sessions, MaxSessions: uint64(p.SessionCapacity), Mappings: p.Mappings,
			TranslationsIn2Out: p.In2outPackets, TranslationsOut2In: p.Out2inPackets,
			SessionsCreated: p.SessionsCreated, SessionsExpired: p.SessionsExpired,
			PortExhaustionDrops: p.PortExhaustionDrops, SessionLimitDrops: p.SessionLimitDrops,
			RateLimitDrops: p.RateLimitDrops, Handoffs: p.Handoffs,
			HandoffCongestionDrops: p.HandoffCongestionDrops, NoMappingDrops: p.NoMappingDrops,
			IcmpUnsupportedDrops: p.IcmpUnsupportedDrops, IcmpErrorNoMappingDrops: p.IcmpErrorNoMappingDrops,
			IcmpErrorsTranslated: p.IcmpErrorsTranslated, Hairpinned: p.Hairpinned, Fragments: p.Fragments,
			Bypassed: p.Bypassed,
		})
	}
	d.launchMu.Lock()
	d.natShort = short
	d.launchMu.Unlock()
	slices.SortFunc(out, func(a, b *upv1.NatPoolStatus) int { return strings.Compare(a.PoolId, b.PoolId) })
	return out
}

// natIsShort is whether the last report found the pool made for fewer
// sessions than its max-sessions.
func (d *Driver) natIsShort(id string) bool {
	d.launchMu.Lock()
	defer d.launchMu.Unlock()
	return d.natShort[id]
}

// natCounters is the NAT counters of the sessions named, for the stats
// report (SessionCounters.nat), by session id: each from the mapping
// whose session_id is the session's, read in one
// cgnat_mapping_counters_dump per countersChunk of them (cgnat 1.4). A
// call a session was a round trip and a barrier a subscriber: 50,000
// NAT subscribers held for 200 s cost 350,917 calls where this costs
// 33,490, one a read (research/cgnat-at-scale.md M8).
// A session without a mapping, one the plugin does not hold, or a read
// that fails is absent: the CP accounts from what it holds, never
// zeros standing in.
func (d *Driver) natCounters(api apiClient, sessionIDs []string) map[string]*upv1.NatCounters {
	var keys []natKey
	var ids []string
	for _, id := range sessionIDs {
		if m, ok := d.circuits.natMappingBySession(id); ok {
			keys = append(keys, m.key())
			ids = append(ids, id)
		}
	}
	out := make(map[string]*upv1.NatCounters, len(keys))
	for start := 0; start < len(keys); start += countersChunk {
		end := min(start+countersChunk, len(keys))
		ctx, cancel := context.WithTimeout(context.Background(), applyTimeout)
		got, err := api.NatMappingCounters(ctx, keys[start:end])
		cancel()
		if err != nil {
			d.log.Warn("nat counters unavailable", "err", err)
			return out
		}
		for i, c := range got {
			out[ids[start+i]] = &upv1.NatCounters{ActiveSessions: c.ActiveSessions, PortsInUse: c.PortsInUse,
				In2OutPackets: c.In2outPackets, Out2InPackets: c.Out2inPackets,
				PortExhaustionDrops: c.PortExhaustionDrops, SessionLimitDrops: c.SessionLimitDrops,
				PortlessDrops: c.PortlessDrops}
		}
	}
	return out
}

// watchNatEvents turns the plugin's ports-exhausted events into the
// contract's SessionEvent for the agent, for as long as the attachment
// lives (watchKeepalives' shape). The plugin names a mapping by its
// key; one this driver does not hold, or holds for no session, is
// counted and dropped, never guessed (rule 5).
func (d *Driver) watchNatEvents(ctx context.Context, api apiClient) {
	events, err := api.WatchNatEvents(ctx)
	if err != nil {
		d.log.Error("cgnat ports-exhausted events unavailable, exhaustion will not reach the cp", "err", err)
		return
	}
	go func() {
		for ev := range events {
			d.onNatEvent(ev)
		}
	}()
}

func (d *Driver) onNatEvent(ev natEvent) {
	m, ok := d.circuits.natMappingByKey(natKey{ev.Table, ev.InsideIP})
	if !ok || m.SessionID == "" {
		d.natEventsUnknown.Add(1)
		d.sample.Warn("ports exhausted for a mapping this driver holds for no session, dropped",
			"pool_id", ev.PoolID, "table", ev.Table, "inside", ev.InsideIP)
		return
	}
	d.natEventsForwarded.Add(1)
	if d.cfg.OnSessionEvent == nil {
		return
	}
	// The reason picks the event (contract v0.13): the session limit is
	// the CP's quota record, the exhaustion its next block.
	typ := upv1.SessionEvent_TYPE_NAT_PORTS_EXHAUSTED
	if ev.Reason == natEventReasonSessionLimit {
		typ = upv1.SessionEvent_TYPE_NAT_SESSION_LIMIT
	}
	d.cfg.OnSessionEvent(&upv1.SessionEvent{
		SessionId:     m.SessionID,
		Type:          typ,
		Detail:        m.PoolEntity,
		Protocol:      uint32(ev.Protocol),
		UpLocalTimeNs: uint64(time.Now().UnixNano()),
	})
}

// The registry's NAT side (circuits.go holds the maps).

func (r *circuitRegistry) natPool(id string) (natPoolArgs, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.natPools[id]
	return p, ok
}

func (r *circuitRegistry) putNatPool(id string, p natPoolArgs) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.natPools[id] = p
}

func (r *circuitRegistry) deleteNatPool(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.natPools, id)
}

func (r *circuitRegistry) putNatPoolOrphan(p natPoolArgs) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.natPoolOrphans[p.PoolID] = p
}

func (r *circuitRegistry) takeNatPoolOrphan(poolID uint32) (natPoolArgs, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.natPoolOrphans[poolID]
	if ok {
		delete(r.natPoolOrphans, poolID)
	}
	return p, ok
}

// natPoolEntity resolves the plugin's pool id to the entity that sent
// it; an adopted pool no entity has claimed has no name.
func (r *circuitRegistry) natPoolEntity(poolID uint32) (string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for id, p := range r.natPools {
		if p.PoolID == poolID {
			return id, true
		}
	}
	return "", false
}

// natMappingsOnCircuit counts the mappings placed by a circuit: the
// condition cgnat-in2out runs on its sub-interface under.
func (r *circuitRegistry) natMappingsOnCircuit(acID string) int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.natOnCircuit[acID]
}

// natStaticMappingsInTable counts the static mappings (no circuit) in a
// table: what decides whether the table's routed interfaces run the
// feature.
func (r *circuitRegistry) natStaticMappingsInTable(table uint32) int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.natStaticInTable[table]
}

// routedIfsInTable is the routed (non-loopback) core interfaces of a
// table by sw_if_index order: where a static mapping's traffic arrives
// and the first of them the owner's NUMA set.
func (r *circuitRegistry) routedIfsInTable(table uint32) []*coreIf {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []*coreIf
	for _, c := range r.coreIfs {
		if !c.IsLoopback && r.vrfs[c.VrfID] == table {
			out = append(out, c)
		}
	}
	slices.SortFunc(out, func(a, b *coreIf) int { return int(a.SwIfIndex) - int(b.SwIfIndex) })
	return out
}

func (r *circuitRegistry) natMappingsOnPool(poolEntity string) int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	n := 0
	for _, m := range r.natMappings {
		if m.PoolEntity == poolEntity {
			n++
		}
	}
	return n
}

func (r *circuitRegistry) natMappingByID(id string) (*natMapping, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	m, ok := r.natMappings[id]
	return m, ok
}

func (r *circuitRegistry) natMappingIDByKey(k natKey) (string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	id, ok := r.natByKey[k]
	return id, ok
}

func (r *circuitRegistry) natMappingByKey(k natKey) (*natMapping, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	id, ok := r.natByKey[k]
	if !ok {
		return nil, false
	}
	m, ok := r.natMappings[id]
	return m, ok
}

func (r *circuitRegistry) natMappingBySession(sessionID string) (*natMapping, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	id, ok := r.natBySession[sessionID]
	if !ok {
		return nil, false
	}
	m, ok := r.natMappings[id]
	return m, ok
}

// putNatMapping stores the mapping under its id and the two indexes,
// dropping the indexes of the shape it replaces.
func (r *circuitRegistry) putNatMapping(m *natMapping) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unindexNatMapping(m.ID)
	r.natMappings[m.ID] = m
	r.natByKey[m.key()] = m.ID
	if m.SessionID != "" {
		r.natBySession[m.SessionID] = m.ID
	}
	if m.ACID != "" {
		r.natOnCircuit[m.ACID]++
	} else {
		r.natStaticInTable[m.Table]++
	}
	r.natEver[m.ID] = true
}

// natEverProgrammed reports whether this driver programmed the mapping
// in any dataplane life (circuits.go natEver).
func (r *circuitRegistry) natEverProgrammed(id string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.natEver[id]
}

func (r *circuitRegistry) deleteNatMapping(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unindexNatMapping(id)
	delete(r.natMappings, id)
	// A mapping the CP deleted is a deallocation, not a state loss: the
	// id is the session's and returns with the session, on a block that
	// is new to the instance and free at once (ADR 0062 point 14; the
	// released block's own rest is the allocator's). Kept, every port of
	// a returning subscriber's block rested for port-reuse-timeout
	// (vbng #610).
	delete(r.natEver, id)
}

// unindexNatMapping: caller holds r.mu.
func (r *circuitRegistry) unindexNatMapping(id string) {
	prev, ok := r.natMappings[id]
	if !ok {
		return
	}
	if r.natByKey[prev.key()] == id {
		delete(r.natByKey, prev.key())
	}
	if prev.SessionID != "" && r.natBySession[prev.SessionID] == id {
		delete(r.natBySession, prev.SessionID)
	}
	// The counts keep no entry at zero: a circuit or a table that held
	// a mapping once is not remembered.
	if prev.ACID != "" {
		if r.natOnCircuit[prev.ACID]--; r.natOnCircuit[prev.ACID] == 0 {
			delete(r.natOnCircuit, prev.ACID)
		}
	} else if r.natStaticInTable[prev.Table]--; r.natStaticInTable[prev.Table] == 0 {
		delete(r.natStaticInTable, prev.Table)
	}
}

func (r *circuitRegistry) putNatOrphan(a natMappingArgs) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.natOrphans[a.key()] = a
}

func (r *circuitRegistry) takeNatOrphan(k natKey) (natMappingArgs, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.natOrphans[k]
	if ok {
		delete(r.natOrphans, k)
	}
	return a, ok
}

func (r *circuitRegistry) putNatBypass(b *upv1.NatBypass) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.natBypasses[b.GetId()] = b
}

func (r *circuitRegistry) natBypass(id string) (*upv1.NatBypass, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	b, ok := r.natBypasses[id]
	return b, ok
}

func (r *circuitRegistry) deleteNatBypass(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.natBypasses, id)
}

// The destination set last sent to the plugin per pool entity, the
// compare of a re-assert; forgotten with the pool, since the plugin
// drops the set with it.
func (r *circuitRegistry) natDestinationsSent(poolEntity string) ([]natDestination, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	s, ok := r.natDestsSent[poolEntity]
	return s, ok
}

func (r *circuitRegistry) putNatDestinationsSent(poolEntity string, dests []natDestination) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.natDestsSent[poolEntity] = dests
}

func (r *circuitRegistry) forgetNatDestinationsSent(poolEntity string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.natDestsSent, poolEntity)
}
