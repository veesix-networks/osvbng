// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package line

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/access"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv4"
	"github.com/veesix-networks/osvbng/internal/cp/ipam"
	"github.com/veesix-networks/osvbng/internal/cp/l2gw"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/routing"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
	"github.com/veesix-networks/osvbng/internal/journal"
)

// Two UPs in srg-1, each with access0 and handoff0, up1 alone with
// handoff1; the terminator vx1 of srg-1. The handoff groups: isp-blue
// (S 200 to 201, C 1 to 2), isp-keep (keep-cvlan, S 400 to 401),
// isp-vx through vx1, isp-none with no S range, isp-far on handoff1,
// and isp-green, the static map's. The circuits: wh, a packet circuit
// of S and any C; dh, a DHCP circuit of one tag; nog, a packet circuit
// with no default group; st, a static map.
const world = `{
  "user-planes": {"user-plane": [
    {"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "handoff0"}}, {"config": {"name": "handoff1"}}]}},
    {"config": {"name": "up2"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "handoff0"}}]}}]},
  "network-instances": {"network-instance": [{"config": {"name": "default", "type": "DEFAULT_INSTANCE"}}]},
  "subscriber-management": {
    "subscriber-profiles": {"subscriber-profile": [{"config": {"name": "lines"}}]},
    "l2gw": {"handoff-groups": {"handoff-group": [
      {"config": {"name": "isp-blue", "parent-type": "PORT", "port": "handoff0", "svlan-first": 200, "svlan-last": 201, "cvlan-first": 1, "cvlan-last": 2}},
      {"config": {"name": "isp-keep", "parent-type": "PORT", "port": "handoff0", "svlan-first": 400, "svlan-last": 401, "keep-cvlan": true}},
      {"config": {"name": "isp-vx", "parent-type": "VXLAN_TERMINATOR", "vxlan-terminator": "vx1", "svlan-first": 500, "svlan-last": 501, "outer-tpid": "DOT1Q"}},
      {"config": {"name": "isp-none", "parent-type": "PORT", "port": "handoff0"}},
      {"config": {"name": "isp-far", "parent-type": "PORT", "port": "handoff1"}},
      {"config": {"name": "isp-green", "parent-type": "PORT", "port": "handoff0"}}]}}},
  "access": {
    "vxlan-terminators": {"vxlan-terminator": [
      {"config": {"name": "vx1", "vni": 100, "resilience-group": "srg-1", "local-address": "198.51.100.1", "remote-address": "203.0.113.9"}}]},
    "circuits": {"circuit": [
      {"config": {"id": "wh", "subscriber-profile": "lines"}, "l2gw": {"config": {"mode": "PACKET", "handoff-group": "isp-blue"}},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"},
         "tags": {"tag": [{"config": {"position": 1, "vid": 100, "vid-last": 199}}, {"config": {"position": 2, "any": true}}]}}},
      {"config": {"id": "dh", "subscriber-profile": "lines"}, "l2gw": {"config": {"mode": "DHCP", "handoff-group": "isp-blue"}},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"},
         "tags": {"tag": [{"config": {"position": 1, "vid": 50, "vid-last": 59}}]}}},
      {"config": {"id": "nog", "subscriber-profile": "lines"}, "l2gw": {"config": {"mode": "PACKET"}},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"},
         "tags": {"tag": [{"config": {"position": 1, "vid": 60, "vid-last": 69}}, {"config": {"position": 2, "any": true}}]}}},
      {"config": {"id": "st"}, "l2gw": {"config": {"mode": "STATIC", "handoff-group": "isp-green"}},
       "handover": {"config": {"parent-type": "PORT", "port": "access0"},
         "tags": {"tag": [{"config": {"position": 1, "vid": 10}}]}}}]},
    "resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "virtual-mac": "02:00:5e:00:01:01", "active-member": "up1"},
      "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0", "vx1"]}}, {"config": {"user-plane": "up2", "logical-port": ["access0", "vx1"]}}]},
      "local-addresses": {"local-address": [{"config": {"network-instance": "default", "address": "198.51.100.1"}}]}}]}
  }}`

// noPlacer satisfies the access and network-instances reconcilers,
// loaded for their modules and never driven.
type noPlacer struct{}

func (noPlacer) PlacedEntities(string) []*upv1.Entity { return nil }
func (noPlacer) PlacedUPs() []string                  { return nil }
func (noPlacer) ApplyTo(string, []*upv1.Entity, []*upv1.Deletion) (uint64, error) {
	return 0, nil
}
func (noPlacer) Capabilities(string) (*upv1.Capabilities, bool) { return nil, false }
func (noPlacer) SrgOperational(string, string) (upv1.SrgStatus_OperationalState, bool) {
	return upv1.SrgStatus_OPERATIONAL_STATE_UNSPECIFIED, false
}

// store is the desired state a line is installed into: every UP
// associated, every entity recorded.
type store struct {
	mu       sync.Mutex
	entities []*upv1.Entity
}

func (s *store) Apply(entities []*upv1.Entity, _ []*upv1.Deletion) (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entities = append(s.entities, entities...)
	return 1, nil
}
func (s *store) HasEntity(string, string) bool                            { return false }
func (s *store) Associated(string) bool                                   { return true }
func (s *store) Capabilities(string) (*upv1.Capabilities, bool)           { return &upv1.Capabilities{}, true }
func (s *store) UpStatus(string) *upv1.StatusReport                       { return nil }
func (s *store) PlacedEntity(string, string, string) (*upv1.Entity, bool) { return nil, false }
func (s *store) SrgOrders() uint64                                        { return 0 }
func (s *store) QueryStats(string, []string) error                        { return nil }

// lines is every line installed, by its access circuit and tags.
func (s *store) lines() []*upv1.L2GwCircuit {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*upv1.L2GwCircuit
	for _, e := range s.entities {
		if l := e.GetL2GwCircuit(); l != nil {
			out = append(out, l)
		}
	}
	return out
}

type noInjector struct{}

func (noInjector) Inject(string, *cpriv1.CpFrame) error { return nil }

// locker is the shard lock; err refuses every key.
type locker struct{ err error }

func (l *locker) Lock(context.Context, string) (func(), error) {
	if l.err != nil {
		return nil, l.err
	}
	return func() {}, nil
}

// aaa answers each request with the result the test set for its key,
// an Accept with no L2GW attributes by default, and counts them.
type aaa struct {
	mu       sync.Mutex
	requests []pipeline.AuthRequest
	answer   map[string]pipeline.AuthResult
	refuse   map[string]bool
}

func (a *aaa) Authenticate(req pipeline.AuthRequest) (pipeline.AuthResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.requests = append(a.requests, req)
	if a.refuse[req.SubscriberKey] {
		return pipeline.AuthResult{}, errors.New("Access-Reject")
	}
	return a.answer[req.SubscriberKey], nil
}

func (a *aaa) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.requests)
}

// flakyJournal refuses the session-context records while fail is set,
// what a full disk does to an install.
type flakyJournal struct {
	*journal.Journal
	fail bool
}

func (f *flakyJournal) Append(rec *journalv1.Record) (uint64, error) {
	if f.fail && rec.GetKind() == journalv1.Kind_KIND_SESSION_CONTEXT {
		return 0, errors.New("disk full")
	}
	return f.Journal.Append(rec)
}

type rig struct {
	p     *pipeline.Pipeline
	fe    *Frontend
	ds    *config.Datastore
	store *store
	aaa   *aaa
	lock  *locker
	j     *flakyJournal
	now   time.Time
}

func newRig(t *testing.T) *rig {
	t.Helper()
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)},
		userplanes.Registration(nil), netinst.Registration(noPlacer{}), access.Registration(noPlacer{}),
		routing.Registration(noPlacer{}), pipeline.Registration(), ipam.Registration(), l2gw.Registration())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := comp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { comp.Stop(context.Background()) })
	ds := comp.Datastore()
	doc, err := config.DecodeJSON([]byte(world))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.MergeJSON(config.Path{}, doc, false)
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	r := &rig{ds: ds, store: &store{}, aaa: &aaa{answer: map[string]pipeline.AuthResult{}, refuse: map[string]bool{}},
		lock: &locker{}, j: &flakyJournal{Journal: raw}, now: time.Unix(1000, 0)}
	r.p = pipeline.New(slog.Default(), r.store, noInjector{}, ds, r.j, r.lock, r.aaa, ipam.New(slog.Default(), ds, r.j))
	r.fe = New(slog.Default(), ds, r.p)
	r.fe.now = func() time.Time { return r.now }
	r.p.Register(r.fe)
	if _, _, err := r.p.Restore(); err != nil {
		t.Fatal(err)
	}
	return r
}

// punt delivers a trigger frame from up1 on a circuit, its tags as the
// UP read them.
func (r *rig) punt(acID string, outer, inner uint16, payload []byte) {
	r.p.HandlePunt("up1", &cpriv1.UpFrame{
		Circuit: &cpriv1.CircuitRef{AcId: acID, Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{
			Port: "access0", OuterVlan: uint32(outer), InnerVlan: uint32(inner)}}},
		Protocol: cpriv1.Protocol_PROTOCOL_TRIGGER,
		Payload:  payload,
	})
}

// line is the live session of a key's line, nil when none.
func (r *rig) line(key string) *journalv1.SessionContext {
	for _, s := range r.p.Sessions(l2gw.AccessProtocol) {
		if s.Key == key {
			return s.Context
		}
	}
	return nil
}

// arp is any frame on a packet circuit.
func arp(outer, inner uint16) []byte { return frame(outer, inner, 0x0806, make([]byte, 28)) }

// dhcp4 is a client's DHCPv4 message of a type in an IPv4 datagram to
// the server port, with a hostname and option 82's circuit and remote
// ids (rfc2131 4.1, rfc2132 9.6, rfc3046 2.0).
func dhcp4(msgType byte) []byte {
	b := make([]byte, 236)
	b[0], b[1], b[2] = 1, 1, 6
	copy(b[28:], []byte{2, 0, 0, 0, 0, 7})
	b = append(b, 99, 130, 83, 99)
	b = append(b, 53, 1, msgType)
	b = append(b, 12, 4, 'h', 'o', 'm', 'e')
	b = append(b, 82, 14, 1, 6, 'o', 'l', 't', '1', '/', '3', 2, 4, 's', 'u', 'b', '9')
	b = append(b, 255)
	return dhcpv4.Datagram(net.IPv4zero, net.IPv4bcast, 68, dhcpv4.ServerPort, b)
}

// L2GW-2, L2GW-3, L2GW-4, decision 2: a frame on a packet circuit is a
// line named by its circuit and tags, admitted once, with the egress
// pair the group's allocator gives it and the handoff's stack and TPID
// on its entity; the next frame of a line already installed is not
// admitted again, and another C on the same S is another line.
func TestAPacketTriggerBecomesALine(t *testing.T) {
	r := newRig(t)
	r.punt("wh", 150, 42, arp(150, 42))
	sc := r.line("wh/150.42")
	if sc == nil {
		t.Fatal("no line")
	}
	ev := sc.GetL2Gw()
	if sc.GetAccessProtocol() != "L2GW" || ev.GetTrigger() != "PACKET" || ev.GetHandoffGroup() != "isp-blue" || ev.GetHandoffPort() != "handoff0" ||
		ev.GetEgressOuterVlan() != 200 || ev.GetEgressInnerVlan() != 1 || ev.GetEgressOuterDot1Q() {
		t.Fatalf("the line's record %v", sc)
	}
	lines := r.store.lines()
	if len(lines) != 1 {
		t.Fatalf("%d lines installed", len(lines))
	}
	l := lines[0]
	st := l.GetHandoff().GetStack()
	if l.GetAccessAcId() != "wh" || l.GetAccessOuterVlan() != 150 || l.GetAccessInnerVlan() != 42 || l.GetHandoff().GetPort() != "handoff0" ||
		len(st) != 2 || st[0].GetVid() != 200 || st[0].GetTpid() != upv1.Tpid_TPID_DOT1AD || st[1].GetVid() != 1 ||
		l.GetSrgId() != "srg-1" || l.GetClientMac() != "02:00:00:00:00:07" {
		t.Fatalf("the line installed %v", l)
	}

	r.punt("wh", 150, 42, arp(150, 42))
	if r.aaa.count() != 1 || len(r.store.lines()) != 1 {
		t.Fatalf("an installed line's next frame: %d requests, %d lines", r.aaa.count(), len(r.store.lines()))
	}
	r.punt("wh", 150, 43, arp(150, 43))
	if ev := r.line("wh/150.43").GetL2Gw(); ev.GetEgressOuterVlan() != 200 || ev.GetEgressInnerVlan() != 2 {
		t.Fatalf("a second line's pair %v", ev)
	}
}

// L2GW-16, rfc2131 4.4.1 and 4.3.2: on a DHCP circuit a DISCOVER makes
// the line and its option 82 and hostname are AAA's evidence; any other
// DHCP message, an IPv4 frame that is no DHCP, and a frame that ends
// inside its tags make none and ask AAA nothing.
func TestADhcpTriggerBecomesALine(t *testing.T) {
	r := newRig(t)
	r.punt("dh", 51, 0, frame(51, 0, 0x0800, dhcp4(7)))
	r.punt("dh", 51, 0, frame(51, 0, 0x0800, []byte{0x45}))
	r.punt("dh", 51, 7, frame(51, 7, 0x0800, nil)[:20])
	if r.aaa.count() != 0 || r.line("dh/51.0") != nil {
		t.Fatalf("no trigger admitted: %d requests", r.aaa.count())
	}
	r.punt("dh", 51, 0, frame(51, 0, 0x0800, dhcp4(1)))
	sc := r.line("dh/51.0")
	if sc == nil || sc.GetL2Gw().GetTrigger() != "DHCP" {
		t.Fatalf("the DISCOVER's line %v", sc)
	}
	ev := r.aaa.requests[0].Evidence
	if ev.CircuitID != "olt1/3" || ev.RemoteID != "sub9" || ev.Hostname != "home" {
		t.Fatalf("AAA's evidence %+v", ev)
	}
	// A one-tag line leaves with no C when the group gives one: isp-blue
	// has a C range, so the pair is S and C all the same.
	if p := sc.GetL2Gw(); p.GetEgressOuterVlan() != 200 || p.GetEgressInnerVlan() != 1 {
		t.Fatalf("the pair %v", p)
	}
}

// L2GW-2, L2GW-17: a frame that cannot be a line of its circuit asks
// AAA nothing: a static map's circuit, a circuit the tree does not
// hold, a frame too short or untagged to read, and tags of another
// shape than the circuit's (L2: one S, or an S and any C). A lock the
// shard refuses drops the frame for the client to retransmit.
func TestAFrameThatIsNoLineAsksNothing(t *testing.T) {
	r := newRig(t)
	r.punt("st", 10, 0, arp(10, 0))
	r.punt("nope", 150, 42, arp(150, 42))
	r.punt("wh", 150, 42, arp(150, 42)[:17])
	r.punt("wh", 150, 42, append(make([]byte, 12), 0x08, 0x06, 0, 0, 0, 0))
	r.punt("wh", 150, 0, arp(150, 0))
	r.punt("dh", 51, 7, arp(51, 7))
	r.lock.err = errors.New("redis away")
	r.punt("wh", 150, 42, arp(150, 42))
	if r.aaa.count() != 0 || len(r.store.lines()) != 0 {
		t.Fatalf("%d requests, %d lines", r.aaa.count(), len(r.store.lines()))
	}
}

// L2GW-5: a line AAA refused is not admitted again for 30 s, so its
// retransmissions cost no Access-Request; past the backoff it is.
func TestARefusedLineIsNotAskedAgainUntilItsBackoffEnds(t *testing.T) {
	r := newRig(t)
	r.aaa.refuse["wh/150.42"] = true
	r.punt("wh", 150, 42, arp(150, 42))
	r.punt("wh", 150, 42, arp(150, 42))
	if r.aaa.count() != 1 || r.line("wh/150.42") != nil {
		t.Fatalf("inside the backoff: %d requests", r.aaa.count())
	}
	r.now = r.now.Add(31 * time.Second)
	r.aaa.refuse["wh/150.42"] = false
	r.punt("wh", 150, 42, arp(150, 42))
	if r.aaa.count() != 2 || r.line("wh/150.42") == nil {
		t.Fatalf("past the backoff: %d requests", r.aaa.count())
	}
}

// L2GW-4, L2GW-15, L6, L7: AAA's handoff group, S and C answer the
// line before the circuit's default, and each is held to what the
// verifier holds configuration to: a group that is not configured, a
// group whose port a member of the line's group lacks, an S a static
// map takes on the handoff, and a group with no S range and no S from
// AAA are each refused, the line backing off with no record left.
func TestAAAAnswerIsHeldToTheHandoff(t *testing.T) {
	for _, c := range []struct {
		name string
		res  pipeline.AuthResult
	}{
		{"a group not configured", pipeline.AuthResult{L2gwHandoffGroup: "isp-gone"}},
		{"a port a member lacks", pipeline.AuthResult{L2gwHandoffGroup: "isp-far"}},
		{"an S a static map takes", pipeline.AuthResult{L2gwHandoffGroup: "isp-blue", L2gwSvlan: 10}},
		{"no S range and no S", pipeline.AuthResult{L2gwHandoffGroup: "isp-none"}},
	} {
		r := newRig(t)
		r.aaa.answer["wh/150.42"] = c.res
		r.punt("wh", 150, 42, arp(150, 42))
		if r.line("wh/150.42") != nil || len(r.store.lines()) != 0 {
			t.Errorf("%s: a line was installed", c.name)
		}
		r.punt("wh", 150, 42, arp(150, 42))
		if r.aaa.count() != 1 {
			t.Errorf("%s: %d requests, the refusal did not back off", c.name, r.aaa.count())
		}
	}

	// A circuit with no default group and an AAA naming none: refused.
	r := newRig(t)
	r.punt("nog", 60, 1, arp(60, 1))
	if r.line("nog/60.1") != nil {
		t.Fatal("a line with no handoff group")
	}
}

// L2GW-4 and decision 4: AAA's S and C are the pair as given; a
// keep-cvlan group keeps the line's own access C on the group's lowest
// S; a terminator's group leaves through the terminator with its TPID.
func TestAAAAndTheGroupChooseThePair(t *testing.T) {
	r := newRig(t)
	r.aaa.answer["wh/150.42"] = pipeline.AuthResult{L2gwSvlan: 210, L2gwCvlan: 7}
	r.aaa.answer["wh/150.43"] = pipeline.AuthResult{L2gwHandoffGroup: "isp-keep"}
	r.aaa.answer["nog/60.5"] = pipeline.AuthResult{L2gwHandoffGroup: "isp-vx"}
	r.punt("wh", 150, 42, arp(150, 42))
	r.punt("wh", 150, 43, arp(150, 43))
	r.punt("nog", 60, 5, arp(60, 5))
	for key, want := range map[string]pair{"wh/150.42": {210, 7}, "wh/150.43": {400, 43}, "nog/60.5": {500, 0}} {
		ev := r.line(key).GetL2Gw()
		if got := (pair{ev.GetEgressOuterVlan(), ev.GetEgressInnerVlan()}); got != want {
			t.Errorf("%s: pair %v, want %v", key, got, want)
		}
	}
	vx := r.line("nog/60.5").GetL2Gw()
	if vx.GetHandoffVxlanTerminator() != "vx1" || vx.GetHandoffPort() != "" || !vx.GetEgressOuterDot1Q() {
		t.Fatalf("a line through a terminator %v", vx)
	}
}

// RS-2: an install the journal refused leaves no line, and its pair is
// free again: the client's next frame is admitted to the same pair, not
// held off by a line that does not exist.
func TestAFailedInstallFreesThePair(t *testing.T) {
	r := newRig(t)
	r.j.fail = true
	r.punt("wh", 150, 42, arp(150, 42))
	if r.line("wh/150.42") != nil || len(r.store.lines()) != 0 {
		t.Fatal("a line the journal refused was installed")
	}
	r.j.fail = false
	r.punt("wh", 150, 42, arp(150, 42))
	if ev := r.line("wh/150.42").GetL2Gw(); ev.GetEgressOuterVlan() != 200 || ev.GetEgressInnerVlan() != 1 {
		t.Fatalf("after the refused install %v", ev)
	}
}
