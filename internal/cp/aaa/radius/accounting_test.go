// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package radius

import (
	"context"
	"encoding/binary"
	"net"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"layeh.com/radius"
	"layeh.com/radius/rfc2865"
	"layeh.com/radius/rfc2866"
	"layeh.com/radius/rfc2869"
	"layeh.com/radius/rfc4679"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

func acctContext() *journalv1.SessionContext {
	sc := contextOf(ipoeRequest())
	sc.AccessProtocol = "PPPOE"
	sc.AccountingState = journalv1.AccountingState_ACCOUNTING_STATE_STARTED
	sc.NasPortId = "ac-1:100.7"
	sc.AcctAuthentic = journalv1.AcctAuthentic_ACCT_AUTHENTIC_RADIUS
	sc.Class = [][]byte{[]byte("c1"), []byte("c2")}
	sc.AccountingUsername = "nemo@isp"
	sc.TerminateCause = journalv1.TerminateCause_TERMINATE_CAUSE_USER_REQUEST
	sc.TerminatedAt = timestamppb.New(sc.GetEstablishedAt().AsTime().Add(90 * time.Second))
	return sc
}

func encode(t *testing.T, pr *Provider, sc *journalv1.SessionContext, status rfc2866.AcctStatusType, total *upv1.SessionCounters, event time.Time, delay time.Duration) *radius.Packet {
	t.Helper()
	g, s := testGroup("")
	wire, err := pr.accountingRequest(g, s, 15, sc, status, total, event, delay)
	if err != nil {
		t.Fatal(err)
	}
	if !radius.IsAuthenticRequest(wire, s.secret) {
		t.Fatal("accounting request authenticator")
	}
	p, err := radius.Parse(wire, s.secret)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// rfc2866 4.1, 5.1 to 5.10, 5.13; rfc2869 2.1, 5.3: Start carries the
// identity set and no counters; Interim-Update and Stop carry the
// cumulative counters and the session time; Stop alone the cause;
// each attribute once; no password, Reply-Message or State; the
// address actually bound; Framed-Protocol for PPPoE only; the same
// Acct-Session-Id throughout; the Accept's User-Name and every Class
// echoed; Acct-Authentic per the plan; Event-Timestamp the event's
// instant and Acct-Delay-Time the delay given.
func TestAccountingRequestAttributes(t *testing.T) {
	pr, _ := reader()
	sc := acctContext()
	event := sc.GetEstablishedAt().AsTime()
	total := &upv1.SessionCounters{Ipv4RxPackets: 10, Ipv4RxBytes: 1000, Ipv4TxPackets: 20, Ipv4TxBytes: 2000, Ipv6RxPackets: 1, Ipv6RxBytes: 100, Ipv6TxPackets: 2, Ipv6TxBytes: 200}
	start := encodeWithView(t, pr, sc, rfc2866.AcctStatusType_Value_Start, nil, event, 0)
	interim := encodeWithView(t, pr, sc, rfc2866.AcctStatusType_Value_InterimUpdate, total, event.Add(60*time.Second), 3*time.Second)
	stop := encodeWithView(t, pr, sc, rfc2866.AcctStatusType_Value_Stop, total, sc.GetTerminatedAt().AsTime(), 0)
	for name, p := range map[string]*radius.Packet{"start": start, "interim": interim, "stop": stop} {
		c := counts(p)
		for _, typ := range []radius.Type{rfc2866.AcctStatusType_Type, rfc2866.AcctSessionID_Type, rfc2865.UserName_Type, rfc2865.NASIdentifier_Type, rfc2865.NASPortType_Type,
			rfc2869.NASPortID_Type, rfc2865.ServiceType_Type, rfc2865.FramedProtocol_Type, rfc2865.FramedIPAddress_Type, rfc2865.CallingStationID_Type, rfc2866.AcctAuthentic_Type,
			rfc2866.AcctDelayTime_Type, rfc2869.EventTimestamp_Type, rfc2865.VendorSpecific_Type} {
			if c[typ] != 1 {
				t.Errorf("%s: type %d appears %d times", name, typ, c[typ])
			}
		}
		for _, typ := range []radius.Type{rfc2865.UserPassword_Type, rfc2865.CHAPPassword_Type, rfc2865.ReplyMessage_Type, rfc2865.State_Type, rfc2869.MessageAuthenticator_Type, rfc2865.NASPort_Type} {
			if c[typ] != 0 {
				t.Errorf("%s: type %d sent", name, typ)
			}
		}
		if c[rfc2865.Class_Type] != 2 || rfc2865.UserName_GetString(p) != "nemo@isp" || rfc2866.AcctSessionID_GetString(p) != sc.GetAccountingSessionId() ||
			rfc2866.AcctAuthentic_Get(p) != rfc2866.AcctAuthentic_Value_RADIUS || !rfc2865.FramedIPAddress_Get(p).Equal(net.IPv4(10, 1, 1, 10)) ||
			rfc2869.NASPortID_GetString(p) != "ac-1:100.7" || rfc4679.ADSLAgentRemoteID_GetString(p) != "r-7" || rfc2865.CallingStationID_GetString(p) != "02:00:00:00:00:07" {
			t.Errorf("%s: identity set %v", name, p.Attributes)
		}
	}
	if c := counts(start); c[rfc2866.AcctInputOctets_Type] != 0 || c[rfc2866.AcctSessionTime_Type] != 0 || c[rfc2866.AcctTerminateCause_Type] != 0 {
		t.Fatalf("start carries counters: %v", start.Attributes)
	}
	if ts := rfc2869.EventTimestamp_Get(start); !ts.Equal(event) {
		t.Fatalf("start event-timestamp %v", ts)
	}
	if rfc2866.AcctInputOctets_Get(interim) != 1100 || rfc2866.AcctOutputOctets_Get(interim) != 2200 || rfc2866.AcctInputPackets_Get(interim) != 11 || rfc2866.AcctOutputPackets_Get(interim) != 22 ||
		rfc2869.AcctInputGigawords_Get(interim) != 0 || rfc2869.AcctOutputGigawords_Get(interim) != 0 || rfc2866.AcctSessionTime_Get(interim) != 60 || rfc2866.AcctDelayTime_Get(interim) != 3 ||
		counts(interim)[rfc2866.AcctTerminateCause_Type] != 0 || counts(interim)[rfc2869.AcctInputGigawords_Type] != 1 {
		t.Fatalf("interim %v", interim.Attributes)
	}
	if rfc2866.AcctTerminateCause_Get(stop) != rfc2866.AcctTerminateCause_Value_UserRequest || rfc2866.AcctSessionTime_Get(stop) != 90 {
		t.Fatalf("stop %v", stop.Attributes)
	}
	// IPoE: no Framed-Protocol; Local when the LOCAL provider admitted;
	// our username when the Accept gave none; no address when none
	// was captured.
	ipoe := acctContext()
	ipoe.AccessProtocol, ipoe.AcctAuthentic, ipoe.AccountingUsername, ipoe.Ipv4Address = "IPOE", journalv1.AcctAuthentic_ACCT_AUTHENTIC_LOCAL, "", ""
	p := encodeWithView(t, pr, ipoe, rfc2866.AcctStatusType_Value_Start, nil, event, 0)
	if c := counts(p); c[rfc2865.FramedProtocol_Type] != 0 || c[rfc2865.FramedIPAddress_Type] != 0 || rfc2866.AcctAuthentic_Get(p) != rfc2866.AcctAuthentic_Value_Local || rfc2865.UserName_GetString(p) != "r-7" {
		t.Fatalf("ipoe start %v", p.Attributes)
	}
	ipoe.AcctAuthentic = journalv1.AcctAuthentic_ACCT_AUTHENTIC_UNSPECIFIED
	if c := counts(encodeWithView(t, pr, ipoe, rfc2866.AcctStatusType_Value_Start, nil, event, 0)); c[rfc2866.AcctAuthentic_Type] != 0 {
		t.Fatal("acct-authentic sent for an unspecified value")
	}
	// Accounting-On: the NAS identity, the status, the delay and the
	// timestamp, nothing of a session.
	g, s := testGroup("127.0.0.9")
	wire, err := accountingOn(g, s, 5*time.Second, event)
	if err != nil {
		t.Fatal(err)
	}
	on, _ := radius.Parse(wire, s.secret)
	if rfc2866.AcctStatusType_Get(on) != rfc2866.AcctStatusType_Value_AccountingOn || rfc2865.NASIdentifier_GetString(on) != "cp1" || !rfc2865.NASIPAddress_Get(on).Equal(net.IPv4(127, 0, 0, 9)) ||
		rfc2866.AcctDelayTime_Get(on) != 5 || rfc2866.AcctSessionID_GetString(on) != "cp1" || len(on.Attributes) != 6 {
		t.Fatalf("on %v", on.Attributes)
	}
}

// ADR 0087 point 5, L2TP-RAD-43: a session with no MAC sends no
// Calling-Station-Id in its Start, Interim-Update or Stop, not an
// empty one, and the rest of the identity set is what any session's
// is; a session with a MAC sends it once in each.
func TestAccountingOfASessionWithNoMacCarriesNoCallingStationId(t *testing.T) {
	pr, _ := reader()
	sc := acctContext()
	sc.MacAddress = ""
	event := sc.GetEstablishedAt().AsTime()
	total := &upv1.SessionCounters{Ipv4RxBytes: 1000}
	for name, status := range map[string]rfc2866.AcctStatusType{
		"start": rfc2866.AcctStatusType_Value_Start, "interim": rfc2866.AcctStatusType_Value_InterimUpdate, "stop": rfc2866.AcctStatusType_Value_Stop,
	} {
		p := encode(t, pr, sc, status, total, event, 0)
		if c := counts(p); c[rfc2865.CallingStationID_Type] != 0 || c[rfc2866.AcctSessionID_Type] != 1 || c[rfc2865.UserName_Type] != 1 || c[rfc2869.NASPortID_Type] != 1 {
			t.Errorf("%s: %v", name, p.Attributes)
		}
		with := encode(t, pr, acctContext(), status, total, event, 0)
		if counts(with)[rfc2865.CallingStationID_Type] != 1 || len(with.Attributes) != len(p.Attributes)+1 {
			t.Errorf("%s: a session with a mac: %v", name, with.Attributes)
		}
	}
}

func encodeWithView(t *testing.T, pr *Provider, sc *journalv1.SessionContext, status rfc2866.AcctStatusType, total *upv1.SessionCounters, event time.Time, delay time.Duration) *radius.Packet {
	t.Helper()
	return encode(t, pr, sc, status, total, event, delay)
}

// rfc2869 5.1, 5.2: octets above 2^32 ride in the gigawords, always
// present, packets as the low 32 bits.
func TestGigawordsSplit(t *testing.T) {
	pr, _ := reader()
	total := &upv1.SessionCounters{Ipv4RxBytes: 5<<30 + 7, Ipv6TxBytes: 1 << 32, Ipv4TxBytes: 3, Ipv4RxPackets: 1 << 33, Ipv4TxPackets: 5}
	p := encodeWithView(t, pr, acctContext(), rfc2866.AcctStatusType_Value_InterimUpdate, total, time.Now(), 0)
	if rfc2869.AcctInputGigawords_Get(p) != 1 || rfc2866.AcctInputOctets_Get(p) != 1<<30+7 || rfc2869.AcctOutputGigawords_Get(p) != 1 || rfc2866.AcctOutputOctets_Get(p) != 3 ||
		rfc2866.AcctInputPackets_Get(p) != 0 || rfc2866.AcctOutputPackets_Get(p) != 5 {
		t.Fatalf("split %v", p.Attributes)
	}
}

func acctJSON(provider string, servers ...*fakeServer) string {
	entries := make([]string, 0, len(servers))
	for _, s := range servers {
		entries = append(entries, serverJSON("127.0.0.1", s.port, ""))
	}
	return labJSON(provider, `"accounting-group": "g1"`, entries...)
}

func run(t *testing.T, pr *Provider) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { pr.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
}

// rfc2866 2, 4.1, 5.2 (ADR 0033 points 3 to 5): a record the server
// does not acknowledge is retried on the backoff forever, each send a
// new packet with Acct-Delay-Time grown from the event's instant and
// a new Identifier; the acknowledgement reaches the core with the
// session's key and id.
func TestAccountingRetriesForeverWithAcctDelayTime(t *testing.T) {
	var seen atomic.Int32
	srv := newFakeServer(t, "testing123", func(req *radius.Packet, raw []byte) *radius.Packet {
		if seen.Add(1) <= 4 {
			return nil
		}
		return answer(radius.CodeAccountingResponse)(req, raw)
	})
	pr, a, _ := newProvider(t, acctJSON("LOCAL", srv))
	run(t, pr)
	sc := acctContext()
	// The event lies 30 s back, as a Start restored after a restart
	// does (ADR 0033 point 5): the delay starts there and grows.
	sc.EstablishedAt = timestamppb.New(time.Now().Add(-30 * time.Second))
	pr.Start(sc)
	got := waitAcks(t, a, 1)
	if got[0].Kind != pipeline.AckStart || got[0].SubscriberKey != sc.GetSubscriberKey() || got[0].AcctSessionID != sc.GetAccountingSessionId() || got[0].Total != nil {
		t.Fatalf("ack %+v", got[0])
	}
	reqs := srv.received()
	if len(reqs) < 5 {
		t.Fatalf("%d requests", len(reqs))
	}
	ids := map[byte]bool{}
	var lastDelay rfc2866.AcctDelayTime
	for i, r := range reqs {
		if rfc2866.AcctStatusType_Get(r) != rfc2866.AcctStatusType_Value_Start {
			t.Fatalf("request %d is %v", i, rfc2866.AcctStatusType_Get(r))
		}
		if d := rfc2866.AcctDelayTime_Get(r); d < lastDelay {
			t.Fatalf("delay went backwards at %d: %d after %d", i, d, lastDelay)
		} else {
			lastDelay = d
		}
		ids[r.Identifier] = true
	}
	if len(ids) < 2 || lastDelay < 30 {
		t.Fatalf("identifiers %d, last delay %d", len(ids), lastDelay)
	}
	if c := pr.counted(); c["g1/127.0.0.1/accounting-requests"] == 0 || c["g1/127.0.0.1/retried-accounting-requests"] == 0 || c["g1/127.0.0.1/accounting-responses"] != 1 {
		t.Fatalf("counters %v", c)
	}
	if _, ok := pr.queue[queueKey(pipeline.AckStart, sc.GetAccountingSessionId())]; ok {
		t.Fatal("acknowledged record still queued")
	}
}

// rfc2869 2.1 (RAD-55): one interim generation per session is ever in
// the queue; a newer one replaces a waiting one, and one that was in
// flight when its replacement arrived acknowledges what it sent, the
// replacement going after.
func TestOneInterimGenerationInFlight(t *testing.T) {
	var seen atomic.Int32
	srv := newFakeServer(t, "testing123", func(req *radius.Packet, raw []byte) *radius.Packet {
		if seen.Add(1) <= 1 {
			return nil
		}
		return answer(radius.CodeAccountingResponse)(req, raw)
	})
	pr, a, _ := newProvider(t, acctJSON("LOCAL", srv))
	sc := acctContext()
	one := &upv1.SessionCounters{Ipv4RxBytes: 1}
	two := &upv1.SessionCounters{Ipv4RxBytes: 2}
	three := &upv1.SessionCounters{Ipv4RxBytes: 3}
	// Waiting, replaced before any send.
	pr.Interim(sc, one)
	pr.Interim(sc, two)
	if len(pr.queue) != 1 || pr.queue[queueKey(pipeline.AckInterim, sc.GetAccountingSessionId())].total != two {
		t.Fatalf("queue %v", pr.queue)
	}
	run(t, pr)
	// In flight (the first send unanswered, the retransmission
	// answered) when the next arrives: the retransmission still
	// carries what the delivery snapshotted and acknowledges it, the
	// replacement goes after.
	time.Sleep(10 * time.Millisecond)
	pr.Interim(sc, three)
	got := waitAcks(t, a, 2)
	if got[0].Kind != pipeline.AckInterim || got[0].Total.GetIpv4RxBytes() != 2 || got[1].Total.GetIpv4RxBytes() != 3 {
		t.Fatalf("acks %+v", got)
	}
	reqs := srv.received()
	if n := len(reqs); n != 3 || rfc2866.AcctInputOctets_Get(reqs[0]) != 2 || rfc2866.AcctInputOctets_Get(reqs[1]) != 2 || rfc2866.AcctInputOctets_Get(reqs[2]) != 3 {
		t.Fatalf("%d requests: %v", n, reqs)
	}
	// The core hears the acknowledgement before the record leaves the
	// queue (deliver tells it outside the lock).
	waitQueueEmpty(t, pr)
}

// A replacement that carries what the record in flight already carries
// (the core's second hand-off of the same Stop, a clone of the same
// context) is collapsed into its acknowledgement, never sent again:
// tests/18 with FreeRADIUS stalled (#299) logged two Stops for one
// ending. The server sees the first send and its retransmission only.
func TestAnIdenticalReplacementInFlightIsNotSentAgain(t *testing.T) {
	var seen atomic.Int32
	srv := newFakeServer(t, "testing123", func(req *radius.Packet, raw []byte) *radius.Packet {
		if seen.Add(1) <= 1 {
			return nil
		}
		return answer(radius.CodeAccountingResponse)(req, raw)
	})
	pr, a, _ := newProvider(t, acctJSON("LOCAL", srv))
	sc := acctContext()
	sc.TerminatedAt = timestamppb.New(time.Now())
	pr.Stop(sc, &upv1.SessionCounters{Ipv4RxBytes: 7})
	run(t, pr)
	time.Sleep(10 * time.Millisecond)
	pr.Stop(proto.Clone(sc).(*journalv1.SessionContext), &upv1.SessionCounters{Ipv4RxBytes: 7})
	if got := waitAcks(t, a, 1); got[0].Kind != pipeline.AckStop {
		t.Fatalf("acks %+v", got)
	}
	waitQueueEmpty(t, pr)
	if n := len(srv.received()); n != 2 {
		t.Fatalf("%d requests, want the send and its retransmission", n)
	}
}

func waitQueueEmpty(t *testing.T, pr *Provider) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(time.Millisecond) {
		pr.mu.Lock()
		n := len(pr.queue)
		pr.mu.Unlock()
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d records still queued", n)
		}
	}
}

// ADR 0033 point 5: a Stop queued while the session's Start is still
// unacknowledged drops the Start, so the server never receives a
// Start after the Stop; a pending interim goes the same way.
func TestStopAloneWhenStartNeverAcknowledged(t *testing.T) {
	var seen atomic.Int32
	srv := newFakeServer(t, "testing123", func(req *radius.Packet, raw []byte) *radius.Packet {
		if seen.Add(1) <= 2 {
			return nil
		}
		return answer(radius.CodeAccountingResponse)(req, raw)
	})
	pr, a, _ := newProvider(t, acctJSON("LOCAL", srv))
	sc := acctContext()
	pr.Start(sc)
	pr.Interim(sc, &upv1.SessionCounters{})
	pr.Stop(sc, &upv1.SessionCounters{Ipv4RxBytes: 9})
	if len(pr.queue) != 1 {
		t.Fatalf("queue %v", pr.queue)
	}
	run(t, pr)
	got := waitAcks(t, a, 1)
	if len(got) != 1 || got[0].Kind != pipeline.AckStop || got[0].Total.GetIpv4RxBytes() != 9 {
		t.Fatalf("acks %+v", got)
	}
	for _, r := range srv.received() {
		if rfc2866.AcctStatusType_Get(r) != rfc2866.AcctStatusType_Value_Stop {
			t.Fatalf("a %v went out after the stop was queued", rfc2866.AcctStatusType_Get(r))
		}
	}
}

// Plan (ADR 0033 point 3; research/radius.md Decisions 7): the policy's
// accounting group enables accounting; the service profile's
// acct-interim-interval overrides the Accept's (rfc2869 2.1) and the
// Accept's applies without it; NAS-Port-Id is rendered from the
// context; Acct-Authentic is Local for a LOCAL policy and RADIUS for a
// RADIUS one; a policy without the group plans nothing. Groups is
// every accounting group named, once, sorted.
func TestAcctAuthenticLocalWithoutRadiusAuthentication(t *testing.T) {
	srv := newFakeServer(t, "testing123", nil)
	pr, _, ds := newProvider(t, acctJSON("LOCAL", srv))
	sc := acctContext()
	plan := pr.Plan(sc, 300)
	if !plan.Enabled || plan.Interval != 300 || plan.NasPortID != "ac-1:100.7" || plan.Authentic != journalv1.AcctAuthentic_ACCT_AUTHENTIC_LOCAL {
		t.Fatalf("plan %+v", plan)
	}
	sc.ServiceProfile = "gold"
	if plan := pr.Plan(sc, 300); plan.Interval != 120 {
		t.Fatalf("profile override: %+v", plan)
	}
	if plan := pr.Plan(&journalv1.SessionContext{AaaPolicy: "nope"}, 300); plan.Enabled {
		t.Fatalf("unknown policy planned: %+v", plan)
	}
	if !reflect.DeepEqual(pr.Groups(), []string{"g1"}) {
		t.Fatalf("groups %v", pr.Groups())
	}
	if err := commit(t, ds, labJSON("RADIUS", `"authentication-group": "g1", "accounting-group": "g1", "password": "x"`, serverJSON("127.0.0.1", srv.port, ""))); err != nil {
		t.Fatal(err)
	}
	if plan := pr.Plan(sc, 0); plan.Authentic != journalv1.AcctAuthentic_ACCT_AUTHENTIC_RADIUS || plan.Interval != 120 {
		t.Fatalf("radius plan %+v", plan)
	}
	// No accounting group at all: nothing planned, no On group.
	if err := commit(t, ds, `{"subscriber-management": {"aaa": {"policies": {"policy": [{"config": {"name": "q", "authentication-provider": "LOCAL", "username-format": "$mac-address$"}}]}}}}`); err != nil {
		t.Fatal(err)
	}
	if plan := pr.Plan(&journalv1.SessionContext{AaaPolicy: "q"}, 60); plan.Enabled {
		t.Fatalf("policy q planned: %+v", plan)
	}
}

// ADR 0033 point 8: the On goes to the group once per queue and its
// acknowledgement names the group; a group that is not configured is
// retried on the backoff until it is (the log at the cap).
func TestAccountingOnReachesTheGroup(t *testing.T) {
	srv := newFakeServer(t, "testing123", answer(radius.CodeAccountingResponse))
	pr, a, _ := newProvider(t, acctJSON("LOCAL", srv))
	// The clock moves under the running loop and its deliveries, so
	// it is read atomically rather than swapped.
	base := time.Now()
	var ahead atomic.Int64
	pr.now = func() time.Time { return base.Add(time.Duration(ahead.Load())) }
	run(t, pr)
	pr.On("g1")
	pr.On("g1")
	got := waitAcks(t, a, 1)
	if got[0].Kind != pipeline.AckOn || got[0].Group != "g1" || len(srv.received()) != 1 {
		t.Fatalf("acks %+v, requests %d", got, len(srv.received()))
	}
	pr.On("g2")
	for i := 1; i <= 8; i++ {
		ahead.Store(int64(time.Duration(i) * 10 * time.Minute))
		pr.Pass(pr.now())
		time.Sleep(20 * time.Millisecond)
	}
	pr.mu.Lock()
	p := pr.queue[queueKey(pipeline.AckOn, "g2")]
	pr.mu.Unlock()
	if p == nil || p.backoff != 60*pr.unit {
		t.Fatalf("unconfigured group not backing off to the cap: %+v", p)
	}
}

// ADR 0054 point 4: a session authenticated by the HTTP provider and
// accounted to a RADIUS group reports Acct-Authentic Remote (rfc2866
// 5.6 value 3), and Accounts answers the dispatcher by the policy's
// accounting group.
func TestAcctAuthenticRemoteForAnHttpPolicy(t *testing.T) {
	srv := newFakeServer(t, "testing123", nil)
	pr, _, _ := newProvider(t, acctJSON("LOCAL", srv))
	if !pr.Accounts("p") || pr.Accounts("nope") {
		t.Fatal("accounts")
	}
	v := pr.current()
	v.policies["p"] = policyView{provider: "HTTP", acctGroup: "g1", nasPortIDFormat: "$circuit$"}
	sc := acctContext()
	if plan := pr.Plan(sc, 60); !plan.Enabled || plan.Authentic != journalv1.AcctAuthentic_ACCT_AUTHENTIC_REMOTE {
		t.Fatalf("plan %+v", plan)
	}
	sc.AcctAuthentic = journalv1.AcctAuthentic_ACCT_AUTHENTIC_REMOTE
	if p := encodeWithView(t, pr, sc, rfc2866.AcctStatusType_Value_Start, nil, time.Now(), 0); rfc2866.AcctAuthentic_Get(p) != rfc2866.AcctAuthentic_Value_Remote {
		t.Fatalf("acct-authentic %v", rfc2866.AcctAuthentic_Get(p))
	}
}

// ADR 0091 point 5 (L2GW-7): every accounting record of a wholesale line
// says what the allocator gave it, its handoff group and egress S-VLAN,
// and the C-VLAN of a two-tag egress; a session that is no line carries
// none of them.
func TestAccountingOfALineCarriesItsHandoff(t *testing.T) {
	for _, c := range []struct {
		name string
		e    *journalv1.L2GwEvidence
		want map[byte]uint32
	}{
		{"two tags", &journalv1.L2GwEvidence{HandoffGroup: "isp-green", EgressOuterVlan: 300, EgressInnerVlan: 42},
			map[byte]uint32{veesixL2gwSvlan: 300, veesixL2gwCvlan: 42}},
		{"one tag", &journalv1.L2GwEvidence{HandoffGroup: "isp-green", EgressOuterVlan: 300},
			map[byte]uint32{veesixL2gwSvlan: 300}},
		{"no line", nil, nil},
	} {
		p := radius.New(radius.CodeAccountingRequest, []byte("secret"))
		l2gwAccounting(p, c.e)
		vsa := veesixAttributes(p)
		if c.e == nil {
			if len(vsa) != 0 {
				t.Errorf("%s: %v", c.name, vsa)
			}
			continue
		}
		if string(vsa[veesixL2gwHandoffGroup]) != c.e.GetHandoffGroup() || len(vsa) != 1+len(c.want) {
			t.Errorf("%s: %v", c.name, vsa)
		}
		for sub, vid := range c.want {
			if got := binary.BigEndian.Uint32(vsa[sub]); got != vid {
				t.Errorf("%s: sub-attribute %d is %d, want %d", c.name, sub, got, vid)
			}
		}
	}
}
