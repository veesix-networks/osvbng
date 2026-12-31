// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pppoe

import (
	"bytes"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/ppp"
)

// The handoff branch of the frontend (design/l2tp.md, "The pppoe
// frontend's changes"; ADR 0071 points 3 to 5, ADR 0077 points 1 to
// 3), over the real pipeline: the provider and the tunnel sets are the
// test's, since the frontend imports neither a tunnelling component
// nor a RADIUS decoder.

// rfc2868 3.1: Tunnel-Type 3 is L2TP, the type whose evidence the
// journal holds.
const tunnelTypeL2TP = 3

// tunnelAuth is the rig's aaa service with tunnel sets added to every
// Accept while a test stages them.
type tunnelAuth struct {
	pipeline.Authenticator
	sets []pipeline.TunnelSet
}

func (a *tunnelAuth) Authenticate(req pipeline.AuthRequest) (pipeline.AuthResult, error) {
	res, err := a.Authenticator.Authenticate(req)
	if err == nil {
		res.Tunnels = a.sets
	}
	return res, err
}

// handoffProvider is a provider as the frontend sees one through the
// core: it records the handoffs opened and the releases, and answers
// only when the test tells it to.
type handoffProvider struct {
	refuses  bool
	opened   []pipeline.Handoff
	released []string
}

func (p *handoffProvider) TunnelType() uint32      { return tunnelTypeL2TP }
func (p *handoffProvider) Serves(string) bool      { return !p.refuses }
func (p *handoffProvider) Open(h pipeline.Handoff) { p.opened = append(p.opened, h) }
func (p *handoffProvider) Release(key string, cause journalv1.TerminateCause) {
	p.released = append(p.released, key+" "+cause.String())
}

// tunnelled stages an Accept with one L2TP set for every admission of
// the lab.
func tunnelled(l *lab) {
	l.auth.sets = []pipeline.TunnelSet{{Type: tunnelTypeL2TP, ServerEndpoint: "192.0.2.9"}}
}

// establish is the provider reporting the far end up, as a LAC does
// once its ICCN is acknowledged: its side of the record is the l2tp
// evidence.
func (p *handoffProvider) establish(t *testing.T, i int) {
	t.Helper()
	err := p.opened[i].Established(func(sc *journalv1.SessionContext) {
		sc.L2Tp = &journalv1.L2TpEvidence{TunnelId: "tun-1", LocalSessionId: 7, PeerSessionId: 9}
	})
	if err != nil {
		t.Fatal(err)
	}
}

// handingPAP is a PAP client whose Accept carried a tunnel set, at the
// point its Authenticate-Request was taken: nothing answered.
func handingPAP(t *testing.T, last byte) (*lab, *client, uint8) {
	t.Helper()
	l := rig(t)
	tunnelled(l)
	c := newClient(t, l, "ac-pap", last)
	c.open()
	if rs := c.papRequest("alice", "secret"); len(rs) != 0 {
		t.Fatalf("the request of a handed-off session was answered: %s", describe(rs))
	}
	if len(l.provider.opened) != 1 {
		t.Fatalf("%d handoffs opened", len(l.provider.opened))
	}
	return l, c, c.nextID
}

// L2TP-RAD-34, L2TP-RAD-41 (rfc2809 4.1.2.2: the NAS SHOULD NOT begin
// NCP negotiation), L2TP-TR-24, ADR 0071 points 3 and 4, ADR 0077
// points 1 and 2: an Accept with a tunnel set goes to the handoff
// instead of the Address stage. No lease is offered, no IPCP
// Configure-Request leaves and the peer's own is discarded as before
// the Network-Layer phase (rfc1332 sec 2); the session is installed
// with no addressing, no clamp and no member, its record names the
// tunnel type and the accepted outcome, and the provider is handed the
// link's record: the Configure-Requests raw and the PAP credential.
func TestAHandedOffSessionStartsNoNcp(t *testing.T) {
	l, c, reqID := handingPAP(t, 1)
	if _, held := l.alloc.Lookup(c.key); held {
		t.Fatal("a lease for a handed-off session")
	}
	zero := []byte{0, 0, 0, 0}
	if rs := c.ppp(protoIPCP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions([]option{{typ: ipcpAddress, data: zero}})}); len(rs) != 0 {
		t.Fatalf("ipcp answered: %s", describe(rs))
	}
	sess := l.store.last(t)
	if sess.GetPppoeSessionId() != uint32(c.id) || sess.GetAddressing() != nil || sess.GetL2Tp() != nil || sess.GetIpv6Ra() != nil ||
		sess.GetServices().GetMssClamp() != nil || sess.GetServices().GetStatsIntervalSeconds() == 0 || sess.GetPppMtu() != pppoeMRU {
		t.Fatalf("entity %+v", sess)
	}
	sc, ok := l.context(t, c.key)
	if !ok || sc.GetHandoffTunnelType() != tunnelTypeL2TP || sc.GetL2Tp() != nil || sc.GetPppoe().GetAuthenticationOutcome() != "ACCEPTED" ||
		sc.GetPppoe().GetAuthenticationProtocol() != "PAP" || sc.GetPppoe().GetIpcpOpened() || sc.GetUsername() != "alice" {
		t.Fatalf("context %+v", sc)
	}
	rec, ok := l.provider.opened[0].Link().(ppp.Record)
	// rfc1661 5.1, 6.1, 6.4: the client's one Configure-Request, MRU
	// 1492 and its Magic-Number, Identifier 1.
	mine := packet{code: codeConfReq, id: 1, data: encodeOptions([]option{{typ: optMRU, data: be16(pppoeMRU)}, {typ: optMagic, data: be32(c.magic)}})}.encode()
	if !ok || !bytes.Equal(rec.FirstReceived, mine) || !bytes.Equal(rec.LastReceived, mine) || len(rec.LastSent) < 4 || rec.LastSent[0] != codeConfReq {
		t.Fatalf("link record %+v", rec)
	}
	if rec.AuthenticationProtocol != protoPAP || rec.Name != "alice" || string(rec.Response) != "secret" || rec.Identifier != reqID || rec.Challenge != nil {
		t.Fatalf("link record, the authentication: %+v", rec)
	}
	s := l.session(c.key)
	if s == nil || !s.installed || s.link.InNetwork() {
		t.Fatalf("session %+v", s)
	}
	if n := l.fe.counted(); n["sessions-installed"] != 1 || n["dropped: ipcp before the network phase"] != 1 {
		t.Fatalf("counters %v", n)
	}
}

// ADR 0077 point 2 under PAP: the Authenticate-Ack is held while the
// handoff runs. A repeated request (rfc1334 2.2.1: repeated until a
// reply) is ignored and the authentication timer does not run; when
// the provider reports the session established the entity is applied
// again with its member (L2TP-TR-15) and only then does the Ack leave,
// with the Identifier of the request that caused it (2.2.2), toward
// the circuit's member, and the link is let go.
func TestTheHeldPapAckIsSentOnlyAtHandedOff(t *testing.T) {
	l, c, reqID := handingPAP(t, 2)
	if rs := c.papRequest("alice", "secret"); len(rs) != 0 {
		t.Fatalf("a repeated request was answered: %s", describe(rs))
	}
	l.fe.Tick(t0.Add(time.Hour))
	l.inj.none(t)
	if l.session(c.key) == nil {
		t.Fatal("the authentication timer ended a session handing off")
	}
	l.provider.establish(t, 0)
	r := l.inj.one(t)
	if r.ppp != protoPAP || r.pkt.code != papAck || r.pkt.id != reqID || r.fr.SessionID != c.id || r.mac != c.mac.String() || r.up != "up1" {
		t.Fatalf("held reply %s to %s via %s", describe([]*reply{r}), r.mac, r.up)
	}
	b := l.store.last(t).GetL2Tp()
	if b.GetTunnelId() != "tun-1" || b.GetLocalSessionId() != 7 || b.GetPeerSessionId() != 9 || b.SessionDscp != nil {
		t.Fatalf("member %+v", b)
	}
	if l.session(c.key) != nil {
		t.Fatal("the link was kept after the handoff")
	}
}

// The same under CHAP (rfc1994 4.2): the Success is held, a repeated
// Response is ignored, and the provider's record holds the Challenge
// we sent, its Identifier, the Response Value and the Name (rfc2661
// 4.4.5).
func TestTheHeldChapSuccessIsSentOnlyAtHandedOff(t *testing.T) {
	l := rig(t)
	tunnelled(l)
	c := newClient(t, l, "ac-chap", 3)
	challenge := c.open()[1]
	for range 2 {
		if rs := c.chapResponse(challenge, "alice", "secret"); len(rs) != 0 {
			t.Fatalf("the response of a handed-off session was answered: %s", describe(rs))
		}
	}
	l.fe.Tick(t0.Add(time.Hour))
	l.inj.none(t)
	rec := l.provider.opened[0].Link().(ppp.Record)
	if rec.AuthenticationProtocol != protoCHAP || rec.Name != "alice" || rec.Identifier != challenge.pkt.id ||
		!bytes.Equal(rec.Challenge, challenge.pkt.data[1:1+challengeLen]) || len(rec.Response) != 16 {
		t.Fatalf("link record %+v", rec)
	}
	l.provider.establish(t, 0)
	r := l.inj.one(t)
	if r.ppp != protoCHAP || r.pkt.code != chapSuccess || r.pkt.id != challenge.pkt.id || len(r.pkt.data) != 0 {
		t.Fatalf("held reply %s", describe([]*reply{r}))
	}
}

// Choice 4 of design/l2tp.md, L2TP-RAD-44: a NONE circuit's session is
// handed off like any other with no authentication in its record, and
// there is no reply to hold: nothing is sent when it is established.
func TestANoneCircuitHandsOffWithNothingHeld(t *testing.T) {
	l := rig(t)
	tunnelled(l)
	c := newClient(t, l, "ac-none", 4)
	if rs := c.open(); len(rs) != 1 || rs[0].pkt.code != codeConfAck {
		t.Fatalf("open %s", describe(rs))
	}
	rec := l.provider.opened[0].Link().(ppp.Record)
	if rec.AuthenticationProtocol != 0 || rec.Name != "" || rec.Response != nil || rec.FirstReceived == nil {
		t.Fatalf("link record %+v", rec)
	}
	if _, held := l.alloc.Lookup(c.key); held {
		t.Fatal("a lease for a handed-off session")
	}
	l.provider.establish(t, 0)
	l.inj.none(t)
	if l.session(c.key) != nil || l.store.last(t).GetL2Tp().GetTunnelId() != "tun-1" {
		t.Fatalf("after the handoff: %+v", l.store.last(t))
	}
}

// L2TP-TR-9, R-28, ADR 0077 point 3: a handed-off session's entity
// carries no echo offload, before the far end is found and after, on
// a profile whose echo-interval is set; once handed off no link of it
// runs here, so a frame of it that reaches the CP is a frame for no
// session and nothing answers it.
func TestAHandedOffSessionHasTheEchoOffloadOff(t *testing.T) {
	l, c, _ := handingPAP(t, 5)
	if d, _ := l.fe.delivery("ac-pap"); d.ppp.EchoInterval == 0 {
		t.Fatal("the profile has no echo to leave out")
	}
	if off := l.store.last(t).GetLcpEchoOffload(); off.GetEnabled() || off.GetIntervalSeconds() != 0 {
		t.Fatalf("offload before the far end is found: %+v", off)
	}
	// Until then the link is ours and answers the peer's echo (rfc1661
	// 5.8).
	if rs := c.ppp(protoLCP, packet{code: codeEchoReq, id: 9, data: be32(c.magic)}); len(rs) != 1 || rs[0].pkt.code != codeEchoRep {
		t.Fatalf("echo while handing off: %s", describe(rs))
	}
	l.provider.establish(t, 0)
	l.inj.take(t)
	if off := l.store.last(t).GetLcpEchoOffload(); off.GetEnabled() || l.store.last(t).GetL2Tp() == nil {
		t.Fatalf("offload after the handoff: %+v", l.store.last(t))
	}
	if rs := c.ppp(protoLCP, packet{code: codeEchoReq, id: 10, data: be32(c.magic)}); len(rs) != 0 {
		t.Fatalf("echo after the handoff: %s", describe(rs))
	}
	if n := l.fe.counted(); n["sessions-rebuilt"] != 0 || n["dropped: frame for an unknown session"] != 1 {
		t.Fatalf("counters %v", n)
	}
}

// L2TP-RAD-4 (rfc2868 3.1), ADR 0071 point 3: a tunnel set on a
// circuit the provider does not serve, or of a type no provider takes,
// is answered as a reject: the Authenticate-Nak with the request's
// Identifier and the link closed (rfc1334 2.2.2), nothing installed
// and no admission kept. Under NONE there is no Nak to send and the
// link closes with its Terminate-Requests to Max-Terminate, then the
// PADT (rfc1661 4.3 Close, 3.7).
func TestARefusedHandoffIsAnsweredAsAReject(t *testing.T) {
	l := rig(t)
	tunnelled(l)
	l.provider.refuses = true
	c := newClient(t, l, "ac-pap", 6)
	c.open()
	rs := c.papRequest("alice", "secret")
	if len(rs) != 2 || rs[0].ppp != protoPAP || rs[0].pkt.code != papNak || rs[0].pkt.id != c.nextID || rs[1].ppp != protoLCP || rs[1].pkt.code != codeTermReq {
		t.Fatalf("refused: %s", describe(rs))
	}
	l.provider.refuses = false
	l.auth.sets = []pipeline.TunnelSet{{Type: 7}}
	d := newClient(t, l, "ac-pap", 7)
	d.open()
	if rs = d.papRequest("alice", "secret"); len(rs) != 2 || rs[0].pkt.code != papNak {
		t.Fatalf("no provider: %s", describe(rs))
	}
	if len(l.store.entities) != 0 || len(l.provider.opened) != 0 {
		t.Fatalf("a refused handoff installed %+v", l.store.entities)
	}
	if s := l.session(c.key); s == nil || s.admitted || s.adm != nil {
		t.Fatalf("session after the refusal %+v", s)
	}
	if n := l.fe.counted(); n["refused: handoff"] != 2 || n["refused: authenticate"] != 2 {
		t.Fatalf("counters %v", n)
	}

	n := newClient(t, l, "ac-none", 8)
	if rs = n.open(); len(rs) != 2 || rs[0].pkt.code != codeConfAck || rs[1].pkt.code != codeTermReq {
		t.Fatalf("none refused: %s", describe(rs))
	}
	l.fe.Tick(t0.Add(3 * time.Second))
	l.fe.Tick(t0.Add(6 * time.Second))
	var codes []int
	for _, r := range l.inj.take(t) {
		if r.mac == n.mac.String() {
			codes = append(codes, int(r.pkt.code)<<8|int(r.fr.Code))
		}
	}
	if !slices.Equal(codes, []int{codeTermReq << 8, int(codePADT)}) || l.session(n.key) != nil {
		t.Fatalf("none refused, the close: %x", codes)
	}
}

// L2TP-RAD-39, L2TP-RAD-40 (rfc2809 4.1.2.2: the NAS MUST send an
// LCP-Terminate), ADR 0076 point 10, ADR 0077 point 2: a handoff the
// provider reports failed ends through the one routine, and the
// frontend sends Terminate-Requests to Max-Terminate and then the
// PADT, whatever the provider's cause, and neither an Ack nor a Nak:
// the credentials were not wrong. The provider is not told what it
// reported. A handoff the core could not install ends the same way
// from the link.
func TestAFailedHandoffSendsATerminateRequestAndNoVerdict(t *testing.T) {
	l, c, _ := handingPAP(t, 9)
	if err := l.provider.opened[0].Ended(journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE); err != nil {
		t.Fatal(err)
	}
	r := l.inj.one(t)
	if r.ppp != protoLCP || r.pkt.code != codeTermReq || r.fr.SessionID != c.id {
		t.Fatalf("the failed handoff's goodbye: %s", describe([]*reply{r}))
	}
	l.fe.Tick(t0.Add(3 * time.Second))
	l.fe.Tick(t0.Add(6 * time.Second))
	rs := l.inj.take(t)
	if len(rs) != 2 || rs[0].pkt.code != codeTermReq || rs[1].fr.Code != codePADT {
		t.Fatalf("the rest of the goodbye: %s", describe(rs))
	}
	if _, ok := l.context(t, c.key); ok || l.session(c.key) != nil || len(l.store.deletions) != 1 || len(l.provider.released) != 0 {
		t.Fatalf("after the failed handoff: deletions %d released %v", len(l.store.deletions), l.provider.released)
	}

	// The install refused: nothing was handed off, no verdict either.
	d := newClient(t, l, "ac-pap", 10)
	d.open()
	l.store.err = errInject
	rs = d.papRequest("alice", "secret")
	l.store.err = nil
	if len(rs) != 1 || rs[0].ppp != protoLCP || rs[0].pkt.code != codeTermReq || len(l.provider.opened) != 1 {
		t.Fatalf("install refused: %s", describe(rs))
	}
	if rs = d.ppp(protoLCP, packet{code: codeTermAck, id: rs[0].pkt.id}); len(rs) != 1 || rs[0].fr.Code != codePADT || l.session(d.key) != nil {
		t.Fatalf("install refused, after the terminate-ack: %s", describe(rs))
	}
	if n := l.fe.counted(); n["install-failures"] != 1 || n["goodbye-terminate-requests"] != 1 {
		t.Fatalf("counters %v", n)
	}
}

// ADR 0077 point 3, ADR 0071 point 5, call table rows A10 and A12: an
// established handed-off session's PPP is the far end's. Its PADT is
// the one frame the frontend acts on: checked against the record, it
// runs the routine as the peer's request with no goodbye (rfc2516
// 5.5), and the routine releases the handoff. A PADT under another
// session id is dropped. A far end that ended is answered with one
// Terminate-Request and the PADT (rfc2809 4.1.2.2).
func TestThePadtOfAnEstablishedHandedOffSessionReachesTheRoutine(t *testing.T) {
	l, c, _ := handingPAP(t, 11)
	l.provider.establish(t, 0)
	l.inj.take(t)
	c.id++
	c.padt()
	c.id--
	if _, ok := l.context(t, c.key); !ok || l.fe.counted()["dropped: padt for an unknown session"] != 1 {
		t.Fatal("a padt under another session id ended the session")
	}
	c.padt()
	l.inj.none(t)
	if _, ok := l.context(t, c.key); ok || len(l.store.deletions) != 1 {
		t.Fatal("the padt did not end the session")
	}
	if want := []string{c.key + " TERMINATE_CAUSE_USER_REQUEST"}; !slices.Equal(l.provider.released, want) {
		t.Fatalf("released %v", l.provider.released)
	}
	if n := l.fe.counted(); n["padt-received"] != 1 || n["goodbye-none"] != 1 {
		t.Fatalf("counters %v", n)
	}

	// The far end ends it: one Terminate-Request and the PADT behind
	// it (rfc2809 4.1.2.2, L2TP-RAD-39), with no wait for an Ack and
	// nothing more on the timer.
	d := newClient(t, l, "ac-pap", 12)
	d.open()
	d.papRequest("alice", "secret")
	l.provider.establish(t, 1)
	l.inj.take(t)
	if err := l.provider.opened[1].Ended(journalv1.TerminateCause_TERMINATE_CAUSE_ADMIN_RESET); err != nil {
		t.Fatal(err)
	}
	rs := l.inj.take(t)
	if len(rs) != 2 || rs[0].ppp != protoLCP || rs[0].pkt.code != codeTermReq || rs[0].fr.SessionID != d.id ||
		rs[1].fr.Code != codePADT || rs[1].fr.SessionID != d.id {
		t.Fatalf("the far end's ending: %s", describe(rs))
	}
	if n := l.fe.counted(); n["goodbye-terminate-requests"] != 1 || n["goodbye-padts"] != 1 {
		t.Fatalf("counters %v", n)
	}
	l.fe.Tick(t0.Add(time.Minute))
	l.inj.none(t)

	// A routine the store refuses is logged, the PADT still counted.
	e := newClient(t, l, "ac-pap", 13)
	e.open()
	e.papRequest("alice", "secret")
	l.provider.establish(t, 2)
	l.inj.take(t)
	l.store.err = errInject
	e.padt()
	l.store.err = nil
	if n := l.fe.counted(); n["padt-received"] != 2 {
		t.Fatalf("counters %v", n)
	}
}

// RS-7, ADR 0077 point 3: a CP restarted over the journal gives a
// handed-off session no link. The entity it builds from the record is
// the one installed, member included; an Echo-Request and an IPCP
// Configure-Request of the session are frames for no session, nothing
// is rebuilt and nothing answers; the provider's word for a session
// this life holds no link for sends nothing; the PADT still ends it
// and releases the handoff. A session restored while still handing
// off is ended with the Terminate-Requests and the PADT.
func TestARestoredHandedOffSessionGetsNoLink(t *testing.T) {
	first, c, _ := handingPAP(t, 14)
	first.provider.establish(t, 0)
	first.inj.take(t)
	installed := first.store.last(t)
	sc, _ := first.context(t, c.key)
	d := newClient(t, first, "ac-pap", 15)
	d.open()
	d.papRequest("alice", "secret")

	second := rigOver(t, first.ds, first.j, first.redisSrv.Addr(), first.store)
	if len(second.store.deletions) != 0 {
		t.Fatal("restore withdrew the installed sessions")
	}
	rebuilt := second.fe.Entity(sc, pipeline.EntityCommon{ID: installed.GetId(), Circuit: "ac-pap", ClientMAC: c.mac.String(), Services: installed.GetServices(), SrgID: installed.GetSrgId()})
	if !proto.Equal(rebuilt.GetPppoeSession(), installed) {
		t.Fatalf("rebuilt %+v, installed %+v", rebuilt, installed)
	}
	c.l = second
	c.ppp(protoLCP, packet{code: codeEchoReq, id: 1, data: be32(c.magic)})
	c.ppp(protoIPCP, packet{code: codeConfReq, id: 2, data: encodeOptions([]option{{typ: ipcpAddress, data: []byte{0, 0, 0, 0}}})})
	second.fe.HandedOff(sc)
	second.fe.Tick(t0.Add(time.Hour))
	second.inj.none(t)
	if n := second.fe.counted(); second.session(c.key) != nil || n["sessions-rebuilt"] != 0 || n["dropped: frame for an unknown session"] != 2 {
		t.Fatalf("counters %v", n)
	}
	c.padt()
	second.inj.none(t)
	if _, ok := second.context(t, c.key); ok || !slices.Equal(second.provider.released, []string{c.key + " TERMINATE_CAUSE_USER_REQUEST"}) {
		t.Fatalf("the padt after the restart: released %v", second.provider.released)
	}

	// The one still handing off: its exchange did not survive, and
	// whoever withdraws it gets the no-verdict goodbye from the record.
	if err := second.p.Terminate(d.key, journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE); err != nil {
		t.Fatal(err)
	}
	if r := second.inj.one(t); r.ppp != protoLCP || r.pkt.code != codeTermReq || r.fr.SessionID != d.id {
		t.Fatalf("the withdrawn handoff's goodbye: %s", describe([]*reply{r}))
	}
}
