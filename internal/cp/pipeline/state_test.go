// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	eventsv1 "github.com/veesix-networks/osvbng/gen/events/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/journal"
)

// stateRig is the accounting rig over a config component that serves
// the core's provider, with a bus collecting the entries' state.changed.
type stateRig struct {
	*rig
	comp *config.Component
	acct *fakeAcct
	fe   *pppoeFrontend
	mu   sync.Mutex
	seen []string
}

func newStateRig(t *testing.T) *stateRig {
	t.Helper()
	comp := startComponent(t)
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	redis := miniredis.RunT(t)
	r := rigOver(t, comp.Datastore(), j, redis.Addr())
	r.redis = redis
	commit(t, r.ds, groupDocument)
	sr := &stateRig{rig: r, comp: comp, acct: &fakeAcct{enabled: true, groups: []string{"g1"}, store: r.store}, fe: &pppoeFrontend{}}
	r.p.SetAccounting(sr.acct)
	r.p.Register(sr.fe)
	if err := comp.AddProviders(r.p.StateProvider()); err != nil {
		t.Fatal(err)
	}
	b := bus.NewLocal(slog.Default(), 256)
	t.Cleanup(b.Close)
	r.p.SetBus(publishing{Bus: b, note: func(ev bus.Event) {
		if msg, ok := ev.Msg.(*eventsv1.StateChanged); ok {
			sr.mu.Lock()
			defer sr.mu.Unlock()
			sr.seen = append(sr.seen, msg.GetPath())
		}
	}})
	return sr
}

// publishing notes every event as it is published: what the core says,
// where a subscriber may be handed two notices of one entry as one
// (bus/topics.go, subjects).
type publishing struct {
	bus.Bus
	note func(bus.Event)
}

func (b publishing) Publish(ev bus.Event) {
	b.note(ev)
	b.Bus.Publish(ev)
}

// read assembles the tree under prefix and returns the leaf reader.
func (sr *stateRig) read(t *testing.T, prefix string) func(p string) string {
	t.Helper()
	tree, err := sr.comp.State(context.Background(), nil, []config.Path{config.MustParsePath(prefix)})
	if err != nil {
		t.Fatal(err)
	}
	return func(p string) string {
		n, err := tree.Get(config.MustParsePath(p))
		if err != nil {
			return "<absent>"
		}
		return n.Lexical()
	}
}

// events waits for n state.changed of the entry and returns how many
// were published in all.
func (sr *stateRig) events(t *testing.T, id string, n int) int {
	t.Helper()
	want := SubscriberEntry(id).String()
	deadline := time.Now().Add(3 * time.Second)
	for {
		sr.mu.Lock()
		count := 0
		for _, p := range sr.seen {
			if p == want {
				count++
			}
		}
		sr.mu.Unlock()
		if count >= n {
			return count
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d state.changed for %s, want %d", count, id, n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (sr *stateRig) reportAt(member, id string, c *upv1.SessionCounters, at uint64, final bool) {
	sr.p.OnSessionStats(bus.Event{Key: member, Msg: &upv1.SessionStatsReport{SessionId: id, Counters: c, UpLocalTimeNs: at, Final: final}})
}

// OS-23, OS-28, OS-40 (ADR 0044 points 1 and 6): every session the
// shard holds is one entry with the record's leaves and the
// placement's group and forwarding member, the one leaf a switchover
// moves; the tree is the CP's, so a backup member's sessions read as
// the active's; an admission in flight is ADMITTING, an ending whose
// Stop is pending TERMINATING until the acknowledgement; a narrowed
// read renders one entry; nothing in an entry is a dataplane handle;
// the core publishes the entry's state.changed at every move.
func TestSubscribersStateFromTheRecords(t *testing.T) {
	sr := newStateRig(t)
	// A PPPoE session on the grouped circuit and an IPoE one on an
	// ungrouped circuit, admitted and committed.
	sr.p.HandlePunt("up1", pppoePunt("ac-g"))
	fg := sr.fe.fctx
	keyG := "ac-g/02:00:00:00:00:09"
	admG, err := fg.Admit(keyG, "02:00:00:00:00:09", Evidence{}, Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	idG := SessionID(keyG)
	// Admitted and not committed: ADMITTING with the circuit alone.
	leaf := sr.read(t, "/subscriber-management/subscribers")
	entryG := "/subscriber-management/subscribers/subscriber[id=" + idG + "]/state/"
	if leaf(entryG+"status") != "ADMITTING" || leaf(entryG+"circuit") != "ac-g" || leaf(entryG+"id") != idG || leaf(entryG+"mac-address") != "<absent>" {
		t.Fatalf("admitting entry: status %s circuit %s", leaf(entryG+"status"), leaf(entryG+"circuit"))
	}
	sr.events(t, idG, 1)
	if err := fg.Commit(admG, Binding{Address: net.IPv4(10, 1, 1, 9), Bound: true}, pppoeFill); err != nil {
		t.Fatal(err)
	}
	sr.online(t, "ac-1", key1, AuthResult{Username: "alice", Policy: "local"})
	id1 := SessionID(key1)
	leaf = sr.read(t, "/subscriber-management/subscribers")
	for p, want := range map[string]string{
		"id": idG, "access-protocol": "osvbng-test-protocols:PPPOE", "status": "ESTABLISHED", "circuit": "ac-g", "resilience-group": "srg-1", "forwarding-member": "up1",
		"mac-address": "02:00:00:00:00:09", "subscriber-profile": "homes", "service-profile": "basic", "ipv4-address": "10.1.1.9",
		"username": "<absent>", "counters/in-octets": "<absent>",
	} {
		if got := leaf(entryG + p); got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
	if leaf(entryG+"established-at") == "<absent>" {
		t.Error("established-at absent")
	}
	entry1 := "/subscriber-management/subscribers/subscriber[id=" + id1 + "]/state/"
	for p, want := range map[string]string{
		"access-protocol": "osvbng-test-protocols:IPOE", "status": "ESTABLISHED", "circuit": "ac-1", "resilience-group": "srg-0", "forwarding-member": "up1",
		"username": "alice", "aaa-policy": "local", "ipv4-address": "10.1.1.10",
	} {
		if got := leaf(entry1 + p); got != want {
			t.Errorf("ungrouped %s = %q, want %q", p, got, want)
		}
	}
	// A narrowed read renders the one entry it names.
	leaf = sr.read(t, "/subscriber-management/subscribers/subscriber[id="+idG+"]")
	if leaf(entryG+"status") != "ESTABLISHED" || leaf(entry1+"status") != "<absent>" {
		t.Fatalf("narrowed read: %s, %s", leaf(entryG+"status"), leaf(entry1+"status"))
	}
	leaf = sr.read(t, "/subscriber-management/subscribers/subscriber[id=sess-nobody]")
	if leaf(entryG+"status") != "<absent>" {
		t.Fatal("a read of an unknown entry rendered another")
	}
	// The switchover moves the forwarding member alone; the backup
	// member holds the same session and reads the same tree.
	commit(t, sr.ds, `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "active-member": "up2"}}]}}}`)
	leaf = sr.read(t, "/subscriber-management/subscribers")
	if leaf(entryG+"forwarding-member") != "up2" || leaf(entryG+"resilience-group") != "srg-1" || leaf(entryG+"ipv4-address") != "10.1.1.9" || leaf(entry1+"forwarding-member") != "up1" {
		t.Fatalf("after the switchover: %s on %s", leaf(entryG+"forwarding-member"), leaf(entryG+"resilience-group"))
	}
	// Every leaf is a name, an address, a time or an enumeration: no
	// sw_if_index, pool index or interface name reaches the tree.
	tree, _ := sr.comp.State(context.Background(), nil, []config.Path{SubscribersPath})
	_ = tree.Leaves(SubscribersPath, func(p config.Path, n *config.Node) {
		for _, bad := range []string{"sw_if_index", "TenGigabit", "host-eth", "/dev/"} {
			if strings.Contains(n.Lexical(), bad) {
				t.Errorf("%s carries a dataplane handle: %s", p, n.Lexical())
			}
		}
	})
	// The ending: an accounted session's entry is TERMINATING with its
	// forwarding member until the Stop is acknowledged, then gone; one
	// whose Stop went from the baseline at once (no member to report
	// through) waits on the acknowledgement alone.
	sc, _ := fg.Context(keyG)
	acctID := sc.GetAccountingSessionId()
	sc1, _ := fg.Context(key1)
	acctID1 := sc1.GetAccountingSessionId()
	sr.p.AccountingAcked(AccountingAck{Kind: AckStart, SubscriberKey: keyG, AcctSessionID: acctID})
	before := sr.events(t, idG, 2)
	if err := sr.p.Terminate(keyG, userRequest); err != nil {
		t.Fatal(err)
	}
	leaf = sr.read(t, "/subscriber-management/subscribers")
	if leaf(entryG+"status") != "TERMINATING" || leaf(entryG+"forwarding-member") != "up2" || leaf(entryG+"circuit") != "ac-g" {
		t.Fatalf("ending: status %s member %s", leaf(entryG+"status"), leaf(entryG+"forwarding-member"))
	}
	sr.events(t, idG, before+1)
	sr.p.AccountingAcked(AccountingAck{Kind: AckStop, SubscriberKey: keyG, AcctSessionID: acctID})
	if err := sr.p.Terminate(key1, userRequest); err != nil {
		t.Fatal(err)
	}
	leaf = sr.read(t, "/subscriber-management/subscribers")
	if leaf(entryG+"status") != "<absent>" || leaf(entry1+"status") != "TERMINATING" {
		t.Fatalf("after the ending: %s, %s", leaf(entryG+"status"), leaf(entry1+"status"))
	}
	sr.p.AccountingAcked(AccountingAck{Kind: AckStop, SubscriberKey: key1, AcctSessionID: acctID1})
	leaf = sr.read(t, "/subscriber-management/subscribers")
	if leaf(entry1+"status") != "<absent>" {
		t.Fatalf("after the acknowledgement: %s", leaf(entry1+"status"))
	}
	sr.events(t, idG, before+2)
	sr.events(t, id1, 4)
}

// OS-6, OS-7, OS-9, OS-10 (ADR 0044 point 4): the counters block is
// the forwarding member's last report folded as accounting folds it,
// with the UP's clock on that report, both families summed: a backup's
// report alone shows nothing, the first active report shows itself,
// the window between a switchover and its fold shows the old
// contributor's last push, the fold moves the block to the new member
// with its time, a reset folds, and a read sends no StatsQuery. The
// ending's entry carries the Stop's total.
func TestSubscribersCountersAreTheFoldedLastReport(t *testing.T) {
	sr := newStateRig(t)
	sr.p.HandlePunt("up1", pppoePunt("ac-g"))
	f := sr.fe.fctx
	key := "ac-g/02:00:00:00:00:09"
	adm, err := f.Admit(key, "02:00:00:00:00:09", Evidence{}, Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 9), Bound: true}, pppoeFill); err != nil {
		t.Fatal(err)
	}
	id := SessionID(key)
	sc := func() *journalv1.SessionContext { c, _ := f.Context(key); return c }
	sr.p.AccountingAcked(AccountingAck{Kind: AckStart, SubscriberKey: key, AcctSessionID: sc().GetAccountingSessionId()})
	block := "/subscriber-management/subscribers/subscriber[id=" + id + "]/state/counters/"
	check := func(step string, inOctets, inPackets, outOctets, outPackets, at string) {
		t.Helper()
		queries := len(sr.store.queries)
		leaf := sr.read(t, "/subscriber-management/subscribers")
		got := fmt.Sprintf("%s %s %s %s %s", leaf(block+"in-octets"), leaf(block+"in-packets"), leaf(block+"out-octets"), leaf(block+"out-packets"), leaf(block+"collected-at"))
		want := fmt.Sprintf("%s %s %s %s %s", inOctets, inPackets, outOctets, outPackets, at)
		if got != want {
			t.Fatalf("%s: counters %s, want %s", step, got, want)
		}
		if len(sr.store.queries) != queries {
			t.Fatalf("%s: a read sent a StatsQuery", step)
		}
	}
	absent := "<absent>"
	check("no report", absent, absent, absent, absent, absent)
	// A backup's report is last seen only; the active has not spoken.
	sr.reportAt("up2", id, counters(5), 500, false)
	check("backup only", absent, absent, absent, absent, absent)
	// The first active report, both families summed (rx is in).
	c := counters(100)
	c.Ipv6RxBytes, c.Ipv6RxPackets, c.Ipv6TxBytes, c.Ipv6TxPackets = 1000, 10, 2000, 20
	sr.reportAt("up1", id, c, 1000, false)
	check("first active report", "1100", "20", "2200", "40", "1000")
	// Switchover to up2: its first report starts the fold; until the
	// old active answers, the block is its last push.
	commit(t, sr.ds, `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "active-member": "up2"}}]}}}`)
	sr.reportAt("up2", id, counters(8), 2000, false)
	check("fold pending", "1100", "20", "2200", "40", "1000")
	// up1 answers: 150 and its IPv6 join the baseline (counters only
	// grow within a life, both families), up2 contributes 8 less its 5
	// as backup, and the block carries up2's clock.
	answer := counters(150)
	answer.Ipv6RxBytes, answer.Ipv6RxPackets, answer.Ipv6TxBytes, answer.Ipv6TxPackets = 1000, 10, 2000, 20
	sr.reportAt("up1", id, answer, 3000, false)
	check("folded", "1153", "25", "2306", "50", "2000")
	sr.reportAt("up2", id, counters(29), 4000, false)
	check("after the fold", "1174", "27", "2348", "54", "4000")
	// A reset on the contributor folds what it forwarded before.
	sr.reportAt("up2", id, counters(3), 5000, false)
	check("reset", "1177", "27", "2354", "54", "5000")
	// The floor the server acknowledged bounds the block from below.
	sr.p.AccountingAcked(AccountingAck{Kind: AckInterim, SubscriberKey: key, AcctSessionID: sc().GetAccountingSessionId(), Total: counters(500)})
	// Per counter: up1's IPv6 stays above the IPv4-only floor.
	check("floor", "1500", "60", "3000", "120", "5000")
	// A report without the UP's clock keeps the CP's receipt time.
	sr.now = sr.now.Add(time.Minute)
	sr.reportAt("up2", id, counters(600), 0, false)
	check("no clock", "1774", "87", "3548", "174", fmt.Sprint(sr.now.UnixNano()))
	// The ending: the entry is TERMINATING with the Stop's total after
	// the final report, until the acknowledgement.
	if err := sr.p.Terminate(key, userRequest); err != nil {
		t.Fatal(err)
	}
	sr.reportAt("up2", id, counters(700), 7000, true)
	leaf := sr.read(t, "/subscriber-management/subscribers")
	if status := leaf("/subscriber-management/subscribers/subscriber[id=" + id + "]/state/status"); status != "TERMINATING" {
		t.Fatalf("status %s", status)
	}
	check("the Stop's total", "1874", "97", "3748", "194", "7000")
	if !strings.HasPrefix(sr.acct.last(), "stop:") || !strings.Contains(sr.acct.last(), ":874:") {
		t.Fatalf("stop %q", sr.acct.last())
	}
}

// pppoePunt is a PPPoE discovery punt on a circuit through a member.
func pppoePunt(acID string) *cpriv1.UpFrame {
	return &cpriv1.UpFrame{Circuit: &cpriv1.CircuitRef{AcId: acID}, Protocol: cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY}
}

// BenchmarkSubscribersProvider bounds the provider at the ADR's scale
// (design/operational-state.md "The benchmark"): a Get of the whole
// list over a synthetic 50k-session pipeline, and a read narrowed to
// one entry. The sessions are built straight into the index with a
// report each, the way a restore leaves them.
func BenchmarkSubscribersProvider(b *testing.B) {
	comp := startComponent(b)
	commit(b, comp.Datastore(), groupDocument)
	ctx := context.Background()
	fe := &captureFrontend{}
	p := New(slog.Default(), &stubStore{}, stubInjector{}, comp.Datastore(), nil, nil, nil, nil, fe)
	now := t0
	for i := 0; i < 50000; i++ {
		key := fmt.Sprintf("ac-g/02:00:00:%02x:%02x:%02x", i>>16, (i>>8)&0xff, i&0xff)
		sc := &journalv1.SessionContext{AccessProtocol: "IPOE", Circuit: "ac-g", MacAddress: key[5:], Username: fmt.Sprintf("user%d", i),
			SubscriberProfile: "homes", AaaPolicy: "local", ServiceProfile: "basic", Ipv4Address: fmt.Sprintf("10.%d.%d.%d", i>>16, (i>>8)&0xff, i&0xff),
			EstablishedAt: timestamppb.New(now), SubscriberKey: key, AccountingMember: "up1", AccountingSessionId: SessionID(key) + "-0001020304050607"}
		s := &session{sc: sc, key: key, circuit: "ac-g", entityType: "ipoe_session", acct: p.newClocks(sc, now)}
		s.acct.keep("up1", &upv1.SessionStatsReport{Counters: counters(uint64(i)), UpLocalTimeNs: uint64(now.UnixNano())}, now)
		p.sessions[SessionID(key)] = s
	}
	if err := comp.AddProviders(p.StateProvider()); err != nil {
		b.Fatal(err)
	}
	b.Run("whole list", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			tree, err := comp.State(ctx, nil, []config.Path{SubscribersPath})
			if err != nil {
				b.Fatal(err)
			}
			if n := len(tree.Root().Path()); n != 0 {
				b.Fatal("root")
			}
		}
	})
	b.Run("one entry", func(b *testing.B) {
		one := SubscriberEntry(SessionID("ac-g/02:00:00:00:10:00"))
		for i := 0; i < b.N; i++ {
			if _, err := comp.State(ctx, nil, []config.Path{one}); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// The core's read side for the block providers (design/operational-
// state.md "The core's read side"): every record kind under the mutex
// for one call, a narrowed prefix to any kind, nothing for an unknown
// id, and a reference that moved on between the snapshot and its
// turn resolves to nothing rather than to another entry.
func TestRecordsReadSide(t *testing.T) {
	sr := newStateRig(t)
	// A session, an admission in flight and an ending whose Stop is
	// pending, side by side.
	sr.online(t, "ac-1", key1, AuthResult{Username: "alice"})
	sr.p.HandlePunt("up1", pppoePunt("ac-g"))
	fg := sr.fe.fctx
	keyG := "ac-g/02:00:00:00:00:09"
	if _, err := fg.Admit(keyG, "02:00:00:00:00:09", Evidence{}, Credentials{}); err != nil {
		t.Fatal(err)
	}
	keyT := "ac-timed/02:00:00:00:00:02"
	sr.online(t, "ac-timed", keyT, AuthResult{Username: "bob"})
	if err := sr.p.Terminate(keyT, userRequest); err != nil {
		t.Fatal(err)
	}
	kinds := func(prefix config.Path) map[string]string {
		out := map[string]string{}
		sr.p.EachRecord(prefix, func(r Record) {
			switch {
			case r.Context == nil:
				out[r.ID] = "admission:" + r.Key
			case r.Context.GetAccountingState() == journalv1.AccountingState_ACCOUNTING_STATE_STOP_PENDING:
				out[r.ID] = "ending:" + r.Key
			default:
				out[r.ID] = "session:" + r.Key
			}
		})
		return out
	}
	all := kinds(SubscribersPath)
	want := map[string]string{SessionID(key1): "session:" + key1, SessionID(keyG): "admission:" + keyG, SessionID(keyT): "ending:" + keyT}
	if fmt.Sprint(all) != fmt.Sprint(want) {
		t.Fatalf("every record: %v, want %v", all, want)
	}
	for id, w := range want {
		if got := kinds(SubscriberEntry(id)); len(got) != 1 || got[id] != w {
			t.Fatalf("narrowed to %s: %v", id, got)
		}
	}
	if got := kinds(SubscriberEntry("sess-nobody")); len(got) != 0 {
		t.Fatalf("an unknown id yielded %v", got)
	}
	// Stale references: the entry left between the snapshot and the
	// lock (an ending acknowledged, an admission withdrawn, a session
	// ended), for the read side and for the core's own entry.
	sr.p.mu.Lock()
	defer sr.p.mu.Unlock()
	for _, r := range []recordRef{{id: "sess-x", acctID: "gone-acct", key: "ac-1/x"}, {id: "sess-y", key: "ac-1/y"}} {
		if _, ok := sr.p.selectRef(r); ok {
			t.Fatalf("stale ref %+v resolved", r)
		}
		if _, ok := sr.p.entry(r, sr.p.profiles.Load(), nil); ok {
			t.Fatalf("stale ref %+v rendered", r)
		}
	}
}

// The subscriber list is paged by the core's provider (config
// EntryLister, osvbng #785): every session's id in order, whatever
// kind of record holds it, and nothing for another path.
func TestTheSubscriberListNamesItsEntries(t *testing.T) {
	sr := newStateRig(t)
	sr.online(t, "ac-timed", "ac-timed/02:00:00:00:00:02", AuthResult{Username: "bob"})
	sr.online(t, "ac-1", key1, AuthResult{Username: "alice"})
	l := sr.p.StateProvider().(config.EntryLister)
	list := append(append(config.Path(nil), SubscribersPath...), config.Elem{Name: "subscriber"})
	ids, ok := l.ListEntries(list)
	if !ok || len(ids) != 2 || ids[0] != SessionID(key1) || ids[1] != SessionID("ac-timed/02:00:00:00:00:02") {
		t.Fatalf("entries %v %v", ids, ok)
	}
	for _, other := range []config.Path{SubscribersPath, SubscriberEntry(ids[0]), append(append(config.Path(nil), SubscribersPath...), config.Elem{Name: "other"})} {
		if _, ok := l.ListEntries(other); ok {
			t.Fatalf("%s was listed", other)
		}
	}
}

// A session's id is derived on every punt and for every row of a
// subscribers read, so it allocates its two strings and nothing else:
// a replacer made a call built 9 KB of tables each time (osvbng #785).
func TestSessionIDAllocatesOnlyItsStrings(t *testing.T) {
	if got := SessionID("ac-g/02:00:00:00:10:00"); got != "sess-ac-g-020000001000" {
		t.Fatalf("id %q", got)
	}
	if n := testing.AllocsPerRun(100, func() { SessionID("ac-g/02:00:00:00:10:00") }); n > 2 {
		t.Fatalf("%v allocations a call", n)
	}
}
