// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"context"
	"errors"
	"slices"
	"sort"
	"sync"
	"time"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// The subscribers tree (ADR 0044 points 1, 3 and 4; design/
// operational-state.md "The subscribers tree"): the core's records
// read back at read time, one entry per session the shard holds, and
// the read side the protocol modules' block providers are built over.
// Nothing here is stored (RS-7) and nothing here sends a StatsQuery
// (OS-6): the counters are the last push, folded as accounting folds
// them.

// SubscribersPath is the prefix every provider of the tree answers
// for: the core's entries first, the blocks after it, because a block
// fills an entry the core created (main adds them in that order).
var SubscribersPath = config.MustParsePath("/subscriber-management/subscribers")

// SubscriberEntry is the path of one session's entry, what the core's
// state.changed names and a block provider merges under.
func SubscriberEntry(id string) config.Path {
	return config.Path{{Name: "subscriber-management"}, {Name: "subscribers"}, {Name: "subscriber", Keys: map[string]string{"id": id}}}
}

// SubscriberOf is the session id a request prefix names, empty when
// it covers the whole list.
func SubscriberOf(prefix config.Path) string {
	if len(prefix) > 2 && prefix[2].Name == "subscriber" {
		return prefix[2].Keys["id"]
	}
	return ""
}

// Record is one session as the core holds it: the id (the entry's
// key, the entity's id on every member, rule 5), the subscriber key
// the lease hangs off, and the context, nil for an admission in
// flight that has none yet. It is handed to a block provider under the
// core's mutex for the one call and must not be retained: the core
// mutates the context in place, and a clone of 48k records per
// provider per read is what the benchmark ruled out.
type Record struct {
	ID      string
	Key     string
	Context *journalv1.SessionContext
}

// Records is the core's read side for the block providers (the ipam,
// ipoe, pppoe and radius modules each fill their block of the entry
// from it, rule 6: the core reads none of the blocks).
type Records interface {
	// EachRecord calls fn for every session the core holds, or for the
	// one the prefix names, each under the core's mutex. fn reads what
	// it needs and returns; a punt waits at most one call.
	EachRecord(prefix config.Path, fn func(Record))
}

// Blocks is the shape every block provider shares: for every record
// the prefix covers, render returns the entry's blocks by name (nil
// for an entry the module has nothing to say about), read under the
// core's mutex and copied out; the merges into the view run after, so
// the JSON work is the reader's. A block lands under the entry's
// state container, which the core's provider created ahead of it.
func Blocks(core Records, prefix config.Path, v *config.View, render func(Record) map[string]any) error {
	type pending struct {
		id     string
		blocks map[string]any
	}
	var out []pending
	core.EachRecord(prefix, func(r Record) {
		if blocks := render(r); len(blocks) > 0 {
			out = append(out, pending{id: r.ID, blocks: blocks})
		}
	})
	var errs []error
	for _, p := range out {
		errs = append(errs, v.Merge(append(SubscriberEntry(p.id), config.Elem{Name: "state"}), p.blocks))
	}
	return errors.Join(errs...)
}

// SetBus binds the bus the core publishes state.changed on (ADR 0044
// point 3): one event per entry after its memory moved. Nil publishes
// nothing, which the tests of the pipeline alone rely on.
func (p *Pipeline) SetBus(b bus.Bus) { p.bus = b }

// changed publishes the entry's state.changed; never under p.mu.
func (p *Pipeline) changed(id string) {
	if p.bus == nil {
		return
	}
	p.bus.Publish(bus.StateChanged("subscriber-management", SubscriberEntry(id).String()))
}

// recordRef is where one entry's record lives, taken under the mutex
// so the per-entry pass finds it again without a scan: a session on
// the index, an ending by its Acct-Session-Id, an admission by its
// subscriber key. A live session outranks an ending under the same
// id (a subscriber back within the Stop's window), which outranks an
// admission.
type recordRef struct {
	id, acctID, key string
}

// refs snapshots every entry's reference under the mutex. Caller does
// not hold p.mu.
func (p *Pipeline) refs() []recordRef {
	p.mu.Lock()
	defer p.mu.Unlock()
	seen := make(map[string]bool, len(p.sessions)+len(p.stopping)+len(p.admissions))
	out := make([]recordRef, 0, len(p.sessions)+len(p.stopping)+len(p.admissions))
	for id, s := range p.sessions {
		seen[id] = true
		out = append(out, recordRef{id: id, key: s.key})
	}
	for acctID, st := range p.stopping {
		id := SessionID(st.sc.GetSubscriberKey())
		if !seen[id] {
			seen[id] = true
			out = append(out, recordRef{id: id, acctID: acctID, key: st.sc.GetSubscriberKey()})
		}
	}
	for key := range p.admissions {
		id := SessionID(key)
		if !seen[id] {
			seen[id] = true
			out = append(out, recordRef{id: id, key: key})
		}
	}
	return out
}

// ref finds the one entry the id names, in the same precedence.
func (p *Pipeline) ref(id string) (recordRef, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if s := p.sessions[id]; s != nil {
		return recordRef{id: id, key: s.key}, true
	}
	for acctID, st := range p.stopping {
		if SessionID(st.sc.GetSubscriberKey()) == id {
			return recordRef{id: id, acctID: acctID, key: st.sc.GetSubscriberKey()}, true
		}
	}
	for key := range p.admissions {
		if SessionID(key) == id {
			return recordRef{id: id, key: key}, true
		}
	}
	return recordRef{}, false
}

// select resolves the referenced record under the mutex as it is now;
// false when it moved on since the snapshot.
func (p *Pipeline) selectRef(r recordRef) (Record, bool) {
	if s := p.sessions[r.id]; s != nil {
		return Record{ID: r.id, Key: s.key, Context: s.sc}, true
	}
	if r.acctID != "" {
		if st := p.stopping[r.acctID]; st != nil {
			return Record{ID: r.id, Key: r.key, Context: st.sc}, true
		}
		return Record{}, false
	}
	if _, ok := p.admissions[r.key]; ok {
		return Record{ID: r.id, Key: r.key}, true
	}
	return Record{}, false
}

// EachRecord implements Records.
func (p *Pipeline) EachRecord(prefix config.Path, fn func(Record)) {
	var refs []recordRef
	if id := SubscriberOf(prefix); id != "" {
		if r, ok := p.ref(id); ok {
			refs = []recordRef{r}
		}
	} else {
		refs = p.refs()
	}
	for _, r := range refs {
		p.mu.Lock()
		rec, ok := p.selectRef(r)
		if ok {
			fn(rec)
		}
		p.mu.Unlock()
	}
}

// StateProvider is the core's provider of subscriber[id]/state (OS-23,
// OS-28, OS-40): every leaf of subscriber-state and the counters block.
func (p *Pipeline) StateProvider() config.StateProvider { return stateProvider{p} }

type stateProvider struct{ p *Pipeline }

func (stateProvider) Prefix() config.Path { return SubscribersPath }

// ListEntries implements config.EntryLister for the subscriber list:
// every session's id, in the id's order, from the one snapshot of
// references a read of the whole list takes. Ids only, so a reader
// pages through tens of thousands of sessions holding a page of them
// rendered (osvbng #785).
func (sp stateProvider) ListEntries(list config.Path) ([]string, bool) {
	if len(list) != 3 || list[2].Name != "subscriber" || len(list[2].Keys) != 0 {
		return nil, false
	}
	return sortIDs(sp.p.ids()), true
}

// sortIDs puts the ids in order. A list of tens of thousands is
// sorted as four parts at once and merged: one sort of 50,000 ids was
// a third of what a table of them cost the CP (osvbng #1110), and a
// read of state runs on the reader's goroutine with cores to spare.
func sortIDs(ids []string) []string {
	const parts = 4
	if len(ids) < 8192 {
		sort.Strings(ids)
		return ids
	}
	var wg sync.WaitGroup
	cut := func(i int) int { return i * len(ids) / parts }
	for i := 0; i < parts; i++ {
		wg.Add(1)
		go func(part []string) {
			defer wg.Done()
			sort.Strings(part)
		}(ids[cut(i):cut(i+1)])
	}
	wg.Wait()
	merge := func(a, b []string) []string {
		out := make([]string, 0, len(a)+len(b))
		for len(a) > 0 && len(b) > 0 {
			if b[0] < a[0] {
				out, b = append(out, b[0]), b[1:]
			} else {
				out, a = append(out, a[0]), a[1:]
			}
		}
		return append(append(out, a...), b...)
	}
	return merge(merge(ids[cut(0):cut(1)], ids[cut(1):cut(2)]), merge(ids[cut(2):cut(3)], ids[cut(3):cut(4)]))
}

// ids is every entry's id, as refs orders what holds it (a session
// before an ending before an admission of the same id), with no
// reference made for each: a session's id is its key in the index,
// and at tens of thousands of them the references and the set that
// kept them apart were a third of what listing cost. Caller does not
// hold p.mu.
func (p *Pipeline) ids() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, 0, len(p.sessions)+len(p.stopping)+len(p.admissions))
	for id := range p.sessions {
		out = append(out, id)
	}
	var others map[string]bool
	add := func(id string) {
		if p.sessions[id] != nil || others[id] {
			return
		}
		if others == nil {
			others = map[string]bool{}
		}
		others[id] = true
		out = append(out, id)
	}
	for _, st := range p.stopping {
		add(SessionID(st.sc.GetSubscriberKey()))
	}
	for key := range p.admissions {
		add(SessionID(key))
	}
	return out
}

func (sp stateProvider) Provide(_ context.Context, prefix config.Path, v *config.View) error {
	p := sp.p
	// The placement is the running configuration's, rendered once per
	// generation; fetched before the lock as every handler does.
	pv := p.view()
	// What the user planes advertised, for the bfd block's reason
	// (bfd.go): the store's lock is never taken under the core's.
	caps := p.capabilitiesByUP(pv)
	var refs []recordRef
	if id := SubscriberOf(prefix); id != "" {
		if r, ok := p.ref(id); ok {
			refs = []recordRef{r}
		}
	} else {
		refs = p.refs()
	}
	var errs []error
	for _, r := range refs {
		// The entry's leaves are copied out under the mutex and merged
		// outside it: the JSON work of the merge is the reader's, not
		// the punt path's (OS-35).
		p.mu.Lock()
		obj, ok := p.entry(r, pv, caps)
		p.mu.Unlock()
		if !ok { // covskip: the entry left between the snapshot and its turn, a race no test can time; entry's own stale branches are tested directly
			continue
		}
		errs = append(errs, v.Merge(append(SubscriberEntry(r.id), config.Elem{Name: "state"}), obj))
	}
	return errors.Join(errs...)
}

// entry renders one entry's state as the record says it now. Caller
// holds p.mu.
func (p *Pipeline) entry(r recordRef, pv *profilesView, caps map[string][]*upv1.Capabilities) (map[string]any, bool) {
	if s := p.sessions[r.id]; s != nil {
		forwarding := pv.placementFor(s.sc).forwarding()
		obj := p.contextLeaves(s.sc, pv, "ESTABLISHED", forwarding)
		countersBlock(obj, s.sc, &s.acct)
		qosBlock(obj, pv.sessionQos(s.sc.GetAaaQos(), pv.services[s.sc.GetServiceProfile()]), s.sc.GetAaaRates().GetDownstreamBps(), &s.acct, s.sc.GetAccountingMember())
		natBlock(obj, p.natMappingOf(r.id), &s.acct, s.sc.GetAccountingMember())
		p.bfdBlock(obj, s, pv, forwarding, caps)
		return obj, true
	}
	if r.acctID != "" {
		st := p.stopping[r.acctID]
		if st == nil {
			return nil, false
		}
		// An ending whose Stop is pending (ADR 0033 point 5): the
		// routine has ended the session and the entry stays until the
		// acknowledgement deletes the record, its cause on the
		// accounting block, its counters the Stop's.
		obj := p.contextLeaves(st.sc, pv, "TERMINATING", st.member)
		countersBlock(obj, st.sc, &st.clocks)
		return obj, true
	}
	a, ok := p.admissions[r.key]
	if !ok {
		return nil, false
	}
	// An admission record and no context yet: what is known is the
	// id, the status and the circuit the attempt arrived on.
	obj := map[string]any{"id": r.id, "status": "ADMITTING"}
	if a.circuit != "" {
		obj["circuit"] = a.circuit
	}
	return obj, true
}

// contextLeaves is the record as Commit captured it plus what the
// placement says now: the session's group as the placement resolves
// the record's (ADR 0065 point 3; place.go placementOf) and the member
// forwarding the session, which is derived at read time and never
// written to the record (DH4-28). Empty values are
// not in use and stay absent (a static-free session has no username,
// an IPv6-only one no IPv4 address).
func (p *Pipeline) contextLeaves(sc *journalv1.SessionContext, pv *profilesView, status, forwarding string) map[string]any {
	obj := map[string]any{"id": SessionID(sc.GetSubscriberKey()), "status": status}
	group := pv.placementFor(sc).group
	for _, leaf := range contextTextLeaves {
		if val := leaf.of(sc, group, forwarding); val != "" {
			obj[leaf.name] = val
		}
	}
	if t := sc.GetEstablishedAt(); t != nil {
		obj["established-at"] = uint64(t.AsTime().UnixNano())
	}
	return obj
}

// contextTextLeaves are the leaves of an entry's state that are text
// out of the record and the placement: what contextLeaves renders for
// the tree and Cells for a table, each through the leaf's own of, so
// the two cannot say different things. of is the leaf for a record,
// empty when it is not in use.
var contextTextLeaves = []contextTextLeaf{
	{"access-protocol", func(sc *journalv1.SessionContext, _, _ string) string { return sc.GetAccessProtocol() }},
	{"circuit", func(sc *journalv1.SessionContext, _, _ string) string { return sc.GetCircuit() }},
	{"resilience-group", func(_ *journalv1.SessionContext, group, _ string) string { return group }},
	{"forwarding-member", func(_ *journalv1.SessionContext, _, forwarding string) string { return forwarding }},
	{"mac-address", func(sc *journalv1.SessionContext, _, _ string) string { return sc.GetMacAddress() }},
	{"username", func(sc *journalv1.SessionContext, _, _ string) string { return sc.GetUsername() }},
	{"subscriber-profile", func(sc *journalv1.SessionContext, _, _ string) string { return sc.GetSubscriberProfile() }},
	{"aaa-policy", func(sc *journalv1.SessionContext, _, _ string) string { return sc.GetAaaPolicy() }},
	{"service-profile", func(sc *journalv1.SessionContext, _, _ string) string { return sc.GetServiceProfile() }},
	{"ipv4-address", func(sc *journalv1.SessionContext, _, _ string) string { return sc.GetIpv4Address() }},
}

type contextTextLeaf struct {
	name string
	of   func(sc *journalv1.SessionContext, group, forwarding string) string
}

// cellLeaves is what Cells answers: every leaf directly under an
// entry's state container but the key, which the list itself is.
var cellLeaves = func() []string {
	names := []string{"status", "established-at"}
	for _, leaf := range contextTextLeaves {
		names = append(names, leaf.name)
	}
	return names
}()

// cellStatus and cellEstablished are the two leaves of cellLeaves
// that are no contextTextLeaf, as a read of cells names its leaves
// to itself: a place in contextTextLeaves otherwise. Resolved once a
// read, since a name compared for each cell of fifty thousand rows
// was a sixth of the read (osvbng #1110).
const (
	cellStatus      = -1
	cellEstablished = -2
)

func cellLeafPlaces(leaves []string) []int {
	places := make([]int, len(leaves))
	for i, name := range leaves {
		switch name {
		case "status":
			places[i] = cellStatus
		case "established-at":
			places[i] = cellEstablished
		default:
			places[i] = slices.IndexFunc(contextTextLeaves, func(leaf contextTextLeaf) bool { return leaf.name == name })
		}
	}
	return places
}

// CellLeaves implements config.CellProvider for the subscriber list.
func (sp stateProvider) CellLeaves(list config.Path) []string {
	if len(list) != 3 || list[2].Name != "subscriber" || len(list[2].Keys) != 0 {
		return nil
	}
	return cellLeaves
}

// Cells implements config.CellProvider: the leaves of each session as
// entry renders them, written from the record with no object between
// (osvbng #1110). A session's record is read under the mutex, a
// session at a time as Provide reads it, and the row is handed on
// outside it.
func (sp stateProvider) Cells(_ config.Path, keys []string, leaves []string, row *config.CellRow, emit func(key string) bool) {
	p := sp.p
	pv := p.view()
	placed := slices.Contains(leaves, "resilience-group") || slices.Contains(leaves, "forwarding-member")
	places := cellLeafPlaces(leaves)
	for _, id := range keys {
		row.Reset(len(leaves))
		// As a reader: nothing here writes a record, and the pages of
		// one table are read at once (gnmi cells).
		p.mu.RLock()
		// A session is found by its id with no reference made first:
		// nearly every row is one, and ref takes the mutex again.
		r, s := recordRef{id: id}, p.sessions[id]
		if s == nil {
			p.mu.RUnlock()
			var ok bool
			if r, ok = p.ref(id); !ok {
				continue
			}
			p.mu.RLock()
			// It may have been established between the two.
			s = p.sessions[id]
		}
		ok := p.cells(r, s, pv, placed, places, row)
		p.mu.RUnlock()
		if ok && !emit(id) {
			return
		}
	}
}

// cells sets one record's leaves as entry renders them: s is the
// session of r's id, nil when it is an ending or an admission, and
// places is cellLeafPlaces of the leaves. Caller holds p.mu.
func (p *Pipeline) cells(r recordRef, s *session, pv *profilesView, placed bool, places []int, row *config.CellRow) bool {
	var sc *journalv1.SessionContext
	var status, group, forwarding string
	switch {
	case s != nil:
		sc, status = s.sc, "ESTABLISHED"
		if placed {
			pl := pv.placementFor(sc)
			group, forwarding = pl.group, pl.forwarding()
		}
	case r.acctID != "":
		st := p.stopping[r.acctID]
		if st == nil {
			return false
		}
		sc, status, forwarding = st.sc, "TERMINATING", st.member
		if placed {
			group = pv.placementFor(sc).group
		}
	default:
		a, ok := p.admissions[r.key]
		if !ok {
			return false
		}
		for i, at := range places {
			switch {
			case at == cellStatus:
				row.String(i, "ADMITTING")
			case at >= 0 && contextTextLeaves[at].name == "circuit":
				row.String(i, a.circuit)
			}
		}
		return true
	}
	for i, at := range places {
		switch at {
		case cellStatus:
			row.String(i, status)
		case cellEstablished:
			if t := sc.GetEstablishedAt(); t != nil {
				// The instant AsTime().UnixNano() is, with no time.Time
				// made of it for each row.
				row.Uint(i, uint64(t.GetSeconds()*1e9+int64(t.GetNanos())))
			}
		default:
			row.String(i, contextTextLeaves[at].of(sc, group, forwarding))
		}
	}
	return true
}

// countersBlock adds the block (ADR 0044 point 4; OS-7, OS-9, OS-10): the
// session's total as the interim and the Stop carry it, from the
// contributing member's last report, with that report's collection
// time. No report yet, no block (rfc8342 5.3: nothing is in use).
// Between a switchover and its fold the contributor is still the old
// member and the block reads its last push, which is exactly what an
// interim would send then (ADR 0033 point 7).
func countersBlock(obj map[string]any, sc *journalv1.SessionContext, c *acctClocks) {
	member := sc.GetAccountingMember()
	last := c.last[member]
	if last == nil {
		return
	}
	t := total(sc, last)
	block := map[string]any{
		"in-octets":   t.GetIpv4RxBytes() + t.GetIpv6RxBytes() + t.GetL2RxBytes(),
		"in-packets":  t.GetIpv4RxPackets() + t.GetIpv6RxPackets() + t.GetL2RxPackets(),
		"out-octets":  t.GetIpv4TxBytes() + t.GetIpv6TxBytes() + t.GetL2TxBytes(),
		"out-packets": t.GetIpv4TxPackets() + t.GetIpv6TxPackets() + t.GetL2TxPackets(),
	}
	if at := c.collectedAt[member]; at != 0 {
		block["collected-at"] = at
	}
	// The member's own count as it stands, operational and never
	// accounted (ADR 0109 point 9): the packets are in the totals above
	// already. Zero is absent: a user plane that does not count the
	// reflection reports none, and the two cannot be told apart.
	if n := last.GetProbeReflectedPackets(); n != 0 {
		block["probe-reflected-packets"] = n
	}
	obj["counters"] = block
}

// qosBlock adds the policer and scheduler counters to the counters
// block (QOS-43; ADR 0060): the forwarding member's last report as it
// stands, never folded (the policers and the scheduler are the UP's
// objects, re-made on each member), each direction with the policer
// name the session's profile gives it now and the scheduler with its
// profile and the rate the session is shaped to. No report, no QoS, or
// an unpoliced direction: absent.
func qosBlock(obj map[string]any, sp serviceProfile, aaaDownBps uint64, c *acctClocks, member string) {
	last := c.last[member]
	block, _ := obj["counters"].(map[string]any)
	if last == nil || block == nil {
		return
	}
	qos := map[string]any{}
	if pc := last.GetUpstreamPolicer(); pc != nil && sp.upstreamName != "" {
		qos["upstream"] = policerLeaves(sp.upstreamName, pc)
	}
	if pc := last.GetDownstreamPolicer(); pc != nil && sp.downstreamName != "" {
		qos["downstream"] = policerLeaves(sp.downstreamName, pc)
	}
	if sc := last.GetDownstreamScheduler(); sc != nil && sp.scheduler != "" {
		qos["scheduler"] = schedulerLeaves(sp, aaaDownBps, sc)
	}
	if len(qos) != 0 {
		block["qos"] = qos
	}
}

// schedulerLeaves is the scheduler block of the counters: the profile
// the service profile names now, the rate the session is shaped to
// (the AAA layer's over the profile's, as the entity carries it), and
// the four classes by name in priority order.
func schedulerLeaves(sp serviceProfile, aaaRate uint64, sc *upv1.SchedulerCounters) map[string]any {
	rate := sp.downstreamRate
	if aaaRate != 0 {
		rate = aaaRate
	}
	names := map[upv1.ClassCounters_Class]string{
		upv1.ClassCounters_CLASS_VOICE: "VOICE", upv1.ClassCounters_CLASS_VIDEO: "VIDEO",
		upv1.ClassCounters_CLASS_BEST_EFFORT: "BEST_EFFORT", upv1.ClassCounters_CLASS_BULK: "BULK",
	}
	var classes []any
	for _, cc := range sc.GetClasses() {
		name, ok := names[cc.GetClass()]
		if !ok {
			continue
		}
		classes = append(classes, map[string]any{"name": name, "state": map[string]any{
			"name":             name,
			"enqueued-packets": cc.GetEnqueuedPackets(), "enqueued-octets": cc.GetEnqueuedBytes(),
			"dequeued-packets": cc.GetDequeuedPackets(), "dequeued-octets": cc.GetDequeuedBytes(),
			"overflow-packets": cc.GetOverflowPackets(), "overflow-octets": cc.GetOverflowBytes(),
			"codel-packets": cc.GetCodelPackets(), "codel-octets": cc.GetCodelBytes(),
		}})
	}
	return map[string]any{"profile": sp.scheduler, "rate": rate, "classes": map[string]any{"class": classes}}
}

func policerLeaves(name string, pc *upv1.PolicerCounters) map[string]any {
	return map[string]any{
		"policer":         name,
		"conform-packets": pc.GetConformPackets(), "conform-octets": pc.GetConformBytes(),
		"exceed-packets": pc.GetExceedPackets(), "exceed-octets": pc.GetExceedBytes(),
		"violate-packets": pc.GetViolatePackets(), "violate-octets": pc.GetViolateBytes(),
	}
}

// keep stores a member's report: the counters the fold reads and the
// UP's clock on them (reports.proto up_local_time_ns, R-115), which the
// tree shows as collected-at. A report without a clock (a UP before
// the field, a test) keeps the CP's receipt time so the block is never
// without one. The maps are newClocks's: an ending's clocks are the
// live session's, and a stopping restored with none is never kept
// into (its awaiting set is empty).
func (c *acctClocks) keep(member string, r *upv1.SessionStatsReport, now time.Time) {
	c.last[member] = r.GetCounters()
	c.epochs[member] = r.GetDataplaneEpoch()
	at := r.GetUpLocalTimeNs()
	if at == 0 {
		at = uint64(now.UnixNano())
	}
	c.collectedAt[member] = at
}

// StatisticsPath is a module root's statistics/state container, where
// the module's closed set of counters lives (ADR 0044 point 7: a
// container of its own because the root pairs no config with a state,
// YM-11).
func StatisticsPath(root config.Path) config.Path {
	return append(append(config.Path(nil), root...), config.Elem{Name: "statistics"}, config.Elem{Name: "state"})
}

// MergeDrops renders a module's open-ended discard reasons as its
// drops/drop[reason]/state entries under root (the drops-top grouping
// of osvbng-subscriber-management): one entry per reason counted, the
// reason the code's string, never one that embeds a name.
func MergeDrops(v *config.View, root config.Path, drops map[string]uint64) error {
	var errs []error
	for reason, n := range drops {
		p := append(append(config.Path(nil), root...), config.Elem{Name: "drops"}, config.Elem{Name: "drop", Keys: map[string]string{"reason": reason}}, config.Elem{Name: "state"})
		errs = append(errs, v.Merge(p, map[string]any{"reason": reason, "count": n}))
	}
	return errors.Join(errs...)
}

// Counters turns a module's counter map into the plain shape the view
// merges without a JSON round trip.
func Counters(counts map[string]uint64) map[string]any {
	out := make(map[string]any, len(counts))
	for k, n := range counts {
		out[k] = n
	}
	return out
}

// The core's own state (ADR 0044 point 7, OS-38): subscriber-management/
// statistics/state/counters from the closed set the core counts by
// leaf name, subscriber-management/drops from the open-ended reasons.
// The prefix is the module root, so a read of the subscribers list
// reaches this provider too and it answers nothing there: the entries
// are the subscribers provider's.
var smRoot = config.MustParsePath("/subscriber-management")

// StatisticsProvider serves the core's own subtree.
func (p *Pipeline) StatisticsProvider() config.StateProvider { return statisticsProvider{p} }

type statisticsProvider struct{ p *Pipeline }

func (statisticsProvider) Prefix() config.Path { return smRoot }

func (sp statisticsProvider) Provide(_ context.Context, prefix config.Path, v *config.View) error {
	if prefix.HasPrefix(SubscribersPath) {
		return nil
	}
	counts, discards := sp.p.snapshot()
	if sp.p.puntDrops != nil {
		for reason, n := range sp.p.puntDrops() {
			discards[reason] = n
		}
	}
	if sp.p.injectDrops != nil {
		if n := sp.p.injectDrops(); n > 0 {
			discards[injectDropReason] = n
		}
	}
	errs := []error{
		v.Merge(StatisticsPath(smRoot), map[string]any{"counters": Counters(counts)}),
		MergeDrops(v, smRoot, discards),
	}
	// The pass over every record is paid only by a read that covers
	// the counts, never by a read of a pool or a profile.
	if prefix.HasPrefix(sessionsPath) || sessionsPath.HasPrefix(prefix) {
		for c, n := range sp.p.sessionCounts() {
			keys := map[string]string{"status": c.status, "access-protocol": c.protocol, "resilience-group": c.group, "user-plane": c.member}
			at := append(append(config.Path(nil), sessionsPath...), config.Elem{Name: "session-count", Keys: keys}, config.Elem{Name: "state"})
			errs = append(errs, v.Merge(at, map[string]any{"status": c.status, "access-protocol": c.protocol, "resilience-group": c.group, "user-plane": c.member, "count": n}))
		}
	}
	if prefix.HasPrefix(bfdSessionsPath) || bfdSessionsPath.HasPrefix(prefix) {
		for state, n := range sp.p.bfdSessionCounts() {
			at := append(append(config.Path(nil), bfdSessionsPath...), config.Elem{Name: "bfd-session-count", Keys: map[string]string{"bfd-state": state}}, config.Elem{Name: "state"})
			errs = append(errs, v.Merge(at, map[string]any{"bfd-state": state, "count": n}))
		}
	}
	return errors.Join(errs...)
}

// bfdSessionsPath is the BFD counts' wrapper (bfd.go bfdSessionCounts).
var bfdSessionsPath = config.MustParsePath("/subscriber-management/statistics/bfd-sessions")

// sessionsPath is the counts list's wrapper (ADR 0044 point 9;
// design/operational-state.md "The session counts in the model").
var sessionsPath = config.MustParsePath("/subscriber-management/statistics/sessions")

// sessionCount is one combination of the subscribers list's leaves
// above the session, the empty string where an entry lacks the leaf.
type sessionCount struct {
	status, protocol, group, member string
}

// sessionCounts is a group-by over the entries the subscribers
// provider renders, in the precedence refs uses (a live session over
// an ending over an admission under one id) and with the same leaves
// contextLeaves and entry derive, so the counts sum to the list's
// length. One pass under the mutex with a map increment per record:
// the same order of work as the snapshot refs takes, and no per-entry
// rendering, which is the point (the scrape at 48k sessions).
func (p *Pipeline) sessionCounts() map[sessionCount]uint32 {
	pv := p.view()
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[sessionCount]uint32)
	seen := make(map[string]bool, len(p.sessions)+len(p.stopping))
	for id, s := range p.sessions {
		seen[id] = true
		pl := pv.placementFor(s.sc)
		out[sessionCount{"ESTABLISHED", s.sc.GetAccessProtocol(), pl.group, pl.forwarding()}]++
	}
	for _, st := range p.stopping {
		id := SessionID(st.sc.GetSubscriberKey())
		if !seen[id] {
			seen[id] = true
			out[sessionCount{"TERMINATING", st.sc.GetAccessProtocol(), pv.placementFor(st.sc).group, st.member}]++
		}
	}
	for key := range p.admissions {
		if id := SessionID(key); !seen[id] {
			seen[id] = true
			out[sessionCount{status: "ADMITTING"}]++
		}
	}
	return out
}

// snapshot copies the counters out under the core's mutex, a few
// entries, so the merges run without it (OS-35).
func (p *Pipeline) snapshot() (counts, discards map[string]uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	counts = make(map[string]uint64, len(p.counts))
	for k, n := range p.counts {
		counts[k] = n
	}
	discards = make(map[string]uint64, len(p.discards))
	for k, n := range p.discards {
		discards[k] = n
	}
	return counts, discards
}
