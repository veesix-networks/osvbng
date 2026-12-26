// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package httpaaa

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// acctContext is the session context Commit would write for the lab's
// IPoE request under policy p, STARTED, with the fields the record
// reads.
func acctContext() *journalv1.SessionContext {
	req := ipoeRequest()
	return &journalv1.SessionContext{SubscriberKey: req.SubscriberKey, AccessProtocol: "IPOE", Circuit: req.Circuit, MacAddress: req.ClientMAC, Username: "r-7",
		AaaPolicy: "p", ServiceProfile: "basic", OuterVlan: req.OuterVlan, InnerVlan: req.InnerVlan, AccountingSessionId: req.AccountingSessionID,
		AuthEvidence: &journalv1.AuthEvidence{CircuitId: req.Evidence.CircuitID, RemoteId: req.Evidence.RemoteID, Hostname: req.Evidence.Hostname},
		Ipv4Address:  "10.1.1.10", Ipv6Address: "2001:db8:2::100", DelegatedPrefix: "2001:db8:100:aa00::/56",
		AccountingState: journalv1.AccountingState_ACCOUNTING_STATE_STARTED, AcctAuthentic: journalv1.AcctAuthentic_ACCT_AUTHENTIC_REMOTE,
		Class: [][]byte{[]byte("c1"), []byte("c2")}, AccountingUsername: "nemo@isp",
		TerminateCause: journalv1.TerminateCause_TERMINATE_CAUSE_USER_REQUEST,
		EstablishedAt:  timestamppb.New(time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)),
		TerminatedAt:   timestamppb.New(time.Date(2026, 11, 11, 12, 1, 30, 0, time.UTC))}
}

// The accounting documents (design/http-aaa.md "POST <url>/accounting";
// HTA-23 to HTA-25): the identity set on every event, no counters on
// the start, the fold's counters both families summed and the session
// time on interim and stop, the cause on stop only, the stamps in UTC,
// the delay from the event, the Class as received, authentic by the
// plan, the addresses as bound; the username the reply's, else ours.
func TestAccountingDocumentsCarryTheLifecycle(t *testing.T) {
	sc := acctContext()
	event := sc.GetEstablishedAt().AsTime()
	total := &upv1.SessionCounters{Ipv4RxPackets: 10, Ipv4RxBytes: 1000, Ipv4TxPackets: 20, Ipv4TxBytes: 2000, Ipv6RxPackets: 1, Ipv6RxBytes: 100, Ipv6TxPackets: 2, Ipv6TxBytes: 200}
	start := record("cp1", pipeline.AckStart, sc, nil, event, event.Add(3*time.Second))
	interim := record("cp1", pipeline.AckInterim, sc, total, event.Add(60*time.Second), event.Add(60*time.Second))
	stop := record("cp1", pipeline.AckStop, sc, total, sc.GetTerminatedAt().AsTime(), sc.GetTerminatedAt().AsTime().Add(45*time.Second))
	for name, d := range map[string]accountingDocument{"start": start, "interim": interim, "stop": stop} {
		if d.Version != 1 || d.NasIdentifier != "cp1" || d.AcctSessionID != sc.GetAccountingSessionId() || d.Policy != "p" || d.Username != "nemo@isp" || d.AccessProtocol != "IPOE" ||
			d.Circuit != "ac-1" || d.ClientMAC != "02:00:00:00:00:07" || d.OuterVlan != 100 || d.InnerVlan != 7 || d.Evidence == nil || d.Evidence.RemoteID != "r-7" ||
			len(d.Class) != 2 || d.Authentic != "remote" || d.IPv4Address != "10.1.1.10" || d.IPv6Address != "2001:db8:2::100" || d.DelegatedPrefix != "2001:db8:100:aa00::/56" ||
			d.EstablishedAt != "2026-11-11T12:00:00Z" {
			t.Errorf("%s identity set %+v", name, d)
		}
	}
	if start.Event != "start" || start.InputOctets != nil || start.SessionTime != nil || start.TerminateCause != "" || start.Delay != 3 || start.EventAt != "2026-11-11T12:00:00Z" || start.SentAt != "2026-11-11T12:00:03Z" {
		t.Errorf("start %+v", start)
	}
	if interim.Event != "interim" || *interim.InputOctets != 1100 || *interim.OutputOctets != 2200 || *interim.InputPackets != 11 || *interim.OutputPackets != 22 || *interim.SessionTime != 60 || interim.Delay != 0 || interim.TerminateCause != "" {
		t.Errorf("interim %+v", interim)
	}
	if stop.Event != "stop" || *stop.SessionTime != 90 || stop.TerminateCause != "USER_REQUEST" || stop.Delay != 45 || stop.EventAt != "2026-11-11T12:01:30Z" {
		t.Errorf("stop %+v", stop)
	}
	// Our username when the reply gave none; local and radius as the
	// plan set them; nothing for an unspecified value; the session
	// time floored at zero when the clocks disagree.
	local := acctContext()
	local.AccountingUsername, local.AcctAuthentic = "", journalv1.AcctAuthentic_ACCT_AUTHENTIC_LOCAL
	if d := record("cp1", pipeline.AckStart, local, nil, event, event); d.Username != "r-7" || d.Authentic != "local" {
		t.Errorf("local %+v", d)
	}
	local.AcctAuthentic = journalv1.AcctAuthentic_ACCT_AUTHENTIC_RADIUS
	if d := record("cp1", pipeline.AckInterim, local, total, event.Add(-time.Second), event); d.Authentic != "radius" || *d.SessionTime != 0 {
		t.Errorf("radius %+v", d)
	}
	local.AcctAuthentic = journalv1.AcctAuthentic_ACCT_AUTHENTIC_UNSPECIFIED
	if d := record("cp1", pipeline.AckStart, local, nil, event, event); d.Authentic != "" {
		t.Errorf("unspecified %+v", d)
	}
	if b, _ := json.Marshal(start); strings.Contains(string(b), "input_octets") || !strings.Contains(string(b), `"class":["YzE=","YzI="]`) {
		t.Errorf("start on the wire %s", b)
	}
}

// HTA-1, HTA-2, HTA-26 (rfc9110 9.2.2; ADR 0033 points 3 to 5; ADR
// 0054 point 3): a record the endpoint does not acknowledge is retried
// on the backoff forever, one send per pass, each repeat the same
// record (acct_session_id, event, event_at) with a larger delay and a
// new sent_at; a 5xx marks the endpoint dead and a 4xx does not; the
// acknowledgement reaches the core with the session's key and id.
func TestAccountingRetriesCarryTheSameKeyAndAGrowingDelay(t *testing.T) {
	var seen atomic.Int32
	srv := newFakeServer(t, func(w http.ResponseWriter, _ received) {
		switch n := seen.Add(1); {
		case n <= 2:
			w.WriteHeader(http.StatusBadGateway)
		case n <= 4:
			w.WriteHeader(http.StatusUnprocessableEntity)
		default:
			w.WriteHeader(http.StatusOK)
		}
	})
	pr, a, _ := newProvider(t, acctJSON("HTTP", srv))
	run(t, pr)
	sc := acctContext()
	sc.EstablishedAt = timestamppb.New(time.Now().Add(-30 * time.Second))
	pr.Start(sc)
	got := waitAcks(t, a, 1)
	if got[0].Kind != pipeline.AckStart || got[0].SubscriberKey != sc.GetSubscriberKey() || got[0].AcctSessionID != sc.GetAccountingSessionId() || got[0].Total != nil {
		t.Fatalf("ack %+v", got[0])
	}
	reqs := srv.requests()
	if len(reqs) < 5 {
		t.Fatalf("%d requests", len(reqs))
	}
	var lastDelay float64
	var eventAt string
	for i, r := range reqs {
		doc := decode(t, r)
		if r.path != "/accounting" || doc["event"] != "start" || doc["acct_session_id"] != sc.GetAccountingSessionId() {
			t.Fatalf("request %d: %s %v", i, r.path, doc)
		}
		if eventAt == "" {
			eventAt = doc["event_at"].(string)
		} else if doc["event_at"] != eventAt {
			t.Fatalf("request %d changed event_at: %v, was %s", i, doc["event_at"], eventAt)
		}
		if d := doc["delay"].(float64); d < lastDelay {
			t.Fatalf("delay went backwards at %d: %v after %v", i, d, lastDelay)
		} else {
			lastDelay = d
		}
	}
	if lastDelay < 30 {
		t.Fatalf("last delay %v", lastDelay)
	}
	c := pr.counted()
	if c["e1/accounting-requests"] < 5 || c["e1/accounting-failures"] != 4 || c["e1/accounting-acks"] != 1 || c["e1/dead-since"] != 0 {
		t.Fatalf("counters %v", c)
	}
	if _, ok := pr.queue[queueKey(pipeline.AckStart, sc.GetAccountingSessionId())]; ok {
		t.Fatal("acknowledged record still queued")
	}
}

// A 5xx on an accounting document marks the endpoint dead for
// authentication too; the record keeps retrying and is the probe.
func TestAnAccountingFailureMarksTheEndpointDead(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	srv := newFakeServer(t, func(w http.ResponseWriter, r received) {
		if fail.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		acceptAll()(w, r)
	})
	pr, a, _ := newProvider(t, acctJSON("HTTP", srv))
	run(t, pr)
	pr.Start(acctContext())
	for deadline := time.Now().Add(2 * time.Second); pr.counted()["e1/dead-since"] == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the endpoint was not marked dead")
		}
	}
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err == nil || !strings.Contains(err.Error(), "endpoint e1 is dead") {
		t.Fatalf("authenticate while dead: %v", err)
	}
	fail.Store(false)
	waitAcks(t, a, 1)
	if c := pr.counted(); c["e1/dead-since"] != 0 || c["e1/accounting-acks"] != 1 {
		t.Fatalf("after the acknowledgement: %v", c)
	}
}

// HTA-7: any 2xx acknowledges an accounting document (204 here), its
// body ignored.
func TestAccountingIsAcknowledgedByAny2xx(t *testing.T) {
	srv := newFakeServer(t, func(w http.ResponseWriter, _ received) { w.WriteHeader(http.StatusNoContent) })
	pr, a, _ := newProvider(t, acctJSON("LOCAL", srv))
	run(t, pr)
	sc := acctContext()
	sc.AcctAuthentic = journalv1.AcctAuthentic_ACCT_AUTHENTIC_LOCAL
	pr.Interim(sc, &upv1.SessionCounters{Ipv4RxBytes: 5})
	got := waitAcks(t, a, 1)
	if got[0].Kind != pipeline.AckInterim || got[0].Total.GetIpv4RxBytes() != 5 || len(srv.requests()) != 1 {
		t.Fatalf("ack %+v, %d requests", got[0], len(srv.requests()))
	}
}

// One interim generation per session is ever in the queue: a newer one
// replaces a waiting one, and one in flight when its replacement
// arrived acknowledges what it sent, the replacement going after; an
// identical replacement is not sent again.
func TestOneInterimGenerationInFlight(t *testing.T) {
	release := make(chan struct{})
	srv := newFakeServer(t, func(w http.ResponseWriter, _ received) {
		<-release
		w.WriteHeader(http.StatusOK)
	})
	// A failed assertion must not leave a handler waiting for the
	// server's close.
	t.Cleanup(func() {
		defer func() { recover() }()
		close(release)
	})
	// The server holds each answer until the case releases it, so the
	// attempt has the whole second and not accounting's 20 ms: on a busy
	// runner the TLS exchange alone overran those, and an attempt that
	// times out waits for a Pass this case does not make.
	pr, a, _ := newProvider(t, strings.Replace(acctJSON("HTTP", srv), shortTimeout, "", 1))
	sc := acctContext()
	pr.Interim(sc, &upv1.SessionCounters{Ipv4RxBytes: 1})
	pr.Interim(sc, &upv1.SessionCounters{Ipv4RxBytes: 2})
	if len(pr.queue) != 1 || pr.queue[queueKey(pipeline.AckInterim, sc.GetAccountingSessionId())].total.GetIpv4RxBytes() != 2 {
		t.Fatalf("queue %v", pr.queue)
	}
	pr.Pass(time.Now())
	for deadline := time.Now().Add(2 * time.Second); len(srv.requests()) == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("nothing sent")
		}
	}
	pr.Interim(sc, &upv1.SessionCounters{Ipv4RxBytes: 3})
	release <- struct{}{}
	got := waitAcks(t, a, 1)
	if got[0].Total.GetIpv4RxBytes() != 2 {
		t.Fatalf("the in-flight generation acknowledged %v", got[0].Total)
	}
	pr.Pass(time.Now())
	release <- struct{}{}
	got = waitAcks(t, a, 2)
	if got[1].Total.GetIpv4RxBytes() != 3 || len(srv.requests()) != 2 {
		t.Fatalf("the replacement: %v, %d requests", got[1].Total, len(srv.requests()))
	}
	// The same Stop handed over again while the first is in flight
	// (the core's clone when its acknowledgement is slow): merged,
	// acknowledged once, not resent; an interim is never identical,
	// its event instant is the send's.
	pr.Stop(sc, &upv1.SessionCounters{Ipv4RxBytes: 4})
	pr.Pass(time.Now())
	for deadline := time.Now().Add(2 * time.Second); len(srv.requests()) < 3; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the stop was not sent")
		}
	}
	pr.Stop(sc, &upv1.SessionCounters{Ipv4RxBytes: 4})
	release <- struct{}{}
	waitAcks(t, a, 3)
	time.Sleep(50 * time.Millisecond)
	pr.Pass(time.Now())
	time.Sleep(50 * time.Millisecond)
	if len(srv.requests()) != 3 || len(pr.queue) != 0 {
		t.Fatalf("an identical replacement was sent again: %d requests, queue %d", len(srv.requests()), len(pr.queue))
	}
}

// ADR 0033 point 5: a stop drops a pending start and interim of the
// same session, so the endpoint never receives a start after the stop;
// Drop gives up everything the session has queued; a record of a
// session the operator's clear removed is not resent.
func TestStopDropsAPendingStartAndDropClearsTheQueue(t *testing.T) {
	srv := newFakeServer(t, func(w http.ResponseWriter, _ received) { w.WriteHeader(http.StatusInternalServerError) })
	pr, _, _ := newProvider(t, acctJSON("HTTP", srv))
	sc := acctContext()
	pr.Start(sc)
	pr.Interim(sc, &upv1.SessionCounters{})
	pr.Stop(sc, &upv1.SessionCounters{Ipv4RxBytes: 9})
	if len(pr.queue) != 1 || pr.queue[queueKey(pipeline.AckStop, sc.GetAccountingSessionId())] == nil {
		t.Fatalf("queue %v", pr.queue)
	}
	pr.Drop(sc.GetAccountingSessionId())
	pr.Drop("nothing")
	if len(pr.queue) != 0 {
		t.Fatalf("queue %v after the drop", pr.queue)
	}
	pr.Pass(time.Now())
	time.Sleep(50 * time.Millisecond)
	if len(srv.requests()) != 0 {
		t.Fatal("a dropped record was sent")
	}
}

// A record whose endpoint left the configuration (renamed under the
// policy) stays queued on the backoff with the reason, never lost.
func TestARecordWhoseEndpointIsGoneRetries(t *testing.T) {
	srv := newFakeServer(t, acceptAll())
	pr, a, ds := newProvider(t, acctJSON("HTTP", srv))
	sc := acctContext()
	pr.Start(sc)
	v, _ := config.DecodeJSON([]byte(labJSON("HTTP", `"authentication-endpoint": "e2", "accounting-endpoint": "e2"`, endpointJSON("e2", srv, ""))))
	if _, err := ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		if err := tree.MergeJSON(config.Path{}, v, false); err != nil {
			return err
		}
		return tree.Delete(config.MustParsePath("/subscriber-management/aaa/http/endpoints/endpoint[name=e1]"))
	}); err != nil {
		t.Fatal(err)
	}
	pr.Pass(time.Now())
	time.Sleep(50 * time.Millisecond)
	if len(a.all()) != 0 || len(srv.requests()) != 0 {
		t.Fatal("a record for a missing endpoint went somewhere")
	}
	p := pr.queue[queueKey(pipeline.AckStart, sc.GetAccountingSessionId())]
	if p == nil || p.backoff != 5*pr.unit {
		t.Fatalf("queue %v", pr.queue)
	}
	// The cap: the backoff doubles to 60 units and the warning fires
	// each pass there.
	for i := 0; i < 6; i++ {
		pr.Pass(time.Now().Add(time.Hour))
		time.Sleep(30 * time.Millisecond)
	}
	if p.backoff != 60*pr.unit {
		t.Fatalf("backoff %v", p.backoff)
	}
}

// Plan (ADR 0054 point 4): enabled for a policy naming an accounting
// endpoint, the profile's interim over the reply's, no NAS-Port-Id,
// Acct-Authentic Remote under HTTP, RADIUS under RADIUS, Local
// otherwise; Accounts answers the dispatcher; Groups and On are
// nothing.
func TestPlanAndAccounts(t *testing.T) {
	srv := newFakeServer(t, acceptAll())
	pr, _, _ := newProvider(t, acctJSON("HTTP", srv))
	sc := acctContext()
	plan := pr.Plan(sc, 300)
	if !plan.Enabled || plan.Interval != 300 || plan.NasPortID != "" || plan.Authentic != journalv1.AcctAuthentic_ACCT_AUTHENTIC_REMOTE || !pr.Accounts("p") || pr.Accounts("q") || pr.Groups() != nil {
		t.Fatalf("plan %+v", plan)
	}
	pr.On("g1")
	sc.ServiceProfile = "gold"
	if plan := pr.Plan(sc, 300); plan.Interval != 120 {
		t.Fatalf("profile override %+v", plan)
	}
	for provider, want := range map[string]journalv1.AcctAuthentic{"LOCAL": journalv1.AcctAuthentic_ACCT_AUTHENTIC_LOCAL, "RADIUS": journalv1.AcctAuthentic_ACCT_AUTHENTIC_RADIUS} {
		js := acctJSON(provider, srv)
		if provider == "RADIUS" {
			js = strings.Replace(js, `"http": {"config": {"accounting-endpoint": "e1"}}`, `"http": {"config": {"accounting-endpoint": "e1"}}, "radius": {"config": {"authentication-group": "g1"}}`, 1)
			js = strings.Replace(js, `"aaa": {`, `"aaa": {"radius": {"server-groups": {"server-group": [{"config": {"name": "g1", "nas-identifier": "cp1"}, "servers": {"server": [{"config": {"address": "10.0.0.10", "secret-key": "testing123"}}]}}]}}, `, 1)
		}
		other, _, _ := newProvider(t, js)
		if plan := other.Plan(sc, 300); plan.Authentic != want || !plan.Enabled {
			t.Fatalf("%s: plan %+v", provider, plan)
		}
	}
	none, _, _ := newProvider(t, labJSON("LOCAL", "", endpointJSON("e1", srv, "")))
	if plan := none.Plan(sc, 300); plan.Enabled || none.Accounts("p") {
		t.Fatalf("no accounting endpoint: %+v", plan)
	}
}

// A transport failure on an accounting document is a failure counted
// on the endpoint, a dead marking, and a retry on the backoff.
func TestAnAccountingTransportErrorRetries(t *testing.T) {
	srv := newFakeServer(t, acceptAll())
	pr, a, _ := newProvider(t, acctJSON("HTTP", srv))
	srv.srv.CloseClientConnections()
	srv.srv.Close()
	sc := acctContext()
	pr.Start(sc)
	pr.Pass(time.Now())
	// The delivery counts its failure, marks the endpoint dead and only
	// then, back under the provider's lock, schedules the retry: the
	// retry's backoff is the last of the three, so it is what is waited
	// for. Waiting on the failure counter read the other two a few
	// instructions early on a loaded box.
	backoff := func() time.Duration {
		pr.mu.Lock()
		defer pr.mu.Unlock()
		if p := pr.queue[queueKey(pipeline.AckStart, sc.GetAccountingSessionId())]; p != nil {
			return p.backoff
		}
		return 0
	}
	for deadline := time.Now().Add(2 * time.Second); backoff() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no retry scheduled: counters %v", pr.counted())
		}
	}
	if c := pr.counted(); c["e1/accounting-failures"] != 1 || c["e1/transport-errors"] != 1 || c["e1/dead-since"] == 0 || len(a.all()) != 0 {
		t.Fatalf("counters %v, acks %v", c, a.all())
	}
	if got := backoff(); got != 1*pr.unit {
		t.Fatalf("backoff %v, want %v", got, 1*pr.unit)
	}
}
