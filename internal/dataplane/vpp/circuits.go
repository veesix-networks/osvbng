// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"cmp"
	"maps"
	"net"
	"slices"
	"sort"
	"strings"
	"sync"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/interface_types"
	"github.com/veesix-networks/osvbng/internal/kernelnet"
)

// circuitRegistry is the driver's one map between node-local handles
// and portable identity. Parent ports arrive from configuration today
// and from DataplanePort entities later; circuits are added as the
// reconcile programs them. Reads happen on the punt path, writes only
// on entity changes, so a plain RWMutex is proportionate (CLAUDE.md
// rule 1: this is control-plane rate, not the packet path).
//
// Everything in here is rebuilt from desired state; nothing is
// persisted, because sw_if_index does not survive a VPP restart and a
// cached one is the same bug as one on the wire (CLAUDE.md rule 5).
type circuitRegistry struct {
	mu sync.RWMutex

	// parent port role name <-> parent sw_if_index, plus each port's
	// own MAC: the local identity inject frames are sourced from.
	portByName  map[string]uint32
	portByIndex map[uint32]string
	portMAC     map[string]net.HardwareAddr
	// What the DataplanePort entities set (ports.go, ADR 0052): named
	// holds a port whose entity applied, portMTU the L3 MTU the port
	// carries as last set or adopted, absent while unknown. Per epoch
	// like the handles: the mirror re-applies the entities.
	named   map[string]bool
	portMTU map[string]uint32
	// portSTags is the outer tag type each port was told, 0x88a8 or another
	// (ADR 0133); a port told nothing is not in it.
	portSTags map[string]uint16
	// fault is why a role the node binds has no port this epoch (a DPDK
	// device VPP did not attach, a resource with no single address):
	// what its DataplanePort is refused with (dpdk.go).
	fault map[string]string
	// terminators are the parents a VxlanTerminator registered beside
	// the ports (vxlan.go, design/vxlan.md "The UP"), by the
	// terminator's id: one namespace with the port names, so a circuit,
	// a group's logical port and a punt's arrival resolve either alike.
	terminators map[string]*terminator

	// programmed circuits, keyed both ways
	byAC    map[string]*circuit
	byIndex map[uint32]*circuit

	// programmed VRFs: contract id to UP-local table number. The number
	// is allocated here and never leaves this node (common.proto: the
	// CP references VRFs by id only; v0 shared a numeric table id
	// across CP and UP and coupled them for nothing).
	vrfs      map[string]uint32
	nextTable uint32
	// prefer is the table each VRF device in the kernel was made with:
	// the device outlives a VPP life, and a new VPP must number the
	// VRF's table the same or linux-cp mirrors its routes elsewhere.
	prefer map[string]uint32

	// programmed core interfaces by contract id.
	coreIfs map[string]*coreIf
	// parentPairs holds each port, by its role name, whose own interface
	// the driver paired under that name as the parent of its vlan
	// uplinks' mirrors (mirror.go ensureParentPair): no untagged uplink
	// rides the port to pair it. Per epoch like the handles; a held pair
	// a live VPP keeps is found again by adoption.
	parentPairs map[string]bool

	// programmed IPoE sessions by contract id.
	sessions map[string]*ipoeSess
	// The sessions that hold a BFD session, by the identity the
	// plugin's event names them with (ipoeIDByBfd): an event is
	// resolved without a walk of every session.
	sessionsByBfd map[bfdKey]string
	// The RA link of each session that has a SLAAC prefix (slaac.go),
	// by session id; made at the first one and emptied with sessions.
	slaacLinks map[string]slaacLink

	// L2GW circuits and lines by contract id (l2gw.go): per epoch like
	// the handles they hold, since bng_l2gw's tables die with VPP and the
	// mirror re-applies the entities into the new one.
	l2gwCircuits map[string]*l2gwCircuit
	l2gwLines    map[string]*l2gwLine

	// observed is what adoption read from the live dataplane per
	// handle (ADR 0022): the state an apply compares against instead
	// of assuming a fresh interface, so re-asserting what VPP already
	// holds programs nothing. Entries are consumed as entities claim
	// their interfaces and are meaningless once an interface is gone.
	observed map[uint32]*observedIf
	// orphans are sessions adoption found in bng_ipoe whose contract id
	// only the mirror knows; applyIpoeSession claims a matching one
	// without programming. Keyed by the plugin's identity.
	orphans map[ipoeKey]*ipoeSess

	// programmed PPPoE sessions by contract id, the plugin's identity
	// of each (for its events), and the ones adoption found in the
	// plugin awaiting their id from the mirror.
	pppoe        map[string]*pppoeSess
	pppoeByKey   map[pppoeKey]string
	pppoeOrphans map[pppoeKey]*pppoeSess

	// The scheduler profiles this UP holds, by contract id (ADR 0060
	// point 8): what a session's downstream_scheduler resolves through
	// at apply. The plugin takes the resolved values per session and
	// knows no profile, so the entity lives here alone; per epoch like
	// everything else, the mirror re-applies it.
	schedulers map[string]*upv1.SchedulerProfile
	// The port trees as programmed or adopted, by the port's role name
	// (porttree.go, ADR 0060 point 5): the compare of a re-assert.
	portTrees map[string]portTreeArgs

	// NAT (nat.go; ADR 0062; design/cgnat.md "The capability gate and
	// the driver"): the pools as sent by entity id and the ones adoption
	// found by the plugin's pool id until an entity claims them; the
	// mappings by entity id with the two indexes the plugin's key (the
	// counters and the exhaustion event name a mapping by it) and the
	// session id (the stats report) resolve through, and the adopted
	// mappings awaiting their entity; the bypasses held for vbng #457.
	natPools       map[string]natPoolArgs
	natPoolOrphans map[uint32]natPoolArgs
	natMappings    map[string]*natMapping
	natByKey       map[natKey]string
	natBySession   map[string]string
	natOrphans     map[natKey]natMappingArgs
	natBypasses    map[string]*upv1.NatBypass
	// natOnCircuit and natStaticInTable count the mappings a circuit
	// placed and the static mappings of a table, kept by putNatMapping
	// and unindexNatMapping: every mapping's install and delete asks
	// whether its circuit still has one, and counting them by a walk
	// of natMappings was 94 percent of the agent's CPU in a release of
	// 50,000 NAT subscribers (research/cgnat-at-scale.md).
	natOnCircuit     map[string]int
	natStaticInTable map[uint32]int
	// natDestsSent is the destination set last sent per pool entity
	// (cgnat.api 1.2), the compare of a bypass re-assert; the plugin
	// drops the set with the pool, so it is forgotten with it.
	natDestsSent map[string][]natDestination
	// natEver is every mapping id this driver has programmed in any
	// dataplane life and the CP has not deleted since, kept across
	// resetNat: a mapping applied again
	// into a new life the plugin does not hold is a re-assert after a
	// state loss, whose ports rest (rfc6888 REQ-8; the entity's
	// rest_ports), where a mapping never seen is a block new to the
	// instance. An agent that restarted with its dataplane cannot tell
	// the two apart and rests nothing (recorded in design/cgnat.md).
	natEver map[string]bool
}

// observedIf is one live interface as adoption saw it.
type observedIf struct {
	AdminUp    bool
	MTU        uint32
	Table      uint32 // IPv4 table binding
	Punts      map[uint8]bool
	Addrs      map[string]bool
	Lender     uint32 // unnumbered lender index, 0 = none
	IpoeFilter bool
	// NdEnabled: bng_srg's ND node runs on this circuit (ADR 0041); RA
	// its RA parameters as the plugin holds them, nil for none.
	NdEnabled bool
	RA        *raParams
	Mirror    string // linux-cp tap name, "" = no pair
	Mpls      bool   // MPLS enabled on the interface
}

// ipoeSess is one programmed subscriber as bng_ipoe holds it (ADR
// 0036, ADR 0042): the session by its circuit and addresses (IPv4,
// IPv6 or both), the client's MAC, the local MAC and the tags of the
// downstream frame, the table.
type ipoeSess struct {
	ID   string
	ACID string
	// Index is bng_ipoe's name for the session, given at its add and
	// kept across a change in place: what its counters are read by
	// (ADR 0097). This VPP's own, never leaving the driver (rule 5).
	Index     uint32
	SwIfIndex uint32 // the circuit's interface at program time
	TableID   uint32
	IPv4      string
	// The IPv6 members as the entity carries them (ADR 0042 point 1):
	// the IA_NA /128, the delegated prefix with its length, the
	// client's link-local (the unicast RA's destination at the install,
	// never a lookup key).
	IPv6            string
	DelegatedPrefix string
	LinkLocal       string
	MAC             string
	LocalMAC        string
	Outer           uint16
	Inner           uint16
	TPID            uint16
	// The TCP MSS clamp per family (ADR 0043), 0 for none.
	MSS4, MSS6 uint16
	// The framed routes as framedRoutesText renders them (ADR 0038
	// point 4), "" for none.
	FramedRoutes string
	// The policer per direction as programmed (ADR 0060), the zero
	// value for none; part of the compare an unchanged re-assert
	// passes without a call and a rate change fails into one add.
	UpPolicer, DownPolicer policerArgs
	// The downstream scheduler as programmed (ADR 0060 point 4), the
	// zero value for none, and the profile it was resolved from, so a
	// profile change finds the sessions to re-apply.
	DownScheduler    schedulerArgs
	SchedulerProfile string
	// The session's resilience group, the Srg entity id (ADR 0065
	// point 4), "" on an ungrouped port: whose virtual MAC LocalMAC is,
	// whose announce the session's encapsulation joins, and whose
	// identity its RA listener names.
	Srg string
	// The session's BFD session as programmed (ADR 0109), the zero
	// value for none; part of the compare, so a timer change is one add
	// and an unchanged re-assert none.
	Bfd bfdArgs
}

// bfdKey is how a bng_ipoe BFD event names its session: BFD is IPv4
// only, so the circuit's interface and the client's address.
type bfdKey struct {
	SwIfIndex uint32
	IPv4      string
}

func (s *ipoeSess) key() ipoeKey {
	return ipoeKey{s.SwIfIndex, s.IPv4, s.IPv6, s.DelegatedPrefix}
}

// hasIPv6 reports whether the session carries anything the RA sender
// teaches: an address or a prefix, with the link-local to unicast to.
func (s *ipoeSess) hasIPv6() bool { return s.IPv6 != "" || s.DelegatedPrefix != "" }

// coreIf is one programmed CoreInterface.
type coreIf struct {
	ID        string
	SwIfIndex uint32
	// OwnsIf: loopbacks and vlan subifs are created and deleted with
	// the entity; a bare uplink rides the parent port, which the entity
	// must never delete.
	OwnsIf bool
	// IsLoopback picks the right teardown call for an owned interface;
	// deleting a subif with delete_loopback corrupts nothing quietly,
	// it just fails, but failing teardown wedges the sweep.
	IsLoopback bool
	// The programmed placement, kept to detect a retune: a changed
	// kind, port or vlan rebuilds the interface rather than
	// reconciling config onto the stale one (same rule as circuits).
	Port  string
	Vlan  uint32
	VrfID string
	// MTU as last programmed or observed; MTUSet when the entity
	// carries its own, which the port's MTU then does not override
	// (ports.go).
	MTU    uint32
	MTUSet bool
	// Enabled is the entity's admin state. On an untagged uplink it is
	// one input of the port's admin state with the port's naming
	// (ports.go syncPortAdmin); elsewhere AdminUp follows it directly.
	Enabled bool
	// NatEnabled: cgnat-in2out runs on this routed interface, which a
	// static mapping in its table asks for (nat.go syncNatInstance,
	// ADR 0062 point 13).
	NatEnabled bool
	// Addresses currently programmed, so re-apply diffs instead of
	// blindly re-adding (VPP rejects duplicate addresses).
	Addrs map[string]bool
	// The punt protocols enabled on an uplink, in plugin numbering
	// (CoreInterface.punt_protocols, ADR 0039 point 3): kept as the
	// circuit's are, so an update applies the delta and teardown
	// clears the plugin's index-keyed bitmap before the interface goes.
	Punts map[uint8]bool
	// AdminUp as last programmed or observed (same rule as circuits).
	AdminUp bool
	// Mirror is the kernel name of the linux-cp tap ("" = no pair);
	// MirrorVrf the VRF the tap was last enslaved to, valid while
	// MirrorEnslaved (an adopted pair is enslaved once more, since the
	// driver cannot tell what an earlier life did).
	Mirror         string
	MirrorVrf      string
	MirrorEnslaved bool
	// MirrorSynced: the tap was given the addresses the interface held
	// when it was paired, which lcp-sync never copies (an adopted pair
	// is given them once more, a replace in the kernel).
	MirrorSynced bool
	// Mpls as last programmed or observed (CoreInterface.mpls_enabled,
	// ADR 0057 point 5): one enable call per change.
	Mpls bool
}

// circuit is one programmed attachment circuit.
type circuit struct {
	ACID      string
	PortName  string
	SwIfIndex uint32
	// OwnsSubif is false for an untagged AC, which rides the parent
	// port itself: deleting the AC must not delete the port.
	OwnsSubif bool
	// The programmed transport shape, kept to detect a retune: the same
	// AC id re-asserted with different VLANs must rebuild the subif,
	// not reconcile punts on the stale one.
	SubifFlags uint32
	SubID      uint32
	// The punt protocols currently enabled in the plugin, in plugin
	// numbering. Kept so an update enables and disables the delta
	// rather than blindly re-asserting.
	Punts map[uint8]bool
	// Unnumbered records the loopback this circuit currently borrows
	// L3 from ("" = none), so updates reconcile the delta and teardown
	// unborrows before anything is deleted.
	Unnumbered string
	// STag is the type of the circuit's outer tag when it is not
	// 0x8100, 0 when it is (ADR 0133): 0x88a8, 0x9100 or 0x9200.
	STag uint16
	// Table is the node-local table both families of the circuit are
	// bound to, as last programmed or observed (0, the default, for a
	// new sub-interface), so a lender change binds tables only when
	// the lender's VRF differs (rule 12).
	Table uint32
	// AdminUp is the interface's admin state as last programmed or
	// observed, so a re-assert sets flags only when they differ.
	AdminUp bool
	// Enabled is the entity's admin state; on an untagged circuit it is
	// one input of the port's (ports.go syncPortAdmin).
	Enabled bool
	// IpoeFilter: bng_ipoe's anti-spoof node runs on this circuit (ADR
	// 0036 point 2), as last programmed or observed.
	IpoeFilter bool
	// NdEnabled: bng_srg's ND node runs on this circuit (ADR 0041
	// point 7), as last programmed or observed; RA its RA parameters
	// as the plugin holds them (AttachmentCircuit.ipv6_ra rendered),
	// nil for none.
	NdEnabled bool
	RA        *raParams
	// NatEnabled: cgnat-in2out runs on this circuit (ADR 0062), as last
	// programmed; the plugin has no per-interface dump, so an adopted
	// circuit starts false and its re-assert makes the one idempotent
	// enable while a pool is held (nat.go).
	NatEnabled bool
}

// anyInner reports whether the circuit matches any inner tag of its
// S-VLAN: each C-VLAN on it is then another access line, and a session
// carries its own (ADR 0129).
func (c *circuit) anyInner() bool {
	return c.SubifFlags&uint32(interface_types.SUB_IF_API_FLAG_INNER_VLAN_ID_ANY) != 0
}

// newCircuitRegistry starts empty: ports arrive through addParent at
// each epoch (adoption or creation), never from construction, so a
// registry can never hold a handle from a dataplane life it has not
// seen.
func newCircuitRegistry() *circuitRegistry {
	r := &circuitRegistry{
		portByName:   make(map[string]uint32),
		portByIndex:  make(map[uint32]string),
		portMAC:      make(map[string]net.HardwareAddr),
		named:        make(map[string]bool),
		portMTU:      make(map[string]uint32),
		portSTags:    make(map[string]uint16),
		fault:        make(map[string]string),
		terminators:  make(map[string]*terminator),
		byAC:         make(map[string]*circuit),
		byIndex:      make(map[uint32]*circuit),
		vrfs:         make(map[string]uint32),
		nextTable:    1, // 0 is VPP's default table
		coreIfs:      make(map[string]*coreIf),
		parentPairs:  make(map[string]bool),
		sessions:     make(map[string]*ipoeSess),
		l2gwCircuits: make(map[string]*l2gwCircuit),
		l2gwLines:    make(map[string]*l2gwLine),
		observed:     make(map[uint32]*observedIf),
		orphans:      make(map[ipoeKey]*ipoeSess),
		pppoe:        make(map[string]*pppoeSess),
		pppoeByKey:   make(map[pppoeKey]string),
		pppoeOrphans: make(map[pppoeKey]*pppoeSess),
		schedulers:   make(map[string]*upv1.SchedulerProfile),
		portTrees:    make(map[string]portTreeArgs),
		natEver:      make(map[string]bool),
	}
	r.resetNat()
	return r
}

// resetNat empties the NAT maps, at construction and at every epoch
// bump: a table id in a mapping's key is this life's (rule 5).
func (r *circuitRegistry) resetNat() {
	r.natPools = make(map[string]natPoolArgs)
	r.natPoolOrphans = make(map[uint32]natPoolArgs)
	r.natMappings = make(map[string]*natMapping)
	r.natByKey = make(map[natKey]string)
	r.natBySession = make(map[string]string)
	r.natOnCircuit = make(map[string]int)
	r.natStaticInTable = make(map[uint32]int)
	r.natOrphans = make(map[natKey]natMappingArgs)
	r.natBypasses = make(map[string]*upv1.NatBypass)
	r.natDestsSent = make(map[string][]natDestination)
}

// portSTag is the outer tag type a port has beside 0x8100 as this life of
// the driver told it, and a circuit other than acID that has one there,
// "" for none. A port that was told nothing has 0x88a8, but for one with
// a circuit adopted from a dataplane that ran on: what that one was told
// is not in any dump, so the answer is 0 and the port is told again.
func (r *circuitRegistry) portSTag(port, acID string) (uint16, string) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	by, adopted := "", false
	for id, c := range r.byAC {
		if c.PortName != port {
			continue
		}
		adopted = adopted || (c.STag == 0 && c.SubifFlags&uint32(interface_types.SUB_IF_API_FLAG_DOT1AD) != 0)
		if id != acID && c.STag != 0 && (by == "" || id < by) {
			by = id
		}
	}
	if t, ok := r.portSTags[port]; ok {
		return t, by
	}
	if adopted {
		return 0, by
	}
	return tpidDot1ad, by
}

func (r *circuitRegistry) setPortSTag(port string, tpid uint16) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.portSTags[port] = tpid
}

func (r *circuitRegistry) pppoeByID(id string) (*pppoeSess, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	s, ok := r.pppoe[id]
	return s, ok
}

// pppoeIDByKey resolves the plugin's identity of a session (its event
// names one this way) to the contract id.
func (r *circuitRegistry) pppoeIDByKey(k pppoeKey) (string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	id, ok := r.pppoeByKey[k]
	return id, ok
}

func (r *circuitRegistry) putPppoe(s *pppoeSess) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pppoe[s.ID] = s
	r.pppoeByKey[s.key()] = s.ID
}

func (r *circuitRegistry) deletePppoe(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s, ok := r.pppoe[id]; ok {
		delete(r.pppoeByKey, s.key())
		delete(r.pppoe, id)
	}
}

func (r *circuitRegistry) putPppoeOrphan(s *pppoeSess) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pppoeOrphans[s.key()] = s
}

func (r *circuitRegistry) takePppoeOrphan(k pppoeKey) (*pppoeSess, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.pppoeOrphans[k]
	if ok {
		delete(r.pppoeOrphans, k)
	}
	return s, ok
}

// addParent registers one parent port for the current epoch.
func (r *circuitRegistry) addParent(swIfIndex uint32, name string, mac net.HardwareAddr) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.portByName[name] = swIfIndex
	r.portByIndex[swIfIndex] = name
	if mac != nil {
		r.portMAC[name] = mac
	}
}

func (r *circuitRegistry) setPortFault(name, why string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fault[name] = why
}

func (r *circuitRegistry) portFault(name string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.fault[name]
}

func (r *circuitRegistry) setNamed(name string, named bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if named {
		r.named[name] = true
	} else {
		delete(r.named, name)
	}
}

func (r *circuitRegistry) isNamed(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.named[name]
}

func (r *circuitRegistry) setPortMTU(name string, mtu uint32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.portMTU[name] = mtu
}

// portMTUOf is the MTU the port carries, 0 while unknown (a port
// created this epoch and not yet named, or no port at all).
func (r *circuitRegistry) portMTUOf(name string) uint32 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.portMTU[name]
}

// onPort lists the circuits and core interfaces riding a port, the
// untagged ones (the port's own interface) among them.
func (r *circuitRegistry) onPort(name string) ([]*circuit, []*coreIf) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var circuits []*circuit
	for _, c := range r.byAC {
		if c.PortName == name {
			circuits = append(circuits, c)
		}
	}
	var cores []*coreIf
	for _, c := range r.coreIfs {
		if !c.IsLoopback && c.Port == name {
			cores = append(cores, c)
		}
	}
	return circuits, cores
}

// PortMAC is the port's own L2 identity, the source MAC for injected
// frames on ungrouped circuits (SRG virtual MAC stamping arrives with
// the driver's Srg entity support; see todo).
func (r *circuitRegistry) PortMAC(name string) (net.HardwareAddr, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	mac, ok := r.portMAC[name]
	return mac, ok
}

// PortName resolves any known handle to its portable identity: a
// circuit's sub-interface resolves to its parent port's role name.
func (r *circuitRegistry) PortName(swIfIndex uint32) (string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if c, ok := r.byIndex[swIfIndex]; ok {
		return c.PortName, true
	}
	name, ok := r.portByIndex[swIfIndex]
	return name, ok
}

func (r *circuitRegistry) PortIndex(name string) (uint32, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	idx, ok := r.portByName[name]
	return idx, ok
}

// portNames is every port of this life by its role name, in order.
func (r *circuitRegistry) portNames() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return slices.Sorted(maps.Keys(r.portByName))
}

// ACID reports which attachment circuit a handle belongs to, so a punt
// from a programmed circuit carries its ac_id and the CP does not have
// to re-derive it from VLANs (cpri.proto CircuitRef).
func (r *circuitRegistry) ACID(swIfIndex uint32) (string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.byIndex[swIfIndex]
	if !ok {
		return "", false
	}
	return c.ACID, true
}

func (r *circuitRegistry) circuitByAC(acID string) (*circuit, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.byAC[acID]
	return c, ok
}

func (r *circuitRegistry) put(c *circuit) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.byAC[c.ACID] = c
	r.byIndex[c.SwIfIndex] = c
}

// reset drops EVERYTHING, parent ports included: an epoch bump means
// every sw_if_index is suspect, and the driver re-establishes its
// ports for the new epoch before anything resolves against them
// (up-contract.md, dataplane epochs; CLAUDE.md rule 5).
func (r *circuitRegistry) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.portByName = make(map[string]uint32)
	r.portByIndex = make(map[uint32]string)
	r.portMAC = make(map[string]net.HardwareAddr)
	r.named = make(map[string]bool)
	r.portMTU = make(map[string]uint32)
	r.portSTags = make(map[string]uint16)
	r.fault = make(map[string]string)
	r.terminators = make(map[string]*terminator)
	r.byAC = make(map[string]*circuit)
	r.byIndex = make(map[uint32]*circuit)
	r.vrfs = make(map[string]uint32)
	r.nextTable = 1
	r.prefer = nil
	r.coreIfs = make(map[string]*coreIf)
	r.parentPairs = make(map[string]bool)
	r.sessions = make(map[string]*ipoeSess)
	r.sessionsByBfd = nil
	r.slaacLinks = nil
	r.l2gwCircuits = make(map[string]*l2gwCircuit)
	r.l2gwLines = make(map[string]*l2gwLine)
	r.observed = make(map[uint32]*observedIf)
	r.orphans = make(map[ipoeKey]*ipoeSess)
	r.pppoe = make(map[string]*pppoeSess)
	r.pppoeByKey = make(map[pppoeKey]string)
	r.pppoeOrphans = make(map[pppoeKey]*pppoeSess)
	r.schedulers = make(map[string]*upv1.SchedulerProfile)
	r.portTrees = make(map[string]portTreeArgs)
	r.resetNat()
}

// observe returns what adoption saw on a handle, or nil for a handle
// that did not exist when the driver attached (a freshly created one).
func (r *circuitRegistry) observe(swIfIndex uint32) *observedIf {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.observed[swIfIndex]
}

func (r *circuitRegistry) putObserved(swIfIndex uint32, o *observedIf) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.observed[swIfIndex] = o
}

// leaveObserved records, through leave, what an untagged rider's
// teardown leaves on its port's own interface, where the next rider of
// the port starts from (applyCoreInterface, buildCircuit). The record
// was adoption's or the last rider's and the claim copied it, so
// without this a rider re-added in the same agent life claimed what its
// predecessor had removed: an uplink its pair, addresses and punts, and
// was refused at the tap's enslave until the next epoch; a circuit its
// punts, filter, ND node and borrow, and was applied with none of them.
// leave runs under the registry's lock. A port with no record has
// nothing stale to claim.
func (r *circuitRegistry) leaveObserved(swIfIndex uint32, leave func(*observedIf)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if o := r.observed[swIfIndex]; o != nil {
		leave(o)
	}
}

func (r *circuitRegistry) putOrphan(s *ipoeSess) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.orphans[s.key()] = s
}

// takeOrphan hands an adopted session to the entity that owns it and
// forgets it as an orphan: the exact identity first, else any orphan
// on the circuit sharing an address with it (a session whose other
// family changed shape, which the caller replaces).
func (r *circuitRegistry) takeOrphan(k ipoeKey) (*ipoeSess, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s, ok := r.orphans[k]; ok {
		delete(r.orphans, k)
		return s, true
	}
	for ok, s := range r.orphans {
		if ok.SwIfIndex != k.SwIfIndex {
			continue
		}
		if (k.IPv4 != "" && ok.IPv4 == k.IPv4) || (k.IPv6 != "" && ok.IPv6 == k.IPv6) ||
			(k.DelegatedPrefix != "" && ok.DelegatedPrefix == k.DelegatedPrefix) {
			delete(r.orphans, ok)
			return s, true
		}
	}
	return nil, false
}

// adoptVrf records a table found in the dataplane under its contract
// id and keeps allocation above every table seen, adopted or not, so
// a new VRF never collides with a table someone else owns.
func (r *circuitRegistry) adoptVrf(vrfID string, table uint32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.vrfs[vrfID] = table
	if table >= r.nextTable {
		r.nextTable = table + 1
	}
}

func (r *circuitRegistry) reserveTables(maxSeen uint32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if maxSeen >= r.nextTable {
		r.nextTable = maxSeen + 1
	}
}

// vrfByTable resolves a table number back to its contract id; table 0
// and unknown tables are "" (the default VRF).
func (r *circuitRegistry) vrfByTable(table uint32) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for id, t := range r.vrfs {
		if t == table {
			return id
		}
	}
	return ""
}

// circuitsOnPorts lists the handles of every programmed circuit whose
// announceEntries is the activation announce for a group (TR-459
// 4.5.47.2, ADR 0037 point 2, ADR 0041 point 6): each gateway address
// of the group, IPv4 and IPv6 and the group's link-local, once per
// distinct encapsulation the group's programmed sessions use, the
// exact tags their frames carry (a session on an inner-any circuit is
// refused at the install, ADR 0036 point 4, so every session here has
// them). The sessions are the group's, not its ports' (ADR 0065 point
// 4): a circuit shared by two groups appears in each group's announce
// with that group's gateways. The access network learns the virtual
// MAC's new port from the frame's source, so a 10k-subscriber N:1 VLAN
// is one entry per gateway and a circuit with no session announces
// nothing. The link-local is the virtual MAC's EUI-64, the address
// every member's circuit holds (ADR 0041 point 4), listed by the driver
// because the plugin takes what it is given. Sorted so an entry's slot
// in the plugin's pacing is reproducible.
func (r *circuitRegistry) announceEntries(srgID string, gateways []string, vmac net.HardwareAddr) []srgAnnounceEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, gw := range gateways {
		if ip := net.ParseIP(gw); ip != nil && ip.To4() == nil {
			gateways = append(append([]string(nil), gateways...), linkLocalOf(vmac).String())
			break
		}
	}
	type encap struct {
		swIfIndex    uint32
		outer, inner uint16
		tpid         uint16
	}
	seen := map[encap]bool{}
	var entries []srgAnnounceEntry
	for _, s := range r.sessions {
		c, ok := r.byAC[s.ACID]
		if !ok || s.Srg != srgID {
			continue
		}
		e := encap{c.SwIfIndex, s.Outer, s.Inner, s.TPID}
		if seen[e] {
			continue
		}
		seen[e] = true
		for _, gw := range gateways {
			entries = append(entries, srgAnnounceEntry{swIfIndex: e.swIfIndex, address: gw,
				outer: e.outer, inner: e.inner, outerTPID: e.tpid})
		}
	}
	slices.SortFunc(entries, func(a, b srgAnnounceEntry) int {
		return cmp.Or(cmp.Compare(a.swIfIndex, b.swIfIndex), cmp.Compare(a.outer, b.outer),
			cmp.Compare(a.inner, b.inner), cmp.Compare(a.outerTPID, b.outerTPID),
			strings.Compare(a.address, b.address))
	})
	return entries
}

func (r *circuitRegistry) circuitsOnPorts(ports []string) []uint32 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	want := make(map[string]bool, len(ports))
	for _, p := range ports {
		want[p] = true
	}
	var out []uint32
	for _, c := range r.byAC {
		if want[c.PortName] {
			out = append(out, c.SwIfIndex)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func (r *circuitRegistry) coreIfByIndex(swIfIndex uint32) (*coreIf, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, c := range r.coreIfs {
		if c.SwIfIndex == swIfIndex {
			return c, true
		}
	}
	return nil, false
}

func (r *circuitRegistry) sessionByID(id string) (*ipoeSess, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	s, ok := r.sessions[id]
	return s, ok
}

func (r *circuitRegistry) putSession(s *ipoeSess) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unindexBfdLocked(r.sessions[s.ID])
	r.sessions[s.ID] = s
	if s.Bfd.Enabled {
		if r.sessionsByBfd == nil {
			r.sessionsByBfd = map[bfdKey]string{}
		}
		r.sessionsByBfd[bfdKey{s.SwIfIndex, s.IPv4}] = s.ID
	}
}

func (r *circuitRegistry) deleteSession(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unindexBfdLocked(r.sessions[id])
	delete(r.sessions, id)
}

// unindexBfdLocked drops a session's BFD name, unless another session
// has taken the address since.
func (r *circuitRegistry) unindexBfdLocked(s *ipoeSess) {
	if s == nil || !s.Bfd.Enabled {
		return
	}
	if k := (bfdKey{s.SwIfIndex, s.IPv4}); r.sessionsByBfd[k] == s.ID {
		delete(r.sessionsByBfd, k)
	}
}

// ipoeIDByBfd resolves the plugin's identity of a session with BFD (its
// event names one this way) to the contract id.
func (r *circuitRegistry) ipoeIDByBfd(k bfdKey) (string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	id, ok := r.sessionsByBfd[k]
	return id, ok
}

func (r *circuitRegistry) delete(acID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.byAC[acID]; ok {
		delete(r.byIndex, c.SwIfIndex)
		delete(r.byAC, acID)
	}
}

// tableOf is the table a lender's addressing lives in: 0 for the
// default VRF (an empty id), else the VRF's table, which exists for as
// long as a core interface binds the VRF (deleteVrf refuses while one
// does), so a programmed lender always resolves.
func (r *circuitRegistry) tableOf(vrfID string) uint32 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.vrfs[vrfID]
}

// vrfTable resolves a contract VRF id to this node's table number.
func (r *circuitRegistry) vrfTable(vrfID string) (uint32, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	t, ok := r.vrfs[vrfID]
	return t, ok
}

// allocVrf returns the existing table for the id, or allocates one: the
// table its kernel VRF device already has when that one is free, else
// the next. The boolean reports whether it already existed.
func (r *circuitRegistry) allocVrf(vrfID string) (uint32, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if t, ok := r.vrfs[vrfID]; ok {
		return t, true
	}
	if t, ok := r.prefer[vrfID]; ok && !r.tableTaken(t) {
		r.vrfs[vrfID] = t
		return t, false
	}
	for r.tableTaken(r.nextTable) || kernelReserved(r.nextTable) {
		r.nextTable++
	}
	t := r.nextTable
	r.nextTable++
	r.vrfs[vrfID] = t
	return t, false
}

// kernelReserved is the kernel's own tables (default, main, local),
// which linux-cp maps onto VPP table 0 or skips: a VRF numbered with
// one would never see its routes mirrored.
func kernelReserved(t uint32) bool { return t >= 253 && t <= 255 }

// tableTaken: caller holds r.mu.
func (r *circuitRegistry) tableTaken(t uint32) bool {
	for _, v := range r.vrfs {
		if v == t {
			return true
		}
	}
	return false
}

// preferTables records the tables the kernel's VRF devices carry, read
// at attach; allocation never hands one to another VRF.
func (r *circuitRegistry) preferTables(devices map[string]uint32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.prefer = devices
	for _, t := range devices {
		if t >= r.nextTable {
			r.nextTable = t + 1
		}
	}
}

func (r *circuitRegistry) deleteVrf(vrfID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.vrfs, vrfID)
}

// vrfInUse reports whether any programmed core interface still binds
// the VRF; deleting a table out from under bound interfaces is how FIB
// state gets corrupted silently.
func (r *circuitRegistry) vrfInUse(vrfID string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, c := range r.coreIfs {
		if c.VrfID == vrfID {
			return true
		}
	}
	return false
}

func (r *circuitRegistry) coreIfByID(id string) (*coreIf, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	c, ok := r.coreIfs[id]
	return c, ok
}

// mirrorNames is every name a kernel device of this dataplane life may
// stand under: each core interface's id, mirrored or not yet, and each
// port's role name, under which a port is paired for its vlan uplinks.
// It errs toward keeping: a device is removed only when nothing this
// life knows could own it (mirror.go sweepDevices).
func (r *circuitRegistry) mirrorNames() map[string]bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string]bool, len(r.coreIfs)+len(r.portByName))
	for id := range r.coreIfs {
		if name, err := kernelnet.DeviceName(id); err == nil {
			out[name] = true
		}
	}
	for port := range r.portByName {
		if name, err := kernelnet.DeviceName(port); err == nil {
			out[name] = true
		}
	}
	return out
}

func (r *circuitRegistry) putCoreIf(c *coreIf) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.coreIfs[c.ID] = c
}

func (r *circuitRegistry) deleteCoreIf(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.coreIfs, id)
}

func (r *circuitRegistry) holdParent(port string, held bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if held {
		r.parentPairs[port] = true
	} else {
		delete(r.parentPairs, port)
	}
}

func (r *circuitRegistry) parentHeld(port string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.parentPairs[port]
}
