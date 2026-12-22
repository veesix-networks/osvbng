// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"net"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/bus"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

const lineMAC = "02:00:00:00:00:01"

// innerTag sets the circuit's two tags: S-VLAN 200, and any inner tag or
// C-VLAN 7.
func (r *rig) innerTag(t *testing.T, circuit string, any bool) {
	t.Helper()
	inner := `{"position": 2, "vid": 7}`
	if any {
		inner = `{"position": 2, "any": true}`
	}
	v, err := config.DecodeJSON([]byte(`{"access": {"circuits": {"circuit": [{"config": {"id": "` + circuit + `"}, "handover": {"tags": {"tag": [
	  {"config": {"position": 1, "vid": 200}}, {"config": ` + inner + `}]}}}]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	// The tags are the circuit's interface: a change of them ends its
	// sessions and the operator says so.
	if _, err := r.ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test", Acknowledge: []config.Impact{config.EntityDisruptive}}, func(tree *config.Tree) error {
		if err := tree.Delete(config.MustParsePath("/access/circuits/circuit[id=" + circuit + "]/handover/tags")); err != nil {
			return err
		}
		return tree.MergeJSON(config.Path{}, v, false)
	}); err != nil {
		t.Fatal(err)
	}
}

func (r *rig) holdsLines(ups ...string) {
	r.store.caps = map[string]*upv1.Capabilities{}
	for _, up := range ups {
		r.store.caps[up] = &upv1.Capabilities{AnyInnerVlan: true}
	}
}

func (r *rig) lineFrame(circuit string, cvlan uint32) *FrameContext {
	return r.frameWith(&cpriv1.CircuitRef{AcId: circuit, Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0", OuterVlan: 200, InnerVlan: cvlan}}})
}

func (r *rig) lineUp(t *testing.T, circuit string, cvlan uint32, last byte) string {
	t.Helper()
	f := r.lineFrame(circuit, cvlan)
	key := f.Identify(lineMAC)
	adm, err := f.Admit(key, lineMAC, Evidence{}, Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, last), Bound: true}, noFill); err != nil {
		t.Fatal(err)
	}
	return key
}

// AIV-1, AIV-10 (ADR 0129 point 1; TR-101 2.5.1: the S-Tag and C-Tag
// pair is the access loop's): on a circuit that matches any inner tag
// the key names the C-VLAN, so one MAC on two of them is two
// subscribers with two session ids; a circuit with exact tags keeps the
// key it had, and no circuit's id can make the same one.
func TestOneMacOnTwoLinesIsTwoSubscribers(t *testing.T) {
	r := newRig(t)
	r.innerTag(t, "ac-1", true)
	r.holdsLines("up1", "up2")
	a, b := r.lineUp(t, "ac-1", 10, 10), r.lineUp(t, "ac-1", 11, 11)
	if a != "ac-1@10/"+lineMAC || b != "ac-1@11/"+lineMAC || SessionID(a) == SessionID(b) {
		t.Fatalf("keys %q %q", a, b)
	}
	for key, cvlan := range map[string]uint32{a: 10, b: 11} {
		if sc, ok := r.lineFrame("ac-1", cvlan).Context(key); !ok || sc.GetInnerVlan() != cvlan || sc.GetOuterVlan() != 200 {
			t.Fatalf("%s on record: %v %v", key, ok, sc)
		}
	}
	if len(r.p.sessions) != 2 {
		t.Fatalf("%d sessions", len(r.p.sessions))
	}
	r.innerTag(t, "ac-timed", false)
	if key := r.lineFrame("ac-timed", 7).Identify(lineMAC); key != "ac-timed/"+lineMAC {
		t.Fatalf("an exact circuit's key: %q", key)
	}
	// The L2 gateway's client is the line itself, on either.
	if key := r.lineFrame("ac-1", 10).IdentifyLine(); key != "ac-1/200.10" {
		t.Fatalf("a line's own key: %q", key)
	}
}

// AIV-10: an untagged circuit, a single tag and two exact tags are as
// they were before a circuit could hold many lines. The user planes here
// lack the capability, so anything of it asked of them would refuse the
// subscriber: the key is the circuit and the client, the entity names no
// inner tag, and a frame of the core's own names the circuit alone.
func TestACircuitWithExactTagsOrNoneIsAsItWas(t *testing.T) {
	for name, tags := range map[string]string{
		"untagged":   ``,
		"single tag": `{"config": {"position": 1, "vid": 200}}`,
		"exact qinq": `{"config": {"position": 1, "vid": 200}}, {"config": {"position": 2, "vid": 7}}`,
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			v, err := config.DecodeJSON([]byte(`{"access": {"circuits": {"circuit": [{"config": {"id": "ac-1"}, "handover": {"tags": {"tag": [` + tags + `]}}}]}}}`))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test", Acknowledge: []config.Impact{config.EntityDisruptive}}, func(tree *config.Tree) error {
				return tree.MergeJSON(config.Path{}, v, false)
			}); err != nil {
				t.Fatal(err)
			}
			var outer, inner uint32
			switch name {
			case "single tag":
				outer = 200
			case "exact qinq":
				outer, inner = 200, 7
			}
			f := r.frameWith(&cpriv1.CircuitRef{AcId: "ac-1", Arrival: &cpriv1.CircuitRef_Vlan{Vlan: &cpriv1.VlanArrival{Port: "access0", OuterVlan: outer, InnerVlan: inner}}})
			key := f.Identify(lineMAC)
			if key != key1 {
				t.Fatalf("key %q", key)
			}
			adm, err := f.Admit(key, lineMAC, Evidence{}, Credentials{})
			if err != nil {
				t.Fatal(err)
			}
			if err := f.Commit(adm, Binding{Address: net.IPv4(10, 1, 1, 10), Bound: true}, noFill); err != nil {
				t.Fatal(err)
			}
			if e := r.store.entities[len(r.store.entities)-1].GetIpoeSession(); e.GetId() != SessionID(key1) || e.GetInnerVlan() != 0 {
				t.Fatalf("entity %v", e)
			}
			if ref := r.p.view().lineRef(f.Trigger().Line()); !proto.Equal(ref, &cpriv1.CircuitRef{AcId: "ac-1"}) {
				t.Fatalf("a frame of the core's own: %v", ref)
			}
			r.p.OnCommitted(bus.Event{})
			if len(r.fe.endings) != 0 {
				t.Fatalf("a commit ended %+v", r.fe.endings)
			}
		})
	}
}

// AIV-2 (contract v0.31): the core hands a frontend's entity the line of
// a circuit that matches any inner tag, and none on one with exact tags,
// whose entities stay as they were.
func TestTheEntityCarriesItsLineOnlyWhereTheCircuitHasMany(t *testing.T) {
	r := newRig(t)
	r.innerTag(t, "ac-1", true)
	r.innerTag(t, "ac-timed", false)
	r.holdsLines("up1", "up2")
	any, exact := r.lineUp(t, "ac-1", 10, 10), r.lineUp(t, "ac-timed", 7, 11)
	got := map[string]uint32{}
	for _, e := range r.store.entities {
		got[e.GetIpoeSession().GetId()] = e.GetIpoeSession().GetInnerVlan()
	}
	if len(got) != 2 || got[SessionID(any)] != 10 || got[SessionID(exact)] != 0 {
		t.Fatalf("inner_vlan by entity: %v", got)
	}
}

// AIV-2: a frame with no trigger behind it (a PPP retransmission, a
// PADT) says its line's tags on such a circuit, on a port or inside a
// VXLAN terminator, and names the circuit alone on any other.
func TestAnInjectOnACircuitOfManyLinesSaysWhich(t *testing.T) {
	r := newRig(t)
	r.innerTag(t, "ac-1", true)
	inj := &recordingInjector{}
	r.p.injector = inj
	line := Line{Circuit: "ac-1", OuterVlan: 200, InnerVlan: 10}
	if err := r.p.Inject(line, "", lineMAC, cpriv1.Protocol_PROTOCOL_PPPOE_SESSION, []byte{1}); err != nil {
		t.Fatal(err)
	}
	if v := inj.frames[0].GetCircuit().GetVlan(); v.GetPort() != "access0" || v.GetOuterVlan() != 200 || v.GetInnerVlan() != 10 {
		t.Fatalf("the arrival %v", inj.frames[0].GetCircuit())
	}
	v := &profilesView{lines: map[string]lineCircuit{"ac-1": {parent: "vtep0", terminator: true}}}
	h := v.lineRef(line).GetHandover()
	if h.GetVxlanTerminator() != "vtep0" || len(h.GetTags()) != 2 || h.GetTags()[0].GetVid() != 200 || h.GetTags()[1].GetVid() != 10 {
		t.Fatalf("inside a terminator: %v", h)
	}
	exact := v.lineRef(Line{Circuit: "ac-2", OuterVlan: 200, InnerVlan: 10})
	if !proto.Equal(exact, &cpriv1.CircuitRef{AcId: "ac-2"}) {
		t.Fatalf("an exact circuit: %v", exact)
	}
}

// AIV-8 (ADR 0129 point 2): a member of the group that cannot hold a
// session to its line refuses the subscriber at Place, by name and
// before AAA or an address; one that is absent is not held against the
// others; a frame without a C-VLAN is no line's. The L2 gateway's key
// and an exact circuit's ask for nothing.
func TestALineIsRefusedWhereAMemberCannotHoldIt(t *testing.T) {
	r, _ := pppoeRig(t)
	r.innerTag(t, "ac-g", true)
	r.holdsLines("up1")
	r.store.caps["up2"] = &upv1.Capabilities{}
	f := r.lineFrame("ac-g", 10)
	if _, err := f.Admit(f.Identify(lineMAC), lineMAC, Evidence{}, Credentials{}); err == nil ||
		!strings.Contains(err.Error(), "circuit ac-g matches any inner tag, which user plane up2 does not support") {
		t.Fatalf("admitted past a member without it: %v", err)
	}
	if r.auth.calls != 0 || len(r.p.admissions) != 0 {
		t.Fatalf("aaa was asked %d times, admissions %v", r.auth.calls, r.p.admissions)
	}
	if err := f.Place(f.IdentifyLine(), ""); err != nil {
		t.Fatalf("the l2 gateway's line: %v", err)
	}
	r.store.away = "up2"
	if f = r.lineFrame("ac-g", 10); f.Place(f.Identify(lineMAC), "") != nil {
		t.Fatal("an absent member refused the line")
	}
	if f = r.lineFrame("ac-g", 0); f.Place(f.Identify(lineMAC), "") == nil {
		t.Fatal("a frame without a C-VLAN was placed")
	}
}

// AIV-9 (ADR 0129 point 7): a circuit whose inner tag goes from exact to
// any, or back, ends the sessions under the name its subscribers no
// longer have, with their leases, and no other circuit's.
func TestACircuitThatChangesItsInnerTagEndsItsSessions(t *testing.T) {
	r := newRig(t)
	r.innerTag(t, "ac-1", false)
	r.innerTag(t, "ac-timed", true)
	r.holdsLines("up1", "up2")
	exact, other := r.lineUp(t, "ac-1", 7, 10), r.lineUp(t, "ac-timed", 10, 11)
	r.p.OnCommitted(bus.Event{})
	if len(r.fe.endings) != 0 {
		t.Fatalf("a commit that changed no tag ended %+v", r.fe.endings)
	}
	r.innerTag(t, "ac-1", true)
	r.p.OnCommitted(bus.Event{})
	if _, held := r.p.sessions[SessionID(exact)]; held || len(r.fe.endings) != 1 {
		t.Fatalf("exact to any: held %v, endings %+v", held, r.fe.endings)
	}
	line := r.lineUp(t, "ac-1", 7, 12)
	r.innerTag(t, "ac-1", false)
	r.p.OnCommitted(bus.Event{})
	if _, held := r.p.sessions[SessionID(line)]; held || len(r.fe.endings) != 2 {
		t.Fatalf("any to exact: held %v, endings %+v", held, r.fe.endings)
	}
	if _, held := r.p.sessions[SessionID(other)]; !held {
		t.Fatal("another circuit's session ended")
	}
}

// AIV-9: a session an earlier release stored on such a circuit is under
// a key no frame finds. The restore withdraws it and keeps the ones that
// name their line, and an L2 gateway's.
func TestARestoreWithdrawsASessionStoredWithoutItsLine(t *testing.T) {
	r := newRig(t)
	r.innerTag(t, "ac-1", true)
	r.holdsLines("up1", "up2")
	kept := r.lineUp(t, "ac-1", 10, 10)
	old := "ac-1/" + lineMAC
	gateway := "ac-1/200.12"
	for key, inner := range map[string]uint32{old: 11, gateway: 12} {
		sc := &journalv1.SessionContext{SubscriberKey: key, Circuit: "ac-1", MacAddress: lineMAC, AccessProtocol: "IPOE", OuterVlan: 200, InnerVlan: inner}
		if _, err := r.j.Append(&journalv1.Record{Kind: journalv1.Kind_KIND_SESSION_CONTEXT, Key: SessionID(key), Body: &journalv1.Record_SessionContext{SessionContext: sc}}); err != nil {
			t.Fatal(err)
		}
		r.store.has[SessionID(key)] = true
	}
	r2 := rigOver(t, r.ds, r.j, r.redis.Addr())
	r2.store.has = r.store.has
	if _, withdrawn, err := r2.p.Restore(); err != nil || withdrawn != 1 {
		t.Fatalf("withdrawn %d, %v", withdrawn, err)
	}
	for key, want := range map[string]bool{kept: true, old: false, gateway: true} {
		if _, held := r2.p.sessions[SessionID(key)]; held != want {
			t.Errorf("%s held %v after the restore", key, held)
		}
	}
	if _, live := r.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)[SessionID(old)]; live {
		t.Error("the record of the withdrawn session is still there")
	}
}
