// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package agent is the UP agent: dials the CP, runs the SCi
// association (ADR 0010) and reconciles desired state into a Dataplane.
// Mark-and-sweep on full sync is the ADR 0011/up-contract recovery
// primitive: everything not re-asserted between SyncBegin and SyncEnd is
// removed. The Mirror makes the desired state durable on the UP (ADR
// 0022): a dataplane that restarts is reprogrammed from it with or
// without the CP, and an agent that restarts against a live dataplane
// has nothing to reprogram.
package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/logging"
)

type Agent struct {
	log *slog.Logger
	// sample carries the storm-shaped warnings and errors, one line per
	// message per interval (design/cp-performance-and-logging.md
	// logging rule 4).
	sample    *logging.Sampler
	nodeID    string
	logicalUP string
	dp        Dataplane
	mirror    *Mirror

	mu         sync.Mutex
	appliedGen uint64
	// dataplaneExit is how the dataplane's last run ended (RunDataplane),
	// reported as StatusReport.dataplane_last_exit; empty while none has.
	dataplaneExit string
	epoch         uint64
	// dpEpoch counts dataplane lives this UP has programmed (UPS-8);
	// it is what StatusReport carries, never the node-local identity.
	dpEpoch uint64
	// known mirrors what the agent believes is programmed, keyed by
	// (type, id): the local ledger mark-and-sweep runs against. Seeded
	// from the mirror at start so a sweep after an agent restart still
	// knows what the previous life programmed.
	known map[[2]string]bool
	// pending holds asserted entities the dataplane could not apply
	// yet, retried until they converge: apply order is not a contract
	// (an AC can arrive before the core interface it references), and
	// transient dataplane failures must heal without waiting for the
	// next full sync. This is the reconcile-loop half of desired state.
	pending map[[2]string]*pendingEntity
	// unwanted holds the keys a sync's sweep could not delete from the
	// dataplane, so their records are still in the mirror: the CP no
	// longer asserts them and a restore leaves them out. A key leaves
	// when the CP asserts it again or its deletion succeeds.
	unwanted map[[2]string]bool

	// RetryInterval paces the pending-entity retry; tests shorten it.
	RetryInterval time.Duration
	// FaultWindow is how long the UP holds course without the CP
	// before deleting its session-class entities (TR-459 R-173, ADR
	// 0026); zero disables the timer (tests of other things). Counted
	// from start and from every association end.
	FaultWindow time.Duration
	associated  bool
	downSince   time.Time
	faultFired  bool
	// statusReq asks the stream loop to send a StatusReport now: the
	// driver's group state changed (R-117: as soon as it changes).
	statusReq chan struct{}
	// events carries what the dataplane detected about sessions (a
	// keepalive timeout, TR-459 4.5.39 step 2) to the stream loop, the
	// only sender. Bounded: the UP repeats a timeout once per interval
	// (ADR 0032 point 7), so a dropped event is a delay, not a loss.
	events chan *upv1.SessionEvent
	// advertised is the dataplane's capabilities as the last Hello
	// carried them; an attach that reports different ones ends the
	// association so the CP hears the new Hello (ADR 0032 point 5).
	advertised *upv1.Capabilities
	// stats is every session entity with a push period (TR-459 4.5.46,
	// the entity's stats_interval_seconds) and when its next report is
	// due; derived from the entities, rebuilt with them.
	stats map[[2]string]*statsClock
	// StatsTick paces the push check; a second by default, shortened
	// by tests.
	StatsTick time.Duration

	// routing is the UP's routing stack (ADR 0038), nil on a UP that
	// runs none. routingReady holds its commits back until the first
	// dataplane epoch has restored the groups: a commit rendered
	// before the group states are known would withdraw every prefix
	// the stack is advertising for the moments an agent restart takes
	// (point 10: an agent or VPP restart leaves FRR untouched).
	routing      Routing
	routingReady bool
	// restoring is true while a dataplane life's restore from the
	// mirror runs, and groupVrfs is each held group's network
	// instances (the vrf_id of its prefixes): the two inputs of a
	// group's NOT_READY condition that only the agent has (ADR 0066
	// point 1, notReady in routing.go).
	restoring bool
	groupVrfs map[string][]string
	// connected is the network instances the stack has reported
	// connected in the dataplane life that is running (noteConnected):
	// one of them not connected any more is a lost core, DOWN, where
	// one never seen is a member still starting, NOT_READY (ADR 0067
	// point 1). Forgotten when a restore starts.
	connected map[string]bool
	// evpn is the VXLAN terminators learned by EVPN this UP holds and
	// the remote each was last given (evpn.go).
	evpn evpnState
	// shows carries answered routing shows to the stream loop, the
	// only sender.
	shows chan *upv1.RoutingShowReply

	// synced closes once this UP's mirror has been through a full sync
	// from the CP: at New when it already had (an applied generation),
	// else at the first SyncEnd. Main starts the dataplane after it, so
	// a first deploy's dataplane starts with the CP's launch settings
	// (ADR 0048 point 9); a UP with a mirror starts at once, CP or no
	// CP (ADR 0003).
	synced     chan struct{}
	syncedOnce sync.Once
}

type statsClock struct {
	interval time.Duration
	nextAt   time.Time
	// hash is the entity as last armed (entityHash), so a change is
	// told from a re-assert without the mirror's copy.
	hash uint64
}

// eventQueue bounds the session events waiting for the stream loop.
const eventQueue = 1024

type pendingEntity struct {
	entity *upv1.Entity
	gen    *upv1.Generation
	seen   bool // was part of the current sync window
	// told is the reason the CP was last given for the refusal, so a
	// retry refused for another says so (osvbng #857).
	told string
}

// New builds an agent over its mirror. The mirror's applied generation
// and association epoch become the agent's, and every mirrored entity
// is known: the agent resumes where its previous life stopped.
func New(log *slog.Logger, nodeID, logicalUP string, dp Dataplane, mirror *Mirror) *Agent {
	a := &Agent{
		log: log, sample: logging.NewSampler(log), nodeID: nodeID, logicalUP: logicalUP, dp: dp, mirror: mirror,
		known:         make(map[[2]string]bool),
		pending:       make(map[[2]string]*pendingEntity),
		unwanted:      make(map[[2]string]bool),
		groupVrfs:     make(map[string][]string),
		evpn:          evpnState{ids: map[string]bool{}, given: map[string]netip.Addr{}},
		RetryInterval: 2 * time.Second,
		StatsTick:     time.Second,
		downSince:     time.Now(),
		statusReq:     make(chan struct{}, 1),
		events:        make(chan *upv1.SessionEvent, eventQueue),
		stats:         make(map[[2]string]*statsClock),
		shows:         make(chan *upv1.RoutingShowReply, 16),
		synced:        make(chan struct{}),
	}
	a.appliedGen = mirror.Applied()
	if a.appliedGen > 0 {
		a.markSynced()
	}
	a.epoch = mirror.AssociationEpoch()
	_, a.dpEpoch = mirror.Dataplane()
	recs, bad, err := mirror.List()
	if err != nil || bad > 0 {
		log.Error("mirror records skipped", "skipped", bad, "err", err)
	}
	for _, r := range recs {
		a.known[[2]string{r.Type, r.ID}] = true
		a.armStats(r.Type, r.ID, r.Entity)
		// The launch settings reach the dataplane before it first runs
		// (the caller starts it after New), so a dataplane this agent
		// life starts takes them with the CP away (ADR 0048 point 3);
		// the restore on attach hands them over again, which the
		// dataplane takes as the same settings. A refusal here is the
		// one the CP already saw when it sent them.
		if r.Type == launchType {
			if err := dp.ApplyEntity(r.Type, r.ID, r.Entity); err != nil {
				log.Error("mirrored launch settings refused", "id", r.ID, "err", err)
			}
		}
	}
	return a
}

// Synced closes once the mirror has been through a full sync (the
// synced field).
func (a *Agent) Synced() <-chan struct{} { return a.synced }

func (a *Agent) markSynced() { a.syncedOnce.Do(func() { close(a.synced) }) }

// armStats keeps the push clock of a session entity with a stats
// interval and drops the clock of one without (ADR 0033 point 6: the
// CP sets the period, zero means no push). Caller holds no lock.
func (a *Agent) armStats(typeName, id string, e *upv1.Entity) {
	key := [2]string{typeName, id}
	interval := time.Duration(contract.StatsInterval(e)) * time.Second
	h := entityHash(e)
	a.mu.Lock()
	defer a.mu.Unlock()
	if interval == 0 {
		delete(a.stats, key)
		return
	}
	if c, ok := a.stats[key]; ok && c.interval == interval {
		c.hash = h
		return
	}
	a.stats[key] = &statsClock{interval: interval, nextAt: time.Now().Add(interval), hash: h}
}

// batchCounters is what one read of the dataplane answered for the
// sessions of a push, a query or an apply batch, and the dataplane
// epoch it was read under.
type batchCounters struct {
	epoch    uint64
	counters map[[2]string]*upv1.SessionCounters
	// changed is the sessions an apply batch's upserts change, whose
	// counters go out before the change.
	changed map[[2]string]bool
}

// readCounters reads the sessions named in one read of the dataplane
// (ADR 0097): a dataplane answers a read of many sessions in a call or
// two, where a read per session costs a round trip each, and on a VPP
// whose main thread forwards a round trip was measured at seconds.
func (a *Agent) readCounters(keys [][2]string) batchCounters {
	// The epoch is read before the counters (ADR 0046 point 4):
	// OnDataplaneEpoch advances it before its restore re-creates any
	// session, so counters from a new dataplane never go out under the
	// old epoch. The other order could label the old life's counters
	// with the new epoch, which the CP would count twice.
	b := batchCounters{epoch: a.DataplaneEpoch()}
	if len(keys) > 0 {
		b.counters = a.dp.SessionCounters(keys)
	}
	return b
}

// countersBefore reads, before an apply batch touches the dataplane,
// the counters its reports carry: of each session an upsert changes
// and of each session a deletion ends. A dataplane may realize a
// change by reinstalling the session (bng_pppoe deletes and adds;
// bng_ipoe changes it in place since 1.3, ADR 0047), which restarts
// its counters inside one dataplane life; the CP folds a report below
// the previous one as a reset (ADR 0046 point 4), so the report before
// the change makes the previous one the exact count at the reinstall.
// Without it the forwarding since the last push was lost, up to a
// stats interval at each CoA (found by tests/20). A re-assert of the
// same entity is no change and reads nothing. The counters of a
// session ended are its final report (reports.proto), read here with
// the rest: what a session forwards between this read and its
// deletion later in the batch is not counted, as it was not when each
// read came from a dump up to a second old.
func (a *Agent) countersBefore(apply *upv1.Apply) batchCounters {
	var keys [][2]string
	changed := map[[2]string]bool{}
	a.mu.Lock()
	for _, e := range apply.GetUpserts() {
		typeName, id, err := contract.EntityKey(e)
		if err != nil || !contract.IsSessionClass(typeName) {
			continue
		}
		key := [2]string{typeName, id}
		if c, ok := a.stats[key]; ok && c.hash != entityHash(e) && !changed[key] {
			changed[key] = true
			keys = append(keys, key)
		}
	}
	a.mu.Unlock()
	for _, d := range apply.GetDeletions() {
		key := [2]string{d.GetEntityType(), d.GetEntityId()}
		if contract.IsSessionClass(key[0]) && !changed[key] {
			keys = append(keys, key)
		}
	}
	b := a.readCounters(keys)
	b.changed = changed
	return b
}

// entityHash identifies an entity's content: FNV-1a over its
// deterministic encoding.
func entityHash(e *upv1.Entity) uint64 {
	b, _ := proto.MarshalOptions{Deterministic: true}.Marshal(e)
	h := fnv.New64a()
	h.Write(b)
	return h.Sum64()
}

// report sends one SessionStatsReport for a session the read answered
// for; a dataplane without counters for it sends nothing (never zeros
// for a missing count). Caller is the stream loop, the only sender,
// so a report is ordered with the pushes.
func (a *Agent) report(stream grpc.BidiStreamingClient[upv1.UpMessage, upv1.CpMessage], b batchCounters, key [2]string, final bool) error {
	c, ok := b.counters[key]
	if !ok {
		return nil
	}
	return stream.Send(&upv1.UpMessage{Kind: &upv1.UpMessage_SessionStats{SessionStats: &upv1.SessionStatsReport{
		SessionId: key[1], Counters: c, UpLocalTimeNs: uint64(time.Now().UnixNano()), Final: final, DataplaneEpoch: b.epoch,
	}}})
}

// reportSessions reads the sessions named in one read and sends each
// one's report.
func (a *Agent) reportSessions(stream grpc.BidiStreamingClient[upv1.UpMessage, upv1.CpMessage], keys [][2]string) error {
	b := a.readCounters(keys)
	for _, key := range keys {
		if err := a.report(stream, b, key, false); err != nil {
			return err
		}
	}
	return nil
}

// pushStats sends the report of every session whose period elapsed
// (TR-459 4.5.46 push method, R-96) and rearms it.
func (a *Agent) pushStats(stream grpc.BidiStreamingClient[upv1.UpMessage, upv1.CpMessage], now time.Time) error {
	var due [][2]string
	a.mu.Lock()
	for key, c := range a.stats {
		if !now.Before(c.nextAt) {
			c.nextAt = now.Add(c.interval)
			due = append(due, key)
		}
	}
	a.mu.Unlock()
	return a.reportSessions(stream, due)
}

// answerQuery reports the sessions a StatsQuery names, every session
// class entity when it names none (TR-459 4.5.46 polling method,
// R-95), from the dataplane's counters now.
func (a *Agent) answerQuery(stream grpc.BidiStreamingClient[upv1.UpMessage, upv1.CpMessage], q *upv1.StatsQuery) error {
	want := map[string]bool{}
	for _, id := range q.GetSessionIds() {
		want[id] = true
	}
	var keys [][2]string
	a.mu.Lock()
	for key := range a.known {
		if contract.IsSessionClass(key[0]) && (len(want) == 0 || want[key[1]]) {
			keys = append(keys, key)
		}
	}
	a.mu.Unlock()
	return a.reportSessions(stream, keys)
}

func (a *Agent) AppliedGeneration() uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.appliedGen
}

// DataplaneEpoch is the number of dataplane lives this UP has
// programmed, as reported to the CP.
func (a *Agent) DataplaneEpoch() uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.dpEpoch
}

// OnDataplaneEpoch is the driver's epoch callback: the dataplane is
// attached and programmable, and identity names its current life.
// Either way the mirror is re-applied: against the same identity the
// driver adopted what it found, so the re-apply claims it and
// programs nothing (UPS-8, UPS-13); against a new identity the epoch
// counter advances, is persisted with the identity, and the re-apply
// is the reprogramming, CP or no CP (UPS-9). Returns true for a new
// epoch so the caller can resync with the CP.
func (a *Agent) OnDataplaneEpoch(identity string) bool {
	prev, epoch := a.mirror.Dataplane()
	same := prev == identity && prev != ""
	if !same {
		epoch++
		if err := a.mirror.SetDataplane(identity, epoch); err != nil {
			a.log.Error("mirror dataplane epoch", "err", err)
		}
		a.mu.Lock()
		a.dpEpoch = epoch
		a.mu.Unlock()
	}
	if !same {
		// What the stack read of its neighbors is of the life before:
		// a member is not ready on a session nothing has crossed since
		// (Routing.DataplaneBack).
		a.mu.Lock()
		r := a.routing
		a.mu.Unlock()
		if r != nil {
			r.DataplaneBack()
		}
	}
	// A group the restore has created is reported while its sessions
	// are still being put back; until the restore returns the member
	// says NOT_READY for it (ADR 0066 point 1, SWR-11), and the report
	// asked for below says it is over.
	a.mu.Lock()
	a.restoring = true
	a.connected = nil
	a.mu.Unlock()
	applied, failed := a.restore()
	if !same {
		a.dropUnrestoredSessionRoutes()
	}
	// One commit for the whole restore, and the gate opens only once
	// the restore has put every group back: a full sync that arrives
	// during the restore must not commit a file rendered before the
	// groups are known, which withdraws their prefixes for a moment
	// (found by the agent kill on tests/03). Against the stack the
	// agent left running the commit renders what FRR already holds and
	// changes nothing (ADR 0038 point 10); a failure is retried on the
	// tick.
	a.mu.Lock()
	a.routingReady = true
	a.restoring = false
	a.mu.Unlock()
	_ = a.commitRouting()
	a.RequestStatus()
	if same {
		a.log.Info("dataplane adopted, mirror re-applied", "epoch", epoch,
			"applied", applied, "pending", failed)
	} else {
		a.log.Info("dataplane epoch started, reprogrammed from mirror",
			"epoch", epoch, "applied", applied, "pending", failed)
		if failed == 0 {
			// Every entity is back: a kernel device left with no
			// interface is one removed while the dataplane was away.
			a.dp.SweepMirrorDevices()
		}
		a.resyncKernelRoutes()
		a.announceRestored()
	}
	// An attach can change what the dataplane offers (the SCi
	// usually associates before VPP is up, so the first Hello of a
	// life advertises nothing): a Hello that no longer describes the
	// dataplane is replaced, which is how the lcp_echo_offload bit the
	// pppoe frontend gates on reaches the CP (ADR 0032 point 5).
	return a.capabilitiesChanged() || !same
}

// dropUnrestoredSessionRoutes takes the routes of every session the
// restore left pending off the stack, before the restore's commit. A
// new dataplane life used to withdraw every session's routes from the
// kernel before it reprogrammed and write them back afterwards (ADR
// 0118 point 8), which cost nothing while the routing stack lost its
// interfaces to the restart anyway. It does not lose them any more
// (ADR 0120): the routes stay advertised through the restart with
// everything else the member advertises (point 6), the restore hands
// each session's over again unchanged and the kernel is not touched
// for it, where the withdrawal was a BGP update a route a restart. A
// session ended while the dataplane was away lost its routes when it
// was deleted (deleteEntity). What is left is a session the new life
// could not take: it does not forward, and a route reaches the stack
// only for one that does (ADR 0118 point 6).
func (a *Agent) dropUnrestoredSessionRoutes() {
	a.mu.Lock()
	r := a.routing
	var ids []string
	for key := range a.pending {
		if contract.IsSessionClass(key[0]) {
			ids = append(ids, key[1])
		}
	}
	a.mu.Unlock()
	if r == nil {
		return
	}
	for _, id := range ids {
		r.SetSessionRoutes(id, "", nil)
	}
}

// resyncKernelRoutes asks a new dataplane life, once the restore has
// put its interfaces and tables back, to read the kernel's routes
// again (Dataplane.ResyncKernelRoutes): what the kernel kept through
// the dataplane's death is otherwise never mirrored. Only a new life
// needs it; an adopted dataplane never lost its mirror. A refusal is
// logged and not retried: the next dataplane life asks again, and a
// dataplane too old to know the request forwards as it did before.
func (a *Agent) resyncKernelRoutes() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.dp.ResyncKernelRoutes(ctx); err != nil {
		a.log.Warn("kernel routes not read again after the dataplane restart", "err", err)
		return
	}
	a.log.Info("kernel routes read again after the dataplane restart")
}

// announceRestored is the activation announce of every group a new
// dataplane life brought back active (RSV-14, ADR 0037). The restore
// creates a group before its sessions are back (a circuit waits for its
// unnumbered loopback, a session for its circuit, so they land on a
// later pass), and the announce the driver sends as the group activates
// finds no session to announce for. Here every session the mirror held
// is programmed, so the access network relearns the virtual MAC on this
// port whatever it aged out during the outage. A group with no session
// has nothing to announce; that refusal is not an error.
func (a *Agent) announceRestored() {
	for _, st := range a.dp.SrgStatuses() {
		if st.GetOperationalState() != upv1.SrgStatus_OPERATIONAL_STATE_ACTIVE {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := a.dp.AnnounceSrg(ctx, st.GetSrgId())
		cancel()
		if err != nil {
			a.log.Info("srg not announced after the dataplane restart", "srg", st.GetSrgId(), "err", err)
			continue
		}
		a.log.Info("srg announced after the dataplane restart", "srg", st.GetSrgId())
	}
}

// capabilitiesChanged reports whether what the UP would advertise now
// differs from its last Hello; nothing before the first Hello.
func (a *Agent) capabilitiesChanged() bool {
	caps := a.capabilities()
	a.mu.Lock()
	changed := a.advertised != nil && !proto.Equal(a.advertised, caps)
	a.mu.Unlock()
	if changed {
		a.log.Info("capabilities changed since the last hello, re-associating")
	}
	return changed
}

// ReportSessionEvent queues a fact the dataplane detected about a
// session for the SCi (SessionEvent, TR-459 4.5.39). Never blocks the
// driver: a full queue drops and logs, and the dataplane's repeat
// covers it.
func (a *Agent) ReportSessionEvent(e *upv1.SessionEvent) {
	select {
	case a.events <- e:
	default:
		a.sample.Warn("session event dropped, queue full", "session", e.GetSessionId(), "type", e.GetType())
	}
}

// restore programs every mirrored entity into the dataplane. Apply
// order is not a contract (a session needs its circuit, a circuit its
// lender), so passes repeat over what was refused until a pass makes
// no progress: the restore must converge on its own, because with the
// CP unreachable there is no association and no retry ticker to lean
// on (UPS-9; found by the recovery suite's vpp-kill-cp-down case).
// What still fails goes to pending for the association's retry loop
// and the CP learns of it on the next sync.
//
// The mirror is what this UP last applied, which is not always what
// the CP last asked of it: a sync that arrives while the dataplane is
// away (a member booting, its agent associated seconds before its VPP
// is up) is refused entity by entity, so its upserts wait in pending
// and its sweep's deletions in unwanted, and neither reaches the
// mirror. Those are the CP's word in this agent life and they win here
// (vbng #495, RSV-26): a pending entity is programmed in place of its
// record and a record the sync swept is not programmed. Restored from
// the mirror alone, a member that died active for a group promoted
// away meanwhile came back holding the group active and announced its
// virtual MAC beside the real active member, until the next sync. The
// mirror alone decides only for what the CP has not spoken of in this
// life, which with the CP unreachable is everything (ADR 0003,
// RSV-14).
func (a *Agent) restore() (applied, failed int) {
	remaining, _, err := a.mirror.List()
	if err != nil {
		a.log.Error("mirror list", "err", err)
		return 0, 0
	}
	// The mirror lists by type name, which put the sessions before
	// their mappings and let them forward untranslated until the second
	// pass; the apply order is the batch's (applyRank).
	slices.SortStableFunc(remaining, func(x, y Record) int {
		return applyRank(x.Type, x.Entity) - applyRank(y.Type, y.Entity)
	})
	for len(remaining) > 0 {
		var todo []Record
		var owed []bool
		for _, r := range remaining {
			key := [2]string{r.Type, r.ID}
			a.mu.Lock()
			p, swept := a.pending[key], a.unwanted[key]
			a.mu.Unlock()
			if swept {
				continue // the next sync's sweep deletes the record
			}
			// A pending entity that differs from its record stays
			// pending once programmed: the retry loop or the resync
			// writes it to the mirror and sends the CP its status,
			// which need the stream this path does not have.
			o := p != nil && !proto.Equal(p.entity, r.Entity)
			if o {
				r.Entity = p.entity
			}
			todo, owed = append(todo, r), append(owed, o)
		}
		// The sessions are the order's tail and go several at a time,
		// as a batch's do: after a dataplane restart this is how long
		// the subscribers wait for forwarding.
		rank := func(i int) int { return applyRank(todo[i].Type, todo[i].Entity) }
		first := tail(len(todo), rank, rankSession)
		// What they name goes the same way, and whole before them.
		firstNamed := tail(first, rank, rankNamed)
		errs := make([]error, 0, len(todo))
		for _, r := range todo[:firstNamed] {
			errs = append(errs, a.applyEntity(r.Type, r.ID, r.Entity))
		}
		named := make([]*upv1.Entity, 0, first-firstNamed)
		for _, r := range todo[firstNamed:first] {
			named = append(named, r.Entity)
		}
		errs = append(errs, severally(namedChains(named), func(n int) error {
			r := todo[firstNamed+n]
			return a.applyEntity(r.Type, r.ID, r.Entity)
		})...)
		keys := make([][2]string, 0, len(todo)-first)
		for _, r := range todo[first:] {
			keys = append(keys, [2]string{r.Type, r.ID})
		}
		errs = append(errs, severally(keys, func(n int) error {
			r := todo[first+n]
			return a.applyEntity(r.Type, r.ID, r.Entity)
		})...)
		var refused []Record
		for i, r := range todo {
			if errs[i] != nil {
				refused = append(refused, r)
				continue
			}
			a.mu.Lock()
			a.known[[2]string{r.Type, r.ID}] = true
			if !owed[i] {
				delete(a.pending, [2]string{r.Type, r.ID})
			}
			a.mu.Unlock()
			applied++
		}
		if len(refused) == len(remaining) {
			break // no progress: the rest is blocked on something absent
		}
		remaining = refused
	}
	a.mu.Lock()
	for _, r := range remaining {
		key := [2]string{r.Type, r.ID}
		// What is pending already is the CP's and keeps its generation.
		if a.pending[key] == nil {
			a.pending[key] = &pendingEntity{entity: r.Entity, gen: &upv1.Generation{Value: r.Generation}}
		}
		failed++
	}
	a.mu.Unlock()
	return applied, failed
}

// applyRank orders the entities of one batch, sync batch or restore
// pass: configuration first, a session's supporting entities next, the
// session entities last, so a session never forwards before what its
// traffic depends on is in place. A NatMapping programmed after its
// session let the first packets of a NAT subscriber out untranslated
// (TR-459.2 4.1.1 step 3; found by tests/36, where bngblaster records a
// flow's first source). Within the configuration a core uplink on a
// VLAN comes after the rest, the untagged uplinks among it, so an
// untagged uplink's pair is its port's and the VLANs' mirrors sit under
// it, as the VPP driver pairs a port for its VLAN uplinks only when no
// untagged uplink rides it (Brandon, 2026-12-07, vbng #637). A VXLAN
// terminator comes after the Vrf its underlay is in and before what
// names it as a parent (design/vxlan.md "Order"): the groups that list
// it as a logical port and the circuits inside it, which keep the
// sender's order between them. Deletions run the ranks in reverse
// (deleteOrdered): a session before its mapping, the circuits and
// groups before the terminator, the terminator before its Vrf, a VLAN
// uplink before the untagged one whose pair its mirror sits under. e is
// the entity, which only a core interface's rank reads; nil ranks one
// as configuration.
//
// The last two ranks are a subscriber's own state and are applied
// several at a time (severally), each rank whole before the next:
// rankNamed is what a session names, its NatMapping and an L2TP
// session's tunnel, and rankSession the sessions. The two were one
// group for a day (the contract's session class holds all of them),
// which put a session in the dataplane's hands beside its own mapping
// and an L2TP session beside its tunnel: the first could forward
// untranslated, the second was refused until the retry.
//
// A Vrf comes before everything, and so goes after everything: a core
// interface, a circuit and a session are bound into its tables, and a
// Vrf deleted while one still is is refused by the dataplane. It shared
// the configuration's rank with the interfaces, whose order within a
// batch is the sender's: a network instance removed with an interface
// still in it, one commit, deleted the Vrf first, the member kept it
// ("still bound by a core interface") and stayed apart from the CP for
// the seven seconds its audit took to find it.
func applyRank(typeName string, e *upv1.Entity) int {
	switch {
	case typeName == "vrf":
		return rankVrf
	case typeName == "core_interface" && e.GetCoreInterface().GetUplink().GetVlan() != 0:
		return 1
	case typeName == "vxlan_terminator":
		return 2
	case typeName == "srg", typeName == "attachment_circuit":
		return 3
	case typeName == natMapping, typeName == "l2tp_tunnel":
		return rankNamed
	case contract.IsSessionClass(typeName):
		return rankSession
	}
	return 0
}

const (
	rankVrf     = -1
	rankNamed   = 4
	rankSession = 5
)

// rankOf is applyRank of an entity as applyOrdered sorts it.
func rankOf(e *upv1.Entity) int {
	typeName, _, _ := contract.EntityKey(e)
	return applyRank(typeName, e)
}

// tail is where the trailing run of n ordered items of one rank
// begins, counted back from end.
func tail(end int, rank func(i int) int, want int) int {
	for end > 0 && rank(end-1) == want {
		end--
	}
	return end
}

// applyOrdered is the batch's upserts in applyRank order, the sender's
// order kept within a rank.
func applyOrdered(upserts []*upv1.Entity) []*upv1.Entity {
	out := slices.Clone(upserts)
	slices.SortStableFunc(out, func(x, y *upv1.Entity) int {
		tx, _, _ := contract.EntityKey(x)
		ty, _, _ := contract.EntityKey(y)
		return applyRank(tx, x) - applyRank(ty, y)
	})
	return out
}

// deleteOrdered is the batch's deletions with the applyRank order
// reversed, the sender's order kept within a rank: what names an entity
// goes before it, so a terminator is never deleted with its circuits
// inside (the driver refuses it) and a Vrf never under a terminator. A
// deletion carries no entity, so rank resolves one by its key (the
// agent's deletionRank).
func deleteOrdered(deletions []*upv1.Deletion, rank func(typeName, id string) int) []*upv1.Deletion {
	type ranked struct {
		d    *upv1.Deletion
		rank int
	}
	byRank := make([]ranked, len(deletions))
	for i, d := range deletions {
		byRank[i] = ranked{d, rank(d.GetEntityType(), d.GetEntityId())}
	}
	slices.SortStableFunc(byRank, func(x, y ranked) int { return y.rank - x.rank })
	out := make([]*upv1.Deletion, len(byRank))
	for i, r := range byRank {
		out[i] = r.d
	}
	return out
}

// deletionRank is applyRank for an entity known only by its key, a
// deletion or a swept record: the mirror's record supplies the entity
// where the rank reads one, and only there, so a batch of session
// deletions reads nothing.
func (a *Agent) deletionRank(typeName, id string) int {
	var e *upv1.Entity
	if typeName == "core_interface" {
		e = a.mirror.Entity(typeName, id)
	}
	return applyRank(typeName, e)
}

// Run performs one association lifetime: returns when the stream ends.
// The caller owns retry/backoff.
func (a *Agent) Run(ctx context.Context, conn *grpc.ClientConn) error {
	client := upv1.NewStateControlServiceClient(conn)
	stream, err := client.Associate(ctx)
	if err != nil {
		return err
	}
	return a.serve(stream)
}

// lockedStream serializes Send between the association's loop and its
// heartbeat; Recv stays with the one reader.
type lockedStream struct {
	grpc.BidiStreamingClient[upv1.UpMessage, upv1.CpMessage]
	mu sync.Mutex
}

func (s *lockedStream) Send(m *upv1.UpMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.BidiStreamingClient.Send(m)
}

// heartbeat is this UP's direction of ADR 0010's heartbeat, at the
// interval the CP's Welcome named, until stop closes or a send fails
// (the stream is ending, which the loop learns from its Recv). It runs
// beside the loop that applies the CP's batches: a dataplane call or a
// synced mirror write that takes seconds on a loaded disk must not
// read as a dead UP (tests/14 saw both UPs declared down by a 5 s
// apply while their echoes waited behind it).
func heartbeat(stream grpc.BidiStreamingClient[upv1.UpMessage, upv1.CpMessage], every time.Duration, stop <-chan struct{}) {
	t := time.NewTicker(every)
	defer t.Stop()
	var seq uint64
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		seq++
		if err := stream.Send(&upv1.UpMessage{Kind: &upv1.UpMessage_Heartbeat{Heartbeat: &upv1.Heartbeat{Sequence: seq}}}); err != nil {
			return
		}
	}
}

// serve is the association on an open stream: Hello, then the CP's
// messages until the stream ends. Separate from Run so a test can
// script the CP side and fail any send, which a real stream only does
// by timing (ADR 0027).
func (a *Agent) serve(stream grpc.BidiStreamingClient[upv1.UpMessage, upv1.CpMessage]) error {
	// Sends come from this loop and from the heartbeat; a gRPC stream
	// takes one sender at a time.
	stream = &lockedStream{BidiStreamingClient: stream}
	// The heartbeat runs beside the loop for the association's life
	// once the Welcome names its interval, and serve waits for it to
	// end: a tick already taken when the stop arrives must not send on
	// the stream after serve has returned.
	var stopBeat, beatDone chan struct{}
	defer func() {
		if stopBeat != nil {
			close(stopBeat)
			<-beatDone
		}
	}()
	// The dataplane's capabilities as they stand now; what this Hello
	// said is kept so an attach that changes them re-associates
	// (OnDataplaneEpoch). The agent adds only what is its own.
	dpCaps := a.capabilities()
	caps := proto.Clone(dpCaps).(*upv1.Capabilities)
	caps.ContractVersion = "v0.1"
	caps.AgentVersion = "skeleton"
	a.mu.Lock()
	a.advertised = dpCaps
	hello := &upv1.UpMessage{Kind: &upv1.UpMessage_Hello{Hello: &upv1.Hello{
		NodeId:            a.nodeID,
		LogicalUpId:       a.logicalUP,
		Capabilities:      caps,
		AppliedGeneration: &upv1.Generation{Value: a.appliedGen},
		AssociationEpoch:  a.epoch,
		StateEpoch:        a.mirror.StateEpoch(),
	}}}
	a.mu.Unlock()
	if err := stream.Send(hello); err != nil {
		return err
	}
	defer a.setAssociated(false)
	live := newLiveAcks(a)
	defer live.wait()

	var (
		inSync    bool
		seenSync  map[[2]string]bool
		syncCount uint64
		syncFail  uint64
	)

	type recvResult struct {
		msg *upv1.CpMessage
		err error
	}
	// The receiver reads ahead so the live Applies the CP's window
	// already sent are waiting when the loop takes one (applyLive).
	msgs := make(chan recvResult, recvAhead)
	go func() {
		for {
			msg, err := stream.Recv()
			msgs <- recvResult{msg, err}
			if err != nil {
				return
			}
		}
	}()

	// Every send but the heartbeat happens from this loop, including
	// retry results, in the order the CP is owed them.
	retry := time.NewTicker(a.RetryInterval)
	defer retry.Stop()
	statsTick := time.NewTicker(a.StatsTick)
	defer statsTick.Stop()

	// held is a message read while gathering live Applies (applyLive)
	// that was not one; it is the next message the loop handles.
	var held *upv1.CpMessage
	for {
		var msg *upv1.CpMessage
		var retryDue, statusDue bool
		if held != nil {
			msg, held = held, nil
		} else {
			select {
			case r := <-msgs:
				if r.err != nil {
					return r.err
				}
				msg = r.msg
			case g := <-live.done:
				live.finish(stream, g)
			case <-retry.C:
				retryDue = true
			case now := <-statsTick.C:
				if err := a.pushStats(stream, now); err != nil {
					return err
				}
				continue
			case <-a.statusReq:
				statusDue = true
			case reply := <-a.shows:
				if err := stream.Send(&upv1.UpMessage{Kind: &upv1.UpMessage_RoutingShow{RoutingShow: reply}}); err != nil {
					return err
				}
				continue
			case e := <-a.events:
				// A fact the dataplane detected about a session (ADR 0032
				// point 4): forwarded as it came, the CP decides.
				if err := stream.Send(&upv1.UpMessage{Kind: &upv1.UpMessage_SessionEvent{SessionEvent: e}}); err != nil {
					return err
				}
				continue
			}
		}
		// A live Apply is programmed at once, behind any flush in
		// flight (liveAcks); a heartbeat answers nothing, nor does a
		// flush returning, which must not wait for the next one. Nor
		// does a report the dataplane asked for, a port or a group that
		// changed state: a failover starts from it, and the disk has no
		// part in what it says. Everything else is answered after the
		// acks the applied batches are owed.
		settle := retryDue
		switch msg.GetKind().(type) {
		case nil, *upv1.CpMessage_Heartbeat:
		case *upv1.CpMessage_Apply:
			settle = inSync
		default:
			settle = true
		}
		if settle {
			live.settle(stream)
		}
		if live.err != nil {
			return live.err
		}
		if retryDue {
			if a.retryPending(stream) {
				// Something pending converged: the applied generation
				// and the mirror moved, so the CP's drift leaves follow
				// (UPS-15, design/operational-state.md).
				if err := a.sendStatus(stream); err != nil {
					return err
				}
			}
			continue
		}
		if statusDue {
			if err := a.sendStatus(stream); err != nil {
				return err
			}
			continue
		}
		switch k := msg.GetKind().(type) {
		case *upv1.CpMessage_Welcome:
			w := k.Welcome
			a.mu.Lock()
			if w.GetAssociationEpoch() < a.epoch {
				a.mu.Unlock()
				return fmt.Errorf("stale association epoch %d < %d",
					w.GetAssociationEpoch(), a.epoch)
			}
			a.epoch = w.GetAssociationEpoch()
			a.mu.Unlock()
			if err := a.mirror.SetAssociationEpoch(w.GetAssociationEpoch()); err != nil {
				a.log.Error("mirror association epoch", "err", err)
			}
			a.log.Info("welcome", "cp", w.GetCpInstance(),
				"epoch", w.GetAssociationEpoch(), "full_sync", w.GetFullSync(),
				"cp_state_epoch", w.GetStateEpoch())
			a.onCpStateEpoch(w.GetStateEpoch())
			a.setAssociated(true)
			if iv := w.GetHeartbeatIntervalMs(); iv > 0 && stopBeat == nil {
				stopBeat, beatDone = make(chan struct{}), make(chan struct{})
				go func() {
					defer close(beatDone)
					heartbeat(stream, time.Duration(iv)*time.Millisecond, stopBeat)
				}()
			}
			if err := a.sendStatus(stream); err != nil {
				return err
			}

		case *upv1.CpMessage_SyncBegin:
			inSync = true
			seenSync = make(map[[2]string]bool)
			syncCount, syncFail = 0, 0

		case *upv1.CpMessage_Apply:
			if inSync {
				r := a.applyBatch(stream, k.Apply, true, seenSync)
				a.flushMirror()
				a.sendStatuses(stream, r.statuses)
				syncCount += r.applied
				syncFail += r.failed
				continue
			}
			// Live batches: every one already waiting behind this
			// one is taken too, up to the read-ahead, and applied
			// for the next flush. What is read and is not a live
			// Apply is held for the next turn, in order; an ended
			// stream ends the loop once the group is answered.
			group := []*upv1.Apply{k.Apply}
			var ended error
		gather:
			for len(group) < recvAhead {
				select {
				case r := <-msgs:
					if r.err != nil {
						ended = r.err
						break gather
					}
					if next, ok := r.msg.GetKind().(*upv1.CpMessage_Apply); ok {
						group = append(group, next.Apply)
						continue
					}
					held = r.msg
					break gather
				default:
					break gather
				}
			}
			live.add(a.applyLive(stream, group))
			if ended != nil {
				live.settle(stream)
				return cmp.Or(live.err, ended)
			}

		case *upv1.CpMessage_SyncEnd:
			a.sweep(seenSync)
			_ = a.commitRouting()
			inSync = false
			a.setApplied(k.SyncEnd.GetGeneration().GetValue())
			if err := stream.Send(&upv1.UpMessage{Kind: &upv1.UpMessage_SyncAck{SyncAck: &upv1.SyncAck{
				Generation: k.SyncEnd.GetGeneration(),
				Applied:    syncCount,
				Failed:     syncFail,
			}}}); err != nil {
				return err
			}
			if err := a.sendStatus(stream); err != nil {
				return err
			}
			a.markSynced()

		case *upv1.CpMessage_Heartbeat:
			// The CP's direction of ADR 0010: nothing to answer, since
			// this UP's own heartbeat is its liveness, sent beside this
			// loop so a slow apply never silences it.

		case *upv1.CpMessage_Action:
			a.runAction(k.Action)

		case *upv1.CpMessage_RoutingShow:
			a.answerShow(k.RoutingShow)

		case *upv1.CpMessage_StatsQuery:
			if err := a.answerQuery(stream, k.StatsQuery); err != nil {
				return err
			}

		case *upv1.CpMessage_AuditRequest:
			// The digest is over the mirror, the durable record of
			// what this UP applied (UPS-16): a mirror the CP agrees
			// with is a UP the CP agrees with.
			if err := stream.Send(&upv1.UpMessage{Kind: &upv1.UpMessage_AuditReport{
				AuditReport: &upv1.AuditReport{Digests: a.digests(k.AuditRequest.GetEntityTypes())},
			}}); err != nil {
				return err
			}

		default:
		}
	}
}

// onCpStateEpoch applies TR-459 R-173 on a CP restart with state lost
// (ADR 0026): a CP state epoch different from the one this mirror
// last synced with means the CP has no record of the sessions it
// placed here, so they and the groups are deleted before its sync is
// processed and the sync re-creates the groups (ADR 0046 point 3).
// The first sync ever, and a CP restart that kept its journal, change
// nothing.
func (a *Agent) onCpStateEpoch(epoch uint64) {
	prev := a.mirror.CpStateEpoch()
	if prev != 0 && epoch != 0 && prev != epoch {
		n := a.tearDownSessions("cp state lost")
		a.log.Warn("cp state lost, sessions deleted", "prev_epoch", prev, "epoch", epoch, "deleted", n)
	}
	if epoch != prev {
		if err := a.mirror.SetCpStateEpoch(epoch); err != nil {
			a.log.Error("mirror cp state epoch", "err", err)
		}
	}
}

// setAssociated tracks the association for the fault window: the
// window counts from the moment the CP was last there.
func (a *Agent) setAssociated(up bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.associated == up {
		return
	}
	a.associated = up
	if up {
		a.faultFired = false
	} else {
		a.downSince = time.Now()
	}
}

// WatchFaults applies R-173's long connectivity fault (ADR 0026, ADR
// 0046 point 3): once the CP has been away for FaultWindow the
// session-class entities and the groups are deleted from the dataplane
// and the mirror, once per outage. Configuration entities stay so
// forwarding for new sessions resumes the moment the CP returns and
// its sync has re-created the groups. Returns when ctx ends.
func (a *Agent) WatchFaults(ctx context.Context) {
	if a.FaultWindow <= 0 {
		<-ctx.Done()
		return
	}
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		a.mu.Lock()
		fire := !a.associated && !a.faultFired && time.Since(a.downSince) >= a.FaultWindow
		if fire {
			a.faultFired = true
		}
		// Without a CP the stream's retry tick is not running, so a
		// commit that failed to withdraw the groups' prefixes is
		// retried here (R-173 "withdraw promptly").
		retry := !a.associated && a.faultFired && a.routing != nil && a.routing.Dirty()
		a.mu.Unlock()
		if fire {
			n := a.tearDownSessions("cp connectivity fault")
			a.log.Warn("cp connectivity fault, sessions deleted", "window", a.FaultWindow, "deleted", n)
		} else if retry {
			_ = a.commitRouting()
		}
	}
}

// tearDownSessions is R-173's deletion (ADR 0026 point 2 as ADR 0046
// point 3 amends it): every session-class entity (contract package),
// then every Srg, leaves the dataplane, the mirror and the pending set,
// and the routing stack commits without the groups, which withdraws
// their prefixes. Sessions go first so no group is torn down under a
// session still programmed on it. Configuration entities stay. Reports
// how many sessions were deleted.
func (a *Agent) tearDownSessions(reason string) int {
	recs, _, err := a.mirror.List()
	if err != nil {
		a.log.Error("mirror list", "reason", reason, "err", err)
	}
	n := 0
	var groups []string
	for _, r := range recs {
		switch {
		case r.Type == "srg":
			groups = append(groups, r.ID)
		case contract.IsSessionClass(r.Type):
			if a.tearDown(reason, r.Type, r.ID) {
				n++
			}
		}
	}
	for _, id := range groups {
		a.tearDown(reason, "srg", id)
	}
	a.mu.Lock()
	for key := range a.pending {
		if contract.IsSessionClass(key[0]) || key[0] == "srg" {
			delete(a.pending, key)
		}
	}
	a.mu.Unlock()
	if err := a.mirror.Flush(); err != nil { // covskip: pebble treats a WAL sync failure as fatal and never returns it
		a.log.Error("mirror flush", "reason", reason, "err", err)
	}
	// The dataplane's group callback commits too, but before
	// deleteEntity has dropped the group from the stack; this commit is
	// the one without the prefixes. A failure is retried while the
	// stack is dirty: on the stream's tick once the CP is back, on
	// WatchFaults' tick while it is away.
	if len(groups) > 0 {
		_ = a.commitRouting()
		a.log.Warn("srgs deleted, prefixes withdrawn", "reason", reason, "srgs", len(groups))
	}
	return n
}

// tearDown deletes one entity the teardown owns; a refusal leaves it in
// the mirror so the next sync or restore meets it again.
func (a *Agent) tearDown(reason, typeName, id string) bool {
	key := [2]string{typeName, id}
	if err := a.deleteEntity(typeName, id); err != nil {
		a.sample.Error("teardown failed", "reason", reason, "type", typeName, "id", id, "err", err)
		return false
	}
	a.mu.Lock()
	delete(a.pending, key)
	a.mu.Unlock()
	a.forget(key)
	return true
}

// setApplied records a fully applied generation in memory and in the
// mirror, so the next Hello, from this life or the next, advertises it.
func (a *Agent) setApplied(gen uint64) {
	a.mu.Lock()
	a.appliedGen = gen
	a.mu.Unlock()
	if err := a.mirror.SetApplied(gen); err != nil {
		a.log.Error("mirror applied generation", "err", err)
	}
}

// sendStatus reports convergence as the CP sees it (UPS-15): the
// generation applied, the dataplane life it was applied into, and
// the generation the mirror holds.
func (a *Agent) sendStatus(stream grpc.BidiStreamingClient[upv1.UpMessage, upv1.CpMessage]) error {
	a.mu.Lock()
	applied, dpEpoch := a.appliedGen, a.dpEpoch
	a.mu.Unlock()
	return stream.Send(&upv1.UpMessage{Kind: &upv1.UpMessage_StatusReport{StatusReport: &upv1.StatusReport{
		AppliedGeneration: &upv1.Generation{Value: applied},
		DataplaneEpoch:    dpEpoch,
		MirrorGeneration:  &upv1.Generation{Value: a.mirror.Generation()},
		Srgs:              a.srgStatuses(),
		Ports:             a.dp.PortStatuses(),
		NetworkInstances:  a.instanceStatuses(),
		// The NAT pools' counters under their contract ids (ADR 0062).
		NatPools: a.dp.NatPoolStatuses(),
		// Each VXLAN terminator's remote, and for one learned by EVPN
		// what the stack learned (ADR 0091 point 4).
		VxlanTerminators: a.vxlanTerminatorStatuses(),
		// The UP is the one party that knows what its running
		// dataplane started with (ADR 0048 point 7).
		DataplaneRestartPending: a.dp.RestartPending(),
		DataplaneLastExit:       a.lastDataplaneExit(),
		// What the host lacks for the dataplane's polling CPUs (ADR
		// 0113 point 5): reported, never acted on here.
		HostFindings: a.dp.HostFindings(),
		// What the node has to bind a port to (ADR 0127 point 4).
		Devices: a.dp.HostDevices(),
	}}})
}

func (a *Agent) lastDataplaneExit() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.dataplaneExit
}

// RunDataplane is one run of the dataplane, run is the driver's: how it
// ended is kept for the StatusReport and a report is asked for, so the
// CP shows why a dataplane that keeps dying does.
func (a *Agent) RunDataplane(ctx context.Context, run func(context.Context) error) error {
	// The devices each port's configuration names reach the dataplane
	// before the life starts (ADR 0127), from the mirror: a life the
	// dataplane launches binds them, the first one after the UP's
	// first sync and one started with the CP away alike.
	a.dp.HoldPorts(a.mirroredPortDevices())
	err := run(ctx)
	if err != nil && ctx.Err() == nil {
		a.mu.Lock()
		a.dataplaneExit = err.Error()
		a.mu.Unlock()
		a.RequestStatus()
	}
	return err
}

// mirroredPortDevices is the devices every DataplanePort names, by
// role: the latest the control plane sent, whether the dataplane took
// it or holds it pending. A port moved to a device the running
// dataplane does not have is refused by that dataplane, so it is
// pending and never mirrored, and it is the next launch that must
// bind it (found by tests/56, #852). A port that names none is absent.
func (a *Agent) mirroredPortDevices() map[string][]string {
	out := map[string][]string{}
	recs, _, err := a.mirror.List()
	if err != nil {
		a.log.Error("mirror records for the ports' devices", "err", err)
	}
	for _, r := range recs {
		if p := r.Entity.GetDataplanePort(); p != nil && len(p.GetDevices()) > 0 {
			out[p.GetName()] = p.GetDevices()
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for key, pe := range a.pending {
		if key[0] != "dataplane_port" {
			continue
		}
		if p := pe.entity.GetDataplanePort(); p != nil {
			if len(p.GetDevices()) > 0 {
				out[p.GetName()] = p.GetDevices()
			} else {
				delete(out, p.GetName())
			}
		}
	}
	return out
}

// RequestStatus asks for a StatusReport on the next loop turn; the
// driver calls it when a group's operational state or a port's link
// changes (R-117). Without an association the next Welcome reports
// anyway.
func (a *Agent) RequestStatus() {
	select {
	case a.statusReq <- struct{}{}:
	default:
	}
}

// recvAhead bounds the CP messages read ahead of the loop, and so the
// live batches one flush covers. The CP's window is 32 batches (ADR
// 0010 point 13), so the read-ahead holds a full window with room for
// the heartbeats and requests between them, and a group never waits
// for one more.
const recvAhead = 64

// batchResult is one Apply applied and staged: its statuses wait for
// the flush that makes it durable (UPS-5).
type batchResult struct {
	statuses        []*upv1.EntityStatus
	applied, failed uint64
}

// liveGroup is live batches applied to the dataplane with their mirror
// writes staged, waiting for the flush that makes them durable.
type liveGroup struct {
	applies []*upv1.Apply
	results []batchResult
	gen     *upv1.Generation
}

// applyLive applies live batches in turn and stages their mirror
// writes and the applied generation; nothing is answered until the
// flush that covers them (liveAcks).
func (a *Agent) applyLive(stream grpc.BidiStreamingClient[upv1.UpMessage, upv1.CpMessage], applies []*upv1.Apply) liveGroup {
	g := liveGroup{applies: applies, results: make([]batchResult, len(applies))}
	for i, apply := range applies {
		g.results[i] = a.applyBatch(stream, apply, false, nil)
		if gen := apply.GetGeneration(); gen != nil {
			g.gen = gen
		}
	}
	if g.gen != nil {
		if err := a.mirror.StageApplied(g.gen.GetValue()); err != nil {
			a.log.Error("mirror applied generation", "err", err)
		}
	}
	// A group's state is told now and not behind the flush: the CP
	// stands the old active member down on the new one's word (TR-459
	// 4.5.47.2), and until then both answer for the group, for as long
	// as this UP's disk takes. A sync of 1.05 s on each member made a
	// switchover of 0.3 s one of 2.1 s (tests/03). The report claims no
	// more than the dataplane did: the applied generation in it is the
	// durable one, and the acks still wait for the disk (UPS-5).
	for _, apply := range applies {
		if slices.ContainsFunc(apply.GetUpserts(), func(e *upv1.Entity) bool { return e.GetSrg() != nil }) {
			if err := a.sendStatus(stream); err != nil {
				// The stream is ending; the loop learns it from its Recv.
				a.log.Debug("group state not sent", "err", err)
			}
			break
		}
	}
	return g
}

// answerLive answers a flushed group: each batch's statuses and SyncAck
// in order, then one StatusReport. A release wave's batches carry a
// session's narrow and its deletion, two entities, because the CP never
// merges an upsert behind a deletion; with a flush and a synced
// generation write of their own, the agent spent 7 of every 8 seconds
// in fsync and deleted about 350 sessions a second (vbng #287's trace).
func (a *Agent) answerLive(stream grpc.BidiStreamingClient[upv1.UpMessage, upv1.CpMessage], g liveGroup) error {
	if g.gen != nil {
		a.mu.Lock()
		a.appliedGen = g.gen.GetValue()
		a.mu.Unlock()
	}
	for i, apply := range g.applies {
		a.sendStatuses(stream, g.results[i].statuses)
		// The live batch's ack (ADR 0010: SyncAck is the ack): it
		// frees the batch's place in the CP's window, after the batch
		// is durable and its statuses are out.
		if err := stream.Send(&upv1.UpMessage{Kind: &upv1.UpMessage_SyncAck{SyncAck: &upv1.SyncAck{
			Generation: apply.GetGeneration(), Applied: g.results[i].applied, Failed: g.results[i].failed,
		}}}); err != nil {
			return err
		}
	}
	// Live batches moved the applied generation and the mirror:
	// reported at once so the CP's operational state shows the UP's
	// drift as placement moves, not only at association (UPS-15, ADR
	// 0022 point 4).
	return a.sendStatus(stream)
}

// liveAcks is serve's group commit of live batches (ADR 0010 amendment
// point 4, extended across the batches already in the window): a batch
// is programmed into the dataplane the moment it is read, one mirror
// fsync runs beside the loop at a time, and each batch is acknowledged
// when the fsync that covers it returns, never before (UPS-5). Batches
// read while an fsync runs are programmed at once and wait together for
// the next one. The fsync used to run inside the loop, so a batch read
// behind it reached VPP only once the disk answered: in tests/02's
// Redis Outage the client was ACKed by the CP (ADR 0033 point 4: the
// reply does not wait for the install) and sent for more than a second
// while the deletion of its old session and the install of its new one
// waited on the previous batch's fsync (vbng #350).
//
// A Flush makes durable every write staged before it is called (the
// mirror's Flush syncs the WAL), so staging during a flush is safe:
// those writes are covered by this flush or the next.
type liveAcks struct {
	a        *Agent
	pending  liveGroup // applied, no flush begun
	inflight bool
	done     chan liveGroup
	flushes  sync.WaitGroup
	// err is the first answer that could not be sent; serve returns it
	// at its next turn (the stream is gone, later sends fail alike).
	err error
}

func newLiveAcks(a *Agent) *liveAcks { return &liveAcks{a: a, done: make(chan liveGroup, 1)} }

// add queues an applied group for the next flush and starts it when
// none is running.
func (l *liveAcks) add(g liveGroup) {
	l.pending.applies = append(l.pending.applies, g.applies...)
	l.pending.results = append(l.pending.results, g.results...)
	if g.gen != nil {
		l.pending.gen = g.gen
	}
	l.start()
}

func (l *liveAcks) start() {
	if l.inflight || len(l.pending.applies) == 0 {
		return
	}
	g := l.pending
	l.pending = liveGroup{}
	l.inflight = true
	l.flushes.Add(1)
	go func() {
		defer l.flushes.Done()
		l.a.flushMirror()
		l.done <- g
	}()
}

// finish answers the group whose flush returned and starts the flush
// of what was applied meanwhile.
func (l *liveAcks) finish(stream grpc.BidiStreamingClient[upv1.UpMessage, upv1.CpMessage], g liveGroup) {
	l.inflight = false
	l.start()
	l.err = cmp.Or(l.err, l.a.answerLive(stream, g))
}

// settle answers every applied batch, waiting for the flushes: what the
// loop sends next (a sync's statuses, a retry's, an audit over the
// mirror, a report) is owed after their acks.
func (l *liveAcks) settle(stream grpc.BidiStreamingClient[upv1.UpMessage, upv1.CpMessage]) {
	for l.inflight {
		l.finish(stream, <-l.done)
	}
}

// wait lets a flush in flight end without answering it: serve is
// returning and the stream is gone; the next association resyncs.
func (l *liveAcks) wait() { l.flushes.Wait() }

// flushMirror makes the staged writes and deletions durable.
func (a *Agent) flushMirror() {
	if err := a.mirror.Flush(); err != nil { // covskip: pebble treats a WAL sync failure as fatal and never returns it
		a.log.Error("mirror flush", "err", err)
	}
}

func (a *Agent) sendStatuses(stream grpc.BidiStreamingClient[upv1.UpMessage, upv1.CpMessage], statuses []*upv1.EntityStatus) {
	for _, st := range statuses {
		_ = stream.Send(&upv1.UpMessage{Kind: &upv1.UpMessage_EntityStatus{EntityStatus: st}})
	}
}

// applyBatch applies one Apply, its upserts then its deletions, and
// stages its mirror writes; the caller flushes and sends the statuses.
func (a *Agent) applyBatch(stream grpc.BidiStreamingClient[upv1.UpMessage, upv1.CpMessage], apply *upv1.Apply, inSync bool, seen map[[2]string]bool) batchResult {
	var applied, failed uint64
	gen := apply.GetGeneration()
	a.mu.Lock()
	epoch := a.epoch
	a.mu.Unlock()
	// Routing entities are stored by the stack and realized by the
	// batch's one commit (ADR 0038 point 6), so their status waits for
	// it: an OK means FRR took it.
	type routed struct {
		key    [2]string
		entity *upv1.Entity
	}
	var held []routed
	routingTouched := false
	// Statuses leave after the mirror flush that covers the batch
	// (UPS-5: durable before acknowledged).
	var statuses []*upv1.EntityStatus
	// Every counter the batch's reports carry, in one read before the
	// batch touches the dataplane.
	before := a.countersBefore(apply)
	upserts := applyOrdered(apply.GetUpserts())
	// The sessions are the order's tail (applyRank): what they name is
	// in the dataplane by the time the first of them is reached, and
	// from there they are applied several at a time (applyWidth).
	rank := func(i int) int { return rankOf(upserts[i]) }
	firstSession := tail(len(upserts), rank, rankSession)
	// What they name is next to last, several at a time as well and
	// whole before the first session (applyRank).
	firstNamed := tail(firstSession, rank, rankNamed)
	var sessionErrs, namedErrs []error
	for i, e := range upserts {
		typeName, id, err := contract.EntityKey(e)
		if i == firstNamed && firstNamed < firstSession {
			named := upserts[firstNamed:firstSession]
			namedErrs = severally(namedChains(named), func(n int) error {
				t, nid, _ := contract.EntityKey(named[n])
				return a.applyEntity(t, nid, named[n])
			})
		}
		if i == firstSession {
			// A changing session's counters leave before any of the
			// group is touched: they were read before the batch.
			keys := make([][2]string, 0, len(upserts)-firstSession)
			for _, s := range upserts[firstSession:] {
				t, sid, _ := contract.EntityKey(s)
				key := [2]string{t, sid}
				keys = append(keys, key)
				if before.changed[key] {
					if err := a.report(stream, before, key, false); err != nil {
						// The stream is ending; the loop learns it from its Recv.
						a.log.Debug("stats before a session change not sent", "session", sid, "err", err)
					}
				}
			}
			sessionErrs = severally(keys, func(n int) error {
				return a.applyEntity(keys[n][0], keys[n][1], upserts[firstSession+n])
			})
		}
		status := &upv1.EntityStatus{
			Result:            upv1.ApplyResult_APPLY_RESULT_OK,
			AppliedGeneration: gen,
		}
		if err != nil {
			status.Result = upv1.ApplyResult_APPLY_RESULT_REJECTED
			status.Detail = err.Error()
			failed++
		} else {
			status.EntityType, status.EntityId = typeName, id
			key := [2]string{typeName, id}
			a.mu.Lock()
			delete(a.unwanted, key) // asserted again
			a.mu.Unlock()
			var applyErr error
			if i >= firstSession {
				applyErr = sessionErrs[i-firstSession]
			} else if i >= firstNamed {
				applyErr = namedErrs[i-firstNamed]
			} else {
				applyErr = a.applyEntity(typeName, id, e)
			}
			routingTouched = routingTouched || touchesRouting(typeName)
			if applyErr == nil && contract.IsRoutingClass(typeName) {
				held = append(held, routed{key, e})
				if inSync {
					seen[key] = true
				}
				continue
			}
			if applyErr == nil {
				// Durable before acknowledged (UPS-5): a mirror the
				// disk refuses is reported as an error the CP sees,
				// and the entity stays pending so the retry loop
				// tries the write again.
				applyErr = a.mirror.Stage(typeName, id, e, gen.GetValue(), epoch)
			}
			if applyErr != nil {
				status.Result = resultOf(applyErr, false)
				status.Detail = applyErr.Error()
				failed++
				a.mu.Lock()
				a.pending[key] = &pendingEntity{entity: e, gen: gen, seen: inSync, told: status.Detail}
				a.mu.Unlock()
				// Asserted is seen, applied or not: the sweep deletes
				// what the sync did not assert, and an entity the
				// dataplane refused for now (a VPP not attached yet, at
				// a member's boot) was asserted. Unseen, a known one
				// was deleted from the dataplane and the mirror until
				// its retry, a rebuilt backup holding no session in
				// the meantime (found by tests/20, the stopped member
				// booting).
				if inSync {
					seen[key] = true
				}
			} else {
				a.mu.Lock()
				a.known[key] = true
				delete(a.pending, key)
				a.mu.Unlock()
				a.armStats(typeName, id, e)
				if inSync {
					seen[key] = true
				}
				applied++
			}
		}
		statuses = append(statuses, status)
	}
	deletions := deleteOrdered(apply.GetDeletions(), a.deletionRank)
	// The sessions are the reversed order's head, deleted several at a
	// time before anything they name.
	delRank := func(i int) int { return a.deletionRank(deletions[i].GetEntityType(), deletions[i].GetEntityId()) }
	sessions := 0
	for sessions < len(deletions) && delRank(sessions) == rankSession {
		sessions++
	}
	ended := make([][2]string, 0, sessions)
	for _, d := range deletions[:sessions] {
		key := [2]string{d.GetEntityType(), d.GetEntityId()}
		ended = append(ended, key)
		a.mu.Lock()
		delete(a.pending, key)
		delete(a.stats, key)
		a.mu.Unlock()
		// The final counters leave before the deletion so the CP's
		// accounting Stop carries them (reports.proto: final=true
		// before the deletion's status; TR-459 R-100, R-101).
		_ = a.report(stream, before, key, true)
	}
	deleteErrs := severally(ended, func(n int) error {
		return a.deleteEntity(ended[n][0], ended[n][1])
	})
	// What the sessions named follows them, several at a time too.
	namedEnd := sessions
	for namedEnd < len(deletions) && delRank(namedEnd) == rankNamed {
		namedEnd++
	}
	unnamed := make([][2]string, 0, namedEnd-sessions)
	for _, d := range deletions[sessions:namedEnd] {
		key := [2]string{d.GetEntityType(), d.GetEntityId()}
		unnamed = append(unnamed, key)
		a.mu.Lock()
		delete(a.pending, key)
		delete(a.stats, key)
		a.mu.Unlock()
	}
	deleteErrs = append(deleteErrs, severally(unnamed, func(n int) error {
		return a.deleteEntity(unnamed[n][0], unnamed[n][1])
	})...)
	for i, d := range deletions {
		key := [2]string{d.GetEntityType(), d.GetEntityId()}
		var err error
		if i < namedEnd {
			err = deleteErrs[i]
		} else {
			a.mu.Lock()
			delete(a.pending, key)
			delete(a.stats, key)
			a.mu.Unlock()
			routingTouched = routingTouched || touchesRouting(key[0])
			err = a.deleteEntity(d.GetEntityType(), d.GetEntityId())
		}
		if err != nil {
			a.sample.Error("delete failed", "type", d.GetEntityType(), "id", d.GetEntityId(), "err", err)
			failed++
			continue
		}
		a.forget(key)
	}
	// A session in a group with subscriber routes leaves the stack dirty
	// (ADR 0118); a session in any other group leaves it as it was, so
	// such a batch commits nothing.
	if routingTouched || (a.routing != nil && a.routing.Dirty()) {
		commitErr := a.commitRouting()
		for _, r := range held {
			status := &upv1.EntityStatus{EntityType: r.key[0], EntityId: r.key[1], Result: upv1.ApplyResult_APPLY_RESULT_OK, AppliedGeneration: gen}
			err := commitErr
			if err == nil {
				err = a.mirror.Stage(r.key[0], r.key[1], r.entity, gen.GetValue(), epoch)
			}
			a.mu.Lock()
			if err != nil {
				status.Result = upv1.ApplyResult_APPLY_RESULT_ERROR
				status.Detail = err.Error()
				a.pending[r.key] = &pendingEntity{entity: r.entity, gen: gen, seen: inSync, told: status.Detail}
				failed++
			} else {
				a.known[r.key] = true
				delete(a.pending, r.key)
				applied++
			}
			a.mu.Unlock()
			statuses = append(statuses, status)
		}
	}
	return batchResult{statuses: statuses, applied: applied, failed: failed}
}

// applyWidth is how many session entities of one batch are in the
// dataplane's hands at once. One call at a time left a VPP that
// answers a queued session call in 12 to 40 microseconds waiting for
// the next: a call was 230 microseconds, most of it the two threads
// waking each other (research/up-apply-rate.md).
const applyWidth = 32

const natMapping = "nat_mapping"

// namedChains is the keys severally orders a rankNamed group of
// upserts by. A mapping's is its inside address in its instance, which
// is what a dataplane holds one mapping for, so two entities that name
// one address are applied in the sender's order and the second is
// refused by name, as it is one at a time. A mapping that appears
// twice with two addresses would then sit in two chains, so such a
// group is one chain, in order. Anything else is ordered by its own
// key, as a session is.
func namedChains(named []*upv1.Entity) [][2]string {
	keys := make([][2]string, len(named))
	insideOf := make(map[string]string, len(named))
	for i, e := range named {
		typeName, id, _ := contract.EntityKey(e)
		if typeName != natMapping {
			keys[i] = [2]string{typeName, id}
			continue
		}
		m := e.GetNatMapping()
		inside := m.GetNetworkInstance() + "/" + m.GetInsideIp()
		if prev, ok := insideOf[id]; ok && prev != inside {
			return make([][2]string, len(named))
		}
		insideOf[id] = inside
		keys[i] = [2]string{natMapping, inside}
	}
	return keys
}

// severally runs fn for each index of keys, applyWidth at a time, and
// returns each one's error at its index. Indexes whose keys are equal
// run in order, one after the other: a merged batch can carry one
// session twice (its install, then a family joining), and the later
// shape must be the one the dataplane is left with.
func severally(keys [][2]string, fn func(i int) error) []error {
	errs := make([]error, len(keys))
	if len(keys) == 1 {
		errs[0] = fn(0)
		return errs
	}
	var chains [][]int
	chainOf := make(map[[2]string]int, len(keys))
	for i, k := range keys {
		c, ok := chainOf[k]
		if !ok {
			c = len(chains)
			chainOf[k] = c
			chains = append(chains, nil)
		}
		chains[c] = append(chains[c], i)
	}
	var wg sync.WaitGroup
	next := make(chan []int)
	for range min(len(chains), applyWidth) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for chain := range next {
				for _, i := range chain {
					errs[i] = fn(i)
				}
			}
		}()
	}
	for _, chain := range chains {
		next <- chain
	}
	close(next)
	wg.Wait()
	return errs
}

// forget drops an entity from the ledger and the mirror once the
// dataplane no longer has it (UPS-6).
func (a *Agent) forget(key [2]string) {
	a.mu.Lock()
	delete(a.known, key)
	delete(a.stats, key)
	delete(a.unwanted, key)
	a.mu.Unlock()
	if err := a.mirror.Delete(key[0], key[1]); err != nil {
		a.sample.Error("mirror delete", "type", key[0], "id", key[1], "err", err)
	}
}

// retryPending re-applies entities the dataplane or the stack refused
// until they stop refusing; success sends the EntityStatus the original
// apply could not (OK, at the generation the entity arrived with). It
// reports whether anything converged; when nothing is left pending the
// mirror's generation is the one fully applied.
func (a *Agent) retryPending(stream grpc.BidiStreamingClient[upv1.UpMessage, upv1.CpMessage]) bool {
	a.mu.Lock()
	batch := make(map[[2]string]*pendingEntity, len(a.pending))
	for k, v := range a.pending {
		batch[k] = v
	}
	epoch := a.epoch
	a.mu.Unlock()

	// Routing entities converge together: stored now, acknowledged
	// after the one commit below. The batch's order (applyRank), so what
	// waited on its parent converges in the tick the parent does.
	keys := slices.Collect(maps.Keys(batch))
	slices.SortStableFunc(keys, func(x, y [2]string) int {
		return applyRank(x[0], batch[x].entity) - applyRank(y[0], batch[y].entity)
	})
	var routed [][2]string
	moved := false
	for _, key := range keys {
		p := batch[key]
		if err := a.applyEntity(key[0], key[1], p.entity); err != nil {
			a.stillRefused(stream, key, p, err)
			continue // still not ready; next tick
		}
		if contract.IsRoutingClass(key[0]) {
			routed = append(routed, key)
			continue
		}
		moved = a.converged(stream, key, p, epoch) || moved
	}
	a.mu.Lock()
	r := a.routing
	a.mu.Unlock()
	if r != nil && (len(routed) > 0 || r.Dirty()) {
		err := a.commitRouting()
		for _, key := range routed {
			if err != nil {
				a.stillRefused(stream, key, batch[key], err)
				continue
			}
			moved = a.converged(stream, key, batch[key], epoch) || moved
		}
	}
	if moved {
		a.mu.Lock()
		left := len(a.pending)
		a.mu.Unlock()
		if left == 0 {
			a.setApplied(a.mirror.Generation())
		}
	}
	return moved
}

// resultOf is the ApplyResult of an entity the dataplane did not take
// (ADR 0147): rejected when the dataplane will not take it as it
// stands, and when it had no room for it at a retry, by which time the
// deletions of the batch it came in have been applied; an error, which
// the retry loop keeps trying, otherwise.
func resultOf(err error, retried bool) upv1.ApplyResult {
	if errors.Is(err, contract.ErrRejected) || retried && errors.Is(err, contract.ErrNoRoom) {
		return upv1.ApplyResult_APPLY_RESULT_REJECTED
	}
	return upv1.ApplyResult_APPLY_RESULT_ERROR
}

// stillRefused tells the CP the reason a pending entity is refused for
// now, when it is not the one it was last told. A rejection is told at
// every retry: the CP acts on one only from the member that forwards
// for the session (ADR 0147 point 3), so a member that becomes active
// with a rejection standing has to be heard again, and the retry is
// the only event it has.
func (a *Agent) stillRefused(stream grpc.BidiStreamingClient[upv1.UpMessage, upv1.CpMessage], key [2]string, p *pendingEntity, err error) {
	result := resultOf(err, true)
	a.mu.Lock()
	same := p.told == err.Error()
	p.told = err.Error()
	a.mu.Unlock()
	if same && result != upv1.ApplyResult_APPLY_RESULT_REJECTED {
		return
	}
	_ = stream.Send(&upv1.UpMessage{Kind: &upv1.UpMessage_EntityStatus{
		EntityStatus: &upv1.EntityStatus{
			EntityType:        key[0],
			EntityId:          key[1],
			Result:            result,
			Detail:            err.Error(),
			AppliedGeneration: p.gen,
		}}})
}

// converged records a pending entity the dataplane or the stack took
// and sends the EntityStatus the original apply could not; false when
// the mirror refused the write and the entity stays pending.
func (a *Agent) converged(stream grpc.BidiStreamingClient[upv1.UpMessage, upv1.CpMessage], key [2]string, p *pendingEntity, epoch uint64) bool {
	if err := a.mirror.Put(key[0], key[1], p.entity, p.gen.GetValue(), epoch); err != nil {
		a.sample.Error("mirror put", "type", key[0], "id", key[1], "err", err)
		return false
	}
	a.mu.Lock()
	a.known[key] = true
	delete(a.pending, key)
	a.mu.Unlock()
	a.armStats(key[0], key[1], p.entity)
	if a.log.Enabled(context.Background(), slog.LevelDebug) {
		a.log.Debug("pending entity converged", "type", key[0], "id", key[1])
	}
	_ = stream.Send(&upv1.UpMessage{Kind: &upv1.UpMessage_EntityStatus{
		EntityStatus: &upv1.EntityStatus{
			EntityType:        key[0],
			EntityId:          key[1],
			Result:            upv1.ApplyResult_APPLY_RESULT_OK,
			AppliedGeneration: p.gen,
		}}})
	return true
}

// digests computes the audit digests over the mirror, all types or
// the ones asked for.
func (a *Agent) digests(types []string) []*upv1.Digest {
	recs, _, err := a.mirror.List()
	if err != nil {
		a.log.Error("mirror list for audit", "err", err)
	}
	want := map[string]bool{}
	for _, t := range types {
		want[t] = true
	}
	entities := make([]*upv1.Entity, 0, len(recs))
	for _, r := range recs {
		if len(want) == 0 || want[r.Type] {
			entities = append(entities, r.Entity)
		}
	}
	return contract.Digests(entities, a.AppliedGeneration())
}

// sweep removes everything not re-asserted during the sync window. A
// pending entity re-asserted in the window stays pending (it is
// desired state the dataplane has not accepted yet); one that was NOT
// re-asserted is no longer desired and is dropped. The mirror is the
// authority on what was applied, so its keys are swept too: a record
// the in-memory ledger has lost track of (UPS-6) still goes.
func (a *Agent) sweep(seen map[[2]string]bool) {
	// The mirror is read before a.mu: a scan of every record is disk
	// and decode work proportional to the sessions, and a.mu is what
	// the driver's group callback and the stats arming wait on
	// (design/cp-performance-and-logging.md rule 2). Nothing writes the
	// mirror meanwhile: this loop is its one writer.
	recs, _, listErr := a.mirror.List()
	a.mu.Lock()
	var stale [][2]string
	for key := range a.known {
		if !seen[key] {
			stale = append(stale, key)
		}
	}
	if listErr == nil {
		for _, r := range recs {
			key := [2]string{r.Type, r.ID}
			if !seen[key] && !a.known[key] {
				stale = append(stale, key)
			}
		}
	}
	for key, p := range a.pending {
		if p.seen {
			p.seen = false // consumed; next sync must re-assert again
		} else {
			delete(a.pending, key)
		}
	}
	a.mu.Unlock()
	// The deletions' order (deleteOrdered): what names an entity goes
	// before it.
	rank := make(map[[2]string]int, len(stale))
	for _, key := range stale {
		rank[key] = a.deletionRank(key[0], key[1])
	}
	slices.SortStableFunc(stale, func(x, y [2]string) int { return rank[y] - rank[x] })
	// The sessions are the order's head and go several at a time, as a
	// batch's do: the sync that follows a mass release sweeps every
	// session the release ended (the CP's queue passed its bound), and
	// one at a time that was the whole of the release, 23 s for 50,000.
	sessions := 0
	for sessions < len(stale) && rank[stale[sessions]] == rankSession {
		sessions++
	}
	errs := severally(stale[:sessions], func(n int) error { return a.deleteEntity(stale[n][0], stale[n][1]) })
	// What they named follows, several at a time too.
	namedEnd := sessions
	for namedEnd < len(stale) && rank[stale[namedEnd]] == rankNamed {
		namedEnd++
	}
	unnamed := stale[sessions:namedEnd]
	errs = append(errs, severally(unnamed, func(n int) error { return a.deleteEntity(unnamed[n][0], unnamed[n][1]) })...)
	for i, key := range stale {
		var err error
		if i < namedEnd {
			err = errs[i]
		} else {
			err = a.deleteEntity(key[0], key[1])
		}
		if err != nil {
			a.sample.Error("sweep delete failed", "type", key[0], "id", key[1], "err", err)
			// Its record stays in the mirror; a restore before the
			// next sync must not bring it back (restore).
			a.mu.Lock()
			a.unwanted[key] = true
			a.mu.Unlock()
			continue
		}
		a.forget(key)
	}
}
