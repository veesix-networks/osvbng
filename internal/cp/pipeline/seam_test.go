// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"errors"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	eventsv1 "github.com/veesix-networks/osvbng/gen/events/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
)

// pppoeFrontend is a second frontend on the rig: another access
// protocol with its own entity kind, registered after construction
// as the real one is (it needs the core as its Core).
type pppoeFrontend struct {
	captureFrontend
	entities int
}

func (p *pppoeFrontend) Protocols() []cpriv1.Protocol {
	return []cpriv1.Protocol{cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY, cpriv1.Protocol_PROTOCOL_PPPOE_SESSION}
}
func (p *pppoeFrontend) AccessProtocol() string { return "PPPOE" }
func (p *pppoeFrontend) Entity(sc *journalv1.SessionContext, common EntityCommon) *upv1.Entity {
	p.entities++
	return &upv1.Entity{Kind: &upv1.Entity_PppoeSession{PppoeSession: &upv1.PppoeSession{
		Id: common.ID, AcId: common.Circuit, ClientMac: common.ClientMAC, Addressing: common.Addressing,
		PppoeSessionId: sc.GetPppoe().GetSessionId(),
		LcpEchoOffload: &upv1.LcpEchoOffload{Enabled: true, TxMagic: sc.GetPppoe().GetLocalMagic(), RxMagic: sc.GetPppoe().GetPeerMagic()}}}}
}

// The rig's PPP link carries the record's MRU, as the real frontend's
// does (ADR 0043 point 4).
func (p *pppoeFrontend) LinkMTU(sc *journalv1.SessionContext) uint32 {
	return sc.GetPppoe().GetPeerMru()
}

// The rig's PPP link stands without an address, as the real one does.
func (p *pppoeFrontend) LinkHeld(*journalv1.SessionContext) bool { return true }

func pppoeFill(sc *journalv1.SessionContext) {
	sc.AccessProtocol = "PPPOE"
	sc.Evidence = &journalv1.SessionContext_Pppoe{Pppoe: &journalv1.PppoeEvidence{SessionId: 77, LocalMagic: 7, PeerMagic: 9, PeerMru: 1492}}
}

// A rig with a group over access2 (up1 active, up2 backup) and a
// circuit on it, beside the single-UP circuits of document.
const groupDocument = `{
  "user-planes": {"user-plane": [
    {"config": {"name": "up1"}, "ports": {"port": [{"config": {"name": "access0"}}, {"config": {"name": "access2"}}]}},
    {"config": {"name": "up2"}, "ports": {"port": [{"config": {"name": "access2"}}]}}
  ]},
  "access": {
    "circuits": {"circuit": [{"config": {"id": "ac-g", "punt-protocol": ["PPPOE_DISCOVERY"], "subscriber-profile": "homes"}, "handover": {"config": {"parent-type": "PORT", "port": "access2"}}}]},
    "resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "virtual-mac": "02:00:5e:00:01:01", "active-member": "up1"},
      "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access2"]}}, {"config": {"user-plane": "up2", "logical-port": ["access2"]}}]}}]}
  }
}`

func pppoeRig(t *testing.T) (*rig, *pppoeFrontend) {
	t.Helper()
	r := newRig(t)
	commit(t, r.ds, groupDocument)
	fe := &pppoeFrontend{}
	r.p.Register(fe)
	return r, fe
}

// ADR 0032 point 1, PP-1, PP-88: the install stage builds no entity of
// its own: the frontend the record's access protocol names wraps the
// common fields (the id, the circuit, the MAC, the addressing from the
// binding) in its kind, at the first install and again at a renewal;
// a record naming a protocol no frontend serves is refused at Commit
// and at Restore; the deletion names the frontend's kind.
func TestInstallUsesTheFrontendsEntity(t *testing.T) {
	r, fe := pppoeRig(t)
	r.p.HandlePunt("up-1", &cpriv1.UpFrame{Circuit: &cpriv1.CircuitRef{AcId: "ac-1"}, Protocol: cpriv1.Protocol_PROTOCOL_PPPOE_SESSION})
	f := fe.fctx
	if f == nil || f.Trigger().Protocol != cpriv1.Protocol_PROTOCOL_PPPOE_SESSION {
		t.Fatalf("pppoe punt did not reach its frontend: %+v", f)
	}
	adm, err := f.Admit(key1, "02:00:00:00:00:01", Evidence{PeerID: "alice"}, Credentials{Protocol: "PAP", Password: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	if r.auth.req.Evidence.PeerID != "alice" || r.auth.req.Credentials.Password != "secret" {
		t.Fatalf("credentials did not reach the provider: %+v", r.auth.req)
	}
	bind := Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true, NetworkInstance: "blue"}
	if err := f.Commit(adm, bind, pppoeFill); err != nil {
		t.Fatal(err)
	}
	if err := f.Commit(adm, bind, pppoeFill); err != nil {
		t.Fatal(err)
	}
	// Two installs, the session's kind for its deletion, and once for
	// the frontend, the kind Place counts a member's limit by.
	if fe.entities != 4 || len(r.store.entities) != 2 {
		t.Fatalf("entity built %d times, applied %d", fe.entities, len(r.store.entities))
	}
	sess := r.store.entities[1].GetPppoeSession()
	if sess.GetId() != SessionID(key1) || sess.GetAcId() != "ac-1" || sess.GetPppoeSessionId() != 77 || sess.GetAddressing().GetVrfId() != "blue" || sess.GetLcpEchoOffload().GetTxMagic() != 7 {
		t.Fatalf("entity %+v", sess)
	}
	sc, ok := f.Context(key1)
	if !ok || sc.GetPppoe().GetSessionId() != 77 || sc.GetAccessProtocol() != "PPPOE" {
		t.Fatalf("context %+v %v", sc, ok)
	}
	if _, ok := f.Context("ac-1/nobody"); ok {
		t.Fatal("context for no session")
	}
	if err := r.p.Terminate(key1, userRequest); err != nil {
		t.Fatal(err)
	}
	if d := r.store.deletions[0]; d.GetEntityType() != "pppoe_session" || d.GetEntityId() != SessionID(key1) {
		t.Fatalf("deletion %+v", d)
	}
	// An attempt abandoned leaves no record. No frontend for the
	// protocol: refused at Commit; a key with no record withdraws every
	// registered kind.
	f.Admit("ac-1/zz", "zz", Evidence{}, Credentials{})
	f.Abandon("ac-1/zz")
	if len(r.live(t, journalv1.Kind_KIND_ADMISSION)) != 0 {
		t.Fatal("an abandoned attempt kept its record")
	}
	adm2, _ := f.Admit("ac-1/bb", "bb", Evidence{}, Credentials{})
	if err := f.Commit(adm2, bind, func(sc *journalv1.SessionContext) { sc.AccessProtocol = "L2TP" }); err == nil || !strings.Contains(err.Error(), "no frontend for access protocol") {
		t.Fatalf("commit without a frontend: %v", err)
	}
	r.store.deletions = nil
	if err := r.p.Terminate("ac-1/bb", userRequest); err != nil || len(r.store.deletions) != 2 || r.store.deletions[0].GetEntityType() != "ipoe_session" || r.store.deletions[1].GetEntityType() != "pppoe_session" {
		t.Fatalf("deletions without a record: %+v %v", r.store.deletions, err)
	}
	// A record no frontend serves fails the restore.
	bad := &journalv1.Record{Kind: journalv1.Kind_KIND_SESSION_CONTEXT, Key: "sess-x", Body: &journalv1.Record_SessionContext{SessionContext: &journalv1.SessionContext{SubscriberKey: "k", AccessProtocol: "L2TP"}}}
	if _, err := r.j.Append(bad); err != nil {
		t.Fatal(err)
	}
	if _, _, err := rigOver(t, r.ds, r.j, r.redis.Addr()).p.Restore(); err == nil || !strings.Contains(err.Error(), "no frontend for access protocol") {
		t.Fatalf("restore with an unserved record: %v", err)
	}
}

// ADR 0032 point 2, PP-88: Ending is called exactly once per ending,
// after the journal holds the deletions, on every path: the frame,
// the timer, the server's drop, Restore's withdrawal; never for a key
// that had no session on record, and not when the store refused the
// deletion.
func TestEndingIsCalledOncePerEndingAfterTheDeletions(t *testing.T) {
	r := newRig(t)
	install := func(key string) *FrameContext {
		f := r.frame("ac-timed")
		adm, _ := f.Admit(key, key[len(key)-2:], Evidence{}, Credentials{})
		if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, noFill); err != nil {
			t.Fatal(err)
		}
		return f
	}
	f := install("ac-timed/aa")
	r.store.has = map[string]bool{}
	if err := f.Terminate("ac-timed/aa", userRequest); err != nil {
		t.Fatal(err)
	}
	if len(r.fe.endings) != 1 || r.fe.endings[0] != (ending{"ac-timed/aa", userRequest}) {
		t.Fatalf("endings %+v", r.fe.endings)
	}
	if r.store.has[SessionID("ac-timed/aa")] || len(r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)) != 0 {
		t.Fatal("ending before the deletions")
	}
	if err := r.p.Terminate("ac-timed/aa", userRequest); err != nil || len(r.fe.endings) != 1 {
		t.Fatalf("a second ending: %v %+v", err, r.fe.endings)
	}
	install("ac-timed/bb")
	r.p.Tick(t0.Add(100 * time.Second))
	install("ac-timed/cc")
	r.p.OnSessionsDropped(bus.Event{Msg: &eventsv1.SessionsDropped{Reason: "up state lost", EntityIds: []string{SessionID("ac-timed/cc")}}})
	install("ac-timed/dd")
	r.store.err = errors.New("journal full")
	r.p.Terminate("ac-timed/dd", userRequest)
	r.store.err = nil
	want := []ending{{"ac-timed/aa", userRequest}, {"ac-timed/bb", sessionTimeout}, {"ac-timed/cc", lostService}}
	if !reflect.DeepEqual(r.fe.endings, want) {
		t.Fatalf("endings %+v, want %+v", r.fe.endings, want)
	}
	// Restore's withdrawal of a context without its entity.
	install("ac-timed/ee")
	second := rigOver(t, r.ds, r.j, r.redis.Addr())
	if _, withdrawn, err := second.p.Restore(); err != nil || withdrawn != 1 {
		t.Fatalf("restore: withdrawn %d %v", withdrawn, err)
	}
	if !reflect.DeepEqual(second.fe.endings, []ending{{"ac-timed/ee", lostService}}) {
		t.Fatalf("restore endings %+v", second.fe.endings)
	}
}

// ADR 0032 point 3, rfc2866 5.10, RAD-50: one cause rides every
// ending, by trigger: a RELEASE or a PADT is User Request, a lease
// expiry Lost Carrier, the session timeout Session Timeout, the
// server's drop and a restart's withdrawal Lost Service, a DECLINE
// User Error; the enum carries the section's values.
func TestTerminateCauseRidesEveryEnding(t *testing.T) {
	values := map[journalv1.TerminateCause]int32{
		journalv1.TerminateCause_TERMINATE_CAUSE_USER_REQUEST: 1, journalv1.TerminateCause_TERMINATE_CAUSE_LOST_CARRIER: 2,
		journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE: 3, journalv1.TerminateCause_TERMINATE_CAUSE_IDLE_TIMEOUT: 4,
		journalv1.TerminateCause_TERMINATE_CAUSE_SESSION_TIMEOUT: 5, journalv1.TerminateCause_TERMINATE_CAUSE_ADMIN_RESET: 6,
		journalv1.TerminateCause_TERMINATE_CAUSE_NAS_REQUEST: 10, journalv1.TerminateCause_TERMINATE_CAUSE_USER_ERROR: 17,
	}
	for c, v := range values {
		if int32(c) != v {
			t.Errorf("%s is %d, want %d", c, c, v)
		}
	}
	r := newRig(t)
	f := r.frame("ac-1")
	adm, _ := f.Admit(key1, "02:00:00:00:00:01", Evidence{}, Credentials{})
	f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, noFill)
	r.alloc.expired = []Expired{{Key: key1, Arm: ArmIPv4, WasBound: true}}
	r.p.Tick(t0)
	if !reflect.DeepEqual(r.fe.endings, []ending{{key1, lostCarrier}}) {
		t.Fatalf("lease expiry endings %+v", r.fe.endings)
	}
	r.alloc.expired = nil
	adm, _ = f.Admit(key1, "02:00:00:00:00:01", Evidence{}, Credentials{})
	f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, noFill)
	f.Terminate(key1, journalv1.TerminateCause_TERMINATE_CAUSE_USER_ERROR)
	if r.fe.endings[1].cause != journalv1.TerminateCause_TERMINATE_CAUSE_USER_ERROR {
		t.Fatalf("endings %+v", r.fe.endings)
	}
}

// ADR 0032 point 4, PP-88: a KEEPALIVE_TIMEOUT the active member
// reports ends the session through the one routine with Lost Carrier
// under the key's lock; an event for a session not on record (unknown,
// or a repeat for one already ended), another event type, a message
// that is not an event, and a refused ending are counted and dropped.
func TestKeepaliveTimeoutEndsTheSessionThroughTheRoutine(t *testing.T) {
	r, fe := pppoeRig(t)
	f := r.frame("ac-1")
	adm, _ := f.Admit(key1, "02:00:00:00:00:01", Evidence{}, Credentials{})
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, pppoeFill); err != nil {
		t.Fatal(err)
	}
	// The circuit's one holder is up1 (the frame's "up-1" is the CPRi
	// client's name, which placement does not know).
	id := SessionID(key1)
	r.p.OnSessionEvent(bus.Event{Key: "up1", Msg: &upv1.Apply{}})
	r.p.OnSessionEvent(bus.Event{Key: "up1", Msg: &upv1.SessionEvent{SessionId: id, Type: upv1.SessionEvent_TYPE_QUOTA_EXHAUSTED}})
	r.p.OnSessionEvent(bus.Event{Key: "up1", Msg: &upv1.SessionEvent{SessionId: "sess-unknown", Type: upv1.SessionEvent_TYPE_KEEPALIVE_TIMEOUT}})
	if len(fe.endings) != 0 {
		t.Fatalf("endings %+v", fe.endings)
	}
	r.p.OnSessionEvent(bus.Event{Key: "up1", Msg: &upv1.SessionEvent{SessionId: id, Type: upv1.SessionEvent_TYPE_KEEPALIVE_TIMEOUT, Detail: "3 missed"}})
	if !reflect.DeepEqual(fe.endings, []ending{{key1, lostCarrier}}) || len(r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)) != 0 {
		t.Fatalf("endings %+v", fe.endings)
	}
	r.p.OnSessionEvent(bus.Event{Key: "up1", Msg: &upv1.SessionEvent{SessionId: id, Type: upv1.SessionEvent_TYPE_KEEPALIVE_TIMEOUT}})
	n := r.p.counted()
	if n["keepalive-timeouts"] != 1 || n["keepalive timeout for a session not on record"] != 2 || n["session event ignored: TYPE_QUOTA_EXHAUSTED"] != 1 {
		t.Fatalf("counters %v", n)
	}
	// Redis away: the ending is refused and counted, the UP repeats.
	adm, _ = f.Admit(key1, "02:00:00:00:00:01", Evidence{}, Credentials{})
	f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, pppoeFill)
	r.redisAway()
	r.p.OnSessionEvent(bus.Event{Key: "up1", Msg: &upv1.SessionEvent{SessionId: id, Type: upv1.SessionEvent_TYPE_KEEPALIVE_TIMEOUT}})
	if r.p.counted()["keepalive timeout refused"] != 1 || len(fe.endings) != 1 {
		t.Fatalf("refused ending: %v %+v", r.p.counted(), fe.endings)
	}
}

// ADR 0147 (#1023): a session entity its forwarding member will not
// take ends the session through the routine with Lost Service, and the
// record goes, so the address is free. A backup's rejection ends
// nothing, nor does one for an id that is no session on record or a
// message of another kind; an ending Redis refuses is counted and left
// to the user plane's repeat.
func TestASessionItsForwardingMemberRejectsEnds(t *testing.T) {
	r, fe := pppoeRig(t)
	r.p.HandlePunt("up1", &cpriv1.UpFrame{Circuit: &cpriv1.CircuitRef{AcId: "ac-g"}, Protocol: cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY})
	f := fe.fctx
	adm, _ := f.Admit("ac-g/aa", "aa", Evidence{}, Credentials{})
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, pppoeFill); err != nil {
		t.Fatal(err)
	}
	id := SessionID("ac-g/aa")
	rejected := func(up, id string) {
		r.p.OnSessionRejected(bus.Event{Key: up, Msg: &upv1.EntityStatus{EntityType: "pppoe_session", EntityId: id,
			Result: upv1.ApplyResult_APPLY_RESULT_REJECTED, Detail: "pppoe_session " + id + ": VPPApiError: Invalid value (-7)"}})
	}
	r.p.OnSessionRejected(bus.Event{Key: "up1", Msg: &upv1.Apply{}})
	rejected("up2", id)
	rejected("up1", "sess-unknown")
	if n := r.p.counted(); len(fe.endings) != 0 || n["rejection from a non-active member"] != 1 || n["rejection for a session not on record"] != 1 {
		t.Fatalf("endings %+v, counters %v", fe.endings, n)
	}
	rejected("up1", id)
	if !reflect.DeepEqual(fe.endings, []ending{{"ac-g/aa", lostService}}) || len(r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)) != 0 {
		t.Fatalf("endings %+v", fe.endings)
	}
	// The user plane repeats until the deletion reaches it: nothing more.
	rejected("up1", id)
	if len(fe.endings) != 1 {
		t.Fatalf("a repeated rejection ended twice: %+v", fe.endings)
	}
	adm, _ = f.Admit("ac-g/aa", "aa", Evidence{}, Credentials{})
	f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, pppoeFill)
	r.redisAway()
	rejected("up1", id)
	if r.p.counted()["rejection refused"] != 1 || len(fe.endings) != 1 {
		t.Fatalf("refused ending: %v %+v", r.p.counted(), fe.endings)
	}
}

// ADR 0032 point 4 and 5, R-108, rule 10: an event from a member
// placement does not name as the circuit's active is dropped and
// counted (a backup never generates); the frame context names every
// member of the circuit's group and the capabilities each advertised;
// the goodbye injected by circuit goes to the active member, to the
// one holder of an ungrouped circuit, and nowhere for a circuit placed
// on no user plane.
func TestSessionEventsFromNonActiveMembersAreDropped(t *testing.T) {
	r, fe := pppoeRig(t)
	r.store.caps = map[string]*upv1.Capabilities{"up1": {LcpEchoOffload: true}}
	r.p.HandlePunt("up1", &cpriv1.UpFrame{Circuit: &cpriv1.CircuitRef{AcId: "ac-g"}, Protocol: cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY})
	f := fe.fctx
	if m := f.Members(); !reflect.DeepEqual(m, []string{"up1", "up2"}) {
		t.Fatalf("members %v", m)
	}
	if caps, ok := f.Capabilities("up1"); !ok || !caps.GetLcpEchoOffload() {
		t.Fatalf("up1 capabilities %v %v", caps, ok)
	}
	if caps, ok := f.Capabilities("up2"); !ok || caps.GetLcpEchoOffload() {
		t.Fatalf("up2 capabilities %v %v", caps, ok)
	}
	r.store.away = "up2"
	if _, ok := f.Capabilities("up2"); ok {
		t.Fatal("capabilities of an unassociated member")
	}
	r.store.away = ""
	if m := r.frame("ac-1").Members(); !reflect.DeepEqual(m, []string{"up1"}) {
		t.Fatalf("ungrouped members %v", m)
	}
	adm, _ := f.Admit("ac-g/aa", "aa", Evidence{}, Credentials{})
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, pppoeFill); err != nil {
		t.Fatal(err)
	}
	id := SessionID("ac-g/aa")
	r.p.OnSessionEvent(bus.Event{Key: "up2", Msg: &upv1.SessionEvent{SessionId: id, Type: upv1.SessionEvent_TYPE_KEEPALIVE_TIMEOUT}})
	if len(fe.endings) != 0 || r.p.counted()["keepalive timeout from a non-active member"] != 1 {
		t.Fatalf("backup's event acted on: %+v %v", fe.endings, r.p.counted())
	}
	r.p.OnSessionEvent(bus.Event{Key: "up1", Msg: &upv1.SessionEvent{SessionId: id, Type: upv1.SessionEvent_TYPE_KEEPALIVE_TIMEOUT}})
	if len(fe.endings) != 1 {
		t.Fatalf("active's event dropped: %+v", fe.endings)
	}
	// An ungrouped circuit's holder is its active member; a UP that
	// holds nothing of the circuit is not.
	g := r.frame("ac-1")
	adm, _ = g.Admit(key1, "02:00:00:00:00:01", Evidence{}, Credentials{})
	g.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, pppoeFill)
	r.p.OnSessionEvent(bus.Event{Key: "up2", Msg: &upv1.SessionEvent{SessionId: SessionID(key1), Type: upv1.SessionEvent_TYPE_KEEPALIVE_TIMEOUT}})
	r.p.OnSessionEvent(bus.Event{Key: "up1", Msg: &upv1.SessionEvent{SessionId: SessionID(key1), Type: upv1.SessionEvent_TYPE_KEEPALIVE_TIMEOUT}})
	if len(fe.endings) != 2 || r.p.counted()["keepalive timeout from a non-active member"] != 2 {
		t.Fatalf("ungrouped: %+v %v", fe.endings, r.p.counted())
	}
	// Inject by circuit.
	inj := &recordingInjector{}
	r.p.injector = inj
	// A circuit in one group names no group on the frame (the port's
	// one group is what an empty srg_id means, contract v0.14), whether
	// the caller knows the group or not.
	if err := r.p.Inject(Line{Circuit: "ac-g"}, "srg-1", "aa", cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY, []byte{1}); err != nil || inj.ups[0] != "up1" || inj.frames[0].GetCircuit().GetAcId() != "ac-g" || inj.frames[0].GetProtocol() != cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY || inj.frames[0].GetSrgId() != "" {
		t.Fatalf("inject to the group: %v %+v", err, inj)
	}
	if err := r.p.Inject(Line{Circuit: "ac-1"}, "", "bb", cpriv1.Protocol_PROTOCOL_PPPOE_SESSION, []byte{1}); err != nil || inj.ups[1] != "up1" {
		t.Fatalf("inject to the holder: %v %+v", err, inj)
	}
	if err := r.p.Inject(Line{Circuit: "ac-none"}, "", "cc", cpriv1.Protocol_PROTOCOL_PPPOE_SESSION, []byte{1}); err == nil || !strings.Contains(err.Error(), "placed on no user plane") {
		t.Fatalf("inject to nowhere: %v", err)
	}
	// ReplyAs names the payload's protocol; Reply the frame's.
	f.Reply([]byte{2}, "aa")
	f.ReplyAs(cpriv1.Protocol_PROTOCOL_PPPOE_SESSION, []byte{3}, "aa")
	if inj.frames[2].GetProtocol() != cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY || inj.frames[3].GetProtocol() != cpriv1.Protocol_PROTOCOL_PPPOE_SESSION {
		t.Fatalf("reply protocols %+v", inj.frames[2:])
	}
}

type recordingInjector struct {
	ups    []string
	frames []*cpriv1.CpFrame
}

func (r *recordingInjector) Inject(up string, frame *cpriv1.CpFrame) error {
	r.ups = append(r.ups, up)
	r.frames = append(r.frames, frame)
	return nil
}

const (
	lostCarrier    = journalv1.TerminateCause_TERMINATE_CAUSE_LOST_CARRIER
	lostService    = journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE
	sessionTimeout = journalv1.TerminateCause_TERMINATE_CAUSE_SESSION_TIMEOUT
)

// ADR 0040's amendment of 2026-12-06 (rfc1661 3.7; PP-117): a session
// whose frontend holds it by its link does not end with its last
// lease. Narrowed to nothing bound it is re-asserted with no address,
// its DHCPv6 evidence cleared with the binding, nothing is deleted and
// its frontend hears no ending; the same binding ends an IPoE session
// (TestReinstallNarrowsOrEnds). The evidence goes as soon as the
// binding holds neither an IA_NA nor an IA_PD, with IPv4 still bound.
func TestALinkHeldSessionNarrowsToNothingAndStays(t *testing.T) {
	r, fe := pppoeRig(t)
	r.p.HandlePunt("up-1", &cpriv1.UpFrame{Circuit: &cpriv1.CircuitRef{AcId: "ac-1"}, Protocol: cpriv1.Protocol_PROTOCOL_PPPOE_SESSION})
	f := fe.fctx
	adm, err := f.Admit(key1, "02:00:00:00:00:01", Evidence{PeerID: "alice"}, Credentials{Protocol: "PAP", Password: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	na := &Lease6{Address: net.ParseIP("2001:db8:1::10"), Bound: true}
	bound := Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true, NA: na}
	if err := f.Commit(adm, bound, func(sc *journalv1.SessionContext) {
		pppoeFill(sc)
		sc.Dhcpv6 = &journalv1.Dhcpv6Evidence{Duid: "0003", IaidNa: 5}
	}); err != nil {
		t.Fatal(err)
	}
	if sc, _ := f.Context(key1); sc.GetDhcpv6().GetIaidNa() != 5 || sc.GetIpv6Address() == "" {
		t.Fatalf("context %+v", sc)
	}

	// The IA_NA goes and IPv4 stays: the evidence goes with the arm.
	r.alloc.bound[key1] = Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}
	if ended, err := f.Reinstall(key1, userRequest); err != nil || ended {
		t.Fatalf("narrow to ipv4: %v %v", ended, err)
	}
	if sc, _ := f.Context(key1); sc.GetDhcpv6() != nil || sc.GetIpv6Address() != "" || sc.GetIpv4Address() == "" {
		t.Fatalf("context after the ia_na left %+v", sc)
	}
	if rec := r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)[SessionID(key1)].GetSessionContext(); rec.GetDhcpv6() != nil {
		t.Fatalf("the record kept the evidence of an arm that left: %+v", rec.GetDhcpv6())
	}

	// Nothing bound, then nothing held at all: the link stays.
	for _, left := range []*Binding{{NA: &Lease6{Address: net.ParseIP("2001:db8:1::10")}}, nil} {
		if left == nil {
			delete(r.alloc.bound, key1)
		} else {
			r.alloc.bound[key1] = *left
		}
		ended, err := f.Reinstall(key1, userRequest)
		if err != nil || ended || len(r.store.deletions) != 0 || len(fe.endings) != 0 {
			t.Fatalf("narrow to nothing: ended %v, %v, %d deletions, endings %+v", ended, err, len(r.store.deletions), fe.endings)
		}
		a := r.store.entities[len(r.store.entities)-1].GetPppoeSession().GetAddressing()
		if a.GetIpv4Address() != "" || a.GetIpv6Address() != "" {
			t.Fatalf("entity of a link with nothing bound %+v", a)
		}
		if sc, ok := f.Context(key1); !ok || sc.GetIpv4Address() != "" {
			t.Fatalf("context of a link with nothing bound %+v %v", sc, ok)
		}
	}
	// The lease timer's path is the same routine under the key's lock.
	if ended, err := r.p.Narrow(key1, journalv1.TerminateCause_TERMINATE_CAUSE_LOST_CARRIER); err != nil || ended {
		t.Fatalf("narrow from the timer: %v %v", ended, err)
	}
	// A CoA reaches the link with nothing bound: it is a session like
	// any other, and its change is not dropped for want of a lease.
	sc, _ := f.Context(key1)
	got, err := r.p.Change(Match{UserName: sc.GetUsername(), Policies: []string{sc.GetAaaPolicy()}}, Change{IdleTimeout: u32(30)})
	if err != nil || got.Changed != 1 {
		t.Fatalf("change of a link with nothing bound: %+v %v", got, err)
	}
	if sc, _ := f.Context(key1); sc.GetIdleTimeoutSeconds() != 30 {
		t.Fatalf("context after the change %+v", sc)
	}
	// LCP ends it: the one routine, as ever.
	if err := r.p.Terminate(key1, userRequest); err != nil || len(r.store.deletions) != 1 || len(fe.endings) != 1 {
		t.Fatalf("terminate %v, %d deletions, endings %+v", err, len(r.store.deletions), fe.endings)
	}
}
