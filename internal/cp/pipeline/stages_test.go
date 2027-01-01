// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	eventsv1 "github.com/veesix-networks/osvbng/gen/events/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/cp/access"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/lock"
	"github.com/veesix-networks/osvbng/internal/cp/nat"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/qos"
	"github.com/veesix-networks/osvbng/internal/cp/routing"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
	"github.com/veesix-networks/osvbng/internal/journal"
)

// stubStore records what is applied and answers HasEntity from it.
type stubStore struct {
	err       error
	entities  []*upv1.Entity
	deletions []*upv1.Deletion
	has       map[string]bool
	// away is the one UP with no SCi association; every other is
	// associated, which is the rig's normal state.
	away string
	// onAssociated runs inside each Associated call, where the core
	// holds no lock: a test changes the sessions there, between two
	// walks of them.
	onAssociated func(logicalUP string)
	caps         map[string]*upv1.Capabilities
	// queries records every StatsQuery as "up:session"; queryErr
	// refuses them all.
	queries  []string
	queryErr error
	// applies counts the Apply calls that succeeded (one generation
	// each).
	applies int
	// status is each UP's latest StatusReport, nil for one that has not
	// reported.
	status map[string]*upv1.StatusReport
	// requested is the state the CP has requested of a member for a
	// group, by "up/group" (the placed Srg entity), and orders the
	// counter a test moves with it; empty is a CP that has placed no
	// group, where the configured active member serves.
	requested map[string]upv1.Srg_RequestedState
	orders    uint64
}

func (s *stubStore) UpStatus(logicalUP string) *upv1.StatusReport { return s.status[logicalUP] }

func (s *stubStore) PlacedEntity(up, typeName, id string) (*upv1.Entity, bool) {
	st, ok := s.requested[up+"/"+id]
	if !ok || typeName != "srg" {
		return nil, false
	}
	return &upv1.Entity{Kind: &upv1.Entity_Srg{Srg: &upv1.Srg{Id: id, RequestedState: st}}}, true
}

func (s *stubStore) SrgOrders() uint64 { return s.orders }

func (s *stubStore) QueryStats(logicalUP string, ids []string) error {
	for _, id := range ids {
		s.queries = append(s.queries, logicalUP+":"+id)
	}
	return s.queryErr
}

func (s *stubStore) Associated(logicalUP string) bool {
	if s.onAssociated != nil {
		s.onAssociated(logicalUP)
	}
	return logicalUP != s.away
}

func (s *stubStore) Apply(e []*upv1.Entity, d []*upv1.Deletion) (uint64, error) {
	if s.err != nil {
		return 0, s.err
	}
	if s.has == nil {
		s.has = map[string]bool{}
	}
	s.applies++
	s.entities = append(s.entities, e...)
	s.deletions = append(s.deletions, d...)
	for _, e := range e {
		if m := e.GetNatMapping(); m != nil {
			s.has[natMappingType+"/"+m.GetId()] = true
			continue
		}
		// Every session entity by its own id, whatever its type: a
		// PPPoE session recorded under the empty id of the IPoE
		// session it is not read as dropped to HasEntity.
		if _, id, err := contract.EntityKey(e); err == nil {
			s.has[id] = true
		}
	}
	for _, d := range d {
		if d.GetEntityType() == natMappingType {
			delete(s.has, natMappingType+"/"+d.GetEntityId())
			continue
		}
		delete(s.has, d.GetEntityId())
	}
	return 1, nil
}

// HasEntity: the session entities by id (whatever their type), the
// mappings by type and id, since a mapping shares its session's id.
func (s *stubStore) HasEntity(typeName, id string) bool {
	if typeName == natMappingType {
		return s.has[natMappingType+"/"+id]
	}
	return s.has[id]
}

// caps is what each associated UP advertised; a UP not in the map is
// associated with no capabilities.
func (s *stubStore) Capabilities(logicalUP string) (*upv1.Capabilities, bool) {
	if logicalUP == s.away {
		return nil, false
	}
	return s.caps[logicalUP], true
}

type stubInjector struct{}

func (stubInjector) Inject(string, *cpriv1.CpFrame) error { return nil }

// stubAllocator holds what it is told to, records releases and
// expires what it is told to.
type stubAllocator struct {
	bound    map[string]Binding
	released []string
	expired  []Expired
	offered  []AddressRequest
}

func (s *stubAllocator) Lookup(key string) (Binding, bool) {
	b, ok := s.bound[key]
	return b, ok
}
func (s *stubAllocator) Offer(req AddressRequest, _ net.IP, _ time.Time) (Binding, error) {
	s.offered = append(s.offered, req)
	return Binding{}, nil
}
func (s *stubAllocator) Bind(string, time.Time, time.Time, time.Time, time.Time) (Binding, error) {
	return Binding{}, nil
}
func (s *stubAllocator) Grant(AddressRequest, Grant, time.Time) (Binding, error) {
	return Binding{}, nil
}
func (s *stubAllocator) Release(key string)                { s.released = append(s.released, key) }
func (s *stubAllocator) Decline(string, net.IP, time.Time) {}
func (s *stubAllocator) Expire(time.Time) []Expired        { return s.expired }
func (s *stubAllocator) Offer6(AddressRequest, IA6Want, time.Time) (Binding, IA6Result, error) {
	return Binding{}, IA6Result{}, nil
}
func (s *stubAllocator) Grant6(AddressRequest, Grant6, time.Time) (Binding, error) {
	return Binding{}, nil
}
func (s *stubAllocator) Bind6(string, bool, bool, Lifetimes6) (Binding, error) { return Binding{}, nil }
func (s *stubAllocator) Decline6(string, net.IP, time.Time)                    {}
func (s *stubAllocator) OnLink6(AddressRequest, net.IP) (bool, bool)           { return false, false }
func (s *stubAllocator) ReleaseArm(key string, arm Arm) {
	s.released = append(s.released, key+"/"+arm.String())
}
func (s *stubAllocator) RetireArm(string, Arm) {}
func (s *stubAllocator) OfferSLAAC(AddressRequest, time.Time) (Binding, error) {
	return Binding{}, nil
}
func (s *stubAllocator) BindSLAAC(string) (Binding, error) { return Binding{}, nil }

// captureAuth keeps the request it was asked with and answers with a
// fixed result or refusal.
type captureAuth struct {
	req   AuthRequest
	res   AuthResult
	err   error
	calls int
}

func (c *captureAuth) Authenticate(r AuthRequest) (AuthResult, error) {
	c.req = r
	c.calls++
	return c.res, c.err
}

// captureFrontend keeps the context it was handed so the stages can be
// driven directly, builds an IpoeSession as its entity and records
// every ending it is told of.
type captureFrontend struct {
	fctx    *FrameContext
	endings []ending
}

type ending struct {
	key   string
	cause journalv1.TerminateCause
}

func (c *captureFrontend) Protocols() []cpriv1.Protocol {
	return []cpriv1.Protocol{cpriv1.Protocol_PROTOCOL_DHCPV4}
}
func (c *captureFrontend) AccessProtocol() string      { return "IPOE" }
func (c *captureFrontend) HandleFrame(f *FrameContext) { c.fctx = f }
func (c *captureFrontend) Entity(_ *journalv1.SessionContext, common EntityCommon) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_IpoeSession{IpoeSession: &upv1.IpoeSession{
		Id: common.ID, AcId: common.Circuit, ClientMac: common.ClientMAC, Addressing: common.Addressing, Services: common.Services, InnerVlan: common.InnerVlan}}}
}
func (c *captureFrontend) Ending(sc *journalv1.SessionContext, cause journalv1.TerminateCause) {
	c.endings = append(c.endings, ending{key: sc.GetSubscriberKey(), cause: cause})
}

// The rig's IPoE link is Ethernet, as the real frontend's is.
func (c *captureFrontend) LinkMTU(*journalv1.SessionContext) uint32 { return 1500 }
func (c *captureFrontend) LinkHeld(*journalv1.SessionContext) bool  { return false }

// The rig's frontends trim the evidence the real ones do, by the rule
// itself and not through the dhcpv6 package, which imports this one.
func (c *captureFrontend) Narrowed(sc *journalv1.SessionContext) bool {
	if sc.GetDhcpv6() == nil || sc.GetIpv6Address() != "" || sc.GetDelegatedPrefix() != "" {
		return false
	}
	sc.Dhcpv6 = nil
	return true
}

const userRequest = journalv1.TerminateCause_TERMINATE_CAUSE_USER_REQUEST

// noPlacer satisfies the reconcilers of the modules the circuit tree
// needs; the tests never drive them.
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

// Two service profiles (one with a session timeout), two subscriber
// profiles, three circuits: bound, bound with the timeout, unbound.
const document = `{
  "user-planes": {"user-plane": [{"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0"}}]}}]},
  "subscriber-management": {
    "service-profiles": {"service-profile": [{"config": {"name": "basic", "idle-timeout": 600}}, {"config": {"name": "limited", "session-timeout": 100}}]},
    "subscriber-profiles": {"subscriber-profile": [{"config": {"name": "homes", "service-profile": "basic"}}, {"config": {"name": "timed", "service-profile": "limited"}}]}
  },
  "access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-0", "virtual-mac": "02:00:5e:00:01:00", "active-member": "up1"},
      "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access0"]}}]}}]},
    "circuits": {"circuit": [
    {"config": {"id": "ac-1", "punt-protocol": ["DHCPV4"], "subscriber-profile": "homes"}, "handover": {"config": {"parent-type": "PORT", "port": "access0"}}},
    {"config": {"id": "ac-timed", "punt-protocol": ["DHCPV4"], "subscriber-profile": "timed"}, "handover": {"config": {"parent-type": "PORT", "port": "access0"}}},
    {"config": {"id": "ac-nosub", "punt-protocol": ["DHCPV4"]}, "handover": {"config": {"parent-type": "PORT", "port": "access0"}}}
  ]}}
}`

func start(t *testing.T) *config.Datastore { return startComponent(t).Datastore() }

// protocolIdentities stands in for the ipoe and pppoe modules, which
// this package cannot import: the two ACCESS_PROTOCOL identities the
// records name and the subscribers tree's access-protocol leaf needs
// to parse.
const protocolIdentities = `module osvbng-test-protocols { yang-version 1.1; namespace "urn:v6n:osvbng:test-protocols"; prefix osvbng-tp;
  import osvbng-extensions { prefix osvbng; } import osvbng-subscriber-management { prefix osvbng-sm; } import osvbng-access { prefix osvbng-acc; }
  organization "t"; contact "t"; description "The access protocol identities for the core's tests."; osvbng:version "0.1.0";
  revision 2026-10-26 { description "t"; reference "t"; }
  identity IPOE { base osvbng-sm:ACCESS_PROTOCOL; description "IP over Ethernet."; }
  identity PPPOE { base osvbng-sm:ACCESS_PROTOCOL; description "PPP over Ethernet."; }
  identity TUNNELLED { base osvbng-sm:ACCESS_PROTOCOL; description "The seam test's access protocol whose circuit is a tunnel group (handoff_test.go)."; }
  identity TUNNEL { base osvbng-acc:HANDOVER_PARENT; description "The seam test's handover parent with no port, as a tunnel group's circuit has."; } }`

// startComponent is the config component over the core's module and
// the ones its view reads, with document committed; the state tests
// read the assembly through it.
func startComponent(t testing.TB) *config.Component {
	t.Helper()
	// The nat module's pool keys live in a journal of their own here:
	// the component's reconciler asks for one at every commit that
	// holds a pool.
	kj, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { kj.Close() })
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)},
		userplanes.Registration(nil), netinst.Registration(noPlacer{}), access.Registration(noPlacer{}), routing.Registration(noPlacer{}), Registration(), qos.Registration(noPlacer{}),
		nat.Registration(noPlacer{}, nat.NewKeys(kj), nat.NewRecorder(slog.Default()), nil, nil),
		config.Registration{Component: "test-protocols", Modules: []config.Module{{Name: "osvbng-test-protocols", YANG: protocolIdentities}}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := comp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { comp.Stop(context.Background()) })
	commit(t, comp.Datastore(), document)
	return comp
}

func commit(t testing.TB, ds *config.Datastore, js string) {
	t.Helper()
	v, err := config.DecodeJSON([]byte(js))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.MergeJSON(config.Path{}, v, false)
	}); err != nil {
		t.Fatal(err)
	}
}

// rig is one pipeline over a real journal and a real lock client
// against an in-process Redis.
type rig struct {
	p     *Pipeline
	store *stubStore
	alloc *stubAllocator
	auth  *captureAuth
	fe    *captureFrontend
	j     *journal.Journal
	redis *miniredis.Miniredis
	ds    *config.Datastore
	now   time.Time
}

var t0 = time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)

func newRig(t *testing.T) *rig {
	t.Helper()
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	redis := miniredis.RunT(t)
	r := rigOver(t, start(t), j, redis.Addr())
	r.redis = redis
	return r
}

// redisAway makes every Redis command fail while the server keeps its
// port. Closing it instead freed the port, and on a busy CI runner a
// listener of another test binary took it and the lock succeeded
// (TestRedisAwayRefusesWorkUnderAKey, hosted CI of vbng #325).
func (r *rig) redisAway() { r.redis.SetError("redis away") }

// redisBack ends redisAway.
func (r *rig) redisBack() { r.redis.SetError("") }

func rigOver(t *testing.T, ds *config.Datastore, j *journal.Journal, redisAddr string) *rig {
	t.Helper()
	r := &rig{store: &stubStore{}, alloc: &stubAllocator{bound: map[string]Binding{}}, auth: &captureAuth{}, fe: &captureFrontend{}, j: j, ds: ds, now: t0}
	locker := lock.New(redisAddr, "shard-test")
	locker.Acquire = 100 * time.Millisecond
	t.Cleanup(func() { locker.Close() })
	r.p = New(slog.Default(), r.store, stubInjector{}, ds, j, locker, r.auth, r.alloc, r.fe)
	r.p.now = func() time.Time { return r.now }
	return r
}

func (r *rig) frame(acID string) *FrameContext {
	return r.frameWith(&cpriv1.CircuitRef{AcId: acID, Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0", OuterVlan: 100}}})
}

func (r *rig) frameWith(ref *cpriv1.CircuitRef) *FrameContext {
	r.p.HandlePunt("up-1", &cpriv1.UpFrame{Circuit: ref, Protocol: cpriv1.Protocol_PROTOCOL_DHCPV4, Payload: []byte{1}})
	return r.fe.fctx
}

// live is the journal's live records of a kind, by key.
func (r *rig) live(t *testing.T, kind journalv1.Kind) map[string]*journalv1.Record {
	t.Helper()
	out := map[string]*journalv1.Record{}
	if err := r.j.Replay(kind, func(rec *journalv1.Record) error {
		if rec.GetDeleted() {
			delete(out, rec.GetKey())
		} else {
			out[rec.GetKey()] = rec
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

const key1 = "ac-1/02:00:00:00:00:01"

func noFill(sc *journalv1.SessionContext) { sc.AccessProtocol = "IPOE" }

// Stage 1: a punt reaches the frontend for its protocol with the
// circuit's subscriber profile on the trigger, read from the core's
// own binding; a circuit without one carries none.
func TestPuntsWithoutAFrontendAreNotOurs(t *testing.T) {
	r := newRig(t)
	r.p.HandlePunt("up-1", &cpriv1.UpFrame{Protocol: cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY})
	if r.fe.fctx != nil {
		t.Fatal("a pppoe punt reached the dhcp frontend")
	}
	// A UP with no SCi association is refused before the frontend:
	// nothing admitted can be placed on it (the CPRi reconnects on its
	// own schedule, ADR 0010).
	r.store.away = "up-1"
	r.frame("ac-1")
	if r.fe.fctx != nil {
		t.Fatal("a punt from an unassociated UP reached the frontend")
	}
	r.store.away = ""
	f := r.frame("ac-1")
	if tr := f.Trigger(); tr.ACID != "ac-1" || tr.LogicalUP != "up-1" || tr.SubscriberProfile != "homes" || len(f.Payload()) != 1 {
		t.Fatalf("trigger %+v", tr)
	}
	if f.Identify("02:00:00:00:00:01") != key1 || f.Allocator() == nil {
		t.Fatal("identify or allocator handle")
	}
	if tr := r.frame("ac-nosub").Trigger(); tr.SubscriberProfile != "" {
		t.Fatalf("unbound circuit carries a profile: %+v", tr)
	}
}

// The bindings are read per configuration generation: rebinding the
// circuit reaches the next punt.
func TestSubscriberProfileFollowsTheGeneration(t *testing.T) {
	r := newRig(t)
	r.frame("ac-1")
	gen := r.p.profiles.Load().generation
	if r.frame("ac-1").Trigger().SubscriberProfile != "homes" || r.p.profiles.Load().generation != gen {
		t.Fatal("view re-rendered within a generation")
	}
	commit(t, r.ds, `{"subscriber-management": {"subscriber-profiles": {"subscriber-profile": [{"config": {"name": "other", "service-profile": "basic"}}]}},
	  "access": {"circuits": {"circuit": [{"config": {"id": "ac-1", "subscriber-profile": "other"}}]}}}`)
	if r.frame("ac-1").Trigger().SubscriberProfile != "other" {
		t.Fatal("rebinding did not reach the next punt")
	}
}

// Each stage names itself in its error so a refused subscriber is
// attributable from the log alone; the Authenticate stage is its
// provider's verdict under the circuit's profile (DH4-26), a circuit
// bound to no profile is refused before the provider is asked (rule
// 8a), and a refused attempt leaves no admission record behind.
func TestStageErrorsAreNamed(t *testing.T) {
	r := newRig(t)
	r.store.err = errors.New("journal full")
	r.auth.err = errors.New("no such user")
	f := r.frame("ac-1")
	key := f.Identify("02:00:00:00:00:01")
	if _, err := f.Admit(key, "02:00:00:00:00:01", Evidence{}, Credentials{}); err == nil || !strings.HasPrefix(err.Error(), "authenticate stage: no such user") {
		t.Fatalf("admit: %v", err)
	}
	if len(r.live(t, journalv1.Kind_KIND_ADMISSION)) != 0 {
		t.Fatal("a refused attempt kept its admission record")
	}
	if _, err := r.frame("ac-nosub").Admit("ac-nosub/x", "02:00:00:00:00:01", Evidence{}, Credentials{}); err == nil || !strings.Contains(err.Error(), "circuit ac-nosub has no subscriber-profile") {
		t.Fatalf("unbound circuit: %v", err)
	}
	r.auth.err = nil
	r.auth.res = AuthResult{Policy: "mac", ServiceProfile: "gold", IPv4Address: net.IPv4(10, 1, 1, 5), IPv4Pool: "vip"}
	adm, err := f.Admit(key, "02:00:00:00:00:01", Evidence{CircuitID: "c1", RemoteID: "r1", Hostname: "h"}, Credentials{})
	if err != nil || adm.SubscriberKey != key || adm.ClientMAC != "02:00:00:00:00:01" || adm.ServiceProfile != "gold" || adm.IPv4Pool != "vip" || !adm.IPv4Address.Equal(net.IPv4(10, 1, 1, 5)) {
		t.Fatalf("admission %+v %v", adm, err)
	}
	// The provider is asked with the frontend's protocol, the profile,
	// the arrival's tags, the protocol's evidence and the
	// Acct-Session-Id of the admission record (rfc2866 5.5: the
	// session id, a hyphen and 16 random hex digits), nothing of the UP.
	want := AuthRequest{SubscriberKey: key, AccessProtocol: "IPOE", Circuit: "ac-1", SubscriberProfile: "homes", ClientMAC: "02:00:00:00:00:01", OuterVlan: 100,
		Evidence: Evidence{CircuitID: "c1", RemoteID: "r1", Hostname: "h"}, AccountingSessionID: adm.AccountingSessionID}
	if !reflect.DeepEqual(r.auth.req, want) || !strings.HasPrefix(adm.AccountingSessionID, SessionID(key)+"-") || len(adm.AccountingSessionID) != len(SessionID(key))+17 {
		t.Fatalf("auth request %+v, want %+v", r.auth.req, want)
	}
	if rec := r.live(t, journalv1.Kind_KIND_ADMISSION)[key]; rec.GetAdmission().GetAccountingSessionId() != adm.AccountingSessionID {
		t.Fatalf("admission record carries %q", rec.GetAdmission().GetAccountingSessionId())
	}
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, noFill); err == nil || !strings.HasPrefix(err.Error(), "install stage: journal full") {
		t.Fatalf("commit: %v", err)
	}
	ran := false
	if err := f.Serialize(key, func() {
		ran = true
		if err := f.Terminate(key, userRequest); err == nil || !strings.HasPrefix(err.Error(), "terminate: ") {
			t.Fatalf("terminate: %v", err)
		}
	}); err != nil || !ran {
		t.Fatalf("serialized function did not run: %v", err)
	}
	// A trigger punt without a matched circuit cannot be installed
	// unless the admission names the circuit it was admitted on (a
	// relayed reply from the core side does, ADR 0039).
	bare := &Admission{SubscriberKey: adm.SubscriberKey, ClientMAC: adm.ClientMAC}
	if err := r.frame("").Commit(bare, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, noFill); err == nil || !strings.Contains(err.Error(), "no ac_id") {
		t.Fatalf("commit without circuit: %v", err)
	}
}

// $svlan$ and $cvlan$ come from the arrival in whichever shape the UP
// reported it: the composed arrival's tags outermost first, the legacy
// kinds' named fields, nothing from an arrival with no tags.
func TestArrivalTagsReachTheAuthenticator(t *testing.T) {
	r := newRig(t)
	cases := []struct {
		name         string
		ref          *cpriv1.CircuitRef
		outer, inner uint32
	}{
		{"composed", &cpriv1.CircuitRef{AcId: "ac-1", Arrival: &cpriv1.CircuitRef_Handover{Handover: &cpriv1.HandoverArrival{
			Parent: &cpriv1.HandoverArrival_Port{Port: "access0"}, Tags: []*cpriv1.ArrivalTag{{Vid: 100}, {Vid: 7}}}}}, 100, 7},
		{"composed single", &cpriv1.CircuitRef{AcId: "ac-1", Arrival: &cpriv1.CircuitRef_Handover{Handover: &cpriv1.HandoverArrival{
			Parent: &cpriv1.HandoverArrival_Port{Port: "access0"}, Tags: []*cpriv1.ArrivalTag{{Vid: 100}}}}}, 100, 0},
		{"vlan", &cpriv1.CircuitRef{AcId: "ac-1", Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0", OuterVlan: 100, InnerVlan: 7}}}, 100, 7},
		{"vxlan", &cpriv1.CircuitRef{AcId: "ac-1", Arrival: &cpriv1.CircuitRef_Vxlan{Vxlan: &cpriv1.VxlanArrival{Vni: 4, OuterVlan: 3, InnerVlan: 2}}}, 3, 2},
		{"none", &cpriv1.CircuitRef{AcId: "ac-1"}, 0, 0},
	}
	for _, tc := range cases {
		f := r.frameWith(tc.ref)
		if _, err := f.Admit("k", "02:00:00:00:00:01", Evidence{}, Credentials{}); err != nil {
			t.Fatal(err)
		}
		if r.auth.req.OuterVlan != tc.outer || r.auth.req.InnerVlan != tc.inner {
			t.Errorf("%s: tags %d/%d, want %d/%d", tc.name, r.auth.req.OuterVlan, r.auth.req.InnerVlan, tc.outer, tc.inner)
		}
		// Each case is its own attempt: an attempt in flight reuses
		// its answer (ADR 0040 point 2).
		f.Abandon("k")
	}
}

// RS-2 for the session: the attempt is an admission record from the
// Identify stage, at the stage it reached; the install writes the
// session context (identity, the profiles captured at admission, the
// timers, the protocol's arm) before the entity is applied and ends
// the admission; a renewal re-asserts the entity and leaves the
// context as admitted.
func TestAdmissionAndSessionContextAreJournaledInOrder(t *testing.T) {
	r := newRig(t)
	r.auth.res = AuthResult{Username: "u", Policy: "mac"}
	f := r.frame("ac-timed")
	key := f.Identify("02:00:00:00:00:01")
	adm, err := f.Admit(key, "02:00:00:00:00:01", Evidence{}, Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	if a := r.live(t, journalv1.Kind_KIND_ADMISSION)[key]; a == nil || a.GetAdmission().GetStage() != journalv1.AdmissionStage_ADMISSION_STAGE_AUTHENTICATED || !a.GetAdmission().GetStartedAt().AsTime().Equal(t0) {
		t.Fatalf("admission record %+v", a)
	}
	// The binding REQUEST admits again: the attempt keeps its first
	// instant.
	r.now = t0.Add(2 * time.Second)
	if adm, err = f.Admit(key, "02:00:00:00:00:01", Evidence{}, Credentials{}); err != nil {
		t.Fatal(err)
	}
	if a := r.live(t, journalv1.Kind_KIND_ADMISSION)[key]; !a.GetAdmission().GetStartedAt().AsTime().Equal(t0) {
		t.Fatalf("a later stage moved the start: %+v", a)
	}
	r.now = t0
	bind := Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true, NetworkInstance: "blue"}
	if err := f.Commit(adm, bind, func(sc *journalv1.SessionContext) {
		sc.AccessProtocol = "IPOE"
		sc.Evidence = &journalv1.SessionContext_Dhcpv4{Dhcpv4: &journalv1.Dhcpv4Evidence{Hostname: "h"}}
	}); err != nil {
		t.Fatal(err)
	}
	id := SessionID(key)
	sc := r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)[id].GetSessionContext()
	if sc.GetSubscriberKey() != key || sc.GetCircuit() != "ac-timed" || sc.GetMacAddress() != "02:00:00:00:00:01" || sc.GetUsername() != "u" ||
		sc.GetSubscriberProfile() != "timed" || sc.GetAaaPolicy() != "mac" || sc.GetServiceProfile() != "limited" || sc.GetAccessProtocol() != "IPOE" ||
		sc.GetDhcpv4().GetHostname() != "h" || !sc.GetEstablishedAt().AsTime().Equal(t0) || !sc.GetSessionTimeoutAt().AsTime().Equal(t0.Add(100*time.Second)) {
		t.Fatalf("session context %+v", sc)
	}
	if len(r.live(t, journalv1.Kind_KIND_ADMISSION)) != 0 {
		t.Fatal("the admission outlived the install")
	}
	sess := r.store.entities[0].GetIpoeSession()
	if sess.GetId() != id || sess.GetAcId() != "ac-timed" || sess.GetAddressing().GetIpv4Address() != "10.1.1.10" || sess.GetAddressing().GetVrfId() != "blue" {
		t.Fatalf("entity %+v", sess)
	}
	// The user's service profile wins over the profile's, and a
	// profile without a timeout leaves the session unlimited with the
	// idle timeout captured.
	r.auth.res = AuthResult{Username: "v", ServiceProfile: "basic"}
	g := r.frame("ac-1")
	adm2, _ := g.Admit(key1, "02:00:00:00:00:01", Evidence{}, Credentials{})
	if err := g.Commit(adm2, bind, noFill); err != nil {
		t.Fatal(err)
	}
	sc = r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)[SessionID(key1)].GetSessionContext()
	if sc.GetServiceProfile() != "basic" || sc.GetSessionTimeoutAt() != nil || sc.GetIdleTimeoutSeconds() != 600 {
		t.Fatalf("second context %+v", sc)
	}
	// A renewal: the same entity again, the context untouched.
	r.now = t0.Add(time.Minute)
	if err := g.Commit(adm2, bind, noFill); err != nil {
		t.Fatal(err)
	}
	sc = r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)[SessionID(key1)].GetSessionContext()
	if !sc.GetEstablishedAt().AsTime().Equal(t0) || len(r.store.entities) != 3 {
		t.Fatalf("renewal rewrote the context: %+v, %d entities", sc, len(r.store.entities))
	}
}

// DH4-25, RS-12: every ending is the one routine with the same steps:
// the admission withdrawn, the lease released, the context withdrawn,
// the entity deleted; a second ending of the same key is harmless.
func TestTerminateIsOneRoutine(t *testing.T) {
	r := newRig(t)
	f := r.frame("ac-1")
	adm, _ := f.Admit(key1, "02:00:00:00:00:01", Evidence{}, Credentials{})
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, noFill); err != nil {
		t.Fatal(err)
	}
	// An attempt in flight beside it.
	if _, err := r.frame("ac-1").Admit("ac-1/bb", "bb", Evidence{}, Credentials{}); err != nil {
		t.Fatal(err)
	}
	if err := r.p.Terminate(key1, userRequest); err != nil {
		t.Fatal(err)
	}
	if err := r.p.Terminate("ac-1/bb", userRequest); err != nil {
		t.Fatal(err)
	}
	if len(r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)) != 0 || len(r.live(t, journalv1.Kind_KIND_ADMISSION)) != 0 {
		t.Fatal("records survived the ending")
	}
	if len(r.alloc.released) != 2 || len(r.store.deletions) != 2 || r.store.deletions[0].GetEntityId() != SessionID(key1) || r.store.deletions[0].GetEntityType() != "ipoe_session" {
		t.Fatalf("released %v deletions %+v", r.alloc.released, r.store.deletions)
	}
	if err := r.p.Terminate(key1, userRequest); err != nil || len(r.alloc.released) != 3 {
		t.Fatalf("a second ending: %v", err)
	}
}

// The session timeout from the service profile ends the session on
// the timer, through the routine; a lease expiry does too, an offer
// that timed out ends nothing, and a store failure is logged without
// stopping the timer.
func TestTimersEndSessionsThroughTheRoutine(t *testing.T) {
	r := newRig(t)
	f := r.frame("ac-timed")
	adm, _ := f.Admit("ac-timed/aa", "aa", Evidence{}, Credentials{})
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, noFill); err != nil {
		t.Fatal(err)
	}
	if n := r.p.Tick(t0.Add(99 * time.Second)); n != 0 {
		t.Fatal("ended before the timeout")
	}
	if n := r.p.Tick(t0.Add(100 * time.Second)); n != 1 || len(r.store.deletions) != 1 || len(r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)) != 0 {
		t.Fatalf("session timeout: %d ended, %+v", n, r.store.deletions)
	}
	// An offer that timed out ends nothing but its attempt: the
	// admission record goes with it; a bound lease's expiry ends its
	// session.
	if _, err := r.frame("ac-1").Admit("ac-1/bb", "bb", Evidence{}, Credentials{}); err != nil {
		t.Fatal(err)
	}
	fa := r.frame("ac-1")
	adma, _ := fa.Admit("ac-1/aa", "aa", Evidence{}, Credentials{})
	if err := fa.Commit(adma, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, noFill); err != nil {
		t.Fatal(err)
	}
	r.alloc.expired = []Expired{
		{Key: "ac-1/aa", Arm: ArmIPv4, WasBound: true},
		{Key: "ac-1/bb", Arm: ArmIPv4},
	}
	if n := r.p.Tick(t0); n != 1 || len(r.store.deletions) != 2 || r.store.deletions[1].GetEntityId() != "sess-ac-1-aa" {
		t.Fatalf("lease expiry: %d ended, %+v", n, r.store.deletions)
	}
	if len(r.live(t, journalv1.Kind_KIND_ADMISSION)) != 0 {
		t.Fatal("a timed-out offer kept its admission record")
	}
	// A refused ending, from a lease expiry or a session timeout, is
	// logged and not counted; the timer goes on.
	g := r.frame("ac-timed")
	adm2, _ := g.Admit("ac-timed/cc", "cc", Evidence{}, Credentials{})
	if err := g.Commit(adm2, Binding{Address: net.IPv4(10, 1, 1, 12)}, noFill); err != nil {
		t.Fatal(err)
	}
	r.store.err = errors.New("journal full")
	if n := r.p.Tick(t0.Add(time.Hour)); n != 0 {
		t.Fatalf("counted a failed terminate: %d", n)
	}
	// Run ticks until the context ends.
	r.store.err = nil
	ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
	defer cancel()
	r.p.Run(ctx)
	if len(r.store.deletions) < 3 {
		t.Fatalf("timer did not run: %d deletions", len(r.store.deletions))
	}
}

// RS-12: the server's own deletions (a UP fault, a UP state loss)
// reach the pipeline over the bus and end the rest of each session
// through the routine; an id the pipeline does not hold, and a message
// that is not the event, are ignored.
func TestServerDropsConvergeOnTheRoutine(t *testing.T) {
	r := newRig(t)
	f := r.frame("ac-1")
	adm, _ := f.Admit(key1, "02:00:00:00:00:01", Evidence{}, Credentials{})
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, noFill); err != nil {
		t.Fatal(err)
	}
	r.p.OnSessionsDropped(bus.Event{Msg: &upv1.Apply{}})
	r.p.OnSessionsDropped(bus.Event{Topic: bus.TopicSessionsDropped, Msg: &eventsv1.SessionsDropped{Reason: "up state lost", EntityIds: []string{"sess-unknown", SessionID(key1)}}})
	if len(r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)) != 0 || len(r.alloc.released) != 1 || len(r.store.deletions) != 1 {
		t.Fatalf("drop not converged: released %v deletions %+v", r.alloc.released, r.store.deletions)
	}
	// A refused ending stays queued and the timer retries it until it
	// converges; a session ended by another path meanwhile leaves the
	// queue untouched.
	g := r.frame("ac-1")
	adm, _ = g.Admit(key1, "02:00:00:00:00:01", Evidence{}, Credentials{})
	g.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, noFill)
	h := r.frame("ac-1")
	adm2, _ := h.Admit("ac-1/bb", "bb", Evidence{}, Credentials{})
	h.Commit(adm2, Binding{Address: net.IPv4(10, 1, 1, 11)}, noFill)
	r.store.err = errors.New("journal full")
	r.p.OnSessionsDropped(bus.Event{Msg: &eventsv1.SessionsDropped{EntityIds: []string{SessionID(key1), SessionID("ac-1/bb")}}})
	if len(r.alloc.released) != 3 || len(r.p.drops) != 2 {
		t.Fatalf("a refused drop was not kept: released %v pending %d", r.alloc.released, len(r.p.drops))
	}
	r.store.err = nil
	if err := r.p.Terminate("ac-1/bb", userRequest); err != nil {
		t.Fatal(err)
	}
	r.p.Tick(t0)
	if len(r.p.drops) != 0 || len(r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)) != 0 {
		t.Fatalf("drops not converged on the timer: pending %d", len(r.p.drops))
	}
}

// RS-3, RS-12: a restart replays the two kinds: an admission found is
// withdrawn through the routine; a context whose entity the store holds
// is indexed with its timeout rearmed; one whose entity is missing (a
// crash between the record and the Apply, or a drop the ending never
// converged) is withdrawn; a context without its key is a replay
// error.
func TestRestoreWithdrawsInFlightAndOrphanedSessions(t *testing.T) {
	first := newRig(t)
	first.auth.res = AuthResult{Username: "u"}
	bind := Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}
	// aa: in flight at the crash. bb: installed. cc: context written,
	// Apply never reached the store. dd: like cc but its lease is gone.
	first.frame("ac-1").Admit("ac-1/aa", "aa", Evidence{}, Credentials{})
	f := first.frame("ac-timed")
	adm, _ := f.Admit("ac-timed/bb", "bb", Evidence{}, Credentials{})
	f.Commit(adm, bind, noFill)
	for _, k := range []string{"ac-1/cc", "ac-1/dd"} {
		g := first.frame("ac-1")
		a, _ := g.Admit(k, strings.TrimPrefix(k, "ac-1/"), Evidence{}, Credentials{})
		first.store.err = errors.New("crashed before the apply")
		g.Commit(a, bind, noFill)
		first.store.err = nil
	}

	second := rigOver(t, first.ds, first.j, first.redis.Addr())
	second.store.has = map[string]bool{SessionID("ac-timed/bb"): true}
	second.alloc.bound = map[string]Binding{"ac-1/cc": bind}
	sessions, withdrawn, err := second.p.Restore()
	if err != nil || sessions != 1 || withdrawn != 3 {
		t.Fatalf("restored %d withdrawn %d: %v", sessions, withdrawn, err)
	}
	live := second.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)
	if len(second.live(t, journalv1.Kind_KIND_ADMISSION)) != 0 || live[SessionID("ac-timed/bb")] == nil || len(live) != 1 {
		t.Fatalf("records after restore: %v", live)
	}
	if len(second.store.entities) != 0 || len(second.alloc.released) != 3 || len(second.store.deletions) != 3 {
		t.Fatalf("withdrawals: entities %d released %v deletions %+v", len(second.store.entities), second.alloc.released, second.store.deletions)
	}
	if n := second.p.Tick(t0.Add(100 * time.Second)); n != 1 {
		t.Fatalf("restored timeout not rearmed: %d", n)
	}
	// A withdrawal the store refuses during the replay is logged and
	// the rest of the replay goes on.
	g := second.frame("ac-1")
	g.Admit("ac-1/ee", "ee", Evidence{}, Credentials{})
	a2, _ := g.Admit("ac-1/ff", "ff", Evidence{}, Credentials{})
	g.Commit(a2, bind, noFill)
	third := rigOver(t, first.ds, first.j, first.redis.Addr())
	third.store.err = errors.New("journal full")
	if _, withdrawn, err := third.p.Restore(); err != nil || withdrawn != 0 {
		t.Fatalf("restore with a refusing store: withdrawn %d, %v", withdrawn, err)
	}
	// A context this build cannot place is a replay error.
	bad := &journalv1.Record{Kind: journalv1.Kind_KIND_SESSION_CONTEXT, Key: "sess-x", Body: &journalv1.Record_SessionContext{SessionContext: &journalv1.SessionContext{Circuit: "ac-1"}}}
	if _, err := first.j.Append(bad); err != nil {
		t.Fatal(err)
	}
	if _, _, err := rigOver(t, first.ds, first.j, first.redis.Addr()).p.Restore(); err == nil || !strings.Contains(err.Error(), "no subscriber key") {
		t.Fatalf("corrupt context: %v", err)
	}
}

// RS-5: the key is held across the shard; with Redis away nothing
// runs under a key, the frame is refused with the reason, and an
// ending is refused too, while a replay (before the first punt) needs
// no lock.
func TestRedisAwayRefusesWorkUnderAKey(t *testing.T) {
	r := newRig(t)
	f := r.frame("ac-1")
	adm, _ := f.Admit(key1, "02:00:00:00:00:01", Evidence{}, Credentials{})
	f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, noFill)
	addr := r.redis.Addr()
	r.redisAway()
	ran := false
	if err := f.Serialize(key1, func() { ran = true }); err == nil || ran || !strings.HasPrefix(err.Error(), "lock "+key1) {
		t.Fatalf("serialize without redis: %v ran=%v", err, ran)
	}
	if err := r.p.Terminate(key1, userRequest); err == nil || !strings.HasPrefix(err.Error(), "terminate: lock") {
		t.Fatalf("terminate without redis: %v", err)
	}
	r.alloc.expired = []Expired{{Key: key1, Arm: ArmIPv4, WasBound: true}}
	if n := r.p.Tick(t0.Add(time.Hour)); n != 0 || len(r.store.deletions) != 0 {
		t.Fatal("an ending ran without the lock")
	}
	if _, _, err := rigOver(t, r.ds, r.j, addr).p.Restore(); err != nil {
		t.Fatalf("restore needed redis: %v", err)
	}
}

// failingJournal refuses what it is asked to write.
type failingJournal struct{ err error }

func (f failingJournal) Append(*journalv1.Record) (uint64, error)      { return 0, f.err }
func (f failingJournal) Delete(journalv1.Kind, string) (uint64, error) { return 0, f.err }
func (f failingJournal) Replay(journalv1.Kind, func(*journalv1.Record) error) error {
	return f.err
}
func (f failingJournal) GetMeta(string) ([]byte, bool, error) { return nil, false, f.err }
func (f failingJournal) SetMeta(string, []byte) error         { return f.err }

// RS-2: a record the journal refuses stops the stage that needed it,
// with the stage named; a refused withdrawal is logged; a failed
// replay is the restore's error.
func TestJournalRefusalsStopTheStage(t *testing.T) {
	r := newRig(t)
	r.p.j = failingJournal{errors.New("disk full")}
	f := r.frame("ac-1")
	if _, err := f.Admit(key1, "02:00:00:00:00:01", Evidence{}, Credentials{}); err == nil || !strings.HasPrefix(err.Error(), "identify stage: admission record: disk full") {
		t.Fatalf("admit: %v", err)
	}
	r.p.j = r.j
	adm, err := f.Admit(key1, "02:00:00:00:00:01", Evidence{}, Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	r.p.j = failingJournal{errors.New("disk full")}
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, noFill); err == nil || !strings.HasPrefix(err.Error(), "install stage: session context record") {
		t.Fatalf("commit: %v", err)
	}
	if len(r.store.entities) != 0 || f.Installed(key1) {
		t.Fatal("entity applied without its context")
	}
	if err := r.p.Terminate(key1, userRequest); err != nil || len(r.alloc.released) != 1 {
		t.Fatalf("terminate with a refused deletion: %v", err)
	}
	if _, _, err := r.p.Restore(); err == nil {
		t.Fatal("failed replay not reported")
	}
	// An installed session whose context deletion the journal refuses
	// still ends: the refusal is logged, the entity goes.
	r.p.j = r.j
	adm, _ = f.Admit(key1, "02:00:00:00:00:01", Evidence{}, Credentials{})
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, noFill); err != nil {
		t.Fatal(err)
	}
	r.p.j = failingJournal{errors.New("disk full")}
	if err := r.p.Terminate(key1, userRequest); err != nil || len(r.store.deletions) != 2 {
		t.Fatalf("terminate with a refused context deletion: %v, %d deletions", err, len(r.store.deletions))
	}
	// The second write of the attempt (the authenticated stage) can
	// fail too, after the provider accepted.
	r.p.j = &halfJournal{Journal: r.j, failAfter: 1}
	if _, err := r.frame("ac-1").Admit("ac-1/zz", "zz", Evidence{}, Credentials{}); err == nil || !strings.HasPrefix(err.Error(), "authenticate stage: admission record") {
		t.Fatalf("second admission write: %v", err)
	}
}

// halfJournal is a journal that refuses appends after a count.
type halfJournal struct {
	*journal.Journal
	failAfter, seen int
}

func (h *halfJournal) Append(rec *journalv1.Record) (uint64, error) {
	h.seen++
	if h.seen > h.failAfter {
		return 0, errors.New("disk full")
	}
	return h.Journal.Append(rec)
}

// Send toward a circuit placed on no user plane is refused by name: a
// relayed reply for a circuit the operator removed meanwhile.
func TestSendRefusesACircuitPlacedNowhere(t *testing.T) {
	r := newRig(t)
	err := r.frame("").Send(&cpriv1.CircuitRef{AcId: "ac-nowhere"}, "02:00:00:00:00:07", []byte{0x45})
	if err == nil || !strings.Contains(err.Error(), "placed on no user plane") {
		t.Fatalf("send: %v", err)
	}
}

// counted is the core's counters and discards in one map, the shape
// the assertions read: a leaf by its schema name, a discard by its
// reason (the two never collide: leaves are hyphenated names).
func (p *Pipeline) counted() map[string]uint64 {
	counts, discards := p.snapshot()
	for k, n := range discards {
		counts[k] = n
	}
	return counts
}
