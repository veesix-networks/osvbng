// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"errors"
	"log/slog"
	"net"
	"testing"
	"time"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/aaa"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv4"
	"github.com/veesix-networks/osvbng/internal/cp/ipam"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

type failingStore struct{}

func (failingStore) Apply([]*upv1.Entity, []*upv1.Deletion) (uint64, error) {
	return 0, errors.New("journal down")
}

func (failingStore) HasEntity(string, string) bool { return false }

func (failingStore) Associated(string) bool { return true }

func (failingStore) UpStatus(string) *upv1.StatusReport { return nil }

func (failingStore) PlacedEntity(string, string, string) (*upv1.Entity, bool) { return nil, false }

func (failingStore) SrgOrders() uint64 { return 0 }

func (failingStore) Capabilities(string) (*upv1.Capabilities, bool) {
	return &upv1.Capabilities{AccessTechnologies: []upv1.AccessTechnology{upv1.AccessTechnology_ACCESS_TECHNOLOGY_IPOE}}, true
}
func (failingStore) QueryStats(string, []string) error { return nil }

type failingInjector struct{}

func (failingInjector) Inject(string, *cpriv1.CpFrame) error { return errors.New("cpri down") }

type refusingAuth struct{}

func (refusingAuth) Authenticate(pipeline.AuthRequest) (pipeline.AuthResult, error) {
	return pipeline.AuthResult{}, errors.New("no such user")
}

// Rule 8a: a circuit the configuration does not fully describe refuses
// every admission with the reason counted, never a default: no
// circuit, no ipoe profile, no unnumbered interface and an interface
// with no address are the frontend's refusals; no subscriber profile
// is the core's (the Authenticate stage); a subscriber profile with no
// pool and an interface with no address in the lease's prefix are the
// engine's drops, each with its reason logged.
func TestCircuitsWithoutProfilePoolOrGatewayAreRefused(t *testing.T) {
	l := rig(t)
	for _, ac := range []string{"", "ac-unknown", "ac-noprofile", "ac-nosub", "ac-nopool", "ac-nolo", "ac-noaddr", "ac-wronglo", "ac-v6only"} {
		l.punt(t, ac, clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	}
	if len(l.inj.frames) != 0 {
		t.Fatalf("%d replies on refused circuits", len(l.inj.frames))
	}
	want := map[string]uint64{
		"refused: punt matched no circuit":                         1,
		"refused: circuit is not configured":                       1,
		"refused: circuit has no ipoe-profile":                     1,
		"refused: authenticate":                                    1,
		"refused: circuit has no unnumbered-interface":             1,
		"refused: unnumbered interface ci-lo2 has no ipv4-address": 1,
		"refused: profile serves no ipv4":                          1,
		"dropped":                                                  2,
	}
	got := l.fe.counted()
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%q counted %d, want %d (all: %v)", k, got[k], v, got)
		}
	}
	// The pool-less profile held nothing; the wrong-interface circuit
	// holds its offer until the timeout, since the address was
	// allocated before the gateway was found missing.
	if _, held := l.alloc.Lookup("ac-nopool/" + subMAC.String()); held {
		t.Fatal("a pool-less profile holds an address")
	}
	if b, held := l.alloc.Lookup("ac-wronglo/" + subMAC.String()); !held || b.Bound {
		t.Fatalf("wrong-interface offer %+v %v", b, held)
	}
	// The Authenticate stage's refusal is counted too, before any
	// address is offered.
	refused := pipeline.New(slog.Default(), &fakeStore{}, l.inj, l.ds, l.j, l.locker, refusingAuth{}, l.alloc, l.fe)
	refused.HandlePunt("up", &cpriv1.UpFrame{
		Circuit:  &cpriv1.CircuitRef{AcId: "ac-1"},
		Protocol: cpriv1.Protocol_PROTOCOL_DHCPV4,
		Payload:  clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC}.build(t),
	})
	if _, held := l.alloc.Lookup(key7); held || l.fe.counted()["refused: authenticate"] != 2 {
		t.Fatal("a refused subscriber was offered an address")
	}
	// An empty configuration refuses the same way.
	ds := start(t)
	empty := New(slog.Default(), ds, l.redis, "shard-test")
	t.Cleanup(func() { empty.Close() })
	bare := pipeline.New(slog.Default(), &fakeStore{}, l.inj, ds, l.j, l.locker, aaa.New(slog.Default(), ds), l.alloc, empty)
	bare.HandlePunt("up", &cpriv1.UpFrame{Circuit: &cpriv1.CircuitRef{AcId: "ac-1"}, Protocol: cpriv1.Protocol_PROTOCOL_DHCPV4, Payload: clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC}.build(t)})
	if empty.counted()["refused: circuit is not configured"] != 1 || len(l.inj.frames) != 0 {
		t.Fatalf("empty configuration: %v", empty.counted())
	}
}

// rfc2131 4.3.1: with no address available the DISCOVER is dropped and
// the problem reported, never answered with someone else's address.
func TestExhaustedPoolDropsTheDiscover(t *testing.T) {
	l := rig(t)
	for i := byte(1); i <= 3; i++ {
		l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: net.HardwareAddr{2, 0, 0, 0, 0, i}})
	}
	replies := len(l.inj.frames)
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	if len(l.inj.frames) != replies || l.fe.counted()["dropped"] != 1 {
		t.Fatalf("exhausted pool answered: %v", l.fe.counted())
	}
}

// The delivery view is rendered once per configuration generation: a
// profile change reaches the next frame, and nothing is re-decoded
// while the generation stands.
func TestDeliveryIsRenderedPerGeneration(t *testing.T) {
	l := rig(t)
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	gen := l.fe.view.generation
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	if l.fe.view.generation != gen || u32(l.inj.last(t).opts[dhcpv4.OptLeaseTime]) != 300 {
		t.Fatal("view re-rendered or lease wrong")
	}
	if err := commit(t, l.ds, `{"subscriber-management": {"ipoe": {"profiles": {"profile": [{"config": {"name": "dhcp-std"}, "ipv4": {"config": {"enabled": true, "address-model": "CONNECTED_SUBNET", "lease-time": 900}}}]}}}}`); err != nil {
		t.Fatal(err)
	}
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	if l.fe.view.generation == gen || u32(l.inj.last(t).opts[dhcpv4.OptLeaseTime]) != 900 {
		t.Fatal("profile change did not reach the next frame")
	}
}

// A journal or CPRi failure is logged and never answered with a
// different protocol outcome: the ack still goes out on a failed
// install, a failed inject or terminate is only logged.
func TestCpSideFailuresAreLoggedNotProtocolErrors(t *testing.T) {
	l := rig(t)
	inj := &fakeInjector{}
	p := pipeline.New(slog.Default(), failingStore{}, inj, l.ds, l.j, l.locker, aaa.New(slog.Default(), l.ds), l.alloc, l.fe)
	frame := func(c clientFrame) *cpriv1.UpFrame {
		return &cpriv1.UpFrame{Circuit: &cpriv1.CircuitRef{AcId: "ac-1"}, Protocol: cpriv1.Protocol_PROTOCOL_DHCPV4, Payload: c.build(t)}
	}
	p.HandlePunt("up", frame(clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC}))
	p.HandlePunt("up", frame(clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.10"), serverID: serverIP}))
	// An install the store refuses is not acked (RS-2): the lease is
	// bound, the session is not, and the client's retransmit is
	// admitted again rather than installed from a bare identity.
	if inj.lastType(t) != dhcpv4.TypeOffer || l.fe.counted()["install-failures"] != 1 {
		t.Fatalf("a refused install was acked: %v", l.fe.counted())
	}
	p.HandlePunt("up", frame(clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.10"), serverID: serverIP}))
	if l.fe.counted()["install-failures"] != 2 {
		t.Fatalf("the retransmit was not re-admitted and committed: %v", l.fe.counted())
	}
	p.HandlePunt("up", frame(clientFrame{msgType: dhcpv4.TypeRelease, mac: subMAC, ciaddr: net.ParseIP("10.1.1.10")}))
	p.HandlePunt("up", frame(clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC}))
	p.HandlePunt("up", frame(clientFrame{msgType: dhcpv4.TypeDecline, mac: subMAC, requested: net.ParseIP("10.1.1.10")}))

	dead := pipeline.New(slog.Default(), &fakeStore{}, failingInjector{}, l.ds, l.j, l.locker, aaa.New(slog.Default(), l.ds), ipam.New(slog.Default(), l.ds, l.j), l.fe)
	dead.HandlePunt("up", frame(clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC}))
	if l.fe.counted()["inject-failures"] != 1 {
		t.Fatalf("counters %v", l.fe.counted())
	}
}

// rfc2131 4.4.5: T1 and T2 keep their order inside any lease, fuzzed
// or set, including a lease too short for the profile's values.
func TestTimersFollowTheProfileOrTheFractions(t *testing.T) {
	e := &Engine{Fuzz: func(n int64) int64 { return 0 }} // the low edge of the fuzz
	t1, t2 := e.timers(300, Delivery{})
	if t1 != 147 || t2 != 257 {
		t.Fatalf("low fuzz: %d %d", t1, t2)
	}
	e.Fuzz = func(n int64) int64 { return n - 1 } // the high edge
	if t1, t2 = e.timers(300, Delivery{}); t1 != 153 || t2 != 267 {
		t.Fatalf("high fuzz: %d %d", t1, t2)
	}
	e.Fuzz = nil // the default source stays inside the band
	if t1, t2 = e.timers(300, Delivery{}); t1 < 147 || t1 > 153 || t2 < 257 || t2 > 267 {
		t.Fatalf("default fuzz: %d %d", t1, t2)
	}
	// Profile values inside the lease are used as set; outside it, the
	// fractions; T2 below T1 is replaced too.
	e.Fuzz = func(n int64) int64 { return n / 2 }
	if t1, t2 = e.timers(300, Delivery{RenewalTime: 100, RebindingTime: 200}); t1 != 100 || t2 != 200 {
		t.Fatalf("profile timers: %d %d", t1, t2)
	}
	if t1, t2 = e.timers(60, Delivery{RenewalTime: 100, RebindingTime: 200}); t1 != 30 || t2 != 52 {
		t.Fatalf("short lease: %d %d", t1, t2)
	}
	if t1, t2 = e.timers(300, Delivery{RenewalTime: 200, RebindingTime: 100}); t1 != 200 || t2 != 262 {
		t.Fatalf("t2 below t1: %d %d", t1, t2)
	}
	// Tiny remaining leases keep the order by clamping.
	if t1, t2 = e.timers(2, Delivery{}); !(t1 < t2 && t2 < 2) {
		t.Fatalf("tiny lease: %d %d", t1, t2)
	}
	_ = time.Second
}

// A REQUEST retransmitted after an install the core refused (tests/41:
// a NAT pool with no block left for the subscriber) is admitted again,
// the attempt's answer reused, and installed from that admission: the
// committed context names the policy and the user. The bound lease the
// refused install left behind once made the retransmit commit the
// subscriber profile's defaults with no AAA behind them.
func TestRetransmitAfterRefusedInstallIsAdmittedAgain(t *testing.T) {
	l := rig(t)
	// ac-1's service profile names a pool; the allocator has no block
	// for the first attempt and one for the retransmit.
	if err := commit(t, l.ds, `{"nat": {"pools": {"pool": [{"config": {"name": "cgn", "id": 1, "outside-network-instance": "default", "block-size": 1024, "max-sessions-per-subscriber": 1000, "max-sessions": 100000},
	  "outside-prefixes": {"outside-prefix": [{"config": {"prefix": "203.0.113.0/24"}}]}}]}},
	  "subscriber-management": {"service-profiles": {"service-profile": [{"config": {"name": "basic"}, "nat": {"config": {"pool": "cgn"}}}]}}}`); err != nil {
		t.Fatal(err)
	}
	nat := &exhaustedNat{exhausted: true}
	l.p.SetNatAllocator(nat)
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeDiscover, mac: subMAC})
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.10"), serverID: serverIP})
	if l.fe.counted()["install-failures"] != 1 || l.inj.lastType(t) != dhcpv4.TypeOffer || len(l.p.Sessions("IPOE")) != 0 {
		t.Fatalf("a refused install was acked or kept: %v", l.fe.counted())
	}
	nat.exhausted = false
	l.punt(t, "ac-1", clientFrame{msgType: dhcpv4.TypeRequest, mac: subMAC, requested: net.ParseIP("10.1.1.10"), serverID: serverIP})
	if l.inj.lastType(t) != dhcpv4.TypeAck || len(l.p.Sessions("IPOE")) != 1 {
		t.Fatalf("the retransmit was not installed: %v", l.fe.counted())
	}
	sc := l.sessionContext(t, "ac-1/"+subMAC.String())
	if sc.GetAaaPolicy() != "mac" || sc.GetUsername() != subMAC.String() {
		t.Fatalf("the retransmit was installed from a bare identity: policy %q user %q", sc.GetAaaPolicy(), sc.GetUsername())
	}
}

// exhaustedNat is a NAT allocator with no block while exhausted and one
// block per session otherwise; the pipeline's stage 5 against it.
type exhaustedNat struct{ exhausted bool }

func (n *exhaustedNat) Allocate(pool, instance, inside, sessionID, circuit string) (*upv1.NatMapping, error) {
	if n.exhausted {
		return nil, pipeline.ErrNatPoolExhausted
	}
	return &upv1.NatMapping{Id: sessionID, PoolId: pool, NetworkInstance: instance, InsideIp: inside, SessionId: sessionID, AcId: circuit,
		Blocks: []*upv1.NatBlock{{OutsideIp: "203.0.113.1", PortStart: 1024, PortEnd: 2047}}}, nil
}

func (n *exhaustedNat) Reallocate(pool, instance, inside, sessionID, circuit string) (*upv1.NatMapping, error) {
	return n.Allocate(pool, instance, inside, sessionID, circuit)
}
func (n *exhaustedNat) Extend(string) (*upv1.NatMapping, error) {
	return nil, pipeline.ErrNatPoolExhausted
}
func (n *exhaustedNat) Release(string)                         {}
func (n *exhaustedNat) Lookup(string) (*upv1.NatMapping, bool) { return nil, false }
func (n *exhaustedNat) RecordPortsExhausted(string, uint32)    {}
func (n *exhaustedNat) RecordQuota(string, uint32)             {}
