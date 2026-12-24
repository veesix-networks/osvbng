// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// Dataplane is what the agent reconciles into, and the only place in the
// UP that knows how a dataplane actually punts and transmits control
// frames. The driver translates its node-internal punt transport (a VPP
// punt socket, memif, whatever a future dataplane offers) into contract
// frames at its own edge: sw_if_index and friends become a CircuitRef
// inside the driver and never escape it, so nothing above this interface
// is welded to VPP. See context/design/up-contract.md, "Driver punt
// boundary". The VPP implementation arrives with the plugin import; Mock
// exists for the skeleton, tests, and forever after as the contract's
// conformance double.
type Dataplane interface {
	// ApplyEntity and DeleteEntity of two different session entities
	// may be called at once (ADR 0101 point 5: the agent has a batch's
	// sessions in the dataplane's hands several at a time); of one
	// entity they never are, and of anything that is not a session
	// never beside anything else.
	ApplyEntity(typeName, id string, e *upv1.Entity) error
	DeleteEntity(typeName, id string) error

	// SrgStatuses is the operational state of every group this
	// dataplane holds (TR-459 R-33, R-119), carried in each
	// StatusReport. A dataplane with no groups returns nil.
	SrgStatuses() []*upv1.SrgStatus

	// PortStatuses is the link of every port this dataplane can see
	// the link of (TR-459 R-35, R-117), carried in each StatusReport;
	// the CP derives a group's resilience state from it (ADR 0038
	// point 9). A dataplane with no link source returns nil.
	PortStatuses() []*upv1.PortStatus

	// NatPoolStatuses is every NAT pool this dataplane holds with its
	// counters (ADR 0062; design/cgnat.md "The counters and the
	// operational state"), carried in each StatusReport under the
	// pool's contract id, the full set on every report. A dataplane
	// without CGNAT returns nil.
	NatPoolStatuses() []*upv1.NatPoolStatus

	// SetVxlanRemote is the remote a VxlanTerminator learned by EVPN
	// sends to and receives from (ADR 0091 points 3 and 4), the agent's
	// pick from what the routing stack learned; the zero Addr is none,
	// a tunnel that decapsulates nothing and sends nothing. It is held
	// by id beside the entity, so a re-apply or a new dataplane life
	// keeps it and a terminator created later takes it; one with a
	// configured remote keeps its own. Forgotten with the terminator.
	SetVxlanRemote(id string, remote netip.Addr) error

	// VxlanTerminatorStatuses is every VxlanTerminator this dataplane
	// holds with the remote in force, empty for none (contract v0.17);
	// the agent adds what the stack learned. Nil without terminators.
	VxlanTerminatorStatuses() []*upv1.VxlanTerminatorStatus

	// Capabilities is the dataplane's part of the Hello advertisement
	// (TR-459 R-14, R-29): its identity, the plugins it found, the
	// access technologies it forwards and the offloads it runs. The
	// agent adds its own fields and sends the rest as given; a bit is
	// true only because the dataplane reported the mechanism behind
	// it, never because the agent assumed (ADR 0032 point 5). It may
	// change across attachments, so the agent re-reads it on every
	// epoch and re-associates when it differs from the last Hello.
	Capabilities() *upv1.Capabilities

	// Punts yields frames the dataplane has punted toward the CP; the
	// CPRi client reads it directly. The channel is driver-owned, never
	// closed, and it is the UP's one punt queue: the driver sheds
	// the oldest frame rather than block when it is full, because the
	// punt path must never backpressure into the dataplane (ADR 0010,
	// amendment of 2026-10-30).
	Punts() <-chan *cpriv1.UpFrame

	// Inject transmits a CP-originated frame out of the dataplane. It
	// runs on the CPRi receive path, so implementations must not block
	// for long: an unreachable circuit is an error, not a wait.
	Inject(frame *cpriv1.CpFrame) error

	// SessionCounters is the cumulative counters of the sessions named
	// (entity type and id), each since it was installed on this
	// dataplane (TR-459 4.5.46, R-95 to R-101), the source of every
	// SessionStatsReport. The agent names every session of a push, a
	// query or an apply batch in one read, so a dataplane can answer
	// in as few calls as it has (ADR 0097): a read per session costs
	// a round trip each. A session is absent from the answer when the
	// dataplane keeps no counters for it (a kind it forwards without
	// per-session counting, or an id it does not hold), in which case
	// nothing is reported and the CP accounts from what it holds (ADR
	// 0033 point 5). Never a guess, never zeros standing in for a
	// missing count.
	SessionCounters(keys [][2]string) map[[2]string]*upv1.SessionCounters

	// Show answers one of the dataplane's on-demand reads (ADR 0044
	// point 5: the srg, pppoe-sessions, pppoe-groups and errors
	// kinds, and the punt leg's counters of vbng #301) with the driver's
	// own JSON, its dumps passed through with
	// every node-local handle resolved to the portable name at this
	// edge (rule 5); never a control input. A kind this dataplane has
	// no plugin for is an error by name.
	Show(ctx context.Context, kind upv1.RoutingShowQuery_Kind) (string, error)

	// Load is how the dataplane shares its work over its workers and
	// receive queues (contract v0.32, ADR 0134), read without holding a
	// worker. It is asked for when an operator reads it and never else.
	Load(ctx context.Context) (*upv1.DataplaneLoad, error)

	// AnnounceSrg re-announces the group's gateways from the virtual
	// MAC as at its activation (ADR 0037): the SrgAnnounce Action the
	// CP sends on the operator's announce (ADR 0044 point 8). A group
	// this dataplane does not hold, or holds backup, is an error by
	// name; a dataplane with no groups refuses every call.
	AnnounceSrg(ctx context.Context, srgID string) error

	// ResyncKernelRoutes has a dataplane that mirrors the kernel's
	// routes read them again, which the agent asks for once a new
	// dataplane life is reprogrammed. A mirror fed by change
	// notifications alone never learns what the kernel already held,
	// and a route through a device the dataplane does not own (the
	// per-VRF label of an L3VPN and a route leaked between VRFs, both
	// through the VRF device) survives the dataplane's death in the
	// kernel and is never announced again: every labelled packet for
	// the VRF was dropped until bgpd restarted (osvbng #585's report).
	// Asked after the restore and never before, since such a route
	// resolves against tables the restore creates. A dataplane that
	// mirrors nothing returns nil.
	ResyncKernelRoutes(ctx context.Context) error

	// SweepMirrorDevices removes the kernel devices no interface of
	// this dataplane life stands behind. A dataplane whose kernel
	// devices outlive it (ADR 0120) leaves the device of an interface
	// that was removed while it was away, with its addresses and the
	// routes the stack still advertises from them. The agent asks
	// after a restore that put every entity back and before the
	// kernel's routes are read again; never after a restore that left
	// an entity pending, whose device must stay. A dataplane with no
	// such devices does nothing.
	SweepMirrorDevices()

	// RestartPending reports whether the launch settings this
	// dataplane holds (a DataplaneLaunch entity, or their absence)
	// differ from those its running life started with, carried in
	// every StatusReport (ADR 0048 point 7). A dataplane that refuses
	// launch settings returns false.
	RestartPending() bool

	// HostFindings is what the host under this dataplane lacks for the
	// CPUs it polls on, as stable codes (internal/hostprep), carried
	// in every StatusReport (contract v0.25, ADR 0113 point 5). Empty
	// on a prepared host and for a dataplane with no polling CPU.
	HostFindings() []string

	// HoldPorts hands the dataplane, before a life starts, the devices
	// each port's configuration names, from the mirror (ADR 0127): the
	// life binds them. HostDevices is what the node has to bind, carried
	// in every StatusReport (contract v0.30, ADR 0127 point 4). A
	// dataplane that binds nothing ignores the first and has none.
	HoldPorts(devices map[string][]string)
	HostDevices() []*upv1.HostDevice

	// RestartDataplane stops the running dataplane so its next launch
	// takes the launch settings held (ADR 0049 point 4): the
	// DataplaneRestart Action the CP sends on the operator's
	// restart-dataplane. It returns once the old life is gone; the
	// new one is reported as a new epoch like any other. A dataplane
	// the agent does not launch refuses, and advertises
	// dataplane_restart false so the CP never sends it.
	RestartDataplane(ctx context.Context) error
}

// launchType is the entity a dataplane takes only at its start (ADR
// 0048); the agent hands a mirrored one over before the dataplane
// first runs.
const launchType = "dataplane_launch"

// DataplaneShow reports whether a show kind is the dataplane's to
// answer rather than the routing stack's.
func DataplaneShow(kind upv1.RoutingShowQuery_Kind) bool {
	switch kind {
	case upv1.RoutingShowQuery_KIND_SRG, upv1.RoutingShowQuery_KIND_PPPOE_SESSIONS,
		upv1.RoutingShowQuery_KIND_PPPOE_GROUPS, upv1.RoutingShowQuery_KIND_ERRORS,
		upv1.RoutingShowQuery_KIND_PUNT, upv1.RoutingShowQuery_KIND_SUPPORT:
		return true
	}
	return false
}

type mockKey struct {
	TypeName string
	ID       string
}

// Load is the mock's Loaded, a dataplane with no workers when it is nil.
func (m *Mock) Load(context.Context) (*upv1.DataplaneLoad, error) {
	if m.Loaded == nil {
		return &upv1.DataplaneLoad{}, nil
	}
	return m.Loaded, nil
}

// Mock records applied entities and injected frames, and exposes a punt
// channel tests drive by hand; safe for concurrent use.
type Mock struct {
	// Devices is what HostDevices answers, set before the mock is used;
	// Held is what HoldPorts was last handed, under mu.
	Devices []*upv1.HostDevice
	Held    map[string][]string
	// HostFound is what HostFindings answers, set before the mock is
	// used; nil for a host with nothing to report.
	HostFound []string
	// Loaded is what Load answers, set before the mock is used.
	Loaded *upv1.DataplaneLoad

	mu       sync.Mutex
	entries  map[mockKey]*upv1.Entity
	injected []*cpriv1.CpFrame
	punts    chan *cpriv1.UpFrame
	srgs     []*upv1.SrgStatus
	ports    []*upv1.PortStatus
	natPools []*upv1.NatPoolStatus
	caps     *upv1.Capabilities
	counters map[mockKey]*upv1.SessionCounters
	// counterReads counts SessionCounters calls.
	counterReads int
	announced    []string
	// kernelResyncs counts ResyncKernelRoutes.
	kernelResyncs int
	// mirrorSweeps counts SweepMirrorDevices.
	mirrorSweeps int
	// The remotes SetVxlanRemote gave, the calls made, and a staged
	// refusal.
	remotes    map[string]netip.Addr
	remoteSets int
	remoteErr  error
}

func NewMock() *Mock {
	return &Mock{
		entries: make(map[mockKey]*upv1.Entity),
		punts:   make(chan *cpriv1.UpFrame, 64),
		// The rig exists to drive IPoE entities over the SCi, so the mock
		// advertises IPoE (and counts what a test stages for a session);
		// PPPoE it does not, so the CP refuses it honestly (ADR 0036).
		// Routing protocols are the routing stack's to advertise (the
		// rig runs the mock stack, internal/routing), never the
		// dataplane's.
		// The server CPRi too (ADR 0039): the mock records a routed
		// inject like any other and the rig's CP may relay through it.
		// IPv6 and the ND offload too (contract v0.5, ADR 0040 point 11):
		// the rig drives dual-stack entities and the mock records them.
		// A group's local addresses too (contract v0.15, ADR 0069 point
		// 9): the Srg is recorded with them. And VXLAN terminators
		// (contract v0.16, ADR 0091 point 2): the CP places them only on
		// a member that advertises the transport, and the mock holds
		// them and the circuits inside. And L2GW circuits and lines
		// (contract v0.18, ADR 0091 point 5), held as the driver holds
		// them.
		caps: &upv1.Capabilities{Dataplane: "mock",
			AccessTechnologies: []upv1.AccessTechnology{upv1.AccessTechnology_ACCESS_TECHNOLOGY_IPOE, upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2GW},
			ServerCpri:         true, Ipv6: true, NdOffload: true, SrgLocalAddresses: true,
			Transports: []upv1.Transport{upv1.Transport_TRANSPORT_VXLAN}},
		counters: make(map[mockKey]*upv1.SessionCounters),
	}
}

// Show answers every dataplane kind with a fixed document naming the
// kind, so the rig and the agent's tests see the dispatch; an
// unspecified kind is the error a real driver gives for a plugin it
// lacks.
func (m *Mock) Show(_ context.Context, kind upv1.RoutingShowQuery_Kind) (string, error) {
	if kind == upv1.RoutingShowQuery_KIND_UNSPECIFIED {
		return "", errors.New("mock dataplane: no kind")
	}
	return `{"mock": "` + kind.String() + `"}`, nil
}

// AnnounceSrg records the announce of a group the mock reports active
// and refuses any other, as a driver does; Announced lists them.
func (m *Mock) AnnounceSrg(_ context.Context, srgID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.srgs {
		if s.GetSrgId() == srgID && s.GetOperationalState() == upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE {
			m.announced = append(m.announced, srgID)
			return nil
		}
	}
	return errors.New("mock dataplane: group " + srgID + " is not held active")
}

// ResyncKernelRoutes counts the requests; KernelResyncs reads them.
func (m *Mock) ResyncKernelRoutes(context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.kernelResyncs++
	return nil
}

// SweepMirrorDevices counts the sweeps; MirrorSweeps reads them.
func (m *Mock) SweepMirrorDevices() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.mirrorSweeps++
}

// MirrorSweeps is how many times the kernel's devices were swept.
func (m *Mock) MirrorSweeps() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.mirrorSweeps
}

// KernelResyncs is how many times the kernel's routes were asked for
// again.
func (m *Mock) KernelResyncs() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.kernelResyncs
}

// Announced is every group AnnounceSrg accepted, in order.
func (m *Mock) Announced() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.announced...)
}

// SessionCounters reports what a test staged for each entity named,
// for as long as the entity is applied; a mock that forwards nothing
// counts nothing of its own. CounterReads counts the reads.
func (m *Mock) SessionCounters(keys [][2]string) map[[2]string]*upv1.SessionCounters {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.counterReads++
	out := make(map[[2]string]*upv1.SessionCounters, len(keys))
	for _, k := range keys {
		c, ok := m.counters[mockKey{k[0], k[1]}]
		if _, applied := m.entries[mockKey{k[0], k[1]}]; ok && applied {
			out[k] = proto.Clone(c).(*upv1.SessionCounters)
		}
	}
	return out
}

// CounterReads is how many times the agent read the dataplane's
// counters: one read serves every session of a push or a batch.
func (m *Mock) CounterReads() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.counterReads
}

// SetCounters stages a session's counters for the next report.
func (m *Mock) SetCounters(typeName, id string, c *upv1.SessionCounters) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.counters[mockKey{typeName, id}] = proto.Clone(c).(*upv1.SessionCounters)
}

// Capabilities is what the mock advertises: a dataplane that programs
// nothing claims no offload, so a CP over the compose rig refuses
// PPPoE honestly rather than admitting sessions nothing forwards.
func (m *Mock) Capabilities() *upv1.Capabilities {
	m.mu.Lock()
	defer m.mu.Unlock()
	return proto.Clone(m.caps).(*upv1.Capabilities)
}

// SetCapabilities stages what the next Hello advertises; the agent's
// epoch callback notices the change the way a driver's attach does.
func (m *Mock) SetCapabilities(c *upv1.Capabilities) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.caps = proto.Clone(c).(*upv1.Capabilities)
}

// ErrNoLaunchSettings is the mock's refusal of launch settings: it has
// no process to start, so it says so rather than hold settings it can
// never take (ADR 0048 point 6).
var ErrNoLaunchSettings = errors.New("this dataplane is not launched by the agent and takes no launch settings")

// refusedLocked is the mock's share of the VPP driver's refusals of
// what contract v0.15 added (ADR 0073; design/l2tp.md "The driver"),
// so a component's Go tests meet the same answers: L2TP in an
// interface's punt protocols, which no UP takes (ADR 0073 point 5), and
// the ordering bng_l2tp needs (docs/API.md, "Order"): an L2tpSession or
// a PppoeSession's handoff member names a tunnel already applied. An
// L2tpSession names its circuit, which the driver writes on the
// session's punts (ADR 0087 point 2, rule 5), and one with no address
// in either family, the install at the ICCN (ADR 0087 point 1), is held
// but with no framed route, policer or echo offload. Its ipv6_ra, the
// link's RA the UP sends (ADR 0087 point 6), is taken only where the
// driver takes it: on a dataplane that advertises nd_offload, the
// nearest the mock has to the driver's bng_srg with an RA sender, and
// on a session with a group, an address and the ppp_mtu the RA carries
// when it states no MTU (ADR 0087 point 15). The
// tunnels, sessions, members and l2tp-transport circuits themselves are
// recorded like any entity. Their capabilities are not advertised by
// default, since the compose rig drives no L2TP; a test stages them
// with SetCapabilities. Callers hold m.mu.
func (m *Mock) refusedLocked(typeName, id string, e *upv1.Entity) error {
	punts := e.GetAttachmentCircuit().GetPuntProtocols()
	if typeName == "core_interface" {
		punts = e.GetCoreInterface().GetPuntProtocols()
	}
	tunnel := e.GetL2TpSession().GetTunnelId()
	if typeName == "pppoe_session" {
		tunnel = e.GetPppoeSession().GetL2Tp().GetTunnelId()
	}
	// Contract v0.16 (ADR 0091 point 2; design/vxlan.md "The UP"): a
	// terminator on a dataplane that does not advertise the transport,
	// and a circuit inside a terminator not applied, as the VPP driver
	// refuses them.
	inside := e.GetAttachmentCircuit().GetHandover().GetVxlanTerminator()
	switch {
	case slices.Contains(punts, upv1.PuntProtocol_PUNT_PROTOCOL_L2TP):
		return fmt.Errorf("mock dataplane: %s %s: punt protocol PUNT_PROTOCOL_L2TP is not an interface's: l2tp control is redirected per tunnel", typeName, id)
	case (typeName == "l2tp_session" || e.GetPppoeSession().GetL2Tp() != nil) && m.entries[mockKey{"l2tp_tunnel", tunnel}] == nil:
		return fmt.Errorf("mock dataplane: %s %s: l2tp_tunnel %q not programmed", typeName, id, tunnel)
	case typeName == "vxlan_terminator" && !slices.Contains(m.caps.GetTransports(), upv1.Transport_TRANSPORT_VXLAN):
		return fmt.Errorf("mock dataplane: vxlan_terminator %s: this dataplane does not advertise TRANSPORT_VXLAN", id)
	case inside != "" && m.entries[mockKey{"vxlan_terminator", inside}] == nil:
		return fmt.Errorf("mock dataplane: attachment_circuit %s: vxlan_terminator %q not programmed", id, inside)
	// Contract v0.18 (design/l2gw.md "The UP"): a line rides an L2GW
	// circuit applied before it, as the VPP driver refuses it otherwise.
	case typeName == "l2gw_circuit" && m.entries[mockKey{"attachment_circuit", e.GetL2GwCircuit().GetAccessAcId()}].GetAttachmentCircuit().GetL2Gw() == nil:
		return fmt.Errorf("mock dataplane: l2gw_circuit %s: circuit %q is no L2GW circuit here", id, e.GetL2GwCircuit().GetAccessAcId())
	}
	if typeName != "l2tp_session" {
		return nil
	}
	s := e.GetL2TpSession()
	if s.GetAcId() == "" {
		return fmt.Errorf("mock dataplane: l2tp_session %s: no ac_id: a session's punts are named by its tunnel group's circuit (ADR 0087 point 2)", id)
	}
	// A session with no address in either family is held with what it
	// carries, as the VPP driver holds it (ADR 0040's amendment of
	// 2026-12-06: an authenticated link outlives its addresses).
	if s.GetIpv6Ra() == nil {
		return nil
	}
	switch {
	case !m.caps.GetNdOffload():
		return fmt.Errorf("mock dataplane: l2tp_session %s: ipv6_ra needs the RA of an l2tp link, which this dataplane does not advertise (nd_offload)", id)
	case s.GetSrgId() == "":
		return fmt.Errorf("mock dataplane: l2tp_session %s: ipv6_ra on a session that names no srg_id: the RA of an l2tp link is sent from its group (ADR 0087 point 6)", id)
	case s.GetPppMtu() == 0:
		return fmt.Errorf("mock dataplane: l2tp_session %s: ipv6_ra on a session with no ppp_mtu: the RA of an l2tp link carries the peer's MRU as its MTU (ADR 0087 point 15)", id)
	}
	return nil
}

func (m *Mock) ApplyEntity(typeName, id string, e *upv1.Entity) error {
	if typeName == launchType {
		return ErrNoLaunchSettings
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.refusedLocked(typeName, id, e); err != nil {
		return err
	}
	m.entries[mockKey{typeName, id}] = e
	return nil
}

func (m *Mock) DeleteEntity(typeName, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.entries, mockKey{typeName, id})
	if typeName == "srg" {
		// A deleted group is no longer reported, as with a real
		// dataplane, so the stack is not handed its state again.
		m.srgs = slices.DeleteFunc(m.srgs, func(s *upv1.SrgStatus) bool { return s.GetSrgId() == id })
	}
	return nil
}

// RestartPending is false: the mock refuses launch settings.
func (m *Mock) RestartPending() bool { return false }

// HostFindings is the mock's HostFound: it polls on no CPU, and a
// test sets what a host would have lacked.
func (m *Mock) HostFindings() []string { return m.HostFound }

// HoldPorts records what it was handed, for a test to read; the mock
// binds nothing.
func (m *Mock) HoldPorts(devices map[string][]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Held = devices
}

// HostDevices is the mock's Devices.
func (m *Mock) HostDevices() []*upv1.HostDevice { return m.Devices }

// RestartDataplane is refused for the reason the launch settings are:
// the mock has no process to stop (ADR 0049 point 5).
func (m *Mock) RestartDataplane(context.Context) error { return ErrNoLaunchSettings }

// SrgStatuses reports what a test staged; the mock holds no groups of
// its own beyond dropping a deleted one.
func (m *Mock) SrgStatuses() []*upv1.SrgStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]*upv1.SrgStatus(nil), m.srgs...)
}

// SetSrgStatuses stages the group states the next report carries.
func (m *Mock) SetSrgStatuses(s []*upv1.SrgStatus) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.srgs = s
}

// PortStatuses reports what a test staged, the mock having no ports with
// a link of their own, then every terminator it holds under its id as
// the VPP driver reports one: up when it has a remote, the mock holding
// no admin state to be down by (design/vxlan.md, ADR 0067 point 2).
func (m *Mock) PortStatuses() []*upv1.PortStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	var terminators []*upv1.PortStatus
	for k, e := range m.entries {
		if k.TypeName == "vxlan_terminator" {
			terminators = append(terminators, &upv1.PortStatus{Port: k.ID, LinkUp: e.GetVxlanTerminator().GetRemoteAddress() != ""})
		}
	}
	slices.SortFunc(terminators, func(a, b *upv1.PortStatus) int { return strings.Compare(a.GetPort(), b.GetPort()) })
	return append(append([]*upv1.PortStatus(nil), m.ports...), terminators...)
}

// SetPortStatuses stages the port links the next report carries.
func (m *Mock) SetPortStatuses(p []*upv1.PortStatus) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ports = p
}

// NatPoolStatuses reports what a test staged; the mock translates
// nothing and counts no pool of its own.
func (m *Mock) NatPoolStatuses() []*upv1.NatPoolStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]*upv1.NatPoolStatus(nil), m.natPools...)
}

// SetVxlanRemote records the remote; RemoteSets counts the calls. A
// remote staged with FailVxlanRemote is refused.
func (m *Mock) SetVxlanRemote(id string, remote netip.Addr) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.remoteSets++
	if m.remoteErr != nil {
		return m.remoteErr
	}
	if m.remotes == nil {
		m.remotes = map[string]netip.Addr{}
	}
	m.remotes[id] = remote
	return nil
}

// FailVxlanRemote makes SetVxlanRemote fail with err until cleared.
func (m *Mock) FailVxlanRemote(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.remoteErr = err
}

// VxlanRemote is the remote last set for id and how many sets were made.
func (m *Mock) VxlanRemote(id string) (netip.Addr, int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.remotes[id], m.remoteSets
}

// VxlanTerminatorStatuses is each VxlanTerminator applied with its own
// remote, or the one set for it.
func (m *Mock) VxlanTerminatorStatuses() []*upv1.VxlanTerminatorStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*upv1.VxlanTerminatorStatus
	for k, e := range m.entries {
		vt := e.GetVxlanTerminator()
		if k.TypeName != "vxlan_terminator" || vt == nil {
			continue
		}
		s := &upv1.VxlanTerminatorStatus{Id: k.ID, RemoteAddress: vt.GetRemoteAddress()}
		if r := m.remotes[k.ID]; vt.GetRemoteAddress() == "" && r.IsValid() {
			s.RemoteAddress = r.String()
		}
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b *upv1.VxlanTerminatorStatus) int { return strings.Compare(a.GetId(), b.GetId()) })
	return out
}

// SetNatPoolStatuses stages the pool states the next report carries.
func (m *Mock) SetNatPoolStatuses(p []*upv1.NatPoolStatus) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.natPools = p
}

func (m *Mock) Has(typeName, id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.entries[mockKey{typeName, id}]
	return ok
}

// Entity returns the applied entity, nil when absent.
func (m *Mock) Entity(typeName, id string) *upv1.Entity {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.entries[mockKey{typeName, id}]
}

func (m *Mock) Count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.entries)
}

func (m *Mock) Punts() <-chan *cpriv1.UpFrame { return m.punts }

// PuntFrame stands in for a real driver's punt reader: whatever a VPP
// punt socket would decode arrives here already in contract form.
// Reports false when the buffer is full, which is the shed a real driver
// performs rather than stalling the dataplane.
func (m *Mock) PuntFrame(frame *cpriv1.UpFrame) bool {
	select {
	case m.punts <- frame:
		return true
	default:
		return false
	}
}

// Inject records the frame. A frame addressed to a tunnel or a session
// entity (contract v0.15, ADR 0073 point 6) is refused by name unless
// that entity is applied, as the VPP driver refuses it.
func (m *Mock) Inject(frame *cpriv1.CpFrame) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch t := frame.GetTarget().(type) {
	case *cpriv1.CpFrame_TunnelEntity:
		if m.entries[mockKey{"l2tp_tunnel", t.TunnelEntity}] == nil {
			return fmt.Errorf("mock dataplane: l2tp_tunnel %q is not held by this UP", t.TunnelEntity)
		}
	case *cpriv1.CpFrame_SessionEntity:
		if m.entries[mockKey{"l2tp_session", t.SessionEntity}] == nil {
			return fmt.Errorf("mock dataplane: l2tp_session %q is not held by this UP", t.SessionEntity)
		}
	}
	m.injected = append(m.injected, frame)
	return nil
}

func (m *Mock) Injected() []*cpriv1.CpFrame {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]*cpriv1.CpFrame(nil), m.injected...)
}
