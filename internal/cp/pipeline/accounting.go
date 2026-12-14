// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"context"
	"encoding/binary"
	"log/slog"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
)

// The accounting lifecycle on the session context (ADR 0033,
// design/pppoe-and-radius.md "Accounting on the session context"). The
// core owns every transition of the record and the provider only
// sends: the Start at Commit (point 4), the interim on the core's
// timer (point 6), STOP_PENDING in the routine with the Stop after the
// active member's final report (point 5), the baseline folded across a
// switchover and a counter reset (point 7), Accounting-On once per CP
// state epoch (point 8), the idle timeout from the reports (point 9).
// Everything here but the record's fields is derived (RS-7) and
// rebuilt from the records and the next report.

// Accounting is the provider interface (ADR 0033 point 3): the aaa
// component's RADIUS module. Plan decides at Commit whether the
// session is accounted and with what (the policy's accounting group,
// the service profile's interim override over the Accept's interval,
// the NAS-Port-Id rendered once, how the user was authenticated); the
// sends take a copy of the context and come back through
// AccountingAcked on the server's acknowledgement; Groups is every
// accounting group of the running configuration, for the On.
type Accounting interface {
	Plan(sc *journalv1.SessionContext, acceptInterval uint32) AccountingPlan
	Start(sc *journalv1.SessionContext)
	Interim(sc *journalv1.SessionContext, total *upv1.SessionCounters)
	Stop(sc *journalv1.SessionContext, total *upv1.SessionCounters)
	On(group string)
	Groups() []string
	// Drop gives up every queued record of the Acct-Session-Id (the
	// operator's accounting clear, ADR 0044 point 8): a send in flight
	// finishes and its acknowledgement is stale to the core.
	Drop(acctSessionID string)
}

// AccountingPlan is Plan's answer. Interval zero means no interims.
type AccountingPlan struct {
	Enabled   bool
	Interval  uint32
	NasPortID string
	Authentic journalv1.AcctAuthentic
}

// Acknowledger is the core as the provider sees it: where every
// acknowledgement goes (the pipeline implements it).
type Acknowledger interface {
	AccountingAcked(AccountingAck)
}

// AckKind names which send the server acknowledged.
type AckKind int

const (
	AckStart AckKind = iota + 1
	AckInterim
	AckStop
	AckOn
)

// AccountingAck is one acknowledgement the provider reports back: the
// session by its subscriber key and Acct-Session-Id (a session that
// ended and came back under the same key has a new id, so a stale ack
// is told apart), the total an interim carried (the new floor), or the
// group whose Accounting-On was answered.
type AccountingAck struct {
	Kind          AckKind
	SubscriberKey string
	AcctSessionID string
	Total         *upv1.SessionCounters
	Group         string
}

// acctClocks is the derived accounting state of one live session: the
// next interim instant, the last report held per member (the active
// member's is the source, a backup's is last seen only), when the
// active member last reported and when its packet counters last
// moved (the idle watermark), and a fold in progress at a switchover.
type acctClocks struct {
	nextInterimAt time.Time
	last          map[string]*upv1.SessionCounters
	// collectedAt is the UP's clock on each member's last report, the
	// subscribers tree's collected-at (state.go, OS-10).
	collectedAt map[string]uint64
	// epochs is the dataplane epoch of each member's last report, the
	// one a fold records for the member it makes the contributor.
	epochs      map[string]uint64
	lastAt      time.Time
	movedAt     time.Time
	lastPackets uint64
	foldFrom    string
	foldTo      string
	foldBy      time.Time
	// foldBase is the new member's last report before it became the
	// active, the base the fold gives it, and that report's epoch.
	foldBase      *upv1.SessionCounters
	foldBaseEpoch uint64
	// heldSince is when an interim that fell due unsettled started
	// waiting (zero when none waits): before any report from the
	// contributor, or while the contributor is not the active member
	// (a switchover whose fold has not started or is in flight).
	heldSince time.Time
	// idleHeld is set when the idle verdict was withheld because the
	// contributor had no association; the contributor's next report
	// clears it and restarts the idle clock, so a member's return
	// never idles a session out on the watermark its absence froze
	// (ADR 0033 amendment of 2026-11-15 point 5).
	idleHeld bool
}

// interimDefer is how long an interim due unsettled waits for the
// StatsQuery's answer that settles it: the contributor's first push
// is due at the same instant as the first interim and must not be
// beaten to the server with zeros; after a switchover the new
// active's first report starts the fold, and an interim never crosses
// a fold in flight (the fold's own bound ends that wait). Suite 13
// (vbng #192) saw an interim carry the old active's last push, a
// minute stale, when the two clocks ran a second apart.
const interimDefer = 3 * time.Second

// withdrawalRefused heads the drops queue's reason for a session whose
// withdrawal the server's journal refused (terminate): queued for the
// timer's retry, not dropped by its UP, which beginStop tells apart.
const withdrawalRefused = "withdrawal refused: "

// stopping is an ending whose Stop waits for the final reports it
// needs, or the deadline, with the clocks the fold needs. member is
// the active member at the ending, the Stop's source; awaiting is
// every member whose final report is still to come: the source and,
// after a switchover whose fold has not run, the contributor still on
// the record (every member reports final at the deletion, and the old
// active's final is its forwarding up to the switch, where its last
// push can be an interval stale: vbng #192's short Stop).
type stopping struct {
	sc       *journalv1.SessionContext
	clocks   acctClocks
	member   string
	awaiting map[string]bool
	deadline time.Time
}

// addStop and dropStop keep the pending stops and their index by
// session together; both are called with mu held. A final report names
// its session's entity, not the stop's record, and finding the stop by
// walking every pending one was a square under the pipeline's lock: a
// release of 50,000 subscribers with accounting on held it for most of
// a minute, the releases behind it overflowed the punt queues, and
// 14,969 sessions whose DHCPRELEASE was shed stayed until their leases
// ended (tests/55-scale-mlx5, the NAT wave under RADIUS).
func (p *Pipeline) addStop(acctID string, st *stopping) {
	p.dropStop(acctID)
	p.stopping[acctID] = st
	id := SessionID(st.sc.GetSubscriberKey())
	p.stopBySession[id] = append(p.stopBySession[id], st)
}

func (p *Pipeline) dropStop(acctID string) {
	st, ok := p.stopping[acctID]
	if !ok {
		return
	}
	delete(p.stopping, acctID)
	id := SessionID(st.sc.GetSubscriberKey())
	left := slices.DeleteFunc(p.stopBySession[id], func(other *stopping) bool { return other == st })
	if len(left) == 0 {
		delete(p.stopBySession, id)
		return
	}
	p.stopBySession[id] = left
}

// stopAwaiting is the pending stop of the session that the member's
// final report is for. A subscriber has more than one pending stop
// when it ended, came back and ended again before the first Stop was
// acknowledged, and the walk this replaced took whichever of them the
// map gave it. In order: the oldest whose Stop has not gone yet and
// waits for the member (its bound still armed); else the oldest that
// would send its Stop again with newer counters (completeStop arms
// the source again); else any one, so the caller says why the report
// is not used. Called with mu held.
func (p *Pipeline) stopAwaiting(sessionID, member string) *stopping {
	var again, any *stopping
	for _, c := range p.stopBySession[sessionID] {
		if c.awaiting[member] {
			if !c.deadline.IsZero() {
				return c
			}
			if again == nil {
				again = c
			}
		}
		any = c
	}
	if again != nil {
		return again
	}
	return any
}

const (
	// A final report that does not arrive within this bound sends the
	// Stop from the baseline (ADR 0033 point 5; not a leaf, the SCi
	// heartbeat already bounds a live UP's reply).
	finalReportBound = 10 * time.Second
	// The old active's answer to the StatsQuery at a switchover is
	// waited for this long before the fold takes the last push.
	foldBound = 5 * time.Second
	// The journal metadata key prefix of ADR 0033 point 8, one entry
	// per accounting group.
	onAckedMetaPrefix = "accounting_on_acked/"
)

// planAccounting fills the record's accounting fields from the
// provider's plan at Commit; without a provider or an accounting
// group the state stays NONE.
func (p *Pipeline) planAccounting(sc *journalv1.SessionContext, acceptInterval uint32) {
	if p.acct == nil {
		return
	}
	plan := p.acct.Plan(sc, acceptInterval)
	if !plan.Enabled {
		return
	}
	sc.AccountingState = journalv1.AccountingState_ACCOUNTING_STATE_START_PENDING
	sc.AcctInterimIntervalSeconds = plan.Interval
	sc.NasPortId = plan.NasPortID
	sc.AcctAuthentic = plan.Authentic
}

// newClocks arms a session's clocks: the first interim at the interval
// plus a uniform offset of up to 10 percent (rfc2869 2.1 MAY, RAD-56),
// then every interval; the idle watermark from now, so a restart or a
// restore costs at most one extra idle period (ADR 0033 point 9).
// A restored context that records its last acknowledged record keeps
// the cadence (ADR 0046 point 5, rfc2869 2.1): the next interim at
// that instant plus the interval, or, already overdue, at the same
// uniform offset into the first 10 percent of the interval, so a
// restart spreads the overdue interims rather than sending them in
// one burst. A context without the instant (written before it, or
// at Commit) takes the first form.
func (p *Pipeline) newClocks(sc *journalv1.SessionContext, now time.Time) acctClocks {
	c := acctClocks{last: map[string]*upv1.SessionCounters{}, collectedAt: map[string]uint64{}, epochs: map[string]uint64{}, movedAt: now}
	if iv := sc.GetAcctInterimIntervalSeconds(); iv != 0 {
		interval := time.Duration(iv) * time.Second
		jitter := time.Duration(binary.BigEndian.Uint16(p.rand(2))) * interval / 10 / 65536
		c.nextInterimAt = now.Add(interval + jitter)
		if last := sc.GetLastInterimAt(); last != nil {
			if due := last.AsTime().Add(interval); due.After(now) {
				c.nextInterimAt = due
			} else {
				c.nextInterimAt = now.Add(jitter)
			}
		}
	}
	return c
}

// startAccounting hands the Start to the provider for a session whose
// record is START_PENDING.
//
// A handed-off session's Start waits for its provider's Established,
// which writes the tunnel the session runs through (ADR 0074 point
// 10: the Start of a LAC session carries it). Commit installs the
// session before the far end is chosen, so a Start sent there would
// name no tunnel; a session that ends before its far end answers has
// its Stop alone, with the cause.
func (p *Pipeline) startAccounting(sc *journalv1.SessionContext) {
	if sc.GetHandoffTunnelType() != 0 && sc.GetTunnel() == nil {
		return
	}
	if sc.GetAccountingState() == journalv1.AccountingState_ACCOUNTING_STATE_START_PENDING {
		p.acct.Start(proto.Clone(sc).(*journalv1.SessionContext))
	}
}

// defaultStatsInterval is the schema's default of the service
// profile's stats-interval (osvbng-subscriber-management), the one value
// the fold falls back on when the view holds no profile for a session.
const defaultStatsInterval = 60

// pushInterval is the entity's push period (ADR 0033 point 6 as ADR
// 0044 point 4 amends it): the smallest of the profile's
// stats-interval, the interim interval and the idle timeout, so
// accounting and the idle verdict never wait on the operational
// cadence and a session with neither still reports.
func pushInterval(sc *journalv1.SessionContext, statsInterval uint32) uint32 {
	interval := statsInterval
	if interval == 0 {
		interval = defaultStatsInterval
	}
	if acct := sc.GetAcctInterimIntervalSeconds(); acct != 0 && acct < interval {
		interval = acct
	}
	if idle := sc.GetIdleTimeoutSeconds(); idle != 0 && idle < interval {
		interval = idle
	}
	return interval
}

// beginStop is the routine's accounting step (ADR 0033 point 5): the
// context rewritten STOP_PENDING with the cause and the instant under
// its Acct-Session-Id, then the wait for the active member's final
// report, bounded; a session the server already dropped, and one whose
// active member has no association to report through, send the Stop
// from the baseline at once. A NONE session has nothing to do.
func (p *Pipeline) beginStop(s *session, cause journalv1.TerminateCause) {
	sc := s.sc
	if sc.GetAccountingState() == journalv1.AccountingState_ACCOUNTING_STATE_UNSPECIFIED {
		return
	}
	now := p.now()
	sc.AccountingState = journalv1.AccountingState_ACCOUNTING_STATE_STOP_PENDING
	sc.TerminateCause = cause
	sc.TerminatedAt = timestamppb.New(now)
	if _, err := p.j.Append(&journalv1.Record{Kind: journalv1.Kind_KIND_SESSION_CONTEXT, Key: sc.GetAccountingSessionId(), Body: &journalv1.Record_SessionContext{SessionContext: sc}}); err != nil {
		p.sample.Error("stop pending record failed", "key", s.key, "err", err)
	}
	st := &stopping{sc: sc, clocks: s.acct, member: p.view().placementFor(sc).forwarding(), awaiting: map[string]bool{}, deadline: now.Add(finalReportBound)}
	if st.member != "" {
		st.awaiting[st.member] = true
	}
	if old := sc.GetAccountingMember(); old != "" && old != st.member && p.store.Associated(old) {
		st.awaiting[old] = true
	}
	p.mu.Lock()
	p.addStop(sc.GetAccountingSessionId(), st)
	// The server's own deletion of the entity (a UP's fault window or
	// state loss) is queued in drops until this ending returns; a
	// withdrawal the journal refused waits there too, and its UP still
	// holds the session.
	reason, queued := p.drops[SessionID(s.key)]
	dropped := queued && !strings.HasPrefix(reason, withdrawalRefused)
	p.mu.Unlock()
	// At once only where no final report can come: no member to wait
	// for, one with no association, or a session the server dropped,
	// which is the Lost Service ending ADR 0033 point 5 means ("the UP
	// that lost state sends no report"). The cause alone does not say
	// so. A frontend ends a live session with Lost Service too (an
	// LNS closing a call, an upstream lease ending), its member reports
	// a millisecond later, and a Stop sent at once on the cause was
	// followed by a second with the final counters: 186 of 50,000
	// tunnelled sessions on tests/55's LAC wave (osvbng #664). Nor does
	// the store say so: a frontend may withdraw its entity before the
	// routine runs.
	if st.member == "" || !p.store.Associated(st.member) || dropped {
		p.count("stops-from-baseline-no-report")
		p.completeStop(st, now)
	}
}

// completeStop sends the Stop from what the clocks hold: the fold of
// a switchover the live session never ran (the active member at the
// ending is not the contributor on the record) runs first, so the Stop
// is the sum of both members' forwarding (RAD-54, ADR 0033 point 7).
// Called with the final reports in, or at the deadline with what came.
func (p *Pipeline) completeStop(st *stopping, now time.Time) {
	p.mu.Lock()
	// The Stop goes now, so the bound has done its work: left armed, a
	// server slower than the bound to acknowledge drew a second Stop
	// "without every final report" (tests/18, #299).
	st.deadline = time.Time{}
	st.awaiting = map[string]bool{}
	if st.member != "" {
		if st.sc.GetAccountingMember() != st.member {
			p.foldInto(st.sc, &st.clocks, st.member, now)
		}
		// A final report from the source after this Stop went (past
		// the deadline) sends it again with the newer counters; the
		// provider collapses the two.
		st.awaiting[st.member] = true
	}
	p.mu.Unlock()
	p.sendStop(st)
}

// sendStop hands the Stop to the provider with the session's total as
// the clocks hold it (R-101: the latest statistics the CP has). The
// entry stays until the acknowledgement deletes the record; a second
// call (the deadline after a final report) is the provider's to
// collapse.
func (p *Pipeline) sendStop(st *stopping) {
	p.acct.Stop(proto.Clone(st.sc).(*journalv1.SessionContext), total(st.sc, st.clocks.last[st.sc.GetAccountingMember()]))
}

// total is the session's cumulative counters (ADR 0033 point 7): the
// folded sum plus what the contributing member forwarded since it
// became the contributor, never below the floor the server holds.
func total(sc *journalv1.SessionContext, current *upv1.SessionCounters) *upv1.SessionCounters {
	t := addCounters(sc.GetAccountingBaseline(), subCounters(current, sc.GetAccountingMemberBase()))
	return maxCounters(t, sc.GetAccountingFloor())
}

func addCounters(a, b *upv1.SessionCounters) *upv1.SessionCounters {
	return &upv1.SessionCounters{
		Ipv4RxPackets: a.GetIpv4RxPackets() + b.GetIpv4RxPackets(), Ipv4RxBytes: a.GetIpv4RxBytes() + b.GetIpv4RxBytes(),
		Ipv4TxPackets: a.GetIpv4TxPackets() + b.GetIpv4TxPackets(), Ipv4TxBytes: a.GetIpv4TxBytes() + b.GetIpv4TxBytes(),
		Ipv6RxPackets: a.GetIpv6RxPackets() + b.GetIpv6RxPackets(), Ipv6RxBytes: a.GetIpv6RxBytes() + b.GetIpv6RxBytes(),
		Ipv6TxPackets: a.GetIpv6TxPackets() + b.GetIpv6TxPackets(), Ipv6TxBytes: a.GetIpv6TxBytes() + b.GetIpv6TxBytes(),
		L2RxPackets: a.GetL2RxPackets() + b.GetL2RxPackets(), L2RxBytes: a.GetL2RxBytes() + b.GetL2RxBytes(),
		L2TxPackets: a.GetL2TxPackets() + b.GetL2TxPackets(), L2TxBytes: a.GetL2TxBytes() + b.GetL2TxBytes(),
	}
}

// subCounters is a minus b, saturating at zero: a member below its
// base has reset and contributes nothing until the fold notices.
func subCounters(a, b *upv1.SessionCounters) *upv1.SessionCounters {
	sub := func(x, y uint64) uint64 {
		if x < y {
			return 0
		}
		return x - y
	}
	return &upv1.SessionCounters{
		Ipv4RxPackets: sub(a.GetIpv4RxPackets(), b.GetIpv4RxPackets()), Ipv4RxBytes: sub(a.GetIpv4RxBytes(), b.GetIpv4RxBytes()),
		Ipv4TxPackets: sub(a.GetIpv4TxPackets(), b.GetIpv4TxPackets()), Ipv4TxBytes: sub(a.GetIpv4TxBytes(), b.GetIpv4TxBytes()),
		Ipv6RxPackets: sub(a.GetIpv6RxPackets(), b.GetIpv6RxPackets()), Ipv6RxBytes: sub(a.GetIpv6RxBytes(), b.GetIpv6RxBytes()),
		Ipv6TxPackets: sub(a.GetIpv6TxPackets(), b.GetIpv6TxPackets()), Ipv6TxBytes: sub(a.GetIpv6TxBytes(), b.GetIpv6TxBytes()),
		L2RxPackets: sub(a.GetL2RxPackets(), b.GetL2RxPackets()), L2RxBytes: sub(a.GetL2RxBytes(), b.GetL2RxBytes()),
		L2TxPackets: sub(a.GetL2TxPackets(), b.GetL2TxPackets()), L2TxBytes: sub(a.GetL2TxBytes(), b.GetL2TxBytes()),
	}
}

func maxCounters(a, b *upv1.SessionCounters) *upv1.SessionCounters {
	return &upv1.SessionCounters{
		Ipv4RxPackets: max(a.GetIpv4RxPackets(), b.GetIpv4RxPackets()), Ipv4RxBytes: max(a.GetIpv4RxBytes(), b.GetIpv4RxBytes()),
		Ipv4TxPackets: max(a.GetIpv4TxPackets(), b.GetIpv4TxPackets()), Ipv4TxBytes: max(a.GetIpv4TxBytes(), b.GetIpv4TxBytes()),
		Ipv6RxPackets: max(a.GetIpv6RxPackets(), b.GetIpv6RxPackets()), Ipv6RxBytes: max(a.GetIpv6RxBytes(), b.GetIpv6RxBytes()),
		Ipv6TxPackets: max(a.GetIpv6TxPackets(), b.GetIpv6TxPackets()), Ipv6TxBytes: max(a.GetIpv6TxBytes(), b.GetIpv6TxBytes()),
		L2RxPackets: max(a.GetL2RxPackets(), b.GetL2RxPackets()), L2RxBytes: max(a.GetL2RxBytes(), b.GetL2RxBytes()),
		L2TxPackets: max(a.GetL2TxPackets(), b.GetL2TxPackets()), L2TxBytes: max(a.GetL2TxBytes(), b.GetL2TxBytes()),
	}
}

// reset reports whether a report from the contributing member follows
// a counter reset (a VPP restart that adopted the session from its
// mirror, ADR 0022). With an epoch on both the report and the record
// the epoch decides (ADR 0046 point 4): exact whether or not the CP
// saw the member's previous report, and whatever the new counters
// are. Within one dataplane life counters only grow, so a report
// below the base there means the base came from an earlier life that
// foldInto could not see (a mark journaled before its epoch was), and
// one below the previous report is a reset the epoch cannot name: a
// wiped mirror counts its lives from one again, so a member that had
// never restarted its VPP reports the same epoch from a new life
// (found by tests/20). Without an epoch (a UP that reports none, a
// context written before the field) the counters decide as ADR 0033
// point 7 did: lower than the base or the previous report. With no
// previous report in memory (the CP restarted since) the previous
// report is the record's own account at the last acknowledged interim
// (recordMark): a session reinstalled just before a CP restart (a CoA's
// change, which restarts its counters in the same dataplane life)
// reported below a mark the CP had lost, and undetected the total held
// at the floor until the new counters caught up with it (found by
// tests/20, the CoA and then the CP restart).
func reset(sc *journalv1.SessionContext, prev *upv1.SessionCounters, r *upv1.SessionStatsReport) bool {
	if prev == nil {
		prev = recordMark(sc)
	}
	if epoch, recorded := r.GetDataplaneEpoch(), sc.GetAccountingMemberDataplaneEpoch(); epoch != 0 && recorded != 0 {
		return epoch != recorded || below(r.GetCounters(), sc.GetAccountingMemberBase()) || below(r.GetCounters(), prev)
	}
	return below(r.GetCounters(), sc.GetAccountingMemberBase()) || below(r.GetCounters(), prev)
}

// foldReset folds what the contributor forwarded before a reset into
// the baseline and has it count from zero in the life epoch names
// (ADR 0046 point 4). Its counters before the reset are its previous
// report; without one in memory (the CP restarted too) they are the
// record's own account at the last acknowledged interim, floor less
// baseline plus base, so the only forwarding lost is what passed
// between that interim and the reset while the CP was away, and the
// totals carry on from the floor, never below it.
func foldReset(sc *journalv1.SessionContext, prev *upv1.SessionCounters, epoch uint64) {
	mark := prev
	if mark == nil {
		mark = recordMark(sc)
	}
	sc.AccountingBaseline = addCounters(sc.GetAccountingBaseline(), subCounters(mark, sc.GetAccountingMemberBase()))
	sc.AccountingMemberBase = nil
	sc.AccountingMemberDataplaneEpoch = epoch
}

// recordMark is the contributor's counters at the last acknowledged
// interim as the record holds them: the floor less the baseline, plus
// the contributor's base.
func recordMark(sc *journalv1.SessionContext) *upv1.SessionCounters {
	return addCounters(subCounters(sc.GetAccountingFloor(), sc.GetAccountingBaseline()), sc.GetAccountingMemberBase())
}

// below reports whether any counter of a is lower than b's.
func below(a, b *upv1.SessionCounters) bool {
	return a.GetIpv4RxPackets() < b.GetIpv4RxPackets() || a.GetIpv4RxBytes() < b.GetIpv4RxBytes() ||
		a.GetIpv4TxPackets() < b.GetIpv4TxPackets() || a.GetIpv4TxBytes() < b.GetIpv4TxBytes() ||
		a.GetIpv6RxPackets() < b.GetIpv6RxPackets() || a.GetIpv6RxBytes() < b.GetIpv6RxBytes() ||
		a.GetIpv6TxPackets() < b.GetIpv6TxPackets() || a.GetIpv6TxBytes() < b.GetIpv6TxBytes() ||
		a.GetL2RxPackets() < b.GetL2RxPackets() || a.GetL2RxBytes() < b.GetL2RxBytes() ||
		a.GetL2TxPackets() < b.GetL2TxPackets() || a.GetL2TxBytes() < b.GetL2TxBytes()
}

func packets(c *upv1.SessionCounters) uint64 {
	return c.GetIpv4RxPackets() + c.GetIpv4TxPackets() + c.GetIpv6RxPackets() + c.GetIpv6TxPackets() +
		c.GetL2RxPackets() + c.GetL2TxPackets()
}

// journalWrites are the records a section under p.mu decided on,
// written in order once mu is released, under jmu (the Pipeline's jmu
// comment). Each context is cloned when it is queued: the live record
// moves on under mu while the write marshals the snapshot.
type journalWrites struct {
	recs []*journalv1.Record
	// meta is the Accounting-On acknowledgement's metadata key, a
	// synced write (the only one the core makes).
	meta []string
}

// context queues the context's record under the key.
func (w *journalWrites) context(key string, sc *journalv1.SessionContext) {
	w.recs = append(w.recs, &journalv1.Record{Kind: journalv1.Kind_KIND_SESSION_CONTEXT, Key: key,
		Body: &journalv1.Record_SessionContext{SessionContext: proto.Clone(sc).(*journalv1.SessionContext)}})
}

// withdraw queues the deletion record of a context (journal.Delete's
// record).
func (w *journalWrites) withdraw(key string) {
	w.recs = append(w.recs, &journalv1.Record{Kind: journalv1.Kind_KIND_SESSION_CONTEXT, Key: key, Deleted: true})
}

// rewrite queues the live session's context after a baseline change
// (one record per acknowledged interim, fold or reset: ADR 0033 point
// 7, compaction's business).
func (w *journalWrites) rewrite(s *session) { w.context(SessionID(s.key), s.sc) }

// write journals what the section queued; the caller holds jmu and not
// mu. A refused record is logged and the rest still written: the
// memory already moved, and the next rewrite of the key carries it.
// The first refusal is returned for a caller that reports it.
func (p *Pipeline) write(w *journalWrites) error {
	var first error
	for _, rec := range w.recs {
		if _, err := p.j.Append(rec); err != nil {
			p.sample.Error("session context record failed", "key", rec.GetKey(), "deleted", rec.GetDeleted(), "err", err)
			if first == nil {
				first = err
			}
		}
	}
	for _, g := range w.meta {
		if err := p.j.SetMeta(onAckedMetaPrefix+g, []byte{1}); err != nil { // covskip: pebble treats a WAL failure as fatal and never returns it
			p.log.Error("accounting on metadata", "group", g, "err", err)
		}
	}
	return first
}

// OnSessionStats is the bus handler for a UP's SessionStatsReport
// (TR-459 4.5.46, R-96 to R-99): the active member's report is the
// accounting source and the idle clock, a backup's is kept as last
// seen, and a final report completes the Stop of the ending that
// waits for it (R-100, R-101). The report's key is the reporting UP.
func (p *Pipeline) OnSessionStats(ev bus.Event) {
	r, ok := ev.Msg.(*upv1.SessionStatsReport)
	if !ok {
		return
	}
	member, id, now := ev.Key, r.GetSessionId(), p.now()
	v := p.view()
	p.jmu.Lock()
	p.mu.Lock()
	s := p.sessions[id]
	if s == nil {
		// The ending's final report, for the stop that waits for it:
		// the report names the entity, not the stop's record, so the
		// stop is found by its session (addStop). Nothing here is
		// journaled.
		p.jmu.Unlock()
		st := p.stopAwaiting(id, member)
		switch {
		case st == nil:
			p.mu.Unlock()
			p.discard("stats for a session not on record")
		case !r.GetFinal() || !st.awaiting[member]:
			p.mu.Unlock()
			p.discard("stats for an ending ignored: not a final report the stop waits for")
		default:
			if member == st.member && st.sc.GetAccountingMember() != member && st.clocks.foldFrom == "" {
				// The final report is this member's first as the
				// active: its base is what it had reported as backup
				// (a fold in flight set the base at its start).
				st.clocks.foldBase, st.clocks.foldBaseEpoch = st.clocks.last[member], st.clocks.epochs[member]
			}
			if member == st.sc.GetAccountingMember() && reset(st.sc, st.clocks.last[member], r) {
				// The contributor's final report from a new dataplane
				// life (a VPP restart, then the ending): the Stop
				// keeps what it forwarded before (ADR 0046 point 4).
				p.counts["counter-resets-folded"]++
				foldReset(st.sc, st.clocks.last[member], r.GetDataplaneEpoch())
			}
			st.clocks.keep(member, r, now)
			delete(st.awaiting, member)
			waiting := len(st.awaiting)
			p.mu.Unlock()
			p.changed(id)
			if waiting > 0 {
				p.count("stops-waiting-final-report")
				return
			}
			p.count("stops-from-final-report")
			p.completeStop(st, now)
		}
		return
	}
	c := &s.acct
	prev := c.last[member]
	// The entry's counters moved (or a member's last seen did); the
	// tree is told once the lock is released, on every exit below.
	defer p.changed(id)
	// The report's BFD status (bfd.go; ADR 0109 point 9), ahead of the
	// accounting cases because a fold in flight returns from them.
	s.keepBfd(member, r.GetCounters().GetBfd(), v.placementFor(s.sc).isActive(member))
	var w journalWrites
	if member == s.sc.GetAccountingMember() && reset(s.sc, prev, r) {
		// A reset on the contributing member, folded on its first
		// report from the new life whether or not it is still the
		// active (ADR 0046 point 4): what it forwarded before is its
		// previous report, which the keep below would overwrite. A
		// contributor that restarted as the group moved away (its
		// mirror wiped, R-174's switchover) reports first as a backup
		// or answers the fold's query from its new life, and folding
		// from that report lost everything it forwarded since the last
		// fold (found by tests/20's wiped active).
		p.counts["counter-resets-folded"]++
		foldReset(s.sc, prev, r.GetDataplaneEpoch())
		w.rewrite(s)
	}
	switch {
	case member == c.foldFrom:
		// The old active answered the switchover's query: fold now.
		c.keep(member, r, now)
		p.foldInto(s.sc, c, c.foldTo, now)
		w.rewrite(s)
	case !v.placementFor(s.sc).isActive(member):
		p.counts["stats-from-backup-kept"]++
	case s.sc.GetAccountingMember() == "":
		// The first report: this member contributes from zero.
		s.sc.AccountingMember = member
		s.sc.AccountingMemberBase = nil
		s.sc.AccountingMemberDataplaneEpoch = r.GetDataplaneEpoch()
		c.lastAt, c.movedAt, c.lastPackets = now, now, packets(r.GetCounters())
		w.rewrite(s)
	case s.sc.GetAccountingMember() != member:
		// A switchover (ADR 0033 point 7): the old active is asked for
		// its latest counters before the fold; its answer or the bound
		// finishes it, and this member's reports are held meanwhile.
		if c.foldFrom == "" {
			old := s.sc.GetAccountingMember()
			c.foldFrom, c.foldTo, c.foldBy = old, member, now.Add(foldBound)
			// The new member's base is what it last reported as backup,
			// not this report: what it forwarded since the switchover
			// is its contribution.
			c.foldBase, c.foldBaseEpoch = c.last[member], c.epochs[member]
			c.keep(member, r, now)
			p.mu.Unlock()
			p.jmu.Unlock()
			// The association is read outside the core's locks, as
			// beginStop reads it: the store's lock is the SCi server's.
			if !p.store.Associated(old) {
				// The old active has no association to be asked
				// through (a member stopped dead and promoted away
				// from, ADR 0046 point 2): the bound would buy nothing
				// and hold an interim due meanwhile, so its last push
				// is folded now (ADR 0033 amendment of 2026-11-15,
				// RAD-82), counted apart from a member that was asked
				// and did not answer.
				p.foldWithoutAssociation(id, old, now)
				return
			}
			if err := p.store.QueryStats(old, []string{id}); err != nil {
				p.count("stats-query-failures")
			}
			return
		}
	default:
		if s.sc.GetAccountingMemberDataplaneEpoch() == 0 {
			// A context from before the field, or a UP that reported
			// no epoch until now, learns it; it reaches the journal
			// with the next rewrite (ADR 0046 point 4: no extra
			// write), and until then a restart falls back on the
			// counters.
			s.sc.AccountingMemberDataplaneEpoch = r.GetDataplaneEpoch()
		}
		if pk := packets(r.GetCounters()); pk != c.lastPackets || c.idleHeld {
			c.lastPackets, c.movedAt = pk, now
		}
		c.idleHeld = false
		c.lastAt = now
	}
	c.keep(member, r, now)
	p.mu.Unlock()
	p.write(&w)
	p.jmu.Unlock()
}

// foldWithoutAssociation completes a fold just started toward a member
// whose predecessor cannot be queried; the fold is checked to be the
// same one, since the locks were released between (a report from the
// old member in that gap would have completed it).
func (p *Pipeline) foldWithoutAssociation(id, old string, now time.Time) {
	var w journalWrites
	p.jmu.Lock()
	p.mu.Lock()
	if s := p.sessions[id]; s != nil && s.acct.foldFrom == old {
		p.foldInto(s.sc, &s.acct, s.acct.foldTo, now)
		p.counts["baseline-folds-no-association"]++
		w.rewrite(s)
	}
	p.mu.Unlock()
	p.write(&w)
	p.jmu.Unlock()
}

// foldInto moves the contributor from the old member to the new one
// (ADR 0033 point 7): the old member's last counters less its base
// join the folded sum, the new member's counters as it last reported
// them before becoming the contributor become its base (a member
// folded once and active again contributes only what it forwarded
// since; what it forwarded between the switchover and its first
// report as the active is counted), the idle clock restarts. Caller
// holds p.mu.
func (p *Pipeline) foldInto(sc *journalv1.SessionContext, c *acctClocks, member string, now time.Time) {
	old := sc.GetAccountingMember()
	sc.AccountingBaseline = addCounters(sc.GetAccountingBaseline(), subCounters(c.last[old], sc.GetAccountingMemberBase()))
	base, baseEpoch := c.foldBase, c.foldBaseEpoch
	if member == sc.GetAccountingPreviousMember() {
		// A switch back: the base is the mark left when this member
		// was folded out, so what it forwarded after that snapshot
		// counts once.
		base, baseEpoch = sc.GetAccountingPreviousMark(), sc.GetAccountingPreviousMarkDataplaneEpoch()
	}
	if epoch := c.epochs[member]; baseEpoch != 0 && epoch != 0 && baseEpoch != epoch {
		// The member restarted since the base was taken (ADR 0046
		// point 4): its counters in this life are all its own, even
		// once they overtake the old base, which below() alone would
		// miss.
		base = nil
	}
	sc.AccountingPreviousMember = old
	sc.AccountingPreviousMark = markOf(c.last[old])
	sc.AccountingPreviousMarkDataplaneEpoch = c.epochs[old]
	sc.AccountingMember = member
	sc.AccountingMemberBase = markOf(base)
	sc.AccountingMemberDataplaneEpoch = c.epochs[member]
	c.foldFrom, c.foldTo, c.foldBase, c.foldBaseEpoch = "", "", nil, 0
	c.lastAt, c.movedAt, c.lastPackets = now, now, packets(c.last[member])
	p.counts["baseline-folds"]++
}

// markOf is a member's report as a fold journals it: a copy without
// the BFD status, which is that member's state at one instant and no
// baseline of anything (ADR 0109 point 4: nothing of a running BFD
// session is kept by the control plane).
func markOf(c *upv1.SessionCounters) *upv1.SessionCounters {
	out := proto.Clone(c).(*upv1.SessionCounters)
	if out != nil {
		out.Bfd = nil
	}
	return out
}

// tickAccounting is the timer's accounting work: the Accounting-On
// check once per configuration generation, folds past their bound,
// Stops past the final-report bound, and the interims due. The
// provider is called outside the lock (its acknowledgements come
// back through AccountingAcked under it).
// interim is one Interim-Update a tick sends, its context cloned and
// its total taken under mu.
type interim struct {
	sc    *journalv1.SessionContext
	total *upv1.SessionCounters
}

func (p *Pipeline) tickAccounting(now time.Time) {
	if p.acct == nil {
		return
	}
	v := p.view()
	if v.generation != p.onGen {
		p.onGen = v.generation
		for _, g := range p.acct.Groups() {
			if _, acked, err := p.j.GetMeta(onAckedMetaPrefix + g); err == nil && !acked {
				p.acct.On(g)
			}
		}
	}
	var stops []*stopping
	var interims []interim
	var queries [][2]string
	var folded []string
	var w journalWrites
	p.mu.Lock()
	for _, st := range p.stopping {
		if !st.deadline.IsZero() && !now.Before(st.deadline) {
			st.deadline = time.Time{}
			stops = append(stops, st)
		}
	}
	p.mu.Unlock()
	// The sessions a chunk at a time (eachSession's reason), each
	// chunk's rewrites journaled before the next.
	ids := p.sessionIDs()
	for start := 0; start < len(ids); start += sessionChunk {
		p.jmu.Lock()
		p.mu.Lock()
		for _, id := range ids[start:min(start+sessionChunk, len(ids))] {
			if s, ok := p.sessions[id]; ok {
				p.tickSessionAccounting(now, v, id, s, &w, &interims, &queries, &folded)
			}
		}
		p.mu.Unlock()
		p.write(&w)
		w = journalWrites{}
		p.jmu.Unlock()
	}
	for _, id := range folded {
		p.changed(id)
	}
	p.sendAccounting(now, stops, interims, queries)
}

// tickSessionAccounting is one session's turn of tickAccounting, under
// jmu and mu.
func (p *Pipeline) tickSessionAccounting(now time.Time, v *profilesView, id string, s *session, w *journalWrites,
	interims *[]interim, queries *[][2]string, folded *[]string) {
	c := &s.acct
	if c.foldFrom != "" && !now.Before(c.foldBy) {
		p.counts["baseline-folds-without-answer"]++
		p.foldInto(s.sc, c, c.foldTo, now)
		w.rewrite(s)
		*folded = append(*folded, id)
	}
	if c.nextInterimAt.IsZero() || now.Before(c.nextInterimAt) || s.sc.GetAccountingState() != journalv1.AccountingState_ACCOUNTING_STATE_STARTED {
		return
	}
	interval := time.Duration(s.sc.GetAcctInterimIntervalSeconds()) * time.Second
	active, member := v.placementFor(s.sc).forwarding(), s.sc.GetAccountingMember()
	// An interim due unsettled waits (RAD-54: the total it carries
	// must be the session's, not the old active's last push): the
	// active member is queried at once so its report settles it
	// (the first report, or the start of the switchover's fold),
	// the wait ends with interimDefer when no fold is in flight,
	// and a fold in flight ends it at its own bound above. The
	// interim stays due meanwhile and keeps its cadence.
	// A contributor's report older than half the push period is
	// unsettled too (Brandon, 2026-11-01, #299): the push clock is
	// armed at the apply and the interim's at Commit, so an interim
	// whose jitter is shorter than that skew falls just before the
	// push, and the report it held was a full interval old; the
	// first one was the agent's report before the install's change,
	// taken before any forwarding (tests/06: output zero).
	push := time.Duration(pushInterval(s.sc, v.services[s.sc.GetServiceProfile()].statsInterval)) * time.Second
	stale := c.last[member] != nil && now.Sub(c.lastAt) > push/2
	if c.last[member] == nil || stale || (active != "" && active != member) {
		if c.heldSince.IsZero() {
			c.heldSince = now
			if active != "" && c.foldFrom == "" {
				*queries = append(*queries, [2]string{active, id})
			}
		}
		if c.foldFrom != "" || now.Sub(c.heldSince) < interimDefer {
			return
		}
		// No report from the contributor since this CP took the
		// session (a takeover, a restart) and an interim already
		// acknowledged: the record's floor is the last
		// acknowledgement the journal holds, and the CP before
		// this one may have sent a later interim whose
		// acknowledgement never reached it. An interim from the
		// floor would then go backwards (rfc2869 2.1: cumulative;
		// tests/50-cp-pair's leader cut sent 1,863 packets after
		// 3,630), so this one is skipped and the next carries
		// the report the query draws. The first interim has no
		// floor and goes with what the core holds.
		if c.last[member] == nil && s.sc.GetAccountingFloor() != nil {
			c.heldSince = time.Time{}
			if c.nextInterimAt = c.nextInterimAt.Add(interval); c.nextInterimAt.Before(now) {
				c.nextInterimAt = now.Add(interval)
			}
			p.counts["interims-skipped-without-a-report"]++
			return
		}
	}
	c.heldSince = time.Time{}
	// A UP that cannot push is polled (ADR 0033 point 6): no report
	// from the active member within the interval draws a query,
	// and this interim carries what the core holds.
	if active != "" && (c.lastAt.IsZero() || now.Sub(c.lastAt) >= interval) {
		*queries = append(*queries, [2]string{active, id})
	}
	if c.nextInterimAt = c.nextInterimAt.Add(interval); c.nextInterimAt.Before(now) {
		c.nextInterimAt = now.Add(interval)
	}
	*interims = append(*interims, interim{sc: proto.Clone(s.sc).(*journalv1.SessionContext), total: total(s.sc, c.last[s.sc.GetAccountingMember()])})
}

// sendAccounting is what a tick sends once its walk is done, outside
// both locks: the queries for missing pushes, the Stops whose bound
// passed, the interims.
func (p *Pipeline) sendAccounting(now time.Time, stops []*stopping, interims []interim, queries [][2]string) {
	for _, q := range queries {
		if err := p.store.QueryStats(q[0], []string{q[1]}); err != nil {
			p.count("stats-query-failures")
		} else {
			p.count("stats-queries-for-missing-push")
		}
	}
	for _, st := range stops {
		p.count("stops-from-baseline-bound-passed")
		p.sample.Warn("accounting stop without every final report, counters from what the core holds", "key", st.sc.GetSubscriberKey(), "member", st.member)
		p.completeStop(st, now)
	}
	for _, i := range interims {
		p.acct.Interim(i.sc, i.total)
	}
}

// idle is every session whose packets have not moved for its idle
// timeout (ADR 0033 point 9, rfc2865 5.28). The verdict is taken from
// the active member's reports alone (ADR 0036 point 7): a session that
// member has never reported on has no watermark to judge from and is
// never idled out, counted, so a user plane that counts nothing is
// visible rather than guessed from.
func (p *Pipeline) idle(now time.Time) []string {
	// The contributors' associations are read outside the lock, as
	// everywhere in this file: the store's lock is the SCi server's.
	// Both walks go a chunk at a time (eachSession).
	ids := p.sessionIDs()
	contributors := map[string]bool{}
	p.eachSession(ids, func(s *session) {
		if m := s.sc.GetAccountingMember(); m != "" && s.sc.GetIdleTimeoutSeconds() != 0 {
			contributors[m] = false
		}
	})
	for m := range contributors {
		contributors[m] = p.store.Associated(m)
	}
	var keys []string
	p.eachSession(ids, func(s *session) {
		t := s.sc.GetIdleTimeoutSeconds()
		if t == 0 {
			return
		}
		c := &s.acct
		if c.lastAt.IsZero() {
			p.counts["idle-verdicts-withheld"]++
			return
		}
		// A contributor that moved since the first walk has no answer
		// yet: the verdict waits a tick rather than read it as absent.
		associated, known := contributors[s.sc.GetAccountingMember()]
		if !known {
			return
		}
		// A watermark nobody moves is not silence: the contributor
		// whose reports set it has no association (its member died and
		// no other was promoted to, so the group keeps the sessions
		// under R-174). The verdict waits for that member's next
		// report, which restarts the clock (ADR 0033 amendment of
		// 2026-11-15 point 5, RAD-85): a member back after an outage
		// longer than the idle timeout must not end every session on
		// the watermark its absence froze.
		if c.idleHeld || !associated {
			c.idleHeld = true
			p.counts["idle-verdicts-withheld"]++
			return
		}
		if !now.Before(c.movedAt.Add(time.Duration(t) * time.Second)) {
			keys = append(keys, s.key)
		}
	})
	return keys
}

// AccountingAcked is the provider's report of one acknowledgement
// (ADR 0033 point 3): the core rewrites the record. A Start's moves the
// session to STARTED; an interim's moves the floor; a Stop's deletes
// the record; an On's writes the group's metadata entry so a restart
// within the epoch never sends it again. An acknowledgement for a
// session that is gone, or back under the same key with another
// Acct-Session-Id, is stale and counted.
func (p *Pipeline) AccountingAcked(ack AccountingAck) {
	var w journalWrites
	p.jmu.Lock()
	p.mu.Lock()
	p.acked(ack, &w)
	p.mu.Unlock()
	p.write(&w)
	p.jmu.Unlock()
	if ack.Kind != AckOn {
		// The accounting block moved, or the TERMINATING entry is gone
		// with its record (ADR 0044 point 3).
		p.changed(SessionID(ack.SubscriberKey))
	}
}

// acked is AccountingAcked under p.mu; what it journals goes into w.
func (p *Pipeline) acked(ack AccountingAck, w *journalWrites) {
	switch ack.Kind {
	case AckOn:
		w.meta = append(w.meta, ack.Group)
		p.log.Info("accounting on acknowledged", "group", ack.Group)
		return
	case AckStop:
		if _, ok := p.stopping[ack.AcctSessionID]; !ok {
			p.discards["stale accounting ack"]++
			return
		}
		p.dropStop(ack.AcctSessionID)
		w.withdraw(ack.AcctSessionID)
		if p.log.Enabled(context.Background(), slog.LevelDebug) {
			p.log.Debug("accounting stop acknowledged", "key", ack.SubscriberKey, "acct_session_id", ack.AcctSessionID)
		}
		return
	}
	s := p.sessions[SessionID(ack.SubscriberKey)]
	if s == nil || s.sc.GetAccountingSessionId() != ack.AcctSessionID {
		p.discards["stale accounting ack"]++
		return
	}
	// Both rewrites record the instant (ADR 0046 point 5): a restore
	// schedules the next interim an interval after it, the Start
	// standing in for the interim a young session has not had yet.
	switch ack.Kind {
	case AckStart:
		if s.sc.GetAccountingState() == journalv1.AccountingState_ACCOUNTING_STATE_START_PENDING {
			s.sc.AccountingState = journalv1.AccountingState_ACCOUNTING_STATE_STARTED
			s.sc.LastInterimAt = timestamppb.New(p.now())
			w.rewrite(s)
		}
	case AckInterim:
		s.sc.AccountingFloor = ack.Total
		s.sc.LastInterimAt = timestamppb.New(p.now())
		w.rewrite(s)
	}
}

// resumeAccounting hands the provider what the replayed records say
// is pending (ADR 0033 point 3): every START_PENDING session's Start
// again and every STOP_PENDING context's Stop from its baseline, the
// provider taking Acct-Delay-Time from the record's instant.
func (p *Pipeline) resumeAccounting() {
	if p.acct == nil {
		return
	}
	for _, s := range p.sessions {
		p.startAccounting(s.sc)
	}
	for _, st := range p.stopping {
		st.deadline = time.Time{}
		p.sendStop(st)
	}
}
