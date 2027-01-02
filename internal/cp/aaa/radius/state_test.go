// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package radius

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"layeh.com/radius"
	"layeh.com/radius/rfc2865"

	eventsv1 "github.com/veesix-networks/osvbng/gen/events/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

type fakeRecords []pipeline.Record

func (f fakeRecords) EachRecord(prefix config.Path, fn func(pipeline.Record)) {
	id := pipeline.SubscriberOf(prefix)
	for _, r := range f {
		if id == "" || r.ID == id {
			fn(r)
		}
	}
}

// OS-23 (ADR 0033 point 2): the accounting block is the record's
// lifecycle on every entry with a context: NONE for a policy without
// an accounting group, the Acct-Session-Id, the User-Name the requests
// carry (the Accept's, else the policy's), the interval in force, and
// the cause once the ending is STOP_PENDING and not before.
func TestAccountingBlockFromTheContext(t *testing.T) {
	comp := startComponent(t)
	none := &journalv1.SessionContext{AccessProtocol: "IPOE", SubscriberKey: "ac-1/02:00:00:00:00:01", Username: "alice"}
	started := &journalv1.SessionContext{AccessProtocol: "IPOE", SubscriberKey: "ac-1/02:00:00:00:00:02", Username: "bob", AccountingUsername: "bob@isp",
		AccountingState: journalv1.AccountingState_ACCOUNTING_STATE_STARTED, AccountingSessionId: "sess-ac-1-020000000002-0011223344556677", AcctInterimIntervalSeconds: 300,
		TerminateCause: journalv1.TerminateCause_TERMINATE_CAUSE_USER_REQUEST}
	stopping := &journalv1.SessionContext{AccessProtocol: "PPPOE", SubscriberKey: "ac-1/02:00:00:00:00:03", Username: "carol",
		AccountingState: journalv1.AccountingState_ACCOUNTING_STATE_STOP_PENDING, AccountingSessionId: "sess-ac-1-020000000003-0011223344556677",
		TerminateCause: journalv1.TerminateCause_TERMINATE_CAUSE_IDLE_TIMEOUT}
	pending := &journalv1.SessionContext{AccessProtocol: "IPOE", SubscriberKey: "ac-1/02:00:00:00:00:04",
		AccountingState: journalv1.AccountingState_ACCOUNTING_STATE_START_PENDING, AccountingSessionId: "sess-ac-1-020000000004-0011223344556677"}
	records := fakeRecords{
		{ID: "sess-a", Key: none.GetSubscriberKey(), Context: none},
		{ID: "sess-b", Key: started.GetSubscriberKey(), Context: started},
		{ID: "sess-c", Key: stopping.GetSubscriberKey(), Context: stopping},
		{ID: "sess-d", Key: pending.GetSubscriberKey(), Context: pending},
		{ID: "sess-e", Key: "ac-1/02:00:00:00:00:05"},
	}
	if err := comp.AddProviders(NewStateProvider(records)); err != nil {
		t.Fatal(err)
	}
	rowsAreTheTree(t, comp, "sess-a", "sess-b", "sess-c", "sess-d", "sess-e")
	tree, err := comp.State(context.Background(), nil, []config.Path{pipeline.SubscribersPath})
	if err != nil {
		t.Fatal(err)
	}
	leaf := func(p string) string {
		n, err := tree.Get(config.MustParsePath("/subscriber-management/subscribers/subscriber" + p))
		if err != nil {
			return "<absent>"
		}
		return n.Lexical()
	}
	for p, want := range map[string]string{
		"[id=sess-a]/state/accounting/state":            "NONE",
		"[id=sess-a]/state/accounting/session-id":       "<absent>",
		"[id=sess-a]/state/accounting/username":         "alice",
		"[id=sess-a]/state/accounting/interim-interval": "0",
		"[id=sess-a]/state/accounting/terminate-cause":  "<absent>",
		"[id=sess-b]/state/accounting/state":            "STARTED",
		"[id=sess-b]/state/accounting/session-id":       "sess-ac-1-020000000002-0011223344556677",
		"[id=sess-b]/state/accounting/username":         "bob@isp",
		"[id=sess-b]/state/accounting/interim-interval": "300",
		"[id=sess-b]/state/accounting/terminate-cause":  "<absent>",
		"[id=sess-c]/state/accounting/state":            "STOP_PENDING",
		"[id=sess-c]/state/accounting/username":         "carol",
		"[id=sess-c]/state/accounting/terminate-cause":  "IDLE_TIMEOUT",
		"[id=sess-d]/state/accounting/state":            "START_PENDING",
		"[id=sess-d]/state/accounting/username":         "<absent>",
		"[id=sess-e]/state/accounting/state":            "<absent>",
	} {
		if got := leaf(p); got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
}

// OS-38 (ADR 0044 point 7): a server's counters and dead-since under
// its entry as the transport counted them, the group's refused, the
// policy's refused for a RADIUS policy, all read through the assembly;
// dead-since moves with a state.changed of the server's entry and goes
// when the server answers again.
func TestServerCountersAndDeadSince(t *testing.T) {
	srv := newFakeServer(t, "testing123", func(*radius.Packet, []byte) *radius.Packet { return nil })
	comp := startComponent(t)
	if err := commit(t, comp.Datastore(), authJSON("", srv)); err != nil {
		t.Fatal(err)
	}
	pr := NewProvider(slog.Default(), comp.Datastore(), newAcks())
	pr.unit = 20 * time.Millisecond
	b := bus.NewLocal(slog.Default(), 64)
	t.Cleanup(b.Close)
	var mu sync.Mutex
	var seen []string
	b.Subscribe(bus.TopicStateChanged, func(ev bus.Event) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, ev.Msg.(*eventsv1.StateChanged).GetPath())
	})
	pr.SetBus(b)
	if err := comp.AddProviders(pr.StateProvider()); err != nil {
		t.Fatal(err)
	}
	waitConverged(t, comp)
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); !errors.Is(err, errAllDead) {
		t.Fatalf("every server dead: %v", err)
	}
	read := func() func(p string) string {
		tree, err := comp.State(context.Background(), nil, []config.Path{aaaRoot})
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
	server := "/subscriber-management/aaa/radius/server-groups/server-group[name=g1]/servers/server[address=127.0.0.1]/state/"
	leaf := read()
	for p, want := range map[string]string{
		server + "counters/access-requests": "1", server + "counters/retried-access-requests": "1", server + "counters/timeout-access-requests": "1",
		server + "counters/access-accepts": "<absent>", server + "counters/queue-overflow": "<absent>",
		server + "address": "127.0.0.1", server + "secret-key": "testing123",
		"/subscriber-management/aaa/radius/server-groups/server-group[name=g1]/state/counters/refused":        "1",
		"/subscriber-management/aaa/radius/server-groups/server-group[name=g1]/state/counters/queue-overflow": "0",
		"/subscriber-management/aaa/policies/policy[name=p]/radius/state/counters/refused":                    "0",
	} {
		if got := leaf(p); got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
	if got := leaf(server + "dead-since"); got == "<absent>" || got == "0" {
		t.Fatalf("dead-since %q after the schedule ran out", got)
	}
	// The bus delivers on its own goroutine: an event follows the call
	// that caused it by a moment on a loaded box, so the test waits for
	// the count it expects, and never fails while holding the mutex the
	// subscriber needs (a Fatalf under it deadlocked the hosted runner).
	events := func(want int) []string {
		for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			mu.Lock()
			got := append([]string(nil), seen...)
			mu.Unlock()
			if len(got) >= want || time.Now().After(deadline) {
				return got
			}
		}
	}
	entry := serverEntry("g1", "127.0.0.1").String()
	if got := events(1); len(got) != 1 || got[0] != entry {
		t.Fatalf("state.changed %v, want one for %s", got, entry)
	}
	// Alive again: the probe by the next request after the dead time
	// clears dead-since with a second event; the counters stay.
	srv.setHandler(accept())
	time.Sleep(60 * time.Millisecond)
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatal(err)
	}
	leaf = read()
	if leaf(server+"dead-since") != "<absent>" || leaf(server+"counters/access-accepts") != "1" || leaf(server+"counters/timeout-access-requests") != "1" {
		t.Fatalf("after the recovery: dead-since %q, accepts %q", leaf(server+"dead-since"), leaf(server+"counters/access-accepts"))
	}
	if got := events(2); len(got) != 2 || got[1] != entry {
		t.Fatalf("state.changed %v after the recovery", got)
	}
}

// OS-38: a RADIUS policy without a password template refuses the IPoE
// admission on the policy's refused leaf (rule 8a), and an Accept
// attribute the reader ignores is a radius drop by reason, both read
// through the assembly.
func TestRadiusDropsAndPolicyRefused(t *testing.T) {
	srv := newFakeServer(t, "testing123", accept())
	comp := startComponent(t)
	// A second server nothing was sent to and a policy of another
	// provider: neither has radius state, nothing of theirs is in use.
	js := strings.Replace(labJSON("RADIUS", `"authentication-group": "g1"`, serverJSON("127.0.0.1", srv.port, ""), serverJSON("127.0.0.2", srv.port, "")),
		`"policies": {"policy": [`, `"policies": {"policy": [{"config": {"name": "local", "authentication-provider": "LOCAL", "username-format": "$remote-id$"}}, `, 1)
	if err := commit(t, comp.Datastore(), js); err != nil {
		t.Fatal(err)
	}
	pr := NewProvider(slog.Default(), comp.Datastore(), newAcks())
	pr.unit = 20 * time.Millisecond
	if err := comp.AddProviders(pr.StateProvider()); err != nil {
		t.Fatal(err)
	}
	waitConverged(t, comp)
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); !errors.Is(err, errNoPassword) {
		t.Fatalf("no password template: %v", err)
	}
	if _, err := pr.readAccept(acceptPacket(func(p *radius.Packet) { rfc2865.FramedIPNetmask_Add(p, net.IPv4(255, 255, 255, 0)) }), nil, pr.current().names, nil, 0); err != nil {
		t.Fatal(err)
	}
	tree, err := comp.State(context.Background(), nil, []config.Path{aaaRoot})
	if err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]string{
		"/subscriber-management/aaa/policies/policy[name=p]/radius/state/counters/refused":                                                       "1",
		"/subscriber-management/aaa/radius/drops/drop[reason=framed-ip-netmask without an address ignored]/state/count":                          "1",
		"/subscriber-management/aaa/radius/drops/drop[reason=framed-ip-netmask without an address ignored]/state/reason":                         "framed-ip-netmask without an address ignored",
		"/subscriber-management/aaa/radius/server-groups/server-group[name=g1]/servers/server[address=127.0.0.1]/state/dead-since":               "<absent>",
		"/subscriber-management/aaa/radius/server-groups/server-group[name=g1]/servers/server[address=127.0.0.2]/state/address":                  "127.0.0.2",
		"/subscriber-management/aaa/radius/server-groups/server-group[name=g1]/servers/server[address=127.0.0.2]/state/counters/access-requests": "<absent>",
		"/subscriber-management/aaa/policies/policy[name=local]/radius/state/counters/refused":                                                   "<absent>",
	} {
		n, err := tree.Get(config.MustParsePath(p))
		got := "<absent>"
		if err == nil {
			got = n.Lexical()
		}
		if got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
	// A server committed after the provider's last refresh is in the
	// view before it is in the provider: nothing of it is in use until
	// the provider reads the generation.
	if err := commit(t, comp.Datastore(), labJSON("RADIUS", `"authentication-group": "g1"`,
		serverJSON("127.0.0.1", srv.port, ""), serverJSON("127.0.0.2", srv.port, ""), serverJSON("127.0.0.3", srv.port, ""))); err != nil {
		t.Fatal(err)
	}
	waitConverged(t, comp)
	tree, err = comp.State(context.Background(), nil, []config.Path{aaaRoot})
	if err != nil {
		t.Fatal(err)
	}
	third := "/subscriber-management/aaa/radius/server-groups/server-group[name=g1]/servers/server[address=127.0.0.3]/state/"
	if _, err := tree.Get(config.MustParsePath(third + "address")); err != nil {
		t.Fatalf("the third server's entry: %v", err)
	}
	if _, err := tree.Get(config.MustParsePath(third + "counters")); err == nil {
		t.Fatal("a server the provider has not read has counters")
	}
}

// waitConverged waits for every driver to apply the running
// generation, which the re-exported entries come from.
func waitConverged(t *testing.T, comp *config.Component) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); !comp.Converged(); {
		if time.Now().After(deadline) {
			t.Fatal("the config component did not converge")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
