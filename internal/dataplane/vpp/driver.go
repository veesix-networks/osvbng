// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"time"

	govpp "go.fd.io/govpp"
	"go.fd.io/govpp/api"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/logging"
)

// livenessInterval is how often a silent attachment checks that the
// region it maps is still the live VPP's and that VPP's API answers.
// It is not how a dead VPP is found: the attachment watches the
// process and ends on its exit (exitwatch.go, rule 15). The check
// stays for what has no event: a VPP whose pid the control ping did
// not give, and a region replaced under a process that lives on.
const livenessInterval = 3 * time.Second

// HealthyLife is how long a VPP must have run for its death to be a
// first failure. The UP's retry loop backs off from the second run in
// a row that lasted less (agent.RetryHealthy, set from this), and a
// VPP that dies sooner is a failed relaunch: the driver stops holding
// its taps' carrier, so the routing stack sees the links go and the
// member stops attracting what it cannot forward (carrierLost; ADR
// 0120 point 7 and its amendment). It is the one constant of the
// product that takes part in when a group moves, there by Brandon's
// word (rule 15): a guard against a loop that is already failing.
const HealthyLife = 2 * time.Minute

// defaultPuntQueue is bng_punt's default punt ring, so the UP holds as
// many frames as the plugin can hand it while the CPRi stream waits on
// the CP. Two queues of 256 in series shed RELEASEs in tests/19 at 3000
// a second; this one's high water there is under 500 (vbng #301; ADR
// 0010, amendment of 2026-10-30). At most 4096 slots of 2 KB, 8 MB.
const defaultPuntQueue = 4096

// vppConn is the API connection Run holds for one attachment: what
// the client layer programs through, plus its teardown.
type vppConn interface {
	api.Connection
	Disconnect()
}

// connectVPP opens the binary API socket. A variable so a test can
// hand Run a scripted connection: what happens between a connection
// that opened and a capability query that fails (a VPP built without
// bng_punt) is Run's to handle and only reachable this way.
var connectVPP = func(socket string) (vppConn, error) {
	return govpp.Connect(socket)
}

// Config is what the driver needs to find the plugin. Defaults match
// bng_punt's own defaults; both sides are startup configuration, so a
// second VPP on the same box is a config change, not a code change.
type Config struct {
	// APISocket is VPP's binary API socket. When set, the driver asks
	// bng_punt where its region lives and refuses a protocol version it
	// does not speak, instead of trusting local configuration to agree
	// with the plugin (ADR 0013). Empty skips the query, which is what
	// tests and a hand-pointed lab run want.
	APISocket string

	// ShmPath and SocketPath override what the capability query
	// reports. Set them only when there is no query to ask.
	ShmPath    string
	SocketPath string

	// StatsSocket is VPP's stats segment socket, read per errors show
	// (ADR 0044 point 5) and nothing else; the launch renders it
	// beside the API socket.
	StatsSocket string

	// PuntQueue bounds frames held between the rings and the CPRi
	// stream, the UP's one punt queue (ADR 0010, amendment of
	// 2026-10-30). Full sheds the oldest, never blocks: backpressure
	// must not reach the dataplane.
	PuntQueue int

	// OnEpoch fires after each successful attach, once the driver can
	// actually program, with the identity of the dataplane life it
	// attached to (the punt region's device and inode, see
	// attachment.identity): the agent decides from it whether this is
	// the VPP it already programmed or a new one to reprogram from its
	// mirror (ADR 0022, up-contract.md dataplane epochs).
	OnEpoch func(identity string)

	// OnSrgChange fires after a group's operational state changed in
	// the dataplane, so the agent reports it at once (TR-459 R-117).
	OnSrgChange func()

	// OnPortChange fires when a port's link changed (links.go), before
	// the groups on it follow, so the CP hears the port status first
	// (TR-459 R-35, R-117; 4.4.7: the member notifies the CP before it
	// acts).
	OnPortChange func()

	// OnSessionEvent fires with a fact bng_pppoe reported about a
	// session (a keepalive timeout), resolved to the contract session
	// id at this edge; the plugin's handles never leave the driver.
	OnSessionEvent func(*upv1.SessionEvent)

	// LaunchVPP renders startup.conf from Launch and supervises the
	// process inside Run (ADR 0015). Off means something else runs VPP
	// and the driver only attaches.
	LaunchVPP bool
	Launch    launchConfig

	// Parents maps existing sw_if_index to port role name: a
	// hand-pointed VPP's interfaces, which the driver does not own
	// (the perf rig's). Ignored when HostPorts is set: then the driver
	// creates its ports itself and owns the map end to end.
	Parents map[uint32]string

	// HostPorts maps kernel interface name to port role name
	// ("eth1" -> "access0"); each becomes an af_packet interface
	// created over binapi at epoch start.
	HostPorts map[string]string

	// Aggregates are the roles the node binds to several devices, each
	// a bond the driver makes of them at epoch start (aggregate.go, ADR
	// 0111). Their members are in neither HostPorts nor ports of their
	// own; a DPDK member is in Launch.DPDK under its member name.
	Aggregates []aggregate

	// UnboundPorts are the DPDK roles whose device plugin resource gave
	// the pod no single address, with the reason their DataplanePort is
	// refused (dpdk.go, ADR 0052 point 2). The bound DPDK ports are in
	// Launch.DPDK: they exist only as startup.conf renders them.
	UnboundPorts map[string]string

	// Node is the binding the node gave (host-ports, dpdk-ports,
	// dpdk-vdevs as written). HostPorts, Aggregates, UnboundPorts and
	// Launch.DPDK are it with the configuration's devices taken over
	// at each launch (binding.go, ADR 0127 point 3).
	Node nodeBinding

	// Netns is the network namespace the kernel mirror lives in, the
	// one the routing stack runs in (ADR 0038 point 2). Empty means no
	// mirror: linux-cp is not loaded and kernel_mirror is refused.
	Netns string
}

func (c Config) withDefaults() Config {
	if c.PuntQueue <= 0 {
		c.PuntQueue = defaultPuntQueue
	}
	return c
}

// ErrNotImplemented marks the parts of the Dataplane contract this
// driver does not serve yet. Reporting the failure honestly is the
// point: the agent turns it into an APPLY_RESULT_ERROR the CP can see,
// which beats silently accepting state that was never programmed.
var ErrNotImplemented = errors.New("vpp driver: entity programming not implemented yet")

// Driver implements agent.Dataplane over the bng_punt shared memory
// region. Punt and inject work; entity programming arrives with the
// binapi layer.
type Driver struct {
	log *slog.Logger
	// sample carries the storm-shaped warnings and errors, one line per
	// message per interval (design/cp-performance-and-logging.md
	// logging rule 4).
	sample   *logging.Sampler
	cfg      Config
	circuits *circuitRegistry

	punts chan *cpriv1.UpFrame

	// loadHeld is the workers and queue placement as last asked for
	// (load.go).
	loadMu   sync.Mutex
	loadHeld *loadLayout

	// evpn is the remote each VXLAN terminator learned by EVPN was
	// given (vxlan.go SetVxlanRemote), under its own lock: it is set on
	// the routing stack's callback beside the apply path.
	evpn vxlanEvpn

	mu     sync.Mutex
	att    *attachment
	caps   Capabilities
	client apiClient
	// adopting is true from the registries' reset to the end of the
	// adoption that refills them: an entity applied in between is
	// created beside what the dataplane already holds, because the
	// registry does not know it yet (tests/20's agent kill, once the
	// agent's first sync arrived 45 ms into its life: a second
	// sub-interface for the circuit and a third loopback, which
	// broke the session's upstream). ApplyEntity and DeleteEntity
	// refuse while it is set; the agent keeps the entity pending and
	// the epoch callback's re-apply and resync bring it in.
	adopting bool
	// detached is true from the end of an attachment until the next
	// one has adopted what its VPP holds: the groups in memory are the
	// last life's meanwhile (SrgStatuses, detachedNow).
	detached bool
	// The attached VPP's pid, as it answered the control ping, and
	// the end of the attachment: what the operator's restart stops
	// and then ends (launch.go RestartDataplane, ADR 0049). Zero and
	// nil between attachments.
	vppPID    int
	endAttach context.CancelFunc
	// vppExit is how the VPP this driver launched last ended, as the
	// reaper saw it ("signal: aborted"), empty until one ends or when
	// another supervisor runs VPP: the reason a "vpp died" carries.
	vppExit string
	// died is set when the attached VPP's process ended by itself, the
	// event the attachment's exit watch reports (exitwatch.go), and
	// stopAsked while the operator's restart is stopping it, so an
	// attachment that ends says which. Both are the attachment's and
	// are cleared with it.
	died      bool
	stopAsked bool
	// reapedPID and reaped are the VPP this driver launched last and
	// the channel its reaper closes once vppExit holds how it ended:
	// the exit watch hears of the death first and waits for that, so
	// the reason is in what the attachment reports.
	reapedPID int
	reaped    chan struct{}
	// kernel is the dataplane namespace's netlink access (mirror.go),
	// opened on first use under its own lock: the open is syscalls,
	// and mu is what every inject takes.
	kernelMu sync.Mutex
	kernel   kernel
	// taps is one queue held on each mirror tap, by device name
	// (mirror.go holdTap; ADR 0120 point 2): the tap keeps its carrier
	// while no VPP is attached to it. It is the agent life's, not an
	// attachment's, and is never emptied with the registry: holding
	// across a dataplane's death is what it is for. Under kernelMu.
	taps map[string]io.Closer
	// mplsLabelsSet: the namespace's platform_labels was written in
	// this life (mirror.go reconcileMpls); the write is idempotent, so
	// a new life writes it again. mplsTableSet: VPP's default MPLS
	// table exists, created here or read at adoption.
	mplsLabelsSet bool
	mplsTableSet  bool

	// Resilience groups this driver programmed (srg.go), by contract
	// id. Read on inject for the virtual MAC, written on apply.
	srgMu sync.RWMutex
	srgs  map[string]*srgState
	// groupMu serializes the writers of group state: the agent's apply
	// and delete, the circuit paths' membership refresh and the port
	// link watch (srg.go followPort).
	groupMu sync.Mutex
	// gated is the set of ports bng_pppoe holds backup (the echo rule's
	// gate, ADR 0032 point 8), as last programmed or adopted, so a gate
	// call is made only when a port's state changes (rule 12). Written
	// under groupMu.
	gated map[string]bool
	// l2tpGated is bng_l2tp's half of the same gate (gateL2tpGroup),
	// written under groupMu.
	l2tpGated map[string]bool
	// ipoeGated is bng_ipoe's gate of its sessions' BFD (bfd.go
	// gateIpoeGroup; ADR 0109 point 4), written under groupMu.
	ipoeGated map[string]bool
	// restoringLost is true while the agent puts its mirror back into
	// a dataplane that came to this attachment holding no session: a
	// new VPP life, whose forwarding state the subscribers can no
	// longer rely on. An IPoE session with BFD that is added meanwhile
	// starts with Diag 4 (bfd.go, rfc5880 6.8.15).
	restoringLost atomic.Bool

	// What bng_l2tp holds for this VPP life (l2tp.go): the entities, the
	// handles the punt path resolves, adoption's orphans. Reset with
	// every new VPP, since its indices are that life's.
	l2tpMu sync.Mutex
	l2tp   *l2tpState

	// Frames held for an L2TP tunnel or session not applied yet
	// (l2tp_held.go), by entity id. heldMu comes after d.mu and before
	// l2tpMu.
	heldMu    sync.Mutex
	held      map[string][]heldFrame
	heldCount int
	heldSwept time.Time

	// natSyncMu orders syncNat: the agent applies a batch's mappings
	// several at a time, and each asks whether its circuit or instance
	// runs the feature yet (NatEnabled) and enables it if not.
	natSyncMu sync.Mutex

	// The launch settings (launch.go, ADR 0048): desired is the
	// DataplaneLaunch held for the next launch, nil for the defaults;
	// launched is what the running VPP life started with, nil when
	// unknown (adopted with no record).
	launchMu sync.Mutex
	desired  *upv1.DataplaneLaunch
	launched *launchSettings
	// launchedConf is the startup.conf the running life read, empty
	// when unknown.
	launchedConf string
	// heldPorts are the devices each port's configuration names, for
	// the next launch; launchedPorts the ones the running life was
	// launched with (binding.go, ADR 0127).
	heldPorts, launchedPorts map[string][]string
	// hostFindings is what the host lacks for this life's polling
	// CPUs (host.go, ADR 0113 point 5). Under launchMu.
	hostFindings []string
	// natShort is the pools the plugin made for fewer sessions than their
	// max-sessions, as of the last report (ADR 0139).
	natShort map[string]bool
	// desiredAgg is each aggregated role's aggregation as its
	// DataplanePort last held it, for the next launch (aggregate.go,
	// ADR 0111 point 4); a role absent from it launches with the
	// defaults. Under launchMu with the rest.
	desiredAgg map[string]aggSettings

	// aggs is this dataplane life's aggregated roles (aggregate.go):
	// their members' indices, links and LACP state, from which the
	// port's link is derived.
	aggMu sync.Mutex
	aggs  map[string]*aggState
	// niced is the scheduling priority the agent runs at for this
	// dataplane (yield.go), 0 for the default.
	niced int
	// placed is the CPU list the driver moved the agent to (yield.go),
	// empty while it runs where the entrypoint put it.
	placed string

	// The link of each port with a source (links.go), by port name.
	linkMu sync.RWMutex
	links  map[string]bool

	puntedFrames atomic.Uint64
	queueDrops   atomic.Uint64
	// queueHigh is the deepest the punt queue has been, written by the
	// drain alone: what an operator sizes punt-queue from.
	queueHigh     atomic.Uint64
	translateFail atomic.Uint64
	injected      atomic.Uint64
	injectDrops   atomic.Uint64
	// injectHeld counts frames held for an L2TP entity not applied yet
	// (l2tp_held.go); one that outlives its bound is an inject drop.
	injectHeld  atomic.Uint64
	backupDrops atomic.Uint64
	// l2tpUnresolved counts arrivals inside a tunnel whose handle names
	// nothing this life programmed (rule 5: dropped, never guessed).
	l2tpUnresolved atomic.Uint64
	// Keepalive timeouts from bng_pppoe handed to the agent, and ones
	// for a session this driver does not hold.
	eventsForwarded atomic.Uint64
	eventsUnknown   atomic.Uint64
	// cgnat's ports-exhausted events handed to the agent, and ones for a
	// mapping this driver does not hold or holds for no session.
	natEventsForwarded atomic.Uint64
	natEventsUnknown   atomic.Uint64
}

func New(log *slog.Logger, cfg Config, parents map[uint32]string) *Driver {
	cfg = cfg.withDefaults()
	if parents != nil {
		cfg.Parents = parents
	}
	return &Driver{
		log:      log,
		sample:   logging.NewSampler(log),
		cfg:      cfg,
		circuits: newCircuitRegistry(),
		punts:    make(chan *cpriv1.UpFrame, cfg.PuntQueue),
		links:    map[string]bool{},
		evpn:     vxlanEvpn{remotes: map[string]netip.Addr{}, entities: map[string]*upv1.VxlanTerminator{}},
	}
}

func (d *Driver) Punts() <-chan *cpriv1.UpFrame { return d.punts }

// Run attaches and drains until ctx ends or the attachment breaks. One
// attachment lifetime per call; the caller owns retry and backoff, the
// same shape as the SCi and CPRi streams.
func (d *Driver) Run(ctx context.Context) error {
	// Launch mode: this driver supervises one VPP (ADR 0015) but does
	// not own its lifetime (ADR 0022): a live VPP is attached to, a
	// dead one is launched, and a VPP this Run launched outlives the
	// Run and the agent. The conf is rendered, never shipped.
	if d.cfg.LaunchVPP {
		if err := d.ensureVPP(); err != nil {
			// A relaunch that failed: no dataplane is coming to the
			// devices, so they stop saying one is there.
			d.carrierLost("the dataplane could not be launched")
			return err
		}
	}
	lifeBegan := time.Now()

	// One API connection per attachment lifetime: the capability query
	// resolves the region, then entity programming reuses the same
	// connection until teardown. No API socket means no entity
	// programming, which ApplyEntity reports per entity.
	var client apiClient
	if d.cfg.APISocket != "" {
		conn, err := connectVPP(d.cfg.APISocket)
		if err != nil {
			return fmt.Errorf("connect vpp api %s: %w", d.cfg.APISocket, err)
		}
		defer conn.Disconnect()
		// Ends before the Disconnect above, and with it every call in
		// flight (lifeconn.go).
		life, endLife := context.WithCancel(context.Background())
		defer endLife()

		caps, err := queryBounded(ctx, conn, queryCapabilities)
		if err != nil {
			return err
		}
		// bng_pppoe is optional (a CGNAT-only box runs without it);
		// its absence is the honest state the Hello then advertises
		// and the CP refuses PPPoE on (ADR 0032 point 5).
		if p, err := queryBounded(ctx, conn, queryPppoeCapabilities); err != nil {
			d.log.Warn("bng_pppoe is not available, pppoe will be refused by the cp", "err", err)
		} else {
			caps.Pppoe = p
			d.log.Info("bng_pppoe capabilities", "api_version", p.APIVersion,
				"lcp_echo_offload", p.LcpEchoOffload, "ipv4", p.IPv4, "ipv6", p.IPv6,
				"max_sessions", p.MaxSessions, "replace", p.Replace)
		}
		// bng_ipoe the same way (ADR 0036 point 6): without it IPoE is
		// not advertised and the CP refuses the DISCOVER.
		if p, err := queryBounded(ctx, conn, queryIpoeCapabilities); err != nil {
			d.log.Warn("bng_ipoe is not available, ipoe will be refused by the cp", "err", err)
		} else {
			caps.Ipoe = p
			d.log.Info("bng_ipoe capabilities", "api_version", p.APIVersion,
				"ipv4", p.IPv4, "ipv6", p.IPv6, "anti_spoof", p.AntiSpoof,
				"max_sessions", p.MaxSessions)
		}
		// bng_srg the same way (ADR 0041): without its NA responder and
		// RA sender nd_offload is not advertised and the CP refuses a
		// DHCPv6 admission on the group.
		if p, err := queryBounded(ctx, conn, querySrgCapabilities); err != nil {
			d.log.Warn("bng_srg is not available, resilience groups and nd offload will be refused", "err", err)
		} else {
			caps.Srg = p
			d.log.Info("bng_srg capabilities", "api_version", p.APIVersion,
				"arp_responder", p.ArpResponder, "na_responder", p.NaResponder,
				"ra_sender", p.RaSender, "ra_l2tp_link", p.RaL2tpLink, "max_groups", p.MaxGroups, "replace", p.Replace)
		}
		// bng_qos the same way (ADR 0060 point 8): without it, or
		// without VPP's policer plugin behind it, qos_policer is not
		// advertised and the CP refuses an admission under a profile
		// that names a policer.
		if p, err := queryBounded(ctx, conn, queryQosCapabilities); err != nil {
			d.log.Warn("bng_qos is not available, policed profiles will be refused by the cp", "err", err)
		} else {
			caps.Qos = p
			d.log.Info("bng_qos capabilities", "api_version", p.APIVersion,
				"policer", p.Policer, "max_policers", p.MaxPolicers,
				"scheduler", p.Scheduler, "max_schedulers", p.MaxSchedulers,
				"hierarchy", p.Hierarchy, "max_svlan_groups", p.MaxSvlanGroups)
		}
		// cgnat the same way (ADR 0062): without it, or without bng_qos
		// behind its owner rule, no nat mode is advertised and the CP
		// refuses a profile that names a pool on this UP.
		if p, err := queryBounded(ctx, conn, queryNatCapabilities); err != nil {
			d.log.Warn("cgnat is not available, nat pools will be refused by the cp", "err", err)
		} else {
			caps.Nat = p
			d.log.Info("cgnat capabilities", "api_version", p.APIVersion, "cp_centric", p.CpCentric,
				"max_pools", p.MaxPools, "max_mappings", p.MaxMappings,
				"filtering_eif", p.FilteringEif, "filtering_adf", p.FilteringAdf,
				"replace", p.Replace, "exhausted_event", p.ExhaustedEvent,
				"icmp_errors", p.IcmpErrors, "hairpinning", p.Hairpinning,
				"fragments", p.Fragments, "portless_refusal", p.PortlessRefusal,
				"block_ranges", p.BlockRanges, "destination_bypass", p.DestinationBypass)
		}
		// bng_l2tp the same way (design/l2tp.md, "The driver"): without
		// it every L2TP bit is false and the entities are refused.
		if p, err := queryBounded(ctx, conn, queryL2tpCapabilities); err != nil {
			d.log.Warn("bng_l2tp is not available, l2tp will be refused by the cp", "err", err)
		} else {
			caps.L2tp = p
			d.log.Info("bng_l2tp capabilities", "api_version", p.APIVersion, "lns", p.Lns,
				"lac_bridge", p.LacBridge, "underlay_ip4", p.UnderlayIP4, "underlay_ip6", p.UnderlayIP6,
				"data_sequencing", p.DataSequencing, "control_rate_limit", p.ControlRateLimit,
				"dscp_marking", p.DscpMarking, "lcp_echo_offload", p.LcpEchoOffload,
				"control_punt", p.ControlPunt, "max_tunnels", p.MaxTunnels, "max_sessions", p.MaxSessions)
		}
		// The vxlan plugin the same way (ADR 0091 point 2): without it
		// TRANSPORT_VXLAN is not advertised and a terminator is refused.
		// Read before the adoption, which dumps its tunnels.
		if err := queryVxlan(conn); err != nil {
			d.log.Warn("vxlan is not available, vxlan terminators will be refused by the cp", "err", err)
		} else {
			caps.Vxlan = true
			d.log.Info("vxlan available, terminators are held")
		}
		// bng_l2gw the same way (ADR 0091 point 5): without it the L2GW
		// technology is not advertised and its circuits and lines are
		// refused.
		if p, err := queryBounded(ctx, conn, queryL2gwCapabilities); err != nil {
			d.log.Warn("bng_l2gw is not available, l2gw circuits will be refused by the cp", "err", err)
		} else {
			caps.L2gw = p
			d.log.Info("bng_l2gw capabilities", "api_version", p.APIVersion, "punt", p.Punt)
		}
		// VPP's lacp plugin the same way (ADR 0111): without it a role
		// bound to several devices cannot be made a port.
		if ok, err := queryBounded(ctx, conn, queryAggregation); err != nil {
			d.log.Warn("the lacp plugin is not available, a port of several devices will be refused", "err", err)
		} else {
			caps.Aggregation = ok
		}
		d.mu.Lock()
		d.caps = caps
		d.mu.Unlock()
		d.log.Info("bng_punt capabilities", "api_version", caps.APIVersion, "shm_version", caps.ShmVersion,
			"punt_rings", caps.NPuntRings, "ring_size", caps.PuntRingSize,
			"slot_size", caps.SlotSize, "protocols", caps.SupportedProtocols,
			"already_attached", caps.Attached)
		client = newGovppClient(lifeConn{Connection: conn, life: life})
		if d.cfg.LaunchVPP {
			d.learnPID(ctx, conn)
		}
	}

	shmPath, socketPath, err := d.resolvePaths()
	if err != nil {
		return err
	}

	att, err := attach(shmPath, socketPath)
	if err != nil {
		return err
	}

	d.mu.Lock()
	d.att = att
	d.client = client
	d.adopting = true
	d.mu.Unlock()

	// New attachment: every handle the registry knew belonged to the
	// previous attachment and may be stale, so the registry empties
	// FIRST and is rebuilt from what the dataplane actually holds
	// (adoption, ADR 0022). Only then does the epoch callback hand the
	// agent the dataplane's identity: it re-applies its mirror, which
	// programs nothing where adoption matched and everything where the
	// dataplane is new.
	d.circuits.reset()
	// The groups too: a group the last life programmed is not in a new
	// VPP, and reconciling against it deletes what the plugin never
	// had ("No such entry") and fails every circuit on its ports until
	// a retry (found by the routing check on tests/03: VPP killed on a
	// group member). Adoption refills what the dataplane holds.
	d.srgMu.Lock()
	d.srgs = nil
	d.srgMu.Unlock()
	// And the gates: a new VPP holds every port active until adoption
	// reads otherwise.
	d.groupMu.Lock()
	d.gated = nil
	d.l2tpGated = nil
	d.ipoeGated = nil
	d.groupMu.Unlock()
	// And bng_l2tp's handles: they are the last life's indices, and a
	// punt resolved through one would name the wrong entity.
	d.l2tpMu.Lock()
	d.l2tp = nil
	d.l2tpMu.Unlock()
	rep, err := d.adopt(ctx, client)
	d.mu.Lock()
	d.adopting = false
	// The groups are this attachment's own from here (SrgStatuses).
	d.detached = err != nil
	d.mu.Unlock()
	if err != nil {
		return err
	}
	d.log.Info("dataplane adopted", "ports_adopted", rep.PortsAdopted,
		"ports_created", rep.PortsCreated, "circuits", rep.Circuits,
		"core_interfaces", rep.CoreIfs, "vrfs", rep.Vrfs, "sessions", rep.Sessions,
		"pppoe_sessions", rep.Pppoe, "groups", rep.Groups, "mirrors", rep.Mirrors,
		"nat_pools", rep.NatPools, "nat_mappings", rep.NatMappings, "l2tp", rep.L2tp,
		"vxlan_terminators", rep.Terminators, "unknown", rep.Unknown)
	if d.cfg.OnEpoch != nil {
		// The callback is the agent's restore of its mirror. Into a
		// dataplane that held no session it is the reprogramming after
		// a forwarding plane reset, and the sessions it puts back say
		// so to their BFD peers (rfc5880 6.8.15). A dataplane an agent
		// restart found running holds its sessions, adoption claims
		// them and nothing is added.
		d.restoringLost.Store(rep.Sessions == 0)
		d.cfg.OnEpoch(att.identity())
		d.restoringLost.Store(false)
	}
	// The keepalive timeouts of this epoch's sessions, for as long as
	// the attachment lives (the watch ends with ctx).
	if client != nil && d.PuntCapabilities().Pppoe != nil {
		d.watchKeepalives(ctx, client)
	}
	if client != nil && d.ipoeBfd() {
		d.watchIpoeBfd(ctx, client)
	}
	if srg := d.PuntCapabilities().Srg; client != nil && srg != nil && srg.NdProbe {
		d.watchUnreachable(ctx, client)
	}
	if l2tp := d.PuntCapabilities().L2tp; client != nil && l2tp != nil && l2tp.LcpEchoOffload {
		d.watchL2tpKeepalives(ctx, client)
	}
	// And cgnat's ports-exhausted events (ADR 0062), when the plugin
	// raises them.
	if nat := d.PuntCapabilities().Nat; client != nil && nat != nil && nat.ExhaustedEvent {
		d.watchNatEvents(ctx, client)
	}
	// The ports' links, for as long as this attachment lives: the
	// groups it adopted and the ones the agent applies into it follow
	// them (links.go), and the next attachment opens its own watch.
	attachCtx, endAttach := context.WithCancel(ctx)
	defer endAttach()
	d.watchLinks(attachCtx)
	d.watchDPDKLinks(attachCtx, client)
	d.watchAggregates(attachCtx, client)
	d.mu.Lock()
	d.endAttach = endAttach
	pid := d.vppPID
	d.mu.Unlock()

	// The attached VPP's exit ends the attachment the moment the
	// kernel knows of it, so the next Run relaunches at once. Before
	// this the exit was logged by the launcher's reaper 0.2 s after a
	// kill and acted on only when the liveness check below next found
	// the API socket refusing, 1.3 to 2.7 s later (rule 15; context
	// research/dataplane-restart-without-interface-loss.md, DRI-3).
	if pid > 0 {
		gone, err := processGone(pid, attachCtx.Done())
		if err != nil { // covskip: a pid VPP named itself by is refused a pidfd only for want of descriptors or memory
			d.log.Warn("vpp's exit is not watched, the liveness check finds a dead one", "pid", pid, "err", err)
		} else {
			go func() {
				select {
				case <-gone:
					d.mu.Lock()
					var reaped chan struct{}
					if d.reapedPID == pid {
						reaped = d.reaped
					}
					d.mu.Unlock()
					if reaped != nil {
						// Its reaper returns from wait(2) on the
						// same exit; an adopted VPP has none.
						<-reaped
					}
					d.mu.Lock()
					d.died = !d.stopAsked
					died := d.died
					d.mu.Unlock()
					if died && time.Since(lifeBegan) < HealthyLife {
						// Dead again before it had lasted: a failed
						// relaunch, not a restart to ride out.
						d.carrierLost("the dataplane died before it had run " + HealthyLife.String())
					}
					endAttach()
				case <-attachCtx.Done():
				}
			}()
		}
	}

	d.log.Info("vpp punt attached", "shm", shmPath,
		"punt_rings", att.header.NPuntRings, "ring_size", att.header.PuntRingSize,
		"slot_size", att.header.SlotSize)

	defer func() {
		d.mu.Lock()
		d.att = nil
		d.detached = true
		d.client = nil
		d.vppPID = 0
		d.endAttach = nil
		d.died, d.stopAsked = false, false
		d.mu.Unlock()
		att.Close()
	}()

	// The eventfd read parks in the runtime poller and only unblocks on
	// data or on close, so the end of the attachment (ctx, or the
	// operator's restart) closes it.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-attachCtx.Done():
			att.puntEvent.Close()
		case <-stop:
		}
	}()

	// Anything already queued before we attached is ours to drain: VPP
	// keeps punting whether or not a driver is listening.
	d.drain(att)

	// The eventfds are this process's own copies, so VPP dying does NOT
	// close them and a silent dataplane is indistinguishable from a
	// dead one by the fd alone. The deadline turns silence into a
	// periodic region identity check: a restarted VPP recreates the
	// region file, and a changed identity ends this epoch.
	for {
		_ = att.puntEvent.SetReadDeadline(time.Now().Add(livenessInterval))
		if _, err := waitEvent(att.puntEvent); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if attachCtx.Err() != nil {
				d.mu.Lock()
				died, exit := d.died, d.vppExit
				d.mu.Unlock()
				if !died {
					return errStoppedForRestart
				}
				if exit != "" {
					return fmt.Errorf("vpp died (%s)", exit)
				}
				return errors.New("vpp died")
			}
			if errors.Is(err, os.ErrDeadlineExceeded) {
				if !att.regionAlive(shmPath) {
					return fmt.Errorf("shm region %s was replaced: vpp restarted", shmPath)
				}
				// A VPP that died and was not restarted leaves the
				// region file in place, so the identity check alone
				// never notices (found by the recovery suite's
				// vpp-kill case). The API socket refusing is the
				// signal; the next Run relaunches or re-attaches.
				if d.cfg.APISocket != "" && !apiAlive(d.cfg.APISocket) {
					d.mu.Lock()
					exit := d.vppExit
					d.mu.Unlock()
					if exit != "" {
						return fmt.Errorf("vpp api %s not answering: vpp died (%s)", d.cfg.APISocket, exit)
					}
					return fmt.Errorf("vpp api %s not answering: vpp died", d.cfg.APISocket)
				}
				continue
			}
			return fmt.Errorf("punt eventfd: %w", err)
		}
		d.drain(att)
	}
}

// establishPorts registers this epoch's parent ports. Host-ports mode
// creates each af_packet interface over binapi, down until its
// DataplanePort applies (ports.go), so the driver is the only author
// of the name-to-handle map; the static Parents map registers a
// hand-pointed VPP's interfaces as they are.
func (d *Driver) establishPorts(ctx context.Context, client apiClient) error {
	if len(d.cfg.HostPorts) > 0 || len(d.cfg.Launch.DPDK) > 0 || len(d.cfg.Aggregates) > 0 {
		if client == nil {
			return errors.New("vpp driver: host-ports and dpdk ports need the api socket")
		}
		for ifname, role := range d.cfg.HostPorts {
			if err := d.createHostPort(ctx, client, ifname, role); err != nil {
				return err
			}
		}
		return nil
	}
	// The stand-in's interfaces are someone else's (a hand-pointed
	// VPP): the driver neither holds them down nor waits for their
	// DataplanePort, which, when it comes, still sets the MTU.
	for idx, name := range d.cfg.Parents {
		mac := net.HardwareAddr(nil)
		if client != nil {
			if m, err := client.InterfaceMAC(ctx, idx); err == nil {
				mac = m
			}
		}
		d.circuits.addParent(idx, name, mac)
		d.circuits.setNamed(name, true)
	}
	return nil
}

// resolvePaths merges explicit configuration over what the capability
// query reported; explicit wins so a lab can point at a second VPP.
func (d *Driver) resolvePaths() (shmPath, socketPath string, err error) {
	shmPath, socketPath = d.cfg.ShmPath, d.cfg.SocketPath

	d.mu.Lock()
	caps := d.caps
	d.mu.Unlock()
	if shmPath == "" {
		shmPath = caps.ShmPath
	}
	if socketPath == "" {
		socketPath = caps.EventSocket
	}

	if shmPath == "" || socketPath == "" {
		return "", "", errors.New(
			"vpp driver: no shm path: set api= to ask the plugin, or give shm= and socket=")
	}
	return shmPath, socketPath, nil
}

// PuntCapabilities reports what the last bng_punt capability query
// returned; zero until a query has succeeded.
func (d *Driver) PuntCapabilities() Capabilities {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.caps
}

// Capabilities is the Hello advertisement this dataplane earns (ADR
// 0032 point 5, ADR 0036 point 6): an access technology only when its
// plugin answered the capability query (IPoE from bng_ipoe, PPPoE and
// the echo offload from bng_pppoe), so a CP refuses what this box
// cannot forward and count. Before the first query it advertises the
// dataplane's name alone, and the agent re-associates once the attach
// says more.
func (d *Driver) Capabilities() *upv1.Capabilities {
	d.mu.Lock()
	defer d.mu.Unlock()
	caps := &upv1.Capabilities{
		Dataplane: "vpp",
		Transports: []upv1.Transport{upv1.Transport_TRANSPORT_UNTAGGED,
			upv1.Transport_TRANSPORT_DOT1Q, upv1.Transport_TRANSPORT_QINQ},
		PluginVersions: map[string]string{},
		// ADR 0049 point 5: only a VPP this driver launches is one it
		// may stop and start again.
		DataplaneRestart: d.cfg.LaunchVPP,
		// ADR 0057 point 7: a label table the namespace can hold.
		Mpls: d.mplsAvailable(),
	}
	if d.caps.ShmVersion != 0 {
		// The api version from 1.1, which made the enable idempotent
		// (ADR 0047); an older plugin answers none.
		caps.PluginVersions["bng_punt"] = fmt.Sprintf("shm-v%d", d.caps.ShmVersion)
		if v := d.caps.APIVersion; v != 0 {
			caps.PluginVersions["bng_punt"] = fmt.Sprintf("%d.%d shm-v%d", v>>16, v&0xffff, d.caps.ShmVersion)
		}
		// The server CPRi (ADR 0039 points 2 and 3) is bng_punt's: the
		// per-interface enable on an uplink and the routed inject of
		// shm version 2, which attach refused if the plugin lacked it.
		caps.ServerCpri = true
	}
	if p := d.caps.Ipoe; p != nil {
		caps.PluginVersions["bng_ipoe"] = fmt.Sprintf("%d.%d", p.APIVersion>>16, p.APIVersion&0xffff)
		caps.AccessTechnologies = append(caps.AccessTechnologies, upv1.AccessTechnology_ACCESS_TECHNOLOGY_IPOE)
		caps.MaxSessions = uint64(p.MaxSessions)
	}
	// Contract v0.5 (ADR 0042 point 5) and its amendment: IPv6 is one
	// bit for the UP, true when every loaded session plugin forwards,
	// filters and counts it; a box with one plugin that does not
	// advertises nothing, and the CP refuses the family at admission.
	caps.Ipv6 = (d.caps.Ipoe != nil || d.caps.Pppoe != nil) &&
		(d.caps.Ipoe == nil || d.caps.Ipoe.IPv6) && (d.caps.Pppoe == nil || d.caps.Pppoe.IPv6)
	if p := d.caps.Srg; p != nil {
		caps.PluginVersions["bng_srg"] = fmt.Sprintf("%d.%d", p.APIVersion>>16, p.APIVersion&0xffff)
		// ADR 0041: the RA per circuit and the gateway NS answered on
		// the UP, advertised together as one bit.
		caps.NdOffload = p.NaResponder && p.RaSender
		// Contract v0.15 (ADR 0069 point 9): bng_srg's own answer, so a
		// member whose plugin lacks it refuses the group by name.
		caps.SrgLocalAddresses = p.LocalAddress
		// Contract v0.21 (ADR 0104): a prefix of its own to one IPoE
		// subscriber needs the RA to that subscriber alone (bng_srg)
		// and the prefix routed to its session and admitted as its
		// source (bng_ipoe's framed routes, in IPv6).
		caps.IpoeSlaac = p.RaSender && p.RaEtherLink && d.caps.Ipoe != nil && d.caps.Ipoe.IPv6 && d.caps.Ipoe.FramedRoutes
		// Contract v0.22 (ADR 0105): a Router Solicitation as a
		// session's start needs its copy punted (bng_srg toward a
		// bng_punt that knows the protocol), and the probe that ends
		// such a session.
		caps.IpoeRsTrigger = caps.IpoeSlaac && p.RsPunt && p.NdProbe && d.caps.Supports(protoNDRS)
	}
	// Contract v0.23 (ADR 0109): a BFD session per IPoE subscriber is
	// bng_ipoe's own, with the per-group gate it is held by.
	caps.IpoeBfd = d.caps.Ipoe != nil && d.caps.Ipoe.Bfd && d.caps.Ipoe.GroupGate
	// Contract v0.31 (ADR 0129): one bit, true when every loaded session
	// plugin holds a session to its access line and bng_srg advertises
	// to each line.
	caps.AnyInnerVlan = (d.caps.Ipoe != nil || d.caps.Pppoe != nil) &&
		(d.caps.Ipoe == nil || d.caps.Ipoe.AnyInnerVlan) && (d.caps.Pppoe == nil || d.caps.Pppoe.AnyInnerVlan) &&
		d.caps.Srg != nil && d.caps.Srg.RaLinkInnerVlan
	// Contract v0.24 (ADR 0111): a port of several devices is VPP's
	// bond with its lacp plugin.
	caps.PortAggregation = d.caps.Aggregation
	// Contract v0.30 (ADR 0127): the devices a port's configuration
	// names are bound at a launch, which only a driver that launches
	// VPP makes.
	caps.PortDevices = d.cfg.LaunchVPP
	// The rings are startup.conf's, so a driver that launches VPP sizes
	// them (ADR 0148).
	caps.PortDescriptors = d.cfg.LaunchVPP
	if p := d.caps.Pppoe; p != nil {
		caps.PluginVersions["bng_pppoe"] = fmt.Sprintf("%d.%d", p.APIVersion>>16, p.APIVersion&0xffff)
		caps.AccessTechnologies = append(caps.AccessTechnologies, upv1.AccessTechnology_ACCESS_TECHNOLOGY_PPPOE)
		caps.LcpEchoOffload = p.LcpEchoOffload
		if caps.MaxSessions == 0 || uint64(p.MaxSessions) < caps.MaxSessions {
			caps.MaxSessions = uint64(p.MaxSessions)
		}
	}
	// Contract v0.7 and v0.8 (ADR 0060 point 8): one bit each, bng_qos's
	// own answer, and every loaded session plugin takes the policer or
	// the scheduler on its add; a box where one does not advertises
	// nothing and the CP refuses a policed or shaped profile at
	// admission.
	if p := d.caps.Qos; p != nil {
		caps.PluginVersions["bng_qos"] = fmt.Sprintf("%d.%d", p.APIVersion>>16, p.APIVersion&0xffff)
		// bng_l2tp terminates an LNS's sessions, so it is one of them.
		caps.QosPolicer = p.Policer && (d.caps.Ipoe == nil || d.caps.Ipoe.QosPolicer) &&
			(d.caps.Pppoe == nil || d.caps.Pppoe.QosPolicer) && (d.caps.L2tp == nil || d.caps.L2tp.QosPolicer)
		caps.QosScheduler = p.Scheduler && (d.caps.Ipoe == nil || d.caps.Ipoe.QosScheduler) &&
			(d.caps.Pppoe == nil || d.caps.Pppoe.QosScheduler) && (d.caps.L2tp == nil || d.caps.L2tp.QosScheduler)
		// Contract v0.9 (ADR 0060 point 5): the port tree, the same rule.
		caps.QosHierarchy = p.Hierarchy && (d.caps.Ipoe == nil || d.caps.Ipoe.QosHierarchy) &&
			(d.caps.Pppoe == nil || d.caps.Pppoe.QosHierarchy)
	}
	// Contract v0.15 (ADR 0073 point 8; design/l2tp.md "The contract"):
	// bng_l2tp's own bits, and nothing L2TP at all when its control is
	// not redirected here, since a tunnel the CP cannot hear is no
	// tunnel. The LAC needs the bridge to bng_pppoe; the LNS and the
	// L2TP transport need the terminating mode. The LNS technology also
	// needs bng_l2tp's own echo offload: an LNS that cannot offload the
	// LCP echo is not served (design/l2tp.md reading 12, L2TP-TR-8), so
	// no session of one is placed here. The Hello's lcp_echo_offload bit
	// stays bng_pppoe's answer.
	if p := d.caps.L2tp; p != nil {
		caps.PluginVersions["bng_l2tp"] = fmt.Sprintf("%d.%d", p.APIVersion>>16, p.APIVersion&0xffff)
		if p.ControlPunt && (p.Lns || p.LacBridge) {
			if p.LacBridge {
				caps.AccessTechnologies = append(caps.AccessTechnologies, upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2TP_LAC)
			}
			if p.Lns && p.LcpEchoOffload {
				caps.AccessTechnologies = append(caps.AccessTechnologies, upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2TP_LNS)
				// The transport follows the technology (ADR 0087 point
				// 12): a tunnel group's circuit is placed only on a
				// member that can serve what arrives on it.
				caps.Transports = append(caps.Transports, upv1.Transport_TRANSPORT_L2TP)
			}
			caps.L2TpDataSequencing = p.DataSequencing
			caps.L2TpControlRateLimit = p.ControlRateLimit
			caps.L2TpDscpMarking = p.DscpMarking
			if p.UnderlayIP4 {
				caps.L2TpUnderlayFamilies = append(caps.L2TpUnderlayFamilies, upv1.IpFamily_IP_FAMILY_IPV4)
			}
			if p.UnderlayIP6 {
				caps.L2TpUnderlayFamilies = append(caps.L2TpUnderlayFamilies, upv1.IpFamily_IP_FAMILY_IPV6)
			}
		}
	}
	// Contract v0.16 (ADR 0091 point 2): a terminator is placed only on
	// a member that holds one, so the transport is advertised only when
	// the vxlan plugin answered.
	if d.caps.Vxlan {
		caps.Transports = append(caps.Transports, upv1.Transport_TRANSPORT_VXLAN)
		// The dataplane's half of vxlan_evpn, a tunnel with no remote, is
		// the same patch (queryVxlan); the agent clears it when the
		// routing stack does not learn remotes.
		caps.VxlanEvpn = true
	}
	// Contract v0.18 (ADR 0091 point 5): L2GW circuits and lines are
	// placed only where bng_l2gw answered and its trigger reaches the CP.
	if p := d.caps.L2gw; p != nil {
		caps.PluginVersions["bng_l2gw"] = fmt.Sprintf("%d.%d", p.APIVersion>>16, p.APIVersion&0xffff)
		if p.Punt {
			caps.AccessTechnologies = append(caps.AccessTechnologies, upv1.AccessTechnology_ACCESS_TECHNOLOGY_L2GW)
		}
	}
	// Contract v0.10 (ADR 0062): CP_CENTRIC only when cgnat answered
	// cp_centric, which it does with bng_qos resolved (the owner rule);
	// UP_CENTRIC is unbuilt and never advertised.
	if p := d.caps.Nat; p != nil {
		caps.PluginVersions["cgnat"] = fmt.Sprintf("%d.%d", p.APIVersion>>16, p.APIVersion&0xffff)
		if p.CpCentric {
			caps.NatModes = append(caps.NatModes, upv1.NatMode_NAT_MODE_CP_CENTRIC)
			caps.MaxNatMappings = uint64(p.MaxMappings)
		}
	}
	return caps
}

// drain empties every punt ring. Each ring is single-producer (one VPP
// thread) and single-consumer (this loop), so no locking is involved.
func (d *Driver) drain(att *attachment) {
	for i := range att.puntRings {
		r := &att.puntRings[i]
		for {
			head := r.loadHead()
			tail := r.loadTail()
			for ; tail != head; tail++ {
				d.handleDescriptor(att, r, tail)
			}
			r.storeTail(tail)

			// Clear after draining, then look again: a frame enqueued
			// between the head read and the clear found the flag still
			// set, so its producer sent no wakeup and this re-check is
			// the only thing that catches it.
			r.clearInterrupt()
			if r.loadHead() == tail {
				break
			}
		}
	}
}

func (d *Driver) handleDescriptor(att *attachment, r *ring, seq uint64) {
	desc := parsePuntDesc(r.desc(seq))

	frame, err := att.frameBytes(desc)
	if err != nil {
		d.translateFail.Add(1)
		d.sample.Error("punt descriptor rejected", "err", err)
		return
	}

	if desc.Kind != puntKindInterface {
		// An arrival inside a tunnel (ADR 0080 points 5 and 7): the
		// handle resolves to the entity ids or the frame is dropped and
		// counted (rule 5); a tunnel's or circuit's group that is backup
		// here gates it at this edge, as a backup port's punts are, so
		// the CP never sees a message twice.
		up, group, err := d.l2tpUpFrame(desc, frame)
		if err != nil {
			d.l2tpUnresolved.Add(1)
			d.sample.Error("l2tp punt dropped", "err", err)
			return
		}
		if d.groupBackupHere(group) {
			d.backupDrops.Add(1)
			return
		}
		up.PuntClass = puntClassToCPRi(desc.Class)
		d.queuePunt(up)
		return
	}

	up, err := toUpFrame(desc, frame, d.circuits)
	if err != nil {
		d.translateFail.Add(1)
		d.sample.Error("punt frame dropped", "err", err,
			"sw_if_index", desc.SwIfIndex, "protocol", desc.Protocol)
		return
	}
	// A backup member of a resilience group generates no control
	// packets for its subscribers (TR-459 R-108, SRG-10): the access
	// network floods the subscriber's broadcasts to every member, and
	// a punt from here would have the CP answer through the backup.
	// Gated at this edge, at control-plane rate, so the plugin stays
	// state-free; a port punts unless every group of it is backup here
	// (ADR 0065 point 3: with two groups of opposite states on the
	// port, the CP's Place stage drops the punt of the member that is
	// not the chosen group's active). A core_interface arrival (a
	// server's reply, ADR 0039 point 2) is not a subscriber's and is
	// never gated: the route to the gateway is the active member's, and
	// one that reaches a backup in the 4.5.47.2 overlap is matched by
	// transaction at the CP. A terminator is gated as a port: its groups
	// list it as a logical port (design/vxlan.md "The backup gate").
	if parent := arrivalParent(up.GetCircuit()); parent != "" && d.allGroupsBackupOnPort(parent) {
		d.backupDrops.Add(1)
		return
	}

	// The class the plugin read from the message type rides to the CP,
	// whose queues drop by it (contract v0.20, ADR 0099). This queue
	// does not: it has not dropped a frame in any measured storm.
	up.PuntClass = puntClassToCPRi(desc.Class)
	d.queuePunt(up)
}

// queuePunt is the UP's one punt queue (ADR 0010): full sheds the
// OLDEST frame and counts it, because the ring must keep draining
// while the CPRi stream waits on the CP, and the oldest control frame
// is the one its client has most likely retransmitted or given up on.
// The drain is the only producer, so the high-water mark needs no CAS.
func (d *Driver) queuePunt(up *cpriv1.UpFrame) {
	for {
		select {
		case d.punts <- up:
			d.puntedFrames.Add(1)
			if n := uint64(len(d.punts)); n > d.queueHigh.Load() {
				d.queueHigh.Store(n)
			}
			return
		default:
		}
		select {
		case old := <-d.punts:
			d.sample.Warn("punt queue full, oldest frame dropped", "dropped", d.queueDrops.Add(1),
				"protocol", old.GetProtocol().String())
		default: // covskip: only the CPRi stream taking a frame between the two selects lands here, and the loop then just retries
		}
	}
}

// Inject transmits a CP frame. Called on the CPRi receive path, so it
// never blocks: a full egress ring drops and counts.
//
// The whole body runs under one lock hold, deliberately. Run's teardown
// nils d.att under the same lock before it unmaps the region, so an
// Inject either finishes against a live mapping or sees nil; splitting
// the lookup from the ring write would leave a window where a VPP
// restart unmaps the region mid-write. The lock also makes this the
// single producer the egress ring's SPSC contract requires.
func (d *Driver) Inject(frame *cpriv1.CpFrame) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	att := d.att
	if att == nil {
		d.injectDrops.Add(1)
		return errors.New("vpp driver: not attached")
	}

	var (
		payload []byte
		// swIfIndex is the transmit interface, or the IPv4 table id
		// when flags carries the route flag.
		swIfIndex uint32
		flags     uint16
		err       error
	)
	if target, ok := frame.GetTarget().(*cpriv1.CpFrame_NetworkInstance); ok {
		// Contract v0.4 (ADR 0039 point 2): the payload is an IPv4
		// packet the plugin looks up in the instance's table and
		// forwards by its own FIB, sourced from an address this box
		// holds there (a relay's giaddr). The Vrf id is resolved at
		// this edge and an unknown one is refused by name, never
		// routed in table 0 by accident (rule 5).
		payload, swIfIndex, err = d.routedInject(target.NetworkInstance, frame.GetPayload())
		if err != nil {
			d.injectDrops.Add(1)
			return err
		}
		flags = egressFlagRoute
	} else if isL2tpTarget(frame) {
		// Contract v0.15 (ADR 0073 point 6, ADR 0080 point 6): the
		// payload as the CP wrote it, addressed by the handle of the
		// tunnel or session it named; bng_l2tp builds everything
		// outside it. An entity this driver does not hold yet has its
		// frame held until the apply lands (l2tp_held.go); anything
		// else is refused by name.
		swIfIndex, flags, err = d.l2tpInject(frame)
		if errors.Is(err, errL2tpNotHeld) {
			kept, retry := d.hold(frame, time.Now())
			if kept {
				return nil
			}
			if retry { // covskip: only when an apply lands between l2tpInject's refusal and hold's second look; hold's answer is TestWhatIsHeldForAnL2tpEntityKeepsItsBounds'
				swIfIndex, flags, err = d.l2tpInject(frame)
			}
		}
		if err != nil {
			d.injectDrops.Add(1)
			return err
		}
		payload = frame.GetPayload()
	} else {
		payload, swIfIndex, err = d.framedInject(frame)
		if err != nil {
			d.injectDrops.Add(1)
			return err
		}
	}
	if uint32(len(payload)) > att.header.SlotSize {
		// Truncating a control frame would produce a subtly broken
		// packet on the wire; refusing is the honest failure.
		d.injectDrops.Add(1)
		return fmt.Errorf("vpp driver: frame of %d bytes exceeds slot size %d",
			len(payload), att.header.SlotSize)
	}

	r := &att.egressRing
	head := r.loadHead()
	tail := r.loadTail()
	if head-tail >= r.size {
		d.injectDrops.Add(1)
		return errors.New("vpp driver: egress ring full")
	}

	slot := head & (r.size - 1)
	offset := uint64(att.header.EgressDataOffset) + slot*uint64(att.header.SlotSize)
	copy(att.region[offset:offset+uint64(len(payload))], payload)

	putEgressDesc(r.desc(head), uint32(offset), swIfIndex, uint16(len(payload)), flags)

	// Release: the descriptor and frame must be visible before the head
	// that advertises them.
	r.storeHead(head + 1)

	if r.takeInterrupt() {
		if err := signalEvent(att.egressEvent); err != nil {
			return fmt.Errorf("vpp driver: signal egress: %w", err)
		}
	}

	d.injected.Add(1)
	return nil
}

// isL2tpTarget reports whether a frame is addressed to a tunnel or a
// session entity rather than a circuit or an instance.
func isL2tpTarget(frame *cpriv1.CpFrame) bool {
	switch frame.GetTarget().(type) {
	case *cpriv1.CpFrame_TunnelEntity, *cpriv1.CpFrame_SessionEntity:
		return true
	}
	return false
}

// routedInject checks a network_instance target's payload and resolves
// the instance to this node's table: "" is the default instance, table
// 0 by VPP's own convention; a named instance must be a programmed
// Vrf. Caller holds d.mu.
func (d *Driver) routedInject(instance string, payload []byte) ([]byte, uint32, error) {
	// The family is the payload's own (ADR 0040 point 11): the plugin
	// reads the same nibble to pick the table family and the lookup.
	if len(payload) < 20 || (payload[0]>>4 != 4 && payload[0]>>4 != 6) ||
		(payload[0]>>4 == 6 && len(payload) < 40) {
		return nil, 0, errors.New("vpp driver: routed inject payload is not an ipv4 or ipv6 packet")
	}
	table := uint32(0)
	if instance != "" {
		t, ok := d.circuits.vrfTable(instance)
		if !ok {
			return nil, 0, fmt.Errorf("vpp driver: unknown network instance %q", instance)
		}
		table = t
	}
	return payload, table, nil
}

// framedInject builds the Ethernet frame for a circuit target. The CP
// is L2-ignorant: the payload starts at the IP header and THIS is where
// the Ethernet header comes into existence, from identity only the UP
// holds (cp-component-architecture.md, gateway identity). The transmit
// port and encapsulation come from the programmed circuit (ac_id) or
// the vlan arrival context. Caller holds d.mu.
func (d *Driver) framedInject(frame *cpriv1.CpFrame) ([]byte, uint32, error) {
	var (
		swIfIndex    uint32
		portName     string
		outer, inner uint16
	)
	// An arrival on a port says its VLAN ids and not the outer tag's
	// type, which is the circuit's.
	tpid := uint16(tpidDot1q)
	if acID := frame.GetCircuit().GetAcId(); acID != "" {
		c, ok := d.circuits.circuitByAC(acID)
		if !ok {
			return nil, 0, fmt.Errorf("vpp driver: unknown circuit %q", acID)
		}
		idx, ok := d.circuits.PortIndex(c.PortName)
		if !ok {
			return nil, 0, fmt.Errorf("vpp driver: circuit %q port %q unresolved", acID, c.PortName)
		}
		swIfIndex, portName, tpid = idx, c.PortName, c.outerTPID()
		// Tags: prefer the ARRIVAL context (the exact encapsulation the
		// subscriber spoke on; the only correct answer for untagged,
		// single-tag, QinQ and inner-vlan-any alike), fall back to the
		// circuit's programmed tags for CP-originated frames that have
		// no arrival.
		var arrived bool
		if outer, inner, arrived = arrivalVids(frame.GetCircuit()); !arrived && c.OwnsSubif {
			outer = uint16(c.SubID >> 12)
			inner = uint16(c.SubID & 0xfff)
		}
	} else if parent := arrivalParent(frame.GetCircuit()); parent != "" {
		idx, ok := d.circuits.PortIndex(parent)
		if !ok {
			return nil, 0, fmt.Errorf("vpp driver: unknown port %q", parent)
		}
		swIfIndex, portName = idx, parent
		outer, inner, _ = arrivalVids(frame.GetCircuit())
	} else {
		return nil, 0, errors.New("vpp driver: inject frame has neither ac_id nor an arrival parent")
	}

	// Source MAC: the frame's group's virtual MAC, or the port's one
	// active group's, or the port's own identity (TR-459 4.4.6: the MAC
	// the subscriber talks to must not change across a switchover;
	// injectSourceMAC). The CP names the group, never the MAC.
	srcMAC, err := d.injectSourceMAC(portName, frame.GetSrgId())
	if err != nil {
		return nil, 0, fmt.Errorf("vpp driver: %w", err)
	}

	payload, err := buildEthernet(frame.GetProtocol(), frame.GetClientMac(), srcMAC, tpid, outer, inner,
		frame.GetPayload())
	if err != nil {
		return nil, 0, fmt.Errorf("vpp driver: %w", err)
	}
	return payload, swIfIndex, nil
}

// Stats reports what the driver has moved and shed since it started,
// read off the punt path; the punt show renders it (vbng #301), so a
// storm names where a frame was lost on the UP: bng_punt's own
// counters in the errors show say what reached the ring, these say
// what left it.
type Stats struct {
	// Punted counts frames queued toward the CP, QueueDrops the oldest
	// of them shed from a full queue before the CPRi stream took them.
	Punted     uint64 `json:"punted"`
	QueueDrops uint64 `json:"queue_drops"`
	// QueueDepth, QueueCapacity and QueueHighWater are the queue now,
	// its bound (punt-queue) and the deepest it has been.
	QueueDepth     uint64 `json:"queue_depth"`
	QueueCapacity  uint64 `json:"queue_capacity"`
	QueueHighWater uint64 `json:"queue_high_water"`
	// TranslateFail counts descriptors and frames dropped at this edge
	// (an unresolvable interface, rule 5; a bad descriptor).
	TranslateFail uint64 `json:"translate_failed"`
	Injected      uint64 `json:"injected"`
	InjectDrops   uint64 `json:"inject_drops"`
	// InjectHeld counts frames held for an L2TP tunnel or session
	// whose apply had not landed yet; a held frame that outlives its
	// two seconds is counted in InjectDrops as well.
	InjectHeld uint64 `json:"inject_held"`
	// BackupDrops counts punts dropped because the port's resilience
	// group is backup here (R-108).
	BackupDrops uint64 `json:"backup_drops"`
	// L2tpUnresolved counts arrivals inside a tunnel whose handle names
	// no tunnel, session or circuit this VPP life programmed, dropped.
	L2tpUnresolved uint64 `json:"l2tp_unresolved"`
	// EventsForwarded and EventsUnknown count bng_pppoe's keepalive
	// timeouts handed to the agent and those for no session of ours.
	EventsForwarded uint64 `json:"events_forwarded"`
	EventsUnknown   uint64 `json:"events_unknown"`
	// NatEventsForwarded and NatEventsUnknown count cgnat's
	// ports-exhausted events handed to the agent and those for no
	// session of ours (ADR 0062).
	NatEventsForwarded uint64 `json:"nat_events_forwarded"`
	NatEventsUnknown   uint64 `json:"nat_events_unknown"`
}

func (d *Driver) Stats() Stats {
	return Stats{
		Punted:             d.puntedFrames.Load(),
		QueueDrops:         d.queueDrops.Load(),
		QueueDepth:         uint64(len(d.punts)),
		QueueCapacity:      uint64(cap(d.punts)),
		QueueHighWater:     d.queueHigh.Load(),
		TranslateFail:      d.translateFail.Load(),
		Injected:           d.injected.Load(),
		InjectDrops:        d.injectDrops.Load(),
		InjectHeld:         d.injectHeld.Load(),
		BackupDrops:        d.backupDrops.Load(),
		L2tpUnresolved:     d.l2tpUnresolved.Load(),
		EventsForwarded:    d.eventsForwarded.Load(),
		EventsUnknown:      d.eventsUnknown.Load(),
		NatEventsForwarded: d.natEventsForwarded.Load(),
		NatEventsUnknown:   d.natEventsUnknown.Load(),
	}
}
