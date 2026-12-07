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

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// The seam's two new frontends (ADR 0071 point 7). Neither test below
// can pass by naming a tunnelling protocol in the core: the provider
// is registered under a tunnel type that is not 3, and the circuit of
// the second frontend has a handover parent only this package's test
// module declares.

// handoffType is a Tunnel-Type no provider of the product registers
// (rfc2868 3.1 assigns 1 to 13; 3 is the one the product hands off).
const handoffType = 9

// handingFrontend is a frontend whose sessions can be handed off: the
// rig's second frontend with the optional interface. Its Entity adds
// the handoff member when the record carries the provider's side,
// which the test provider writes to the record's l2tp evidence, the
// one provider arm the journal holds, as the pppoe frontend's Entity
// reads it.
type handingFrontend struct {
	pppoeFrontend
	handed []*journalv1.SessionContext
}

func (h *handingFrontend) HandedOff(sc *journalv1.SessionContext) { h.handed = append(h.handed, sc) }

func (h *handingFrontend) Entity(sc *journalv1.SessionContext, common EntityCommon) *upv1.Entity {
	e := h.pppoeFrontend.Entity(sc, common)
	if far := sc.GetL2Tp(); far != nil {
		e.GetPppoeSession().Handoff = &upv1.PppoeSession_L2Tp{L2Tp: &upv1.L2TpBridge{TunnelId: far.GetTunnelId()}}
	}
	return e
}

// testProvider records what the core asks of a provider and what the
// user plane held when it was asked.
type testProvider struct {
	tunnelType uint32
	refuses    bool
	store      *stubStore
	opened     []Handoff
	// entitiesAtOpen is how many entities had been applied when Open
	// was called, and contextAtOpen whether the session's record was
	// live then.
	entitiesAtOpen []int
	contextAtOpen  []bool
	live           func() map[string]*journalv1.Record
	released       []ending
}

func (p *testProvider) TunnelType() uint32 { return p.tunnelType }
func (p *testProvider) Serves(string) bool { return !p.refuses }
func (p *testProvider) Release(key string, cause journalv1.TerminateCause) {
	p.released = append(p.released, ending{key: key, cause: cause})
}
func (p *testProvider) Open(h Handoff) {
	p.opened = append(p.opened, h)
	p.entitiesAtOpen = append(p.entitiesAtOpen, len(p.store.entities))
	_, ok := p.live()[SessionID(h.Key())]
	p.contextAtOpen = append(p.contextAtOpen, ok)
}

func handoffRig(t *testing.T) (*rig, *handingFrontend, *testProvider) {
	t.Helper()
	r := newRig(t)
	commit(t, r.ds, groupDocument)
	fe := &handingFrontend{}
	r.p.Register(fe)
	provider := &testProvider{tunnelType: handoffType, store: r.store, live: func() map[string]*journalv1.Record { return r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT) }}
	r.p.RegisterHandoff(provider)
	return r, fe, provider
}

const keyG = "ac-g/02:00:00:00:00:01"

// admitTunnelled punts a frame of the grouped circuit to the handing
// frontend and admits a subscriber whose answer carries the sets.
func admitTunnelled(t *testing.T, r *rig, fe *handingFrontend, sets ...TunnelSet) (*FrameContext, *Admission) {
	t.Helper()
	r.auth.res = AuthResult{Username: "alice", Tunnels: sets}
	r.p.HandlePunt("up1", &cpriv1.UpFrame{Circuit: &cpriv1.CircuitRef{AcId: "ac-g"}, Protocol: cpriv1.Protocol_PROTOCOL_PPPOE_SESSION})
	f := fe.fctx
	adm, err := f.Admit(keyG, "02:00:00:00:00:01", Evidence{CircuitID: "line-1", PeerID: "alice"}, Credentials{Protocol: "PAP", Password: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	return f, adm
}

// ADR 0074 point 3: HandsOff is the registry an AAA provider's usable
// test reads, true for a tunnel type with a provider and false for any
// other.
func TestHandsOffAnswersForTheRegisteredTunnelTypesOnly(t *testing.T) {
	r, _, _ := handoffRig(t)
	if !r.p.HandsOff(handoffType) || r.p.HandsOff(handoffType+1) {
		t.Fatalf("HandsOff(%d) %v, HandsOff(%d) %v", handoffType, r.p.HandsOff(handoffType), handoffType+1, r.p.HandsOff(handoffType+1))
	}
}

// L2TP-RAD-5 (rfc2868 3.1; ADR 0074 point 4): an answer with a tunnel
// set that reaches a frontend with no handoff is treated as a reject,
// whether or not a provider exists for the set's type: the admission
// ends and nothing is installed.
func TestATunnelSetOnAFrontendWithNoHandoffIsAReject(t *testing.T) {
	r := newRig(t)
	for _, registered := range []bool{false, true} {
		if registered {
			r.p.RegisterHandoff(&testProvider{tunnelType: 3, store: r.store})
		}
		r.auth.res = AuthResult{Username: "alice", Tunnels: []TunnelSet{{Type: 3, ServerEndpoint: "192.0.2.1"}}}
		f := r.frame("ac-1")
		_, err := f.Admit(key1, "02:00:00:00:00:01", Evidence{}, Credentials{})
		if err == nil || !strings.Contains(err.Error(), "authenticate stage") || !strings.Contains(err.Error(), "IPOE sessions are not handed off") {
			t.Fatalf("provider registered %v: admitted with a tunnel set: %v", registered, err)
		}
		if n := len(r.live(t, journalv1.Kind_KIND_ADMISSION)); n != 0 {
			t.Fatalf("provider registered %v: the refused attempt kept %d admission record(s)", registered, n)
		}
		if len(r.store.entities) != 0 || f.Installed(key1) {
			t.Fatalf("provider registered %v: a refused answer installed %+v", registered, r.store.entities)
		}
	}
	// The same frontend with no set in the answer is admitted.
	r.auth.res = AuthResult{Username: "alice"}
	if _, err := r.frame("ac-1").Admit(key1, "02:00:00:00:00:01", Evidence{}, Credentials{}); err != nil {
		t.Fatal(err)
	}
}

// L2TP-RAD-4, the pipeline's half (rfc2868 3.1; ADR 0071 point 3): a
// handoff with no provider for any set's tunnel type, or on a circuit
// the provider does not serve, is refused before anything is
// installed, and the frontend answers as to a reject.
func TestHandOffWithNoProviderOrNoLacBindingIsARefusal(t *testing.T) {
	r, fe, provider := handoffRig(t)
	for name, arrange := range map[string]func() []TunnelSet{
		"no provider for the type": func() []TunnelSet { return []TunnelSet{{Type: 3}, {Type: 1}} },
		"a circuit the provider does not serve": func() []TunnelSet {
			provider.refuses = true
			return []TunnelSet{{Type: handoffType}}
		},
	} {
		f, adm := admitTunnelled(t, r, fe, arrange()...)
		err := f.HandOff(adm, "link", pppoeFill)
		if !errors.Is(err, ErrHandoffRefused) {
			t.Fatalf("%s: %v", name, err)
		}
		if len(provider.opened) != 0 || len(r.store.entities) != 0 || f.Installed(keyG) {
			t.Fatalf("%s: a refused handoff opened %d and installed %+v", name, len(provider.opened), r.store.entities)
		}
		if n := len(r.live(t, journalv1.Kind_KIND_ADMISSION)) + len(r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)); n != 0 {
			t.Fatalf("%s: a refused handoff left %d record(s)", name, n)
		}
	}
	if !strings.Contains(func() string { _, _, err := r.p.provider("ac-g", []TunnelSet{{Type: 1}}); return err.Error() }(), "has a provider") {
		t.Fatal("the refusal does not say no type has a provider")
	}
	if !strings.Contains(func() string { _, _, err := r.p.provider("ac-g", []TunnelSet{{Type: handoffType}}); return err.Error() }(), "circuit ac-g hands off to no provider") {
		t.Fatal("the refusal does not name the circuit")
	}
}

// L2TP-TR-24 (TR-459 6.4; ADR 0071 point 4): the session is installed
// with no addressing, no NAT mapping and no handoff member, whatever
// addressing the answer carried, and its record names the provider's
// tunnel type and no address.
func TestHandOffCommitsWithNoAddressingNoNatAndNoMember(t *testing.T) {
	r, fe, _ := handoffRig(t)
	r.auth.res = AuthResult{}
	f, adm := admitTunnelled(t, r, fe, TunnelSet{Type: handoffType, ServerEndpoint: "192.0.2.1"})
	adm.IPv4Address = net.IPv4(10, 1, 1, 10)
	if err := f.HandOff(adm, "link", pppoeFill); err != nil {
		t.Fatal(err)
	}
	if len(r.store.entities) != 1 {
		t.Fatalf("applied %+v", r.store.entities)
	}
	sess := r.store.entities[0].GetPppoeSession()
	a := sess.GetAddressing()
	if sess.GetId() != SessionID(keyG) || sess.GetAcId() != "ac-g" || sess.GetHandoff() != nil ||
		a.GetIpv4Address() != "" || a.GetIpv6Address() != "" || a.GetDelegatedPrefix() != "" || a.GetSlaacPrefix() != "" {
		t.Fatalf("entity %+v", sess)
	}
	sc, ok := f.Context(keyG)
	if !ok || sc.GetHandoffTunnelType() != handoffType || sc.GetIpv4Address() != "" || sc.GetResilienceGroup() != "srg-1" || sc.GetAccessProtocol() != "PPPOE" {
		t.Fatalf("context %+v %v", sc, ok)
	}
	if n := len(r.live(t, journalv1.Kind_KIND_ADMISSION)); n != 0 {
		t.Fatalf("the committed attempt kept %d admission record(s)", n)
	}
}

// L2TP-TR-24 (TR-459 6.4: the session exists on the user plane "before
// the identification or the creation of the L2TP tunnel"): the
// provider's Open is called once, after the record is written and the
// entity applied, with the answer's sets of its own type in their
// order, the frontend's link and the attempt's evidence; a repeated
// HandOff of the installed session opens nothing again.
func TestHandOffInstallsTheSessionBeforeTheProviderOpens(t *testing.T) {
	r, fe, provider := handoffRig(t)
	first, second := TunnelSet{Type: handoffType, ServerEndpoint: "192.0.2.1", Preference: 1, HasPreference: true, Password: "s3"}, TunnelSet{Type: handoffType, ServerEndpoint: "192.0.2.2"}
	f, adm := admitTunnelled(t, r, fe, TunnelSet{Type: 3, ServerEndpoint: "192.0.2.9"}, first, second)
	link := &struct{ name string }{"the link record"}
	if err := f.HandOff(adm, link, pppoeFill); err != nil {
		t.Fatal(err)
	}
	if len(provider.opened) != 1 || provider.entitiesAtOpen[0] != 1 || !provider.contextAtOpen[0] {
		t.Fatalf("opened %d with %v entities applied, record live %v", len(provider.opened), provider.entitiesAtOpen, provider.contextAtOpen)
	}
	h := provider.opened[0]
	if h.Key() != keyG || h.Circuit() != "ac-g" || h.ResilienceGroup() != "srg-1" || h.Link() != any(link) || h.Evidence() != (Evidence{CircuitID: "line-1", PeerID: "alice"}) {
		t.Fatalf("handoff %+v", h)
	}
	if !reflect.DeepEqual(h.Tunnels(), []TunnelSet{first, second}) {
		t.Fatalf("sets %+v", h.Tunnels())
	}
	// The rest of what a format of the tree expands over: the client
	// address and the arrival's tags (ac-g carries none).
	if outer, inner := h.Vlans(); h.ClientMAC() != "02:00:00:00:00:01" || outer != adm.OuterVlan || inner != adm.InnerVlan {
		t.Fatalf("handoff of %s with tags %d and %d", h.ClientMAC(), outer, inner)
	}
	// The password is the provider's alone: no record holds it.
	for _, rec := range r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT) {
		if strings.Contains(rec.String(), "s3") {
			t.Fatalf("the record holds the tunnel password: %v", rec)
		}
	}
	if err := f.HandOff(adm, link, pppoeFill); err != nil || len(provider.opened) != 1 || len(r.store.entities) != 1 {
		t.Fatalf("a repeated handoff: %v, opened %d, applied %d", err, len(provider.opened), len(r.store.entities))
	}
}

// namingProvider is a provider whose own configuration names the sets
// of a circuit's sessions (CircuitTunnels).
type namingProvider struct {
	*testProvider
	circuits map[string][]TunnelSet
}

func (n namingProvider) CircuitTunnels(circuit string) []TunnelSet { return n.circuits[circuit] }

// ADR 0075 point 11 ("The tunnel set: AAA's ..., else the circuit's;
// never both"), under a tunnel type that is not 3: an answer that
// names no set is handed off by the sets the provider's configuration
// names for the circuit, an answer that names one keeps its own and
// gains none, a circuit the provider names nothing for terminates
// here, and of two providers that both name sets the lower tunnel type
// answers.
func TestAnAnswerWithNoSetTakesTheCircuitsFromItsProvider(t *testing.T) {
	r, fe, provider := handoffRig(t)
	circuit := TunnelSet{Type: handoffType, ServerEndpoint: "192.0.2.50"}
	r.p.RegisterHandoff(namingProvider{provider, map[string][]TunnelSet{"ac-g": {circuit}}})
	other := &testProvider{tunnelType: handoffType + 1, store: r.store}
	r.p.RegisterHandoff(namingProvider{other, map[string][]TunnelSet{"ac-g": {{Type: handoffType + 1}}}})
	// A provider that names nothing is passed over.
	r.p.RegisterHandoff(&testProvider{tunnelType: handoffType - 1, store: r.store})

	_, adm := admitTunnelled(t, r, fe)
	if !reflect.DeepEqual(adm.Tunnels, []TunnelSet{circuit}) {
		t.Fatalf("an answer with no set was admitted with %+v", adm.Tunnels)
	}
	r.p.endAdmission(keyG)
	named := TunnelSet{Type: handoffType, ServerEndpoint: "192.0.2.1"}
	_, adm = admitTunnelled(t, r, fe, named)
	if !reflect.DeepEqual(adm.Tunnels, []TunnelSet{named}) {
		t.Fatalf("an answer with a set was admitted with %+v", adm.Tunnels)
	}
	r.p.endAdmission(keyG)
	if got := r.p.circuitTunnels("ac-1"); got != nil {
		t.Fatalf("a circuit no provider names sets for has %+v", got)
	}
}

// ADR 0071 points 4 and 5, L2TP-TR-15: Established writes the
// provider's side to the record, applies the same entity again with
// its member and tells the frontend once; a session that then ends
// from the access side releases its handoff with the cause, in this
// process and in one that restored the record.
// ADR 0074 point 10: a handed-off session's Start carries the tunnel
// it runs through, which only the provider's Established knows; Commit
// installs the session earlier and holds the Start, Established sends
// it once with the tunnel on the context.
func TestAHandedOffSessionsStartWaitsForItsTunnel(t *testing.T) {
	r, fe, provider := handoffRig(t)
	acct := &fakeAcct{enabled: true, store: r.store}
	r.p.SetAccounting(acct)
	f, adm := admitTunnelled(t, r, fe, TunnelSet{Type: handoffType, ServerEndpoint: "192.0.2.1"})
	if err := f.HandOff(adm, "link", pppoeFill); err != nil {
		t.Fatal(err)
	}
	if n := acct.count("start:"); n != 0 {
		t.Fatalf("%d Start(s) at Commit, before the tunnel is known", n)
	}
	tunnel := &journalv1.TunnelAttributes{Type: handoffType, ServerEndpoint: "192.0.2.1", Connection: "7"}
	if err := provider.opened[0].Established(func(sc *journalv1.SessionContext) { sc.Tunnel = tunnel }); err != nil {
		t.Fatal(err)
	}
	if n := acct.count("start:"); n != 1 {
		t.Fatalf("%d Start(s) after Established, want 1", n)
	}
	if sc, _ := f.Context(keyG); sc.GetTunnel().GetConnection() != "7" {
		t.Fatalf("context %+v", sc)
	}
}

func TestEstablishedAppliesTheEntityAgainWithItsMember(t *testing.T) {
	r, fe, provider := handoffRig(t)
	f, adm := admitTunnelled(t, r, fe, TunnelSet{Type: handoffType})
	if err := f.HandOff(adm, nil, pppoeFill); err != nil {
		t.Fatal(err)
	}
	h := provider.opened[0]
	if err := h.Established(func(sc *journalv1.SessionContext) { sc.L2Tp = &journalv1.L2TpEvidence{TunnelId: "far-1"} }); err != nil {
		t.Fatal(err)
	}
	if len(r.store.entities) != 2 {
		t.Fatalf("applied %d", len(r.store.entities))
	}
	sess := r.store.entities[1].GetPppoeSession()
	if sess.GetId() != SessionID(keyG) || sess.GetL2Tp().GetTunnelId() != "far-1" || sess.GetAddressing().GetIpv4Address() != "" {
		t.Fatalf("entity after Established %+v", sess)
	}
	if len(fe.handed) != 1 || fe.handed[0].GetSubscriberKey() != keyG || fe.handed[0].GetL2Tp().GetTunnelId() != "far-1" {
		t.Fatalf("frontend told %+v", fe.handed)
	}
	rec := r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)[SessionID(keyG)].GetSessionContext()
	if rec.GetL2Tp().GetTunnelId() != "far-1" || rec.GetHandoffTunnelType() != handoffType {
		t.Fatalf("record %+v", rec)
	}

	// A restored CP: the record names the tunnel type, so the ending
	// finds the provider with no memory of the handoff.
	r2 := rigOver(t, r.ds, r.j, r.redis.Addr())
	fe2 := &handingFrontend{}
	r2.p.Register(fe2)
	provider2 := &testProvider{tunnelType: handoffType, store: r2.store}
	r2.p.RegisterHandoff(provider2)
	r2.store.has = map[string]bool{SessionID(keyG): true}
	if n, _, err := r2.p.Restore(); err != nil || n != 1 {
		t.Fatalf("restore: %d %v", n, err)
	}
	if err := r2.p.Terminate(keyG, userRequest); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(provider2.released, []ending{{key: keyG, cause: userRequest}}) || len(fe2.endings) != 1 {
		t.Fatalf("restored: released %+v, endings %+v", provider2.released, fe2.endings)
	}

	// The same from the process that handed it off.
	if err := r.p.Terminate(keyG, lostCarrier); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(provider.released, []ending{{key: keyG, cause: lostCarrier}}) || len(fe.endings) != 1 || fe.endings[0].cause != lostCarrier {
		t.Fatalf("released %+v, endings %+v", provider.released, fe.endings)
	}
	// The session is over: the provider's late reports are refused.
	if err := h.Established(func(*journalv1.SessionContext) {}); !errors.Is(err, errHandoffOver) {
		t.Fatalf("Established after the end: %v", err)
	}
	if err := h.Ended(lostService); !errors.Is(err, errHandoffOver) {
		t.Fatalf("Ended after the end: %v", err)
	}
}

// ADR 0071 point 5: a far end that ended is the one teardown routine
// with the provider's cause, the frontend's Ending included, and the
// provider is not told what it reported. A handoff of an earlier
// session cannot end the subscriber's next one.
func TestAProviderEndingRunsTheRoutineAndIsNotReleased(t *testing.T) {
	r, fe, provider := handoffRig(t)
	f, adm := admitTunnelled(t, r, fe, TunnelSet{Type: handoffType})
	if err := f.HandOff(adm, nil, pppoeFill); err != nil {
		t.Fatal(err)
	}
	old := provider.opened[0]
	if err := old.Ended(lostService); err != nil {
		t.Fatal(err)
	}
	if len(provider.released) != 0 {
		t.Fatalf("the provider was released for an ending it reported: %+v", provider.released)
	}
	if len(fe.endings) != 1 || fe.endings[0] != (ending{key: keyG, cause: lostService}) || f.Installed(keyG) {
		t.Fatalf("endings %+v", fe.endings)
	}
	if d := r.store.deletions; len(d) == 0 || d[0].GetEntityType() != "pppoe_session" || d[0].GetEntityId() != SessionID(keyG) {
		t.Fatalf("deletions %+v", d)
	}
	// The subscriber is back and handed off again: the old handoff is
	// refused and the new session stays.
	f, adm = admitTunnelled(t, r, fe, TunnelSet{Type: handoffType})
	if err := f.HandOff(adm, nil, pppoeFill); err != nil {
		t.Fatal(err)
	}
	if err := old.Ended(lostCarrier); !errors.Is(err, errHandoffOver) || !f.Installed(keyG) {
		t.Fatalf("an old handoff ended the next session: %v", err)
	}
	if err := old.Established(func(*journalv1.SessionContext) {}); !errors.Is(err, errHandoffOver) {
		t.Fatalf("an old handoff changed the next session: %v", err)
	}
	// Redis away: the report is refused under the key, as every step is.
	r.redisAway()
	if err := provider.opened[1].Ended(lostCarrier); err == nil || errors.Is(err, errHandoffOver) {
		t.Fatalf("Ended with the lock away: %v", err)
	}
	if err := provider.opened[1].Established(func(*journalv1.SessionContext) {}); err == nil || errors.Is(err, errHandoffOver) {
		t.Fatalf("Established with the lock away: %v", err)
	}
	r.redisBack()
	// A user plane that refuses the apply fails the report by name.
	r.store.err = errors.New("apply refused")
	if err := provider.opened[1].Established(func(*journalv1.SessionContext) {}); err == nil || !strings.Contains(err.Error(), "apply refused") {
		t.Fatalf("Established with the apply refused: %v", err)
	}
}

// A journal that refuses the record fails Established by name, and a
// Commit that fails leaves nothing handed off.
func TestHandoffStopsAtARefusedRecord(t *testing.T) {
	r, fe, provider := handoffRig(t)
	f, adm := admitTunnelled(t, r, fe, TunnelSet{Type: handoffType})
	if err := f.HandOff(adm, nil, pppoeFill); err != nil {
		t.Fatal(err)
	}
	live := r.p.j
	r.p.j = failingJournal{err: errors.New("disk full")}
	if err := provider.opened[0].Established(func(*journalv1.SessionContext) {}); err == nil || !strings.Contains(err.Error(), "session context record") {
		t.Fatalf("Established over a refusing journal: %v", err)
	}
	r.p.j = live
	if err := r.p.Terminate(keyG, userRequest); err != nil {
		t.Fatal(err)
	}
	f, adm = admitTunnelled(t, r, fe, TunnelSet{Type: handoffType})
	r.p.j = failingJournal{err: errors.New("disk full")}
	if err := f.HandOff(adm, nil, pppoeFill); err == nil || errors.Is(err, ErrHandoffRefused) || len(provider.opened) != 1 {
		t.Fatalf("handoff over a refusing journal: %v, opened %d", err, len(provider.opened))
	}
}

// ADR 0071 point 6 (ADR 0067): an inject addressed to a tunnel or a
// session entity leaves through the member that serves the entity's
// group, names the entity as the frame's target and nothing else, and
// follows the group to its other member; a group the tree does not
// hold and a kind a frame cannot address are refused.
func TestInjectEntityGoesThroughTheGroupsServingMember(t *testing.T) {
	r, _ := pppoeRig(t)
	inj := &recordingInjector{}
	r.p.injector = inj
	if err := r.p.InjectEntity(TunnelEntity, "tun-1", "srg-1", cpriv1.Protocol_PROTOCOL_L2TP, []byte{0xc8, 0x02}); err != nil {
		t.Fatal(err)
	}
	if err := r.p.InjectEntity(SessionEntity, "sess-1", "srg-1", cpriv1.Protocol_PROTOCOL_PPP, []byte{0xc0, 0x21}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(inj.ups, []string{"up1", "up1"}) {
		t.Fatalf("sent through %v", inj.ups)
	}
	tun, sess := inj.frames[0], inj.frames[1]
	if tun.GetTunnelEntity() != "tun-1" || tun.GetProtocol() != cpriv1.Protocol_PROTOCOL_L2TP || !reflect.DeepEqual(tun.GetPayload(), []byte{0xc8, 0x02}) || tun.GetClientMac() != "" || tun.GetSrgId() != "" || tun.GetCircuit() != nil {
		t.Fatalf("tunnel frame %+v", tun)
	}
	if sess.GetSessionEntity() != "sess-1" || sess.GetProtocol() != cpriv1.Protocol_PROTOCOL_PPP || sess.GetTunnelEntity() != "" {
		t.Fatalf("session frame %+v", sess)
	}
	commit(t, r.ds, `{"access": {"resilience-groups": {"resilience-group": [{"config": {"name": "srg-1", "active-member": "up2"}}]}}}`)
	if err := r.p.InjectEntity(TunnelEntity, "tun-1", "srg-1", cpriv1.Protocol_PROTOCOL_L2TP, nil); err != nil || inj.ups[2] != "up2" {
		t.Fatalf("after the group moved: %v through %v", err, inj.ups)
	}
	if err := r.p.InjectEntity(TunnelEntity, "tun-1", "srg-9", cpriv1.Protocol_PROTOCOL_L2TP, nil); err == nil || !strings.Contains(err.Error(), `no resilience group "srg-9"`) {
		t.Fatalf("unknown group: %v", err)
	}
	if err := r.p.InjectEntity(EntityKind(0), "x", "srg-1", cpriv1.Protocol_PROTOCOL_L2TP, nil); err == nil || !strings.Contains(err.Error(), "entity kind") {
		t.Fatalf("unknown kind: %v", err)
	}
	if len(inj.frames) != 3 {
		t.Fatalf("a refused inject sent a frame: %d", len(inj.frames))
	}
}

// tunnelledFrontend is the seam's frontend whose circuit is a tunnel
// group (ADR 0071 point 2): its frames arrive with an entity for an
// arrival and no port, tag or MAC, and its entity is a session kind of
// its own.
type tunnelledFrontend struct{ captureFrontend }

func (*tunnelledFrontend) Protocols() []cpriv1.Protocol {
	return []cpriv1.Protocol{cpriv1.Protocol_PROTOCOL_PPP}
}
func (*tunnelledFrontend) AccessProtocol() string { return "TUNNELLED" }
func (*tunnelledFrontend) Entity(sc *journalv1.SessionContext, common EntityCommon) *upv1.Entity {
	return &upv1.Entity{Kind: &upv1.Entity_L2TpSession{L2TpSession: &upv1.L2TpSession{
		Id: common.ID, AcId: common.Circuit, Addressing: common.Addressing, Services: common.Services, SrgId: common.SrgID}}}
}

// A circuit with no port, in one named group: what a tunnel group's
// circuit is (ADR 0075 point 12).
const tunnelGroupDocument = `{
  "access": {"circuits": {"circuit": [{"config": {"id": "tg-1", "subscriber-profile": "homes", "resilience-groups": ["srg-1"]}, "handover": {"config": {"parent-type": "osvbng-test-protocols:TUNNEL"}}}]}}
}`

// ADR 0071 point 2: a session whose circuit is a tunnel group is
// admitted, placed, installed and ended by the path every session
// takes. Its key is the circuit and the frontend's own identity, its
// group the circuit's, its record carries no MAC and no tag, its
// deletion names the frontend's kind, and an answer with a tunnel set
// is a reject for it too (L2TP-RAD-5: a tunnel terminator).
func TestASessionWhoseCircuitIsATunnelGroupTakesTheSamePath(t *testing.T) {
	r, _ := pppoeRig(t)
	commit(t, r.ds, tunnelGroupDocument)
	fe := &tunnelledFrontend{}
	r.p.Register(fe)
	arrival := &cpriv1.CircuitRef{AcId: "tg-1", Arrival: &cpriv1.CircuitRef_L2Tp{L2Tp: &cpriv1.L2TpArrival{TunnelId: "tun-1", SessionId: "sess-tun-1-7"}}}
	r.p.HandlePunt("up2", &cpriv1.UpFrame{Circuit: arrival, Protocol: cpriv1.Protocol_PROTOCOL_PPP, Payload: []byte{0xc0, 0x21}})
	f := fe.fctx
	if f == nil || f.Trigger().SubscriberProfile != "homes" {
		t.Fatalf("the frame did not reach its frontend with the circuit's profile: %+v", f)
	}
	key := f.Identify("tun-1.7")
	if key != "tg-1/tun-1.7" {
		t.Fatalf("key %q", key)
	}
	if err := f.Place(key, ""); err != nil || f.Group() != "srg-1" {
		t.Fatalf("place: %v, group %q", err, f.Group())
	}
	if m := f.Members(); !reflect.DeepEqual(m, []string{"up1", "up2"}) {
		t.Fatalf("members %v", m)
	}
	adm, err := f.Admit(key, "", Evidence{PeerID: "bob"}, Credentials{Protocol: "CHAP"})
	if err != nil {
		t.Fatal(err)
	}
	if q := r.auth.req; q.AccessProtocol != "TUNNELLED" || q.Circuit != "tg-1" || q.ClientMAC != "" || q.OuterVlan != 0 || q.InnerVlan != 0 {
		t.Fatalf("auth request %+v", q)
	}
	fill := func(sc *journalv1.SessionContext) { sc.AccessProtocol = "TUNNELLED" }
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 20), Bound: true}, fill); err != nil {
		t.Fatal(err)
	}
	sess := r.store.entities[len(r.store.entities)-1].GetL2TpSession()
	if sess.GetId() != SessionID(key) || sess.GetAcId() != "tg-1" || sess.GetSrgId() != "srg-1" || sess.GetAddressing().GetIpv4Address() != "10.1.1.20" {
		t.Fatalf("entity %+v", sess)
	}
	sc, _ := f.Context(key)
	if sc.GetMacAddress() != "" || sc.GetOuterVlan() != 0 || sc.GetInnerVlan() != 0 || sc.GetResilienceGroup() != "srg-1" || sc.GetCircuit() != "tg-1" || sc.GetHandoffTunnelType() != 0 {
		t.Fatalf("context %+v", sc)
	}
	r.store.deletions = nil
	if err := r.p.Terminate(key, userRequest); err != nil {
		t.Fatal(err)
	}
	if d := r.store.deletions; len(d) == 0 || d[0].GetEntityType() != "l2tp_session" || d[0].GetEntityId() != SessionID(key) {
		t.Fatalf("deletions %+v", d)
	}
	if len(fe.endings) != 1 || fe.endings[0] != (ending{key: key, cause: userRequest}) {
		t.Fatalf("endings %+v", fe.endings)
	}
	// A tunnel terminator handed a tunnel set by AAA: a reject.
	r.auth.res = AuthResult{Tunnels: []TunnelSet{{Type: 3}}}
	if _, err := f.Admit(key, "", Evidence{}, Credentials{}); err == nil || !strings.Contains(err.Error(), "TUNNELLED sessions are not handed off") {
		t.Fatalf("a tunnelled session admitted with a tunnel set: %v", err)
	}
}
