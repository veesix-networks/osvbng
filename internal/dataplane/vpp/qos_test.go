// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.fd.io/govpp/api"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/bng_qos"
)

func twoRate() *upv1.Policer {
	return &upv1.Policer{Type: upv1.Policer_TYPE_TWO_RATE_THREE_COLOR, CirBps: 8000000, PirBps: 12000500, BcBytes: 16000, BeBytes: 32000,
		Conform: &upv1.PolicerAction{Type: upv1.PolicerAction_TYPE_TRANSMIT}, Exceed: &upv1.PolicerAction{Type: upv1.PolicerAction_TYPE_MARK_DSCP, Dscp: 14},
		Violate: &upv1.PolicerAction{Type: upv1.PolicerAction_TYPE_DROP}}
}

// ADR 0060 point 6 (research/qos.md option 7): the contract's bits per
// second become the plugin's kbps once, to the nearest, never below 1
// and never wrapped; the types and actions map; an absent policer is
// the plugin's NONE; a policer on a plugin whose capability lacks it,
// an unknown type or action, or a DSCP past 6 bits is refused by name.
func TestPolicerOfEntityConverts(t *testing.T) {
	a, err := policerOfEntity(twoRate(), true, "bng_ipoe")
	if err != nil {
		t.Fatal(err)
	}
	if a != (policerArgs{Type: 2, CirKbps: 8000, PirKbps: 12001, CbBytes: 16000, EbBytes: 32000, ConformAction: 0, ExceedAction: 2, ExceedDSCP: 14, ViolateAction: 1}) {
		t.Fatalf("%+v", a)
	}
	one := &upv1.Policer{Type: upv1.Policer_TYPE_ONE_RATE_TWO_COLOR, CirBps: 400, BcBytes: 1500}
	if a, err = policerOfEntity(one, true, "bng_ipoe"); err != nil || a != (policerArgs{Type: 1, CirKbps: 1, CbBytes: 1500}) {
		t.Fatalf("one-rate at 400 bit/s: %+v %v", a, err)
	}
	if a, err = policerOfEntity(nil, false, "bng_ipoe"); err != nil || a != (policerArgs{}) {
		t.Fatalf("absent: %+v %v", a, err)
	}
	for name, p := range map[string]*upv1.Policer{
		"unsupported": twoRate(),
		"type":        {Type: upv1.Policer_TYPE_UNSPECIFIED, CirBps: 1, BcBytes: 1},
		"action":      {Type: upv1.Policer_TYPE_ONE_RATE_TWO_COLOR, CirBps: 1, BcBytes: 1, Violate: &upv1.PolicerAction{Type: 9}},
		"conform":     {Type: upv1.Policer_TYPE_ONE_RATE_TWO_COLOR, CirBps: 1, BcBytes: 1, Conform: &upv1.PolicerAction{Type: 9}},
		"exceed":      {Type: upv1.Policer_TYPE_ONE_RATE_TWO_COLOR, CirBps: 1, BcBytes: 1, Exceed: &upv1.PolicerAction{Type: 9}},
		"dscp":        {Type: upv1.Policer_TYPE_ONE_RATE_TWO_COLOR, CirBps: 1, BcBytes: 1, Violate: &upv1.PolicerAction{Type: upv1.PolicerAction_TYPE_MARK_DSCP, Dscp: 64}},
		"rate":        {Type: upv1.Policer_TYPE_ONE_RATE_TWO_COLOR, CirBps: 1 << 50, BcBytes: 1},
		"peak":        {Type: upv1.Policer_TYPE_TWO_RATE_THREE_COLOR, CirBps: 1, PirBps: 1 << 50, BcBytes: 1, BeBytes: 1},
	} {
		if _, err := policerOfEntity(p, name != "unsupported", "bng_ipoe"); err == nil || !strings.Contains(err.Error(), "policer") {
			t.Errorf("%s accepted: %v", name, err)
		}
	}
	// The wire form round trips through the dump's reading, a policer
	// and the absent one alike.
	for _, want := range []policerArgs{a, {Type: 2, CirKbps: 8000, PirKbps: 12001, CbBytes: 16000, EbBytes: 32000, ExceedAction: 2, ExceedDSCP: 14, ViolateAction: 1}} {
		if got := policerOf(policerAPI(want)); got != want {
			t.Fatalf("round trip %+v, want %+v", got, want)
		}
	}
}

// A policer the driver cannot convert refuses the whole session by
// name and direction, on both session plugins, before anything is
// sent (the CP's gate admitted it; the refusal is the last line).
func TestSessionWithAnUnconvertiblePolicerIsRefused(t *testing.T) {
	d, api := withIpoe(t)
	d.mu.Lock()
	d.caps.Ipoe.QosPolicer = true
	d.mu.Unlock()
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)); err != nil {
		t.Fatal(err)
	}
	wide := &upv1.Policer{Type: upv1.Policer_TYPE_ONE_RATE_TWO_COLOR, CirBps: 1 << 50, BcBytes: 1500}
	api.calls = nil
	err := d.ApplyEntity("ipoe_session", "sess-1", &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: "sess-1", AcId: "ac-1", ClientMac: "02:00:00:00:00:07", Addressing: &upv1.SubscriberAddressing{Ipv4Address: "10.1.1.10"},
		Services: &upv1.ServiceBundle{DownstreamPolicer: wide}}}})
	if err == nil || !strings.Contains(err.Error(), "ipoe_session sess-1: downstream: policer cir") {
		t.Fatalf("ipoe downstream: %v", err)
	}
	assertCalls(t, api.calls, nil)

	p, papi := withPppoe(t)
	p.mu.Lock()
	p.caps.Pppoe.QosPolicer = true
	p.mu.Unlock()
	if err := p.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION)); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		dir  string
		fill func(*upv1.PppoeSession)
	}{
		{"upstream", func(s *upv1.PppoeSession) { s.Services = &upv1.ServiceBundle{UpstreamPolicer: wide} }},
		{"downstream", func(s *upv1.PppoeSession) { s.Services = &upv1.ServiceBundle{DownstreamPolicer: wide} }},
	} {
		papi.calls = nil
		err := p.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1", c.fill))
		if err == nil || !strings.Contains(err.Error(), "pppoe_session sess-1: "+c.dir+": policer cir") {
			t.Fatalf("pppoe %s: %v", c.dir, err)
		}
		assertCalls(t, papi.calls, nil)
	}
}

// The attach's bng_qos query (ADR 0060 point 8): a connection that
// refuses the message is the plugin's absence, named; an answer is the
// capability as given.
func TestQueryQosCapabilities(t *testing.T) {
	if _, err := queryQosCapabilities(context.Background(), &fakeConn{invokeErr: errors.New("no such message")}); err == nil || !strings.Contains(err.Error(), "bng_qos_capabilities_get: no such message") {
		t.Fatalf("refused: %v", err)
	}
	conn := &fakeConn{reply: func(_, reply api.Message) {
		if r, ok := reply.(*bng_qos.BngQosCapabilitiesGetReply); ok {
			r.APIVersion, r.Policer, r.MaxPolicers = 1<<16|2, true, 131072
			r.Hierarchy, r.MaxSvlanGroups, r.MaxSvlanRanges = true, 256, 16
		}
	}}
	q, err := queryQosCapabilities(context.Background(), conn)
	if err != nil || *q != (QosCapabilities{APIVersion: 1<<16 | 2, Policer: true, MaxPolicers: 131072, Hierarchy: true, MaxSvlanGroups: 256, MaxSvlanRanges: 16}) {
		t.Fatalf("answered: %+v %v", q, err)
	}
}

// QOS-41 (rule 12; ADR 0060 point 2): a policed session is one add with
// both policers; an unchanged re-assert sends nothing; a rate change is
// one add with the new values on the same session; a policer leaving
// is one add without it; a policer on a plugin without the capability
// is refused by name; the stats report carries the policers' counters
// for the policed directions alone; adoption reads them back.
func TestIpoeSessionPolicersAreOneUpsert(t *testing.T) {
	d, api := withIpoe(t)
	d.mu.Lock()
	d.caps.Ipoe.QosPolicer = true
	d.caps.Qos = &QosCapabilities{APIVersion: 1 << 16, Policer: true, MaxPolicers: 131072}
	d.mu.Unlock()
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)); err != nil {
		t.Fatal(err)
	}
	sess := func(up, down *upv1.Policer) *upv1.Entity {
		return &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
			Id: "sess-1", AcId: "ac-1", ClientMac: "02:00:00:00:00:07",
			Addressing: &upv1.SubscriberAddressing{Ipv4Address: "10.1.1.10"},
			Services:   &upv1.ServiceBundle{UpstreamPolicer: up, DownstreamPolicer: down},
		}}}
	}
	api.calls = nil
	if err := d.ApplyEntity("ipoe_session", "sess-1", sess(twoRate(), twoRate())); err != nil {
		t.Fatal(err)
	}
	const add = "ipoe add client=02:00:00:00:00:07 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=10.1.1.10 table=0 police=2:8000/12001/16000/32000:0.0/2.14/1.0,2:8000/12001/16000/32000:0.0/2.14/1.0"
	assertCalls(t, api.calls, []string{add})
	api.calls = nil
	if err := d.ApplyEntity("ipoe_session", "sess-1", sess(twoRate(), twoRate())); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)
	// A rate change: the one add, the session index the plugin's.
	faster := twoRate()
	faster.CirBps, faster.PirBps = 20000000, 20000000
	if err := d.ApplyEntity("ipoe_session", "sess-1", sess(twoRate(), faster)); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"ipoe add client=02:00:00:00:00:07 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=10.1.1.10 table=0 police=2:8000/12001/16000/32000:0.0/2.14/1.0,2:20000/20000/16000/32000:0.0/2.14/1.0"})
	api.calls = nil
	if err := d.ApplyEntity("ipoe_session", "sess-1", sess(nil, faster)); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"ipoe add client=02:00:00:00:00:07 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=10.1.1.10 table=0 police=-,2:20000/20000/16000/32000:0.0/2.14/1.0"})
	// The counters: the policed direction's block, the other absent.
	api.ipoeCounters = []ipoeCounters{{ipoeKey: ipoeKey{SwIfIndex: 101, IPv4: "10.1.1.10"}, RxPackets: 10,
		Down: policerCounters{ConformPackets: 7, ConformBytes: 700, ExceedPackets: 2, ExceedBytes: 200, ViolatePackets: 1, ViolateBytes: 100}}}
	c, ok := sessionCounters(d, "ipoe_session", "sess-1")
	if !ok || c.GetUpstreamPolicer() != nil || c.GetDownstreamPolicer().GetConformPackets() != 7 || c.GetDownstreamPolicer().GetViolateBytes() != 100 {
		t.Fatalf("counters %v %v", c, ok)
	}
	// Without the capability: refused by name, nothing sent.
	d.mu.Lock()
	d.caps.Ipoe.QosPolicer = false
	d.mu.Unlock()
	api.calls = nil
	if err := d.ApplyEntity("ipoe_session", "sess-2", &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: "sess-2", AcId: "ac-1", ClientMac: "02:00:00:00:00:08", Addressing: &upv1.SubscriberAddressing{Ipv4Address: "10.1.1.11"},
		Services: &upv1.ServiceBundle{UpstreamPolicer: twoRate()}}}}); err == nil || !strings.Contains(err.Error(), "does not police") {
		t.Fatalf("a policer without the capability: %v", err)
	}
	assertCalls(t, api.calls, nil)
}

// The same on bng_pppoe: the policers ride the add and a change is one
// add.
func TestPppoeSessionPolicersAreOneUpsert(t *testing.T) {
	d, api := withPppoe(t)
	d.mu.Lock()
	d.caps.Pppoe.QosPolicer = true
	d.mu.Unlock()
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION)); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	policed := func(s *upv1.PppoeSession) { s.Services = &upv1.ServiceBundle{UpstreamPolicer: twoRate()} }
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1", policed)); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"pppoe add id=42 client=02:00:00:00:00:07 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=10.1.1.10 table=0 mtu=1492 echo={Enabled:true Interval:30 MaxMissed:3 TxMagic:7 RxMagic:9} police=2:8000/12001/16000/32000:0.0/2.14/1.0,-"})
	api.calls = nil
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1", policed)); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)
	api.calls = nil
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{"pppoe add id=42 client=02:00:00:00:00:07 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=10.1.1.10 table=0 mtu=1492 echo={Enabled:true Interval:30 MaxMissed:3 TxMagic:7 RxMagic:9}"})
}

// ADR 0060 point 8: qos_policer is advertised from bng_qos's own
// answer, and only while every loaded session plugin takes the
// policer on its add.
func TestCapabilitiesAdvertiseQosPolicer(t *testing.T) {
	d, _ := withIpoe(t)
	if c := d.Capabilities(); c.GetQosPolicer() {
		t.Fatal("advertised without bng_qos")
	}
	d.mu.Lock()
	d.caps.Qos = &QosCapabilities{APIVersion: 1 << 16, Policer: true}
	d.mu.Unlock()
	if c := d.Capabilities(); c.GetQosPolicer() || c.GetPluginVersions()["bng_qos"] != "1.0" {
		t.Fatalf("advertised with bng_ipoe before 1.5: %v", c.GetPluginVersions())
	}
	d.mu.Lock()
	d.caps.Ipoe.QosPolicer = true
	d.mu.Unlock()
	if c := d.Capabilities(); !c.GetQosPolicer() {
		t.Fatal("not advertised with bng_qos and bng_ipoe 1.5")
	}
	d.mu.Lock()
	d.caps.Qos.Policer = false
	d.mu.Unlock()
	if c := d.Capabilities(); c.GetQosPolicer() {
		t.Fatal("advertised while bng_qos lacks the policer plugin")
	}
}

func shapedProfile() *upv1.SchedulerProfile {
	return &upv1.SchedulerProfile{Id: "shaped", ClassMode: upv1.SchedulerProfile_CLASS_MODE_DIFFSERV4, BurstBytes: 16000, QueueLimitBytes: 64000,
		CodelTargetUs: 5000, CodelIntervalUs: 100000}
}

func profileEntity(p *upv1.SchedulerProfile) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_SchedulerProfile{SchedulerProfile: p}}
}

// ADR 0060 points 4 and 6: the profile's shape at the session's rate
// becomes the plugin's kbps, bytes and microseconds once; the class
// modes map; an absent scheduler is the plugin's NONE; a scheduler on
// a plugin whose capability lacks it, a profile this UP does not hold,
// an unknown class mode, an overhead or MPU outside the plugin's range
// or a rate past its u32 is refused by name. The wire form round trips
// through the dump's reading.
func TestSchedulerOfEntityConverts(t *testing.T) {
	ds := &upv1.DownstreamScheduler{ProfileId: "shaped", RateBps: 6000400}
	a, err := schedulerOfEntity(ds, shapedProfile(), true, "bng_ipoe")
	if err != nil {
		t.Fatal(err)
	}
	if a != (schedulerArgs{Mode: 3, RateKbps: 6000, BurstBytes: 16000, QueueLimit: 64000, CodelTargetUs: 5000, CodelIntervalUs: 100000}) {
		t.Fatalf("%+v", a)
	}
	dsl := shapedProfile()
	dsl.ClassMode, dsl.OverheadBytes, dsl.MpuBytes, dsl.Atm = upv1.SchedulerProfile_CLASS_MODE_DIFFSERV3, -14, 64, true
	if a, err = schedulerOfEntity(ds, dsl, true, "bng_ipoe"); err != nil || a.Mode != 2 || a.Overhead != -14 || a.MPU != 64 || !a.ATM {
		t.Fatalf("dsl: %+v %v", a, err)
	}
	one := shapedProfile()
	one.ClassMode = upv1.SchedulerProfile_CLASS_MODE_BEST_EFFORT
	if a, err = schedulerOfEntity(ds, one, true, "bng_ipoe"); err != nil || a.Mode != 1 {
		t.Fatalf("best effort: %+v %v", a, err)
	}
	if a, err = schedulerOfEntity(nil, nil, false, "bng_ipoe"); err != nil || a != (schedulerArgs{}) {
		t.Fatalf("absent: %+v %v", a, err)
	}
	for name, c := range map[string]struct {
		ds        *upv1.DownstreamScheduler
		p         *upv1.SchedulerProfile
		supported bool
		want      string
	}{
		"unsupported": {ds, shapedProfile(), false, "does not shape"},
		"unknown":     {ds, nil, true, `scheduler profile "shaped" not programmed`},
		"mode":        {ds, &upv1.SchedulerProfile{Id: "shaped"}, true, "class mode"},
		"overhead":    {ds, &upv1.SchedulerProfile{Id: "shaped", ClassMode: 3, OverheadBytes: 300}, true, "overhead 300"},
		"mpu":         {ds, &upv1.SchedulerProfile{Id: "shaped", ClassMode: 3, MpuBytes: 300}, true, "mpu 300"},
		"rate":        {&upv1.DownstreamScheduler{ProfileId: "shaped", RateBps: 1 << 50}, shapedProfile(), true, "scheduler rate"},
	} {
		if _, err := schedulerOfEntity(c.ds, c.p, c.supported, "bng_ipoe"); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, want := range []schedulerArgs{a, {Mode: 2, RateKbps: 100, BurstBytes: 1500, QueueLimit: 1500, Overhead: -14, MPU: 64, ATM: true, CodelTargetUs: 1, CodelIntervalUs: 2}} {
		if got := schedulerOf(schedulerAPI(want)); got != want {
			t.Fatalf("round trip %+v, want %+v", got, want)
		}
	}
	if got := schedulerOf(schedulerAPI(schedulerArgs{})); got != (schedulerArgs{}) {
		t.Fatalf("none round trips as %+v", got)
	}
}

// QOS-41 (rule 12; ADR 0060 point 4): a shaped session is one add with
// the scheduler; an unchanged re-assert sends nothing; a rate change is
// one add with the new rate on the same session; the scheduler leaving
// is one add without it; a session naming a profile this UP does not
// hold is refused by name and nothing sent; a scheduler on a plugin
// without the capability is refused by name; the stats report carries
// the four classes for a shaped session and nothing for an unshaped
// one; adoption reads the scheduler back.
func TestIpoeSessionSchedulerIsOneUpsert(t *testing.T) {
	d, api := withIpoe(t)
	d.mu.Lock()
	d.caps.Ipoe.QosScheduler = true
	d.caps.Qos = &QosCapabilities{APIVersion: 1<<16 | 1, Policer: true, Scheduler: true}
	d.mu.Unlock()
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4)); err != nil {
		t.Fatal(err)
	}
	sess := func(ds *upv1.DownstreamScheduler) *upv1.Entity {
		return &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
			Id: "sess-1", AcId: "ac-1", ClientMac: "02:00:00:00:00:07",
			Addressing: &upv1.SubscriberAddressing{Ipv4Address: "10.1.1.10"},
			Services:   &upv1.ServiceBundle{DownstreamScheduler: ds},
		}}}
	}
	shaped := &upv1.DownstreamScheduler{ProfileId: "shaped", RateBps: 6000000}
	// The profile is not on this UP yet: refused by name, nothing sent.
	api.calls = nil
	if err := d.ApplyEntity("ipoe_session", "sess-1", sess(shaped)); err == nil || !strings.Contains(err.Error(), `ipoe_session sess-1: scheduler profile "shaped" not programmed`) {
		t.Fatalf("before the profile: %v", err)
	}
	assertCalls(t, api.calls, nil)
	if err := d.ApplyEntity("scheduler_profile", "shaped", profileEntity(shapedProfile())); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyEntity("ipoe_session", "sess-1", sess(shaped)); err != nil {
		t.Fatal(err)
	}
	const base = "ipoe add client=02:00:00:00:00:07 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=10.1.1.10 table=0"
	assertCalls(t, api.calls, []string{base + " sched=3:6000/16000/64000:0/0/false:5000/100000"})
	api.calls = nil
	if err := d.ApplyEntity("ipoe_session", "sess-1", sess(shaped)); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)
	if err := d.ApplyEntity("ipoe_session", "sess-1", sess(&upv1.DownstreamScheduler{ProfileId: "shaped", RateBps: 3000000})); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{base + " sched=3:3000/16000/64000:0/0/false:5000/100000"})
	// The profile cannot leave while the session names it.
	if err := d.DeleteEntity("scheduler_profile", "shaped"); err == nil || !strings.Contains(err.Error(), "scheduler_profile shaped is named by 1 sessions") {
		t.Fatalf("deleted under a session: %v", err)
	}
	// The counters: the four classes in order for the shaped session.
	api.ipoeCounters = []ipoeCounters{{ipoeKey: ipoeKey{SwIfIndex: 101, IPv4: "10.1.1.10"}, TxPackets: 10,
		Sched: schedulerCounters{Voice: classCounters{EnqueuedPackets: 2, DequeuedPackets: 2}, BestEffort: classCounters{EnqueuedPackets: 8, DequeuedPackets: 5, OverflowPackets: 2, OverflowBytes: 2000, CodelPackets: 1, CodelBytes: 1000}}}}
	c, ok := sessionCounters(d, "ipoe_session", "sess-1")
	classes := c.GetDownstreamScheduler().GetClasses()
	if !ok || len(classes) != 4 || classes[0].GetClass() != upv1.ClassCounters_CLASS_VOICE || classes[0].GetDequeuedPackets() != 2 ||
		classes[2].GetClass() != upv1.ClassCounters_CLASS_BEST_EFFORT || classes[2].GetOverflowBytes() != 2000 || classes[2].GetCodelPackets() != 1 || classes[3].GetClass() != upv1.ClassCounters_CLASS_BULK {
		t.Fatalf("counters %v %v", c, ok)
	}
	// The scheduler leaving: one add without it, and no block.
	api.calls = nil
	if err := d.ApplyEntity("ipoe_session", "sess-1", sess(nil)); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{base})
	if c, ok := sessionCounters(d, "ipoe_session", "sess-1"); !ok || c.GetDownstreamScheduler() != nil {
		t.Fatalf("a block for an unshaped session: %v", c)
	}
	if err := d.DeleteEntity("scheduler_profile", "shaped"); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteEntity("scheduler_profile", "shaped"); err != nil {
		t.Fatalf("deleting an absent profile: %v", err)
	}
	// Without the capability: refused by name, nothing sent.
	d.mu.Lock()
	d.caps.Ipoe.QosScheduler = false
	d.mu.Unlock()
	api.calls = nil
	if err := d.ApplyEntity("ipoe_session", "sess-2", &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: "sess-2", AcId: "ac-1", ClientMac: "02:00:00:00:00:08", Addressing: &upv1.SubscriberAddressing{Ipv4Address: "10.1.1.11"},
		Services: &upv1.ServiceBundle{DownstreamScheduler: shaped}}}}); err == nil || !strings.Contains(err.Error(), "does not shape") {
		t.Fatalf("a scheduler without the capability: %v", err)
	}
	assertCalls(t, api.calls, nil)
	// An empty or misnamed profile entity is refused.
	if err := d.ApplyEntity("scheduler_profile", "x", profileEntity(nil)); err == nil || !strings.Contains(err.Error(), "empty entity") {
		t.Fatalf("empty: %v", err)
	}
	if err := d.ApplyEntity("scheduler_profile", "x", profileEntity(shapedProfile())); err == nil || !strings.Contains(err.Error(), `names itself "shaped"`) {
		t.Fatalf("misnamed: %v", err)
	}
	if err := d.ApplyEntity("scheduler_profile", "bad", profileEntity(&upv1.SchedulerProfile{Id: "bad"})); err == nil || !strings.Contains(err.Error(), "class mode") {
		t.Fatalf("a shape the driver cannot program: %v", err)
	}
}

// QOS-41 (ADR 0060 point 8): a changed SchedulerProfile re-applies
// every session of either plugin naming it, one add each from the
// mirror at the session's own rate, in id order; an equal profile
// re-applies nothing; sessions on other profiles are untouched.
func TestSchedulerProfileChangeReappliesItsSessions(t *testing.T) {
	d, api := withIpoe(t)
	d.mu.Lock()
	d.caps.Ipoe.QosScheduler = true
	d.caps.Pppoe = &PppoeCapabilities{APIVersion: 1<<16 | 7, LcpEchoOffload: true, IPv4: true, MaxSessions: 65536, Replace: true, FramedRoutes: true, QosScheduler: true}
	d.mu.Unlock()
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_DHCPV4, upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION)); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"shaped", "other"} {
		p := shapedProfile()
		p.Id = id
		if err := d.ApplyEntity("scheduler_profile", id, profileEntity(p)); err != nil {
			t.Fatal(err)
		}
	}
	ipoe := func(id, mac, ip, profile string, rate uint64) *upv1.Entity {
		return &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
			Id: id, AcId: "ac-1", ClientMac: mac, Addressing: &upv1.SubscriberAddressing{Ipv4Address: ip},
			Services: &upv1.ServiceBundle{DownstreamScheduler: &upv1.DownstreamScheduler{ProfileId: profile, RateBps: rate}}}}}
	}
	if err := d.ApplyEntity("ipoe_session", "sess-b", ipoe("sess-b", "02:00:00:00:00:08", "10.1.1.11", "shaped", 8000000)); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyEntity("ipoe_session", "sess-a", ipoe("sess-a", "02:00:00:00:00:07", "10.1.1.10", "shaped", 6000000)); err != nil {
		t.Fatal(err)
	}
	if err := d.ApplyEntity("ipoe_session", "sess-c", ipoe("sess-c", "02:00:00:00:00:09", "10.1.1.12", "other", 1000000)); err != nil {
		t.Fatal(err)
	}
	for _, p := range []struct {
		id, ip string
		sid    uint32
		mac    string
	}{{"ppp-2", "10.1.1.21", 43, "02:00:00:00:00:17"}, {"ppp-1", "10.1.1.20", 42, "02:00:00:00:00:07"}} {
		if err := d.ApplyEntity("pppoe_session", p.id, pppoeEntity(p.id, func(s *upv1.PppoeSession) {
			s.Addressing.Ipv4Address, s.PppoeSessionId, s.ClientMac = p.ip, p.sid, p.mac
			s.Services = &upv1.ServiceBundle{DownstreamScheduler: &upv1.DownstreamScheduler{ProfileId: "shaped", RateBps: 2000000}}
		})); err != nil {
			t.Fatal(err)
		}
	}
	// An equal profile: nothing.
	api.calls = nil
	if err := d.ApplyEntity("scheduler_profile", "shaped", profileEntity(shapedProfile())); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)
	// A plugin refusing a session's re-add names it and leaves the
	// mirror as it was for that session; the profile holds the new
	// shape, so the agent's retry reaches the session again.
	wider := shapedProfile()
	wider.QueueLimitBytes = 128000
	api.failNext = "ip=10.1.1.11"
	if err := d.ApplyEntity("scheduler_profile", "shaped", profileEntity(wider)); err == nil || !strings.Contains(err.Error(), "scheduler_profile shaped: ipoe_session sess-b: injected failure") {
		t.Fatalf("the refused re-add: %v", err)
	}
	if s, _ := d.circuits.sessionByID("sess-b"); s.DownScheduler.QueueLimit != 64000 {
		t.Fatalf("the refused session's mirror moved: %+v", s.DownScheduler)
	}
	api.failNext = "id=43"
	if err := d.ApplyEntity("scheduler_profile", "shaped", profileEntity(wider)); err == nil || !strings.Contains(err.Error(), "scheduler_profile shaped: pppoe_session ppp-2: injected failure") {
		t.Fatalf("the refused pppoe re-add: %v", err)
	}
	// The new limit on every session naming the profile, in id order
	// and at their own rates (the ones already re-applied included: the
	// profile's apply is the upsert, the plugin's set in place); the
	// session on the other profile untouched.
	api.calls = nil
	if err := d.ApplyEntity("scheduler_profile", "shaped", profileEntity(wider)); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{
		"ipoe add client=02:00:00:00:00:07 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=10.1.1.10 table=0 sched=3:6000/16000/128000:0/0/false:5000/100000",
		"ipoe add client=02:00:00:00:00:08 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=10.1.1.11 table=0 sched=3:8000/16000/128000:0/0/false:5000/100000",
		"pppoe add id=42 client=02:00:00:00:00:07 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=10.1.1.20 table=0 mtu=1492 echo={Enabled:true Interval:30 MaxMissed:3 TxMagic:7 RxMagic:9} sched=3:2000/16000/128000:0/0/false:5000/100000",
		"pppoe add id=43 client=02:00:00:00:00:17 local=02:fe:00:00:00:01 if=101 tags=100/200/8100 ip=10.1.1.21 table=0 mtu=1492 echo={Enabled:true Interval:30 MaxMissed:3 TxMagic:7 RxMagic:9} sched=3:2000/16000/128000:0/0/false:5000/100000",
	})
	// The mirror holds the new shape: the same sessions re-asserted
	// send nothing.
	api.calls = nil
	if err := d.ApplyEntity("ipoe_session", "sess-a", ipoe("sess-a", "02:00:00:00:00:07", "10.1.1.10", "shaped", 6000000)); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)
}

// The same on bng_pppoe: the scheduler rides the add, the frame's
// PPPoE headers charged by the plugin; a change is one add.
func TestPppoeSessionSchedulerIsOneUpsert(t *testing.T) {
	d, api := withPppoe(t)
	d.mu.Lock()
	d.caps.Pppoe.QosScheduler = true
	d.mu.Unlock()
	if err := d.ApplyEntity("attachment_circuit", "ac-1", qinqAC(upv1.PuntProtocol_PUNT_PROTOCOL_PPPOE_SESSION)); err != nil {
		t.Fatal(err)
	}
	shaped := func(s *upv1.PppoeSession) {
		s.Services = &upv1.ServiceBundle{DownstreamScheduler: &upv1.DownstreamScheduler{ProfileId: "shaped", RateBps: 6000000}}
	}
	// The profile is not on this UP yet: refused by name, nothing sent.
	api.calls = nil
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1", shaped)); err == nil || !strings.Contains(err.Error(), `pppoe_session sess-1: scheduler profile "shaped" not programmed`) {
		t.Fatalf("before the profile: %v", err)
	}
	assertCalls(t, api.calls, nil)
	if err := d.ApplyEntity("scheduler_profile", "shaped", profileEntity(shapedProfile())); err != nil {
		t.Fatal(err)
	}
	api.calls = nil
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1", shaped)); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{pppoeAdd + " sched=3:6000/16000/64000:0/0/false:5000/100000"})
	api.calls = nil
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1", shaped)); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, nil)
	api.pppoeCounters = []pppoeCounters{{SessionID: 42, ClientMAC: "02:00:00:00:00:07", TxPackets: 3,
		Sched: schedulerCounters{Bulk: classCounters{EnqueuedPackets: 3, DequeuedPackets: 3, DequeuedBytes: 300}}}}
	if c, ok := sessionCounters(d, "pppoe_session", "sess-1"); !ok || c.GetDownstreamScheduler().GetClasses()[3].GetDequeuedBytes() != 300 {
		t.Fatalf("counters %v %v", c, ok)
	}
	api.calls = nil
	if err := d.ApplyEntity("pppoe_session", "sess-1", pppoeEntity("sess-1")); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, api.calls, []string{pppoeAdd})
}

// ADR 0060 point 8: qos_scheduler is advertised from bng_qos's own
// answer, and only while every loaded session plugin takes the
// scheduler on its add.
func TestCapabilitiesAdvertiseQosScheduler(t *testing.T) {
	d, _ := withIpoe(t)
	d.mu.Lock()
	d.caps.Qos = &QosCapabilities{APIVersion: 1<<16 | 1, Policer: true, Scheduler: true}
	d.mu.Unlock()
	if c := d.Capabilities(); c.GetQosScheduler() || c.GetPluginVersions()["bng_qos"] != "1.1" {
		t.Fatalf("advertised with bng_ipoe before 1.6: %v", c.GetPluginVersions())
	}
	d.mu.Lock()
	d.caps.Ipoe.QosScheduler = true
	d.mu.Unlock()
	if c := d.Capabilities(); !c.GetQosScheduler() {
		t.Fatal("not advertised with bng_qos 1.1 and bng_ipoe 1.6")
	}
	d.mu.Lock()
	d.caps.Pppoe = &PppoeCapabilities{APIVersion: 1<<16 | 6}
	d.mu.Unlock()
	if c := d.Capabilities(); c.GetQosScheduler() {
		t.Fatal("advertised with a bng_pppoe before 1.7")
	}
}
