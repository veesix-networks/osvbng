// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package l2tp

import (
	"bytes"
	"crypto/md5"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
)

const (
	// The peer's Assigned Tunnel ID and the UDP port it answers from,
	// which is not 1701 (rfc2661 8.1).
	lnsTunnelID = 0x2222
	lnsPort     = 40001

	lostService = journalv1.TerminateCause_TERMINATE_CAUSE_LOST_SERVICE
)

// wire is one datagram the tunnel transmitted, read back.
type wire struct {
	h   header
	m   message
	zlb bool
}

// value, u16 and u32 read one AVP of a transmitted message, the zero
// value when it is absent.
func (w wire) value(a attr) []byte {
	v, _ := w.m.value(0, a)
	return v
}

func (w wire) u16(a attr) uint16 {
	v, _ := w.m.u16(a)
	return v
}

func (w wire) u32(a attr) uint32 {
	v, _ := w.m.u32(a)
	return v
}

// bed is a tunnel with everything outside it: the host the component
// will be, the journal, a clock moved by hand, a random source that
// counts, and the peer's end of the control channel.
type bed struct {
	t   *testing.T
	cfg tunnelConfig
	tun *tunnel

	mu    sync.Mutex
	clock time.Time
	// async: the goroutine test. Every now() moves the clock by step
	// and what happens is also sent on events.
	step   time.Duration
	events chan string
	// hold, when set, stops the goroutine at its next reading of the
	// clock until it is closed.
	hold chan struct{}
	// readings counts the readings of the clock, and spun, when set, is
	// closed at reading number limit: a goroutine that reads the clock
	// that often is spinning.
	readings, limit int
	spun            chan struct{}

	// The peer: the next Ns it sends and the next of ours it expects.
	peerNs, peerNr uint16
	port           uint16

	sent []wire
	// Every tunnel record written, each made whole from the message
	// and call records the journal held when it was (kept), and how
	// many of those were written, by kind.
	records []*journalv1.L2TpTunnelRecord
	kept    replayed
	writes  map[journalv1.Kind]int
	deleted []string
	facts   []tunnelFacts
	removed []string
	ended   []failure
	up      map[string]establishedCall
	failed  map[string]failure
	down    map[string]callEnd
	info    map[string][]avp
	counts  map[string]uint64
	drops   map[string]uint64
	log     []string

	appendErr, deleteErr, applyErr error
	meta                           map[string][]byte
	metaErr                        error
	seed                           byte

	// A peer's calls as the tunnel reported them connected, and what
	// the host answers a tunnel a peer opened: no frontend, a member
	// without data sequencing, a session that cannot be placed.
	connected   map[string]connectedCall
	unserved    bool
	unsequenced bool
	sessionErr  error
}

func newBed(t *testing.T) *bed {
	t.Helper()
	b := &bed{
		t:      t,
		clock:  time.Unix(2_000_000, 0),
		port:   lnsPort,
		up:     map[string]establishedCall{},
		failed: map[string]failure{},
		down:   map[string]callEnd{},
		info:   map[string][]avp{},
		counts: map[string]uint64{},
		drops:  map[string]uint64{},
		meta:   map[string][]byte{},
		writes: map[journalv1.Kind]int{},
	}
	b.cfg = tunnelConfig{
		log:             slog.New(slog.DiscardHandler),
		id:              "l2tp-tunnel-1",
		role:            journalv1.L2TpTunnelRecord_ROLE_LAC,
		resilienceGroup: "srg-1",
		networkInstance: "wholesale",
		localAddress:    netip.MustParseAddr("192.0.2.1"),
		peerAddress:     netip.MustParseAddr("198.51.100.7"),
		// The tunnel profile's defaults: rfc2661 5.8's timers and
		// count, 6.5's 60 seconds. The idle-timeout keeps an empty
		// tunnel so a case can look at it; the cases of the idle rule
		// set their own.
		profile: tunnelProfile{
			name:                             "tp-1",
			hostName:                         "lac.example",
			helloInterval:                    60 * time.Second,
			retransmissionInterval:           time.Second,
			retransmissionCap:                16 * time.Second,
			maxRetransmissions:               5,
			maxRetransmissionsNotEstablished: 5,
			receiveWindow:                    4,
			idleTimeout:                      300 * time.Second,
		},
		assignmentID: "assign-1",
		version:      "v1.4.2",
		random:       b.random,
		journal:      b,
		serials:      newCallSerials(b),
	}
	b.cfg.ids = newIDAllocator(b.random)
	b.connected = map[string]connectedCall{}
	return b
}

// random counts: octet n of everything ever asked for is n. The first
// two octets are the tunnel id 0x0102, the next eight the Tie Breaker,
// then the Challenge when the tunnel has a secret.
func (b *bed) random(n int) []byte {
	out := make([]byte, n)
	for i := range out {
		b.seed++
		out[i] = b.seed
	}
	return out
}

func (b *bed) note(format string, args ...any) {
	s := fmt.Sprintf(format, args...)
	b.log = append(b.log, s)
	if b.events != nil {
		b.events <- s
	}
}

func (b *bed) now() time.Time {
	b.mu.Lock()
	b.clock = b.clock.Add(b.step)
	now, hold := b.clock, b.hold
	b.readings++
	if b.spun != nil && b.readings == b.limit {
		close(b.spun)
	}
	b.mu.Unlock()
	if hold != nil {
		<-hold
	}
	return now
}

func (b *bed) transmit(id string, raw []byte) {
	h, body, drop := parseHeader(raw)
	if drop != headerOK {
		b.t.Errorf("the tunnel transmitted a malformed header: %s", drop)
	}
	w := wire{h: h, zlb: len(body) == 0}
	if !w.zlb {
		var v verdict
		w.m, v, _ = parseMessage(body, b.cfg.secret)
		if v != verdictAccept {
			b.t.Errorf("the tunnel transmitted a %s the codec does not accept", w.m.typ)
		}
		// The peer takes it when it is the one it expects.
		if h.ns == b.peerNr {
			b.peerNr++
		}
	}
	b.sent = append(b.sent, w)
	if w.zlb {
		b.note("transmit ZLB")
	} else {
		b.note("transmit %s", w.m.typ)
	}
}

func (b *bed) applyTunnel(f tunnelFacts) error {
	if b.applyErr != nil {
		return b.applyErr
	}
	b.facts = append(b.facts, f)
	b.note("apply peer=%d port=%d", f.peerTunnelID, f.peerPort)
	return nil
}

func (b *bed) deleteTunnel(id string) {
	b.removed = append(b.removed, id)
	b.note("delete entity")
}

func (b *bed) tunnelEnded(id string, why failure) {
	b.ended = append(b.ended, why)
	b.note("tunnel ended %d", why)
}

func (b *bed) callEstablished(key string, c establishedCall) {
	b.up[key] = c
	b.note("established %s", key)
}

func (b *bed) callFailed(key string, why failure) {
	if _, twice := b.failed[key]; twice {
		b.t.Errorf("call %s was reported failed twice", key)
	}
	b.failed[key] = why
	b.note("failed %s %d", key, why)
}

func (b *bed) callEnded(key string, e callEnd) {
	if _, twice := b.down[key]; twice {
		b.t.Errorf("call %s was reported ended twice", key)
	}
	b.down[key] = e
	b.note("ended %s", key)
}

func (b *bed) callLinkInfo(key string, avps []avp) { b.info[key] = avps }

func (b *bed) serves() bool { return !b.unserved }

func (b *bed) sequences() bool { return !b.unsequenced }

func (b *bed) applySession(c connectedCall) error {
	if b.sessionErr != nil {
		return b.sessionErr
	}
	b.note("apply session %s", c.key)
	return nil
}

func (b *bed) callConnected(c connectedCall) {
	if _, twice := b.connected[c.key]; twice {
		b.t.Errorf("call %s was reported connected twice", c.key)
	}
	b.connected[c.key] = c
	b.note("connected %s", c.key)
}

func (b *bed) count(leaf string, n uint64) { b.counts[leaf] += n }

func (b *bed) drop(reason string) { b.drops[reason]++ }

// refusingJournal is the journal of an assembly that must write
// nothing: the bed's records are all of one tunnel and in the shape
// of ADR 0103.
type refusingJournal struct{ t *testing.T }

func (j refusingJournal) Append(rec *journalv1.Record) (uint64, error) {
	j.t.Errorf("the assembly wrote a record of kind %s and key %q", rec.GetKind(), rec.GetKey())
	return 0, nil
}

func (j refusingJournal) Delete(kind journalv1.Kind, key string) (uint64, error) {
	j.t.Errorf("the assembly deleted kind %s, key %q", kind, key)
	return 0, nil
}

func (b *bed) Append(rec *journalv1.Record) (uint64, error) {
	if b.appendErr != nil {
		return 0, b.appendErr
	}
	// ADR 0103: a message and a call are records of their own, written
	// ahead of the tunnel's. The bed keeps what the journal would hold
	// of each and lists every tunnel record made whole from them, as a
	// restore would read it at that instant (assemble).
	switch rec.GetKind() {
	case journalv1.Kind_KIND_L2TP_MESSAGE:
		if b.kept.messages == nil {
			b.kept.messages = map[string]*journalv1.L2TpMessageRecord{}
		}
		b.kept.messages[rec.GetKey()] = proto.Clone(rec.GetL2TpMessage()).(*journalv1.L2TpMessageRecord)
		b.writes[rec.GetKind()]++
		return 0, nil
	case journalv1.Kind_KIND_L2TP_CALL:
		if b.kept.calls == nil {
			b.kept.calls = map[string]*journalv1.L2TpCallRecord{}
		}
		b.kept.calls[rec.GetKey()] = proto.Clone(rec.GetL2TpCall()).(*journalv1.L2TpCallRecord)
		b.writes[rec.GetKind()]++
		return 0, nil
	}
	if rec.GetKind() != journalv1.Kind_KIND_L2TP_TUNNEL || rec.GetKey() != b.cfg.id {
		b.t.Errorf("a record of kind %s and key %q", rec.GetKind(), rec.GetKey())
	}
	if len(rec.GetL2TpTunnel().GetQueue()) > 0 || len(rec.GetL2TpTunnel().GetCalls()) > 0 {
		b.t.Errorf("a tunnel record that holds its queue or its calls inside it")
	}
	// The journal marshals inside Append; a clone is the same promise.
	r := proto.Clone(rec.GetL2TpTunnel()).(*journalv1.L2TpTunnelRecord)
	whole := replayed{tunnels: map[string]*journalv1.L2TpTunnelRecord{r.GetId(): r}, messages: b.kept.messages, calls: b.kept.calls}
	if err := assemble(refusingJournal{b.t}, slog.New(slog.DiscardHandler), whole); err != nil {
		b.t.Errorf("the record made whole: %v", err)
	}
	slices.SortFunc(r.Calls, func(x, y *journalv1.L2TpTunnelRecord_Call) int { return strings.Compare(x.GetKey(), y.GetKey()) })
	b.records = append(b.records, r)
	b.note("record state=%s ns=%d nr=%d queue=%d calls=%d", strings.TrimPrefix(r.GetState().String(), "STATE_"), r.GetNs(), r.GetNr(), len(r.GetQueue()), len(r.GetCalls()))
	return 0, nil
}

func (b *bed) Delete(kind journalv1.Kind, key string) (uint64, error) {
	if b.deleteErr != nil {
		return 0, b.deleteErr
	}
	switch kind {
	case journalv1.Kind_KIND_L2TP_MESSAGE:
		delete(b.kept.messages, key)
		return 0, nil
	case journalv1.Kind_KIND_L2TP_CALL:
		delete(b.kept.calls, key)
		return 0, nil
	}
	if kind != journalv1.Kind_KIND_L2TP_TUNNEL {
		b.t.Errorf("a deletion of kind %s", kind)
	}
	b.deleted = append(b.deleted, key)
	b.note("delete record")
	return 0, nil
}

func (b *bed) SetMeta(name string, val []byte) error {
	if b.metaErr != nil {
		return b.metaErr
	}
	b.meta[name] = val
	return nil
}

func (b *bed) GetMeta(name string) ([]byte, bool, error) {
	if b.metaErr != nil {
		return nil, false, b.metaErr
	}
	val, ok := b.meta[name]
	return val, ok, nil
}

// do has the tunnel handle one item at the bed's clock.
func (b *bed) do(it item) {
	b.t.Helper()
	b.tun.handle(b.clock, it)
	// What the goroutine arms its timer from: a tunnel with nothing due
	// would arm it in the past and spin (ADR 0087 point 13).
	if !b.tun.gone && b.tun.next().IsZero() {
		b.t.Errorf("after an item of kind %d the tunnel, in state %d, has no deadline", it.kind, b.tun.state)
	}
}

// drain handles what the entry points queued.
func (b *bed) drain() {
	b.t.Helper()
	for it, ok := b.tun.queue.take(); ok; it, ok = b.tun.queue.take() {
		b.do(it)
	}
}

// advance moves the clock by d, stopping at every instant the tunnel
// has something due, as its goroutine would.
func (b *bed) advance(d time.Duration) {
	b.t.Helper()
	target := b.clock.Add(d)
	for range 10_000 {
		at := b.tun.next()
		if b.tun.gone || at.IsZero() || at.After(target) {
			b.clock = target
			if !b.tun.gone {
				b.do(item{})
			}
			return
		}
		if at.After(b.clock) {
			b.clock = at
		}
		b.do(item{})
	}
	b.t.Fatal("the tunnel's timers never settle")
}

// open is the Local Open request: a tunnel made and its start item
// handled.
func (b *bed) open() {
	b.t.Helper()
	tun, ok := newTunnel(b.cfg, b, b.clock)
	if !ok {
		b.t.Fatal("no tunnel id")
	}
	b.tun = tun
	b.drain()
}

// peer sends one control message from the LNS: the header carries the
// id we assigned in our SCCRQ, the peer's next Ns and the Nr of what
// it has taken from us.
func (b *bed) peer(sessionID uint16, typ messageType, avps ...avp) {
	b.t.Helper()
	raw, err := message{typ: typ, avps: avps}.marshal(header{tunnelID: b.tun.localID, sessionID: sessionID, ns: b.peerNs, nr: b.peerNr}, b.cfg.secret)
	if err != nil {
		b.t.Fatal(err)
	}
	b.peerRaw(raw)
}

// peerBehind is peer with an Nr one short: the message left the LNS
// before the last message of ours reached it.
func (b *bed) peerBehind(sessionID uint16, typ messageType, avps ...avp) {
	b.t.Helper()
	raw, err := message{typ: typ, avps: avps}.marshal(header{tunnelID: b.tun.localID, sessionID: sessionID, ns: b.peerNs, nr: b.peerNr - 1}, b.cfg.secret)
	if err != nil {
		b.t.Fatal(err)
	}
	b.peerRaw(raw)
}

// settle has the peer send a Hello and the tunnel acknowledge it, so
// the last record holds an empty queue.
func (b *bed) settle() {
	b.t.Helper()
	b.peer(0, msgHello)
	b.advance(zlbDelay)
	b.take()
}

// peerAVPs sends a message whose AVP section is given octet by octet,
// for what the codec's marshal will not build.
func (b *bed) peerAVPs(avps []byte) {
	b.t.Helper()
	b.peerRaw(header{tunnelID: b.tun.localID, ns: b.peerNs, nr: b.peerNr}.marshal(avps))
}

func (b *bed) peerRaw(raw []byte) {
	b.t.Helper()
	b.peerNs++
	b.do(item{kind: itemDatagram, b: raw, port: b.port})
}

// ack is the peer's ZLB for everything it has taken.
func (b *bed) ack() {
	b.t.Helper()
	b.do(item{kind: itemDatagram, b: header{tunnelID: b.tun.localID, ns: b.peerNs, nr: b.peerNr}.marshal(nil), port: b.port})
}

// sccrpAVPs is an SCCRP with what 6.2 requires: Protocol Version 1.0,
// Framing Capabilities with both bits, a Host Name and the peer's
// Assigned Tunnel ID.
func sccrpAVPs(more ...avp) []avp {
	return append([]avp{
		avpU16(attrProtocolVersion, 0x0100),
		avpU32(attrFramingCapabilities, 0x3),
		avpOctets(attrHostName, []byte("lns.example")),
		avpU16(attrAssignedTunnelID, lnsTunnelID),
	}, more...)
}

// establish opens the tunnel and answers its SCCRQ acceptably.
func (b *bed) establish() {
	b.t.Helper()
	b.open()
	b.peer(0, msgSCCRP, sccrpAVPs()...)
	b.ack()
	b.take()
}

// The peer of a tunnel group's bed is a LAC, built from the RFC's
// numbers: the SCCRQ of 6.1 with tunnel id zero and Ns zero, the SCCCN
// of 6.3, the ICRQ of 6.6 and the ICCN of 6.8.

// newGroupBed is a bed whose tunnel a peer opens on tunnel group
// tg-1.
func newGroupBed(t *testing.T) *bed {
	t.Helper()
	b := newBed(t)
	b.cfg.role, b.cfg.circuit = journalv1.L2TpTunnelRecord_ROLE_LNS, "tg-1"
	b.cfg.assignmentID = ""
	b.cfg.profile.hostName = "lns.example"
	b.cfg.profile.sessionLimit = protocolLimit
	return b
}

// sccrqAVPs is an SCCRQ with what 6.1 requires: Protocol Version 1.0,
// a Host Name, Framing Capabilities with both bits and the peer's
// Assigned Tunnel ID.
func sccrqAVPs(more ...avp) []avp {
	return append([]avp{
		avpU16(attrProtocolVersion, 0x0100),
		avpOctets(attrHostName, []byte("lac.example")),
		avpU32(attrFramingCapabilities, 0x3),
		avpU16(attrAssignedTunnelID, lnsTunnelID),
	}, more...)
}

// request is the peer's SCCRQ arriving with tunnel id zero, as the
// component hands it over: a tunnel made for it and its accept item
// handled. over is the component's word that the peer is at its
// tunnel limit.
func (b *bed) request(over bool, avps ...avp) {
	b.t.Helper()
	raw, err := message{typ: msgSCCRQ, avps: avps}.marshal(header{}, b.cfg.secret)
	if err != nil {
		b.t.Fatal(err)
	}
	m := message{avps: avps}
	assigned, _ := m.u16(attrAssignedTunnelID)
	tun, ok := acceptTunnel(b.cfg, b, b.clock, raw, assigned, b.port, over)
	if !ok {
		b.t.Fatal("no tunnel id")
	}
	b.tun, b.peerNs = tun, 1
	b.drain()
}

// answer brings a tunnel group's tunnel up: the peer's SCCRQ, our
// SCCRP, its SCCCN with the Challenge Response when we challenged.
func (b *bed) answer() {
	b.t.Helper()
	b.request(false, sccrqAVPs()...)
	sccrp := b.one(msgSCCRP)
	var avps []avp
	if challenge, ok := sccrp.m.value(0, attrChallenge); ok {
		avps = append(avps, avpOctets(attrChallengeResponse, challengeResponse(msgSCCCN, b.cfg.secret, challenge)))
	}
	b.peer(0, msgSCCCN, avps...)
	b.state(tunnelEstablished)
}

// lacICRQ is an ICRQ with what 6.6 requires: the peer's Assigned
// Session ID and a Call Serial Number.
func lacICRQ(peerSession uint16, more ...avp) []avp {
	return append([]avp{avpU16(attrAssignedSessionID, peerSession), avpU32(attrCallSerialNumber, 4242)}, more...)
}

// lacICCN is an ICCN with what 6.8 requires: the (Tx) Connect Speed
// and a Framing Type.
func lacICCN(more ...avp) []avp {
	return append([]avp{avpU32(attrTxConnectSpeed, 100_000_000), avpU32(attrFramingType, 0x1)}, more...)
}

// ring is the peer's ICRQ and returns our session id from the ICRP
// that answers it.
func (b *bed) ring(peerSession uint16, more ...avp) uint16 {
	b.t.Helper()
	b.peer(0, msgICRQ, lacICRQ(peerSession, more...)...)
	icrp := b.one(msgICRP)
	if icrp.h.sessionID != peerSession {
		b.t.Errorf("the ICRP's header names session %d, want the peer's %d", icrp.h.sessionID, peerSession)
	}
	return icrp.u16(attrAssignedSessionID)
}

// pickUp is ring and the peer's ICCN: an established call of the
// peer's, whose key is returned.
func (b *bed) pickUp(peerSession uint16, more ...avp) string {
	b.t.Helper()
	local := b.ring(peerSession)
	b.peer(local, msgICCN, lacICCN(more...)...)
	key := lnsKey("tg-1", b.cfg.id, local)
	if _, ok := b.connected[key]; !ok {
		b.t.Fatalf("call %s did not connect", key)
	}
	return key
}

// speed is the ICCN AVP every caller supplies (6.8).
var speed = []avp{avpU32(attrTxConnectSpeed, 1_000_000_000)}

// call asks for a call for key.
func (b *bed) call(key string) {
	b.t.Helper()
	b.do(item{kind: itemOpen, key: key, iccn: speed})
}

// local is our session id of key's call.
func (b *bed) local(key string) uint16 {
	b.t.Helper()
	c, ok := b.tun.calls[key]
	if !ok {
		b.t.Fatalf("no call %s", key)
	}
	return c.local
}

// connect brings key's call up: ICRQ, the peer's ICRP with its
// session id, ICCN, the peer's acknowledgement.
func (b *bed) connect(key string, peerSession uint16) {
	b.t.Helper()
	b.call(key)
	b.peer(b.local(key), msgICRP, avpU16(attrAssignedSessionID, peerSession))
	b.ack()
	if _, ok := b.up[key]; !ok {
		b.t.Fatalf("call %s did not establish", key)
	}
	b.take()
}

// take returns the messages transmitted since the last take, ZLBs
// left out, and forgets them.
func (b *bed) take() []wire {
	var out []wire
	for _, w := range b.sent {
		if !w.zlb {
			out = append(out, w)
		}
	}
	b.sent = nil
	return out
}

// zlbs counts the ZLBs transmitted since the last take.
func (b *bed) zlbs() int {
	n := 0
	for _, w := range b.sent {
		if w.zlb {
			n++
		}
	}
	return n
}

// one returns the single message transmitted since the last take.
func (b *bed) one(typ messageType) wire {
	b.t.Helper()
	got := b.take()
	if len(got) != 1 || got[0].m.typ != typ {
		b.t.Fatalf("transmitted %s, want one %s", names(got), typ)
	}
	return got[0]
}

// none asserts nothing but ZLBs was transmitted since the last take.
func (b *bed) none() {
	b.t.Helper()
	if got := b.take(); len(got) != 0 {
		b.t.Fatalf("transmitted %s, want nothing", names(got))
	}
}

func names(ws []wire) string {
	var s []string
	for _, w := range ws {
		s = append(s, w.m.typ.String())
	}
	return "[" + strings.Join(s, " ") + "]"
}

func (b *bed) state(want tunnelState) {
	b.t.Helper()
	if b.tun.state != want {
		b.t.Errorf("tunnel state %d, want %d", b.tun.state, want)
	}
	if got := b.tun.snapshot().state; got != want {
		b.t.Errorf("snapshot state %d, want %d", got, want)
	}
}

// wantResult checks the Result Code AVP of a StopCCN or a CDN.
func wantResult(t *testing.T, w wire, want result) {
	t.Helper()
	got, ok := w.m.result()
	if !ok || got != want {
		t.Errorf("%s carries result %+v, want %+v", w.m.typ, got, want)
	}
}

func wantU16(t *testing.T, w wire, a attr, want uint16) {
	t.Helper()
	if got, ok := w.m.u16(a); !ok || got != want {
		t.Errorf("%s carries %s %d (present %t), want %d", w.m.typ, avpSpecs[a].name, got, ok, want)
	}
}

func wantU32(t *testing.T, w wire, a attr, want uint32) {
	t.Helper()
	if got, ok := w.m.u32(a); !ok || got != want {
		t.Errorf("%s carries %s %#x (present %t), want %#x", w.m.typ, avpSpecs[a].name, got, ok, want)
	}
}

// before asserts that the log holds first and then second.
func (b *bed) before(first, second string) {
	b.t.Helper()
	i := slices.IndexFunc(b.log, func(s string) bool { return strings.HasPrefix(s, first) })
	j := slices.IndexFunc(b.log, func(s string) bool { return strings.HasPrefix(s, second) })
	if i < 0 || j < 0 || i > j {
		b.t.Errorf("want %q before %q in\n%s", first, second, strings.Join(b.log, "\n"))
	}
}

// stopCCN is a StopCCN as the peer sends it (6.4): its own Assigned
// Tunnel ID and a Result Code.
func stopCCN(code uint16) []avp {
	return []avp{avpU16(attrAssignedTunnelID, lnsTunnelID), avpResult(result{code: code})}
}

// The 7.2.1 table (L2TP-156, L2TP-158, L2TP-163), every row a tunnel
// can reach: the originator's on a tunnel we open, the receiver's
// (C2, C3, C10 to C12) on one a peer opens on a tunnel group. C4 and
// C5 are for a tunnel id that finds no tunnel, which the UP drops.
func TestEveryCellOfTheControlConnectionTable(t *testing.T) {
	sccrq := sccrqAVPs()
	// request is a peer's SCCRQ and takes our SCCRP off the wire: a
	// tunnel in wait-ctl-conn.
	request := func(b *bed) { b.request(false, sccrq...); b.take() }
	cases := []struct {
		row string
		// established: the tunnel is brought up first, with a call.
		established bool
		// receiver: the tunnel is a peer's to open, which the event
		// does; it has no call.
		receiver bool
		event    func(b *bed)
		sends    messageType
		result   result
		state    tunnelState
		// What the tunnel's one call hears: nothing, failed or ended.
		failed failure
		ended  bool
	}{
		{row: "C1 idle, Local Open request: Send SCCRQ, wait-ctl-reply",
			event: func(b *bed) {}, sends: msgSCCRQ, state: tunnelWaitReply},
		{row: "C2 idle, Receive SCCRQ acceptable: Send SCCRP, wait-ctl-conn", receiver: true,
			event: func(b *bed) { b.request(false, sccrq...) }, sends: msgSCCRP, state: tunnelWaitConn},
		{row: "C3 idle, Receive SCCRQ not acceptable: Send StopCCN, Clean up", receiver: true,
			event: func(b *bed) { b.request(false, sccrq[1:]...) },
			sends: msgStopCCN, result: general(generalVendorSpecific, "missing Protocol Version"), state: tunnelStopped},
		{row: "C10 wait-ctl-conn, Receive SCCCN acceptable: established", receiver: true,
			event: func(b *bed) { request(b); b.peer(0, msgSCCCN) }, state: tunnelEstablished},
		{row: "C11 wait-ctl-conn, Receive SCCCN not acceptable: Send StopCCN, Clean up", receiver: true,
			event: func(b *bed) { request(b); b.peer(0, msgSCCCN, avp{typ: 999, m: true}) },
			sends: msgStopCCN, result: general(generalUnknownMandatoryAvp, "vendor 0 attribute 999"), state: tunnelStopped},
		{row: "C12 wait-ctl-conn, Receive SCCRP: Send StopCCN, Clean up", receiver: true,
			event: func(b *bed) { request(b); b.peer(0, msgSCCRP, sccrpAVPs()...) },
			sends: msgStopCCN, result: resultTunnelOutOfSequence, state: tunnelStopped},
		{row: "C12 wait-ctl-conn, Receive SCCRQ: Send StopCCN, Clean up", receiver: true,
			event: func(b *bed) { request(b); b.peer(0, msgSCCRQ, sccrq...) },
			sends: msgStopCCN, result: resultTunnelOutOfSequence, state: tunnelStopped},
		{row: "C16 wait-ctl-conn, Receive StopCCN: Clean up", receiver: true,
			event: func(b *bed) { request(b); b.peer(0, msgStopCCN, stopCCN(stopShuttingDown)...) },
			state: tunnelStopped},
		{row: "C6 wait-ctl-reply, Receive SCCRP acceptable: Send SCCCN, tunnel-open, established",
			event: func(b *bed) { b.take(); b.peer(0, msgSCCRP, sccrpAVPs()...) }, sends: msgSCCCN, state: tunnelEstablished},
		{row: "C7 wait-ctl-reply, Receive SCCRP not acceptable: Send StopCCN, Clean up",
			event: func(b *bed) {
				b.take()
				b.peer(0, msgSCCRP, avpU16(attrProtocolVersion, 0x0200), avpU32(attrFramingCapabilities, 0x3),
					avpOctets(attrHostName, []byte("lns.example")), avpU16(attrAssignedTunnelID, lnsTunnelID))
			}, sends: msgStopCCN, result: resultVersionUnsupported, state: tunnelStopped, failed: failTunnelRefused},
		{row: "C8 wait-ctl-reply, Receive SCCRQ, lose tie-breaker: Clean up",
			event: func(b *bed) { b.take(); b.do(item{kind: itemCollision, b: make([]byte, 8)}) },
			state: tunnelStopped, failed: failTunnelClosed},
		{row: "C9 wait-ctl-reply, Receive SCCCN: Send StopCCN, Clean up",
			event: func(b *bed) { b.take(); b.peer(0, msgSCCCN) },
			sends: msgStopCCN, result: resultTunnelOutOfSequence, state: tunnelStopped, failed: failTunnelRefused},
		{row: "C13 established, Local Open request (new call): tunnel-open", established: true,
			event: func(b *bed) { b.call("second") }, sends: msgICRQ, state: tunnelEstablished},
		{row: "C14 established, Admin Tunnel Close: Send StopCCN, Clean up", established: true,
			event: func(b *bed) { b.do(item{kind: itemClear, reply: make(chan int, 1)}) },
			sends: msgStopCCN, result: resultTunnelCleared, state: tunnelStopped, ended: true},
		{row: "C15 established, Receive SCCRQ: Send StopCCN, Clean up", established: true,
			event: func(b *bed) { b.peer(0, msgSCCRQ, sccrq...) },
			sends: msgStopCCN, result: resultTunnelOutOfSequence, state: tunnelStopped, ended: true},
		{row: "C15 established, Receive SCCRP: Send StopCCN, Clean up", established: true,
			event: func(b *bed) { b.peer(0, msgSCCRP, sccrpAVPs()...) },
			sends: msgStopCCN, result: resultTunnelOutOfSequence, state: tunnelStopped, ended: true},
		{row: "C15 established, Receive SCCCN: Send StopCCN, Clean up", established: true,
			event: func(b *bed) { b.peer(0, msgSCCCN) },
			sends: msgStopCCN, result: resultTunnelOutOfSequence, state: tunnelStopped, ended: true},
		{row: "C16 wait-ctl-reply, Receive StopCCN: Clean up",
			event: func(b *bed) { b.take(); b.peer(0, msgStopCCN, stopCCN(stopNotAuthorized)...) },
			state: tunnelStopped, failed: failStoppedInExchange},
		{row: "C16 established, Receive StopCCN: Clean up", established: true,
			event: func(b *bed) { b.peer(0, msgStopCCN, stopCCN(stopShuttingDown)...) },
			state: tunnelStopped, ended: true},
		{row: "C16 idle, Receive StopCCN: Clean up", established: true,
			event: func(b *bed) {
				b.peer(0, msgStopCCN, stopCCN(stopShuttingDown)...)
				b.peer(0, msgStopCCN, stopCCN(stopShuttingDown)...)
			}, state: tunnelStopped, ended: true},
	}
	for _, tc := range cases {
		t.Run(tc.row, func(t *testing.T) {
			b := newBed(t)
			switch {
			case tc.receiver:
				b = newGroupBed(t)
			case tc.established:
				b.establish()
				b.connect("call", 0x7001)
			default:
				b.open()
				b.call("call")
			}
			tc.event(b)
			b.state(tc.state)
			got := b.take()
			switch {
			case tc.sends == 0 && len(got) != 0:
				t.Errorf("transmitted %s, want nothing", names(got))
			case tc.sends != 0 && (len(got) == 0 || got[0].m.typ != tc.sends):
				t.Errorf("transmitted %s, want a %s first", names(got), tc.sends)
			case tc.sends == msgStopCCN:
				wantResult(t, got[0], tc.result)
				if len(got) != 1 {
					t.Errorf("transmitted %s, want the StopCCN alone", names(got))
				}
			}
			if why := b.failed["call"]; why != tc.failed {
				t.Errorf("the call failed with %d, want %d", why, tc.failed)
			}
			if _, ended := b.down["call"]; ended != tc.ended {
				t.Errorf("the call ended: %t, want %t", ended, tc.ended)
			}
		})
	}
}

// L2TP-150, reading 1: a tunnel-level message out of sequence clears
// the tunnel, with the StopCCN of row S16.
func TestATunnelMessageOutOfSequenceClearsTheTunnel(t *testing.T) {
	b := newBed(t)
	b.establish()
	b.connect("a", 0x7001)
	b.peer(0, msgSCCCN)
	wantResult(t, b.one(msgStopCCN), result{code: 7})
	b.state(tunnelStopped)
	if got := b.down["a"]; got.cause != lostService || got.received {
		t.Errorf("the session ended with %+v, want LOST_SERVICE and no result of the peer's", got)
	}
	if b.ended[0] != failTunnelClosed {
		t.Errorf("the tunnel ended with %d, want failTunnelClosed", b.ended[0])
	}
}

// L2TP-33: 4.4.1, "if the M-bit is set within the Message Type AVP
// and the Message Type is unknown to the implementation, the tunnel
// MUST be cleared. If the M-bit is not set, then the implementation
// may ignore an unknown message type."
func TestAnUnknownMandatoryMessageTypeClearsTheTunnel(t *testing.T) {
	b := newBed(t)
	b.establish()
	// Message Type AVP, M clear, Length 8, type 99.
	b.peerAVPs([]byte{0x00, 0x08, 0, 0, 0, 0, 0, 99})
	b.none()
	b.state(tunnelEstablished)
	b.advance(zlbDelay)
	if b.zlbs() != 1 {
		t.Error("the ignored message was not acknowledged")
	}
	// The same with M set.
	b.peerAVPs([]byte{0x80, 0x08, 0, 0, 0, 0, 0, 99})
	w := b.one(msgStopCCN)
	wantResult(t, w, result{code: 2, hasErr: true, err: 6, message: "unknown message type 99"})
	b.state(tunnelStopped)
}

// The SCCRQ of 6.1 with every AVP the mapping gives it.
func TestTheSccrqCarriesWhatSection61RequiresAndOurOptions(t *testing.T) {
	b := newBed(t)
	b.cfg.secret = []byte("s3cret")
	b.open()
	w := b.one(msgSCCRQ)
	if w.h.tunnelID != 0 || w.h.sessionID != 0 || w.h.ns != 0 {
		t.Errorf("header %+v, want tunnel id 0, session id 0, Ns 0", w.h)
	}
	wantU16(t, w, attrProtocolVersion, 0x0100)
	wantU16(t, w, attrAssignedTunnelID, 0x0102)
	wantU16(t, w, attrReceiveWindowSize, 4)
	if got, _ := w.m.value(0, attrHostName); string(got) != "lac.example" {
		t.Errorf("Host Name %q, want the profile's", got)
	}
	if got, _ := w.m.value(0, attrTieBreaker); !bytes.Equal(got, []byte{3, 4, 5, 6, 7, 8, 9, 10}) {
		t.Errorf("Tie Breaker %v, want the 8 random octets", got)
	}
	if got, _ := w.m.value(0, attrChallenge); len(got) != 16 || got[0] != 11 {
		t.Errorf("Challenge %v, want 16 random octets", got)
	}
	for _, a := range w.m.avps {
		// 4.4.3: the M bit of the Tie Breaker, the Firmware Revision
		// and the Vendor Name "MUST be set to 0", of the others to 1.
		want := a.typ != attrTieBreaker && a.typ != attrFirmwareRevision && a.typ != attrVendorName
		if a.m != want || a.hide {
			t.Errorf("%s has M %t and H %t", avpSpecs[a.typ].name, a.m, a.hide)
		}
	}

	// ADR 0074 point 7: the set's Tunnel-Client-Auth-ID is the Host
	// Name when it names one. A tunnel with no secret sends no
	// Challenge.
	b = newBed(t)
	b.cfg.clientName = "client.example"
	b.open()
	w = b.one(msgSCCRQ)
	if got, _ := w.m.value(0, attrHostName); string(got) != "client.example" {
		t.Errorf("Host Name %q, want the set's client name", got)
	}
	if _, ok := w.m.value(0, attrChallenge); ok {
		t.Error("a Challenge without a secret")
	}
	if b.counts["tunnels-opened"] != 1 {
		t.Errorf("tunnels-opened %d, want 1", b.counts["tunnels-opened"])
	}
}

// L2TP-45: both framing bits (4.4.3: A is 2, S is 1).
func TestFramingCapabilitiesIsSentWithBothBits(t *testing.T) {
	b := newBed(t)
	b.open()
	wantU32(t, b.one(msgSCCRQ), attrFramingCapabilities, 0x3)
}

// L2TP-47, L2TP-50: neither bearer bit.
func TestBearerCapabilitiesIsSentWithNeitherBit(t *testing.T) {
	b := newBed(t)
	b.open()
	wantU32(t, b.one(msgSCCRQ), attrBearerCapabilities, 0)
}

// L2TP-56.
func TestVendorNameIsTheBrand(t *testing.T) {
	b := newBed(t)
	b.open()
	if got := b.one(msgSCCRQ).value(attrVendorName); string(got) != "veesix ::networks" {
		t.Errorf("Vendor Name %q", got)
	}
}

// L2TP-54, reading 26.
func TestFirmwareRevisionIsMajorTimes256PlusMinor(t *testing.T) {
	for version, want := range map[string]uint16{
		"v1.4.2":   1*256 + 4,
		"2.10":     2*256 + 10,
		"255.255":  0xffff,
		"":         0,
		"dev":      0,
		"v3":       0,
		"x.1.0":    0,
		"1.y.0":    0,
		"256.0.0":  0,
		"1.256.0":  0,
		"v0.0.0":   0,
		"v12.0.99": 12 * 256,
	} {
		if got := firmwareRevision(version); got != want {
			t.Errorf("version %q gives %d, want %d", version, got, want)
		}
	}
	b := newBed(t)
	b.open()
	wantU16(t, b.one(msgSCCRQ), attrFirmwareRevision, 0x0104)
}

// Design choice 1: 1, 2, 4, 8, 16 and 16 at the defaults.
func TestTheRetentionIsOneFullRetransmissionCycle(t *testing.T) {
	p := newBed(t).cfg.profile
	if got := retransmissionCycle(p); got != 47*time.Second {
		t.Errorf("the default cycle is %s, want 47s", got)
	}
	p.maxRetransmissions = 2
	if got := retransmissionCycle(p); got != 7*time.Second {
		t.Errorf("a count of 2 gives %s, want 7s", got)
	}
}

// ADR 0070 point 2 and row C1: the record, then the entity, then the
// SCCRQ.
func TestTheTunnelEntityIsAppliedBeforeItsFirstMessage(t *testing.T) {
	b := newBed(t)
	b.open()
	want := []string{
		"record state=WAIT_CTL_REPLY ns=0 nr=0 queue=0 calls=0",
		"apply peer=0 port=0",
		"record state=WAIT_CTL_REPLY ns=1 nr=0 queue=1 calls=0",
		"transmit SCCRQ",
	}
	if !slices.Equal(b.log, want) {
		t.Errorf("the open did\n%s\nwant\n%s", strings.Join(b.log, "\n"), strings.Join(want, "\n"))
	}
	if b.facts[0] != (tunnelFacts{id: "l2tp-tunnel-1", localTunnelID: 0x0102}) {
		t.Errorf("the entity was applied with %+v", b.facts[0])
	}
	r := b.records[0]
	if r.GetId() != "l2tp-tunnel-1" || r.GetRole() != journalv1.L2TpTunnelRecord_ROLE_LAC || r.GetResilienceGroup() != "srg-1" ||
		r.GetNetworkInstance() != "wholesale" || r.GetLocalAddress() != "192.0.2.1" || r.GetPeerAddress() != "198.51.100.7" ||
		r.GetLocalTunnelId() != 0x0102 || r.GetTunnelProfile() != "tp-1" || r.GetAssignmentId() != "assign-1" ||
		r.GetCircuit() != "" || r.GetPeerReceiveWindow() != 4 || r.GetEstablishedAt() != nil {
		t.Errorf("the first record is %v", r)
	}
}

// L2TP-184, L2TP-SEC-7, row C6: the SCCRP's source port and Assigned
// Tunnel ID are learned and change the entity in place, before the
// SCCCN leaves; the record holds "established" before the SCCCN,
// which acknowledges the SCCRP (ADR 0070 point 2).
func sccrpFromAnotherPort(t *testing.T) {
	b := newBed(t)
	b.open()
	b.log = nil
	b.take()
	b.peer(0, msgSCCRP, sccrpAVPs(
		avpU16(attrReceiveWindowSize, 8),
		avpOctets(attrVendorName, []byte("an LNS")),
	)...)
	want := []string{
		"apply peer=8738 port=40001",
		"record state=ESTABLISHED ns=2 nr=1 queue=1 calls=0",
		"transmit SCCCN",
	}
	if !slices.Equal(b.log, want) {
		t.Errorf("the SCCRP did\n%s\nwant\n%s", strings.Join(b.log, "\n"), strings.Join(want, "\n"))
	}
	w := b.one(msgSCCCN)
	if w.h.tunnelID != lnsTunnelID || w.h.nr != 1 {
		t.Errorf("the SCCCN's header is %+v, want the peer's tunnel id and Nr 1", w.h)
	}
	if len(w.m.avps) != 0 {
		t.Errorf("the SCCCN carries %d AVPs, want none: the peer did not challenge", len(w.m.avps))
	}
	s := b.tun.snapshot()
	if s.peerTunnelID != lnsTunnelID || s.peerPort != lnsPort || s.peerHostName != "lns.example" || s.peerVendorName != "an LNS" ||
		s.peerReceiveWindow != 8 || s.authenticated || !s.establishedAt.Equal(b.clock) || s.localTunnelID != 0x0102 {
		t.Errorf("the snapshot is %+v", s)
	}
	r := b.records[len(b.records)-1]
	if r.GetPeerPort() != lnsPort || r.GetPeerTunnelId() != lnsTunnelID || r.GetPeerHostName() != "lns.example" ||
		r.GetPeerVendorName() != "an LNS" || r.GetPeerReceiveWindow() != 8 || !r.GetEstablishedAt().AsTime().Equal(b.clock) {
		t.Errorf("the record is %v", r)
	}
}

func TestAnSccrpFromAnotherSourcePortIsAcceptedAndThePortLearned(t *testing.T) {
	sccrpFromAnotherPort(t)
}

func TestSccrpFromAnotherPortIsAcceptedAndThePortLearned(t *testing.T) { sccrpFromAnotherPort(t) }

// A peer's strings are kept as valid UTF-8 whatever it sent.
func TestAPeersNamesAreKeptAsValidUtf8(t *testing.T) {
	b := newBed(t)
	b.open()
	b.peer(0, msgSCCRP,
		avpU16(attrProtocolVersion, 0x0100), avpU32(attrFramingCapabilities, 0x3),
		avpOctets(attrHostName, []byte{'l', 0xff}), avpU16(attrAssignedTunnelID, lnsTunnelID),
		avpOctets(attrVendorName, []byte{0xfe, 'x'}))
	if s := b.tun.snapshot(); s.peerHostName != "l�" || s.peerVendorName != "�x" {
		t.Errorf("names %q and %q", s.peerHostName, s.peerVendorName)
	}
}

// response is 4.4.3's Challenge Response: MD5 over the Message Type
// of the message that carries it, the secret and the challenge.
func response(carriedIn byte, secret string, challenge []byte) []byte {
	sum := md5.Sum(append(append([]byte{carriedIn}, secret...), challenge...))
	return sum[:]
}

// Rows C6 and C7 with a secret (5.1.1; L2TP-99).
func TestTunnelAuthenticationAsTheInitiator(t *testing.T) {
	ours := func(b *bed) []byte { return b.one(msgSCCRQ).value(attrChallenge) }
	t.Run("C6 the response matches and the peer's challenge is answered in the SCCCN", func(t *testing.T) {
		b := newBed(t)
		b.cfg.secret = []byte("s3cret")
		b.open()
		theirs := []byte("a challenge of the LNS")
		// 2 is the SCCRP's Message Type, 3 the SCCCN's.
		b.peer(0, msgSCCRP, sccrpAVPs(
			avpOctets(attrChallengeResponse, response(2, "s3cret", ours(b))),
			avpOctets(attrChallenge, theirs),
		)...)
		w := b.one(msgSCCCN)
		if got, _ := w.m.value(0, attrChallengeResponse); !bytes.Equal(got, response(3, "s3cret", theirs)) {
			t.Errorf("the SCCCN's Challenge Response is %x", got)
		}
		if !b.tun.snapshot().authenticated || !b.records[len(b.records)-1].GetAuthenticated() {
			t.Error("the tunnel is not marked authenticated")
		}
		b.state(tunnelEstablished)
	})
	refused := []struct {
		name   string
		secret string
		server string
		avps   func(challenge []byte) []avp
		result result
		why    failure
		auth   uint64
	}{
		{"S6 the response is absent", "s3cret", "", func([]byte) []avp { return sccrpAVPs() },
			result{code: 4}, failAuthentication, 1},
		{"S6 the response is wrong", "s3cret", "", func(c []byte) []avp {
			return sccrpAVPs(avpOctets(attrChallengeResponse, response(2, "another", c)))
		}, result{code: 4}, failAuthentication, 1},
		{"S7 the peer challenges and we hold no secret", "", "", func([]byte) []avp {
			return sccrpAVPs(avpOctets(attrChallenge, []byte("x")))
		}, result{code: 4}, failAuthentication, 1},
		{"S8 the Host Name is not the Tunnel-Server-Auth-ID", "", "other.example", func([]byte) []avp { return sccrpAVPs() },
			result{code: 4}, failAuthentication, 1},
		{"S13 the Assigned Tunnel ID is 0", "", "", func([]byte) []avp {
			return []avp{avpU16(attrProtocolVersion, 0x0100), avpU32(attrFramingCapabilities, 0x3),
				avpOctets(attrHostName, []byte("lns.example")), avpU16(attrAssignedTunnelID, 0)}
		}, result{code: 2, hasErr: true, err: 3}, failTunnelRefused, 0},
		{"S13 the Receive Window Size is 0", "", "", func([]byte) []avp {
			return sccrpAVPs(avpU16(attrReceiveWindowSize, 0))
		}, result{code: 2, hasErr: true, err: 3}, failTunnelRefused, 0},
		{"S14 the Host Name is missing", "", "", func([]byte) []avp {
			return []avp{avpU16(attrProtocolVersion, 0x0100), avpU32(attrFramingCapabilities, 0x3), avpU16(attrAssignedTunnelID, lnsTunnelID)}
		}, result{code: 2, hasErr: true, err: 6, message: "missing Host Name"}, failTunnelRefused, 0},
	}
	for _, tc := range refused {
		t.Run("C7 "+tc.name, func(t *testing.T) {
			b := newBed(t)
			b.cfg.secret = []byte(tc.secret)
			b.cfg.serverName = tc.server
			b.open()
			b.call("waiting")
			b.peer(0, msgSCCRP, tc.avps(ours(b))...)
			wantResult(t, b.one(msgStopCCN), tc.result)
			b.state(tunnelStopped)
			if b.failed["waiting"] != tc.why || len(b.ended) != 1 || b.ended[0] != tc.why {
				t.Errorf("the call failed with %d and the tunnel ended with %v, want %d", b.failed["waiting"], b.ended, tc.why)
			}
			if b.counts["authentication-failures"] != tc.auth || b.counts["tunnels-refused"] != 1 || b.counts["tunnels-cleared"] != 1 {
				t.Errorf("counters %v", b.counts)
			}
		})
	}
	t.Run("C6 the Host Name is the Tunnel-Server-Auth-ID", func(t *testing.T) {
		b := newBed(t)
		b.cfg.serverName = "lns.example"
		b.open()
		b.peer(0, msgSCCRP, sccrpAVPs()...)
		b.state(tunnelEstablished)
	})
}

// L2TP-44 and row S4: 7.2.1, "If the version is earlier and not
// supported, a StopCCN MUST be sent"; 4.4.2: "Error Code indicates
// highest version supported".
func anotherVersion(t *testing.T) {
	b := newBed(t)
	b.open()
	b.take()
	b.peer(0, msgSCCRP, avpU16(attrProtocolVersion, 0x0001), avpU32(attrFramingCapabilities, 0x3),
		avpOctets(attrHostName, []byte("lns.example")), avpU16(attrAssignedTunnelID, lnsTunnelID))
	w := b.one(msgStopCCN)
	wantResult(t, w, result{code: 5, hasErr: true, err: 0x0100})
	// The StopCCN is addressed with what the SCCRP taught.
	if w.h.tunnelID != lnsTunnelID {
		t.Errorf("the StopCCN's tunnel id is %d, want the peer's", w.h.tunnelID)
	}
	if b.facts[len(b.facts)-1].peerPort != lnsPort {
		t.Error("the peer's port was not learned for the StopCCN")
	}
	b.state(tunnelStopped)
}

func TestAPeerWithAnotherProtocolVersionEndsTheAttempt(t *testing.T) { anotherVersion(t) }

func TestAnSccrpWithAnotherVersionIsAnsweredWithAStopCcn(t *testing.T) { anotherVersion(t) }

// L2TP-51 to L2TP-53: 4.4.3's rules as they fall on the tunnel whose
// SCCRQ carried a Tie Breaker, which every one of ours does.
func TestTieBreakerRulesOf443(t *testing.T) {
	ours := []byte{0, 0, 0, 0, 0, 0, 0, 5}
	for _, tc := range []struct {
		rule   string
		theirs []byte
		lost   bool
	}{
		{"the lower value wins: ours is lower", []byte{0, 0, 0, 0, 0, 0, 0, 6}, false},
		{"the lower value wins: theirs is lower", []byte{0, 0, 0, 0, 0, 0, 0, 4}, true},
		{"the comparison is of the whole value", []byte{0, 0, 0, 0, 0, 0, 1, 0}, false},
		{"equal values discard both", []byte{0, 0, 0, 0, 0, 0, 0, 5}, true},
		{"one present wins over none", nil, false},
	} {
		if got := tieBreakerLost(ours, tc.theirs); got != tc.lost {
			t.Errorf("%s: lost %t, want %t", tc.rule, got, tc.lost)
		}
	}
}

// L2TP-155, L2TP-161, row C8 and row S10.
func TestAnSccrqCollisionIsResolvedByTheTieBreaker(t *testing.T) {
	// Our Tie Breaker is 03 04 05 06 07 08 09 0a.
	b := newBed(t)
	b.open()
	b.call("waiting")
	b.take()
	if !b.tun.collide([]byte{9, 0, 0, 0, 0, 0, 0, 0}) {
		t.Fatal("the collision was not queued")
	}
	b.drain()
	b.state(tunnelWaitReply)
	if len(b.failed) != 0 {
		t.Error("the winner's waiting call failed")
	}
	// The loser "MUST silently discard its tunnel": nothing is sent,
	// the entity and the record go at once.
	b.log = nil
	b.do(item{kind: itemCollision, b: []byte{1, 0, 0, 0, 0, 0, 0, 0}})
	b.none()
	if !b.tun.gone || len(b.removed) != 1 || len(b.deleted) != 1 || b.failed["waiting"] != failTunnelClosed {
		t.Errorf("gone %t, entity deletions %d, record deletions %d, the call failed with %d", b.tun.gone, len(b.removed), len(b.deleted), b.failed["waiting"])
	}
	// On an established tunnel our SCCRQ is not outstanding.
	b = newBed(t)
	b.establish()
	b.do(item{kind: itemCollision, b: []byte{1, 0, 0, 0, 0, 0, 0, 0}})
	b.state(tunnelEstablished)
}

// L2TP-115, L2TP-139, ADR 0070 point 4.
func TestAHelloIsSentAfterTheIntervalWithNoControlMessageReceived(t *testing.T) {
	b := newBed(t)
	b.establish()
	b.advance(59 * time.Second)
	b.none()
	// A control message from the peer, a ZLB included, starts the
	// interval again.
	b.ack()
	b.advance(59 * time.Second)
	b.none()
	b.advance(time.Second)
	w := b.one(msgHello)
	// 6.5: "The Session ID in a HELLO message MUST be 0"; the Message
	// Type is its only AVP (L2TP-140).
	if w.h.sessionID != 0 || w.h.tunnelID != lnsTunnelID || len(w.m.avps) != 0 {
		t.Errorf("the Hello is %+v with %d AVPs", w.h, len(w.m.avps))
	}
	b.ack()
	b.advance(60 * time.Second)
	b.one(msgHello)
	if s := b.tun.snapshot(); s.hellosSent != 2 || b.counts["hellos-sent"] != 2 {
		t.Errorf("hellos sent %d, counted %d, want 2", s.hellosSent, b.counts["hellos-sent"])
	}
	// No Hello before the tunnel is established.
	b = newBed(t)
	b.open()
	b.take()
	b.advance(time.Second)
	if got := b.take(); len(got) != 1 || got[0].m.typ != msgSCCRQ {
		t.Errorf("in wait-ctl-reply the tunnel sent %s, want the SCCRQ again", names(got))
	}
}

// L2TP-140: 6.5, "The Session ID in a HELLO message MUST be 0" and
// the Message Type is the one AVP that must be present.
func TestAHelloCarriesSessionIdZeroAndTheMessageTypeOnly(t *testing.T) {
	b := newBed(t)
	b.establish()
	b.connect("a", 0x7001)
	b.advance(60 * time.Second)
	if w := b.one(msgHello); w.h.sessionID != 0 || len(w.m.avps) != 0 {
		t.Errorf("the Hello has session id %d and %d AVPs beside its Message Type", w.h.sessionID, len(w.m.avps))
	}
}

// L2TP-138: 6.5, "A peer MUST NOT expect HELLO messages at any time
// or interval"; one that arrives is acknowledged.
func TestAPeersHelloIsAcknowledgedAndNeverExpected(t *testing.T) {
	b := newBed(t)
	b.establish()
	b.peer(0, msgHello)
	b.none()
	b.advance(zlbDelay)
	if b.zlbs() != 1 {
		t.Error("the peer's Hello was not acknowledged")
	}
	if s := b.tun.snapshot(); s.hellosReceived != 1 || b.counts["hellos-received"] != 1 || s.channel.received != 2 {
		t.Errorf("hellos received %d, counted %d, control received %d", s.hellosReceived, b.counts["hellos-received"], s.channel.received)
	}
	b.state(tunnelEstablished)
}

// L2TP-115, L2TP-139, row S18: 5.5, "if the Hello message is not
// reliably delivered then the tunnel is declared down and is reset".
// Nothing is sent, nothing retained, the sessions end.
func TestAnUndeliveredHelloClearsTheTunnel(t *testing.T) {
	b := newBed(t)
	b.establish()
	b.connect("a", 0x7001)
	// The peer falls silent. The Hello leaves at 60 s and is given up
	// 47 s later at the defaults.
	b.advance(60 * time.Second)
	b.one(msgHello)
	b.advance(47*time.Second - time.Millisecond)
	if b.tun.gone {
		t.Fatal("the tunnel was cleared before the cycle ended")
	}
	b.advance(time.Millisecond)
	if !b.tun.gone || len(b.removed) != 1 || len(b.deleted) != 1 {
		t.Fatalf("gone %t, entity deletions %d, record deletions %d", b.tun.gone, len(b.removed), len(b.deleted))
	}
	if got := b.take(); names(got) != "[HELLO HELLO HELLO HELLO HELLO]" {
		t.Errorf("after the Hello the tunnel sent %s, want its five retransmissions and nothing else", names(got))
	}
	if b.down["a"] != (callEnd{cause: lostService, by: endedByExhaustion}) || b.ended[0] != failExhausted {
		t.Errorf("a ended %+v, the tunnel ended %v", b.down["a"], b.ended)
	}
	if b.counts["retransmissions-exhausted"] != 1 || b.counts["retransmissions"] != 5 || b.counts["tunnels-cleared"] != 1 {
		t.Errorf("counters %v", b.counts)
	}
	// The tunnel id is quarantined for a cycle (L2TP-191).
	if until := b.cfg.ids.held[0x0102]; !until.Equal(b.clock.Add(47 * time.Second)) {
		t.Errorf("the tunnel id is held until %s", until)
	}
}

// Row S18 for a call still in its exchange: its owner hears the
// exhaustion, which is what puts the LNS in its dead time (ADR 0076
// point 6).
func TestExhaustionFailsTheCallsStillInTheirExchange(t *testing.T) {
	b := newBed(t)
	b.establish()
	b.connect("a", 0x7001)
	b.call("b")
	b.advance(47 * time.Second)
	if !b.tun.gone || b.down["a"].cause != lostService || b.failed["b"] != failExhausted {
		t.Errorf("gone %t, a ended %+v, b failed %d", b.tun.gone, b.down["a"], b.failed["b"])
	}
}

// ADR 0076 point 5: the count of a tunnel in its exchange.
func TestTheExchangeUsesTheNotEstablishedCount(t *testing.T) {
	b := newBed(t)
	b.cfg.profile.maxRetransmissionsNotEstablished = 2
	b.open()
	b.call("waiting")
	b.advance(7*time.Second - time.Millisecond)
	if b.tun.gone {
		t.Fatal("cleared before 7 s")
	}
	b.advance(time.Millisecond)
	if !b.tun.gone || b.failed["waiting"] != failExhausted {
		t.Errorf("gone %t, the waiting call failed with %d", b.tun.gone, b.failed["waiting"])
	}
	if got := len(b.take()); got != 3 {
		t.Errorf("the SCCRQ left %d times, want once and two retransmissions", got)
	}
}

// L2TP-117, L2TP-128: 5.7, the receiver of a StopCCN "MUST send a ZLB
// ACK ... and maintain enough control connection state to properly
// accept StopCCN retransmissions over at least a full retransmission
// cycle".
func TestAStopCcnIsAcknowledgedAndItsRetransmissionsAcceptedForOneCycle(t *testing.T) {
	b := newBed(t)
	b.establish()
	raw, _ := message{typ: msgStopCCN, avps: stopCCN(stopGeneralRequest)}.marshal(
		header{tunnelID: b.tun.localID, ns: b.peerNs, nr: b.peerNr}, nil)
	b.peerRaw(slices.Clone(raw))
	b.state(tunnelStopped)
	b.advance(zlbDelay)
	if b.zlbs() != 1 || len(b.take()) != 0 {
		t.Fatal("the StopCCN was not acknowledged with a ZLB alone")
	}
	// The record says stopped once the acknowledgement has left.
	if got := b.records[len(b.records)-1].GetState(); got != journalv1.L2TpTunnelRecord_STATE_STOPPED {
		t.Errorf("the record's state is %s", got)
	}
	// The peer lost our ZLB and retransmits, to the end of the cycle.
	for _, at := range []time.Duration{time.Second, 20 * time.Second, 25 * time.Second} {
		b.advance(at)
		b.do(item{kind: itemDatagram, b: slices.Clone(raw), port: lnsPort})
		b.advance(zlbDelay)
		if b.zlbs() != 1 || len(b.take()) != 0 {
			t.Fatalf("a retransmitted StopCCN was not acknowledged %s later", at)
		}
	}
	if b.tun.gone || len(b.deleted) != 0 {
		t.Fatal("the tunnel went before the cycle ended")
	}
	// Anything else that arrives is acknowledged and changes nothing.
	b.peer(0, msgSCCRP, sccrpAVPs()...)
	b.none()
	b.advance(time.Second)
	if !b.tun.gone || len(b.removed) != 1 || len(b.deleted) != 1 {
		t.Errorf("47 s after the StopCCN: gone %t, entity deletions %d, record deletions %d", b.tun.gone, len(b.removed), len(b.deleted))
	}
	if b.counts["duplicates-received"] != 3 {
		t.Errorf("duplicates-received %d, want 3", b.counts["duplicates-received"])
	}
}

// L2TP-128, L2TP-154, L2TP-182: 5.8, "the state and reliable delivery
// mechanisms MUST be maintained and operated for the full
// retransmission interval after the final message exchange".
func TestTheChannelRunsForOneCycleAfterAStopCcnWeSent(t *testing.T) {
	// The StopCCN is never acknowledged: it is retransmitted five
	// times, the established count whatever state the tunnel stopped
	// in, and the state goes with the cycle.
	b := newBed(t)
	b.cfg.profile.maxRetransmissionsNotEstablished = 1
	b.open()
	b.take()
	b.peer(0, msgSCCCN)
	b.one(msgStopCCN)
	b.advance(47*time.Second - time.Millisecond)
	if got := b.take(); len(got) != 5 || b.tun.gone {
		t.Fatalf("%d retransmissions of the StopCCN, gone %t; want 5 with the established count and the state kept", len(got), b.tun.gone)
	}
	b.advance(time.Millisecond)
	if !b.tun.gone || len(b.ended) != 1 {
		t.Errorf("gone %t, ended %v", b.tun.gone, b.ended)
	}

	// Acknowledged at once, the state is kept all the same, and the
	// peer's retransmission of an earlier message is acknowledged.
	b = newBed(t)
	b.establish()
	old, _ := message{typ: msgHello}.marshal(header{tunnelID: b.tun.localID, ns: b.peerNs, nr: b.peerNr}, nil)
	b.peerRaw(slices.Clone(old))
	b.do(item{kind: itemClear, reply: make(chan int, 1)})
	b.ack()
	b.take()
	b.advance(46 * time.Second)
	if b.tun.gone {
		t.Fatal("the state went before the cycle ended")
	}
	b.do(item{kind: itemDatagram, b: old, port: lnsPort})
	b.advance(zlbDelay)
	if b.zlbs() != 1 {
		t.Error("a duplicate in the retention was not acknowledged")
	}
	b.advance(time.Second)
	if !b.tun.gone {
		t.Error("the state outlived the cycle")
	}
}

// ADR 0070 point 2: "The deletion, after the retransmission cycle
// that follows a StopCCN". The entity goes with it and the tunnel id
// is quarantined for one more cycle.
func TestTheTunnelRecordIsDeletedAfterTheCycleThatFollowsAStopCcn(t *testing.T) {
	b := newBed(t)
	b.establish()
	b.do(item{kind: itemClear, reply: make(chan int, 1)})
	if got := b.records[len(b.records)-1]; got.GetState() != journalv1.L2TpTunnelRecord_STATE_STOPPED || len(got.GetQueue()) != 1 {
		t.Errorf("the record written before the StopCCN left is %v", got)
	}
	b.before("record state=STOPPED", "transmit StopCCN")
	b.ack()
	b.advance(47*time.Second - time.Millisecond)
	if len(b.deleted) != 0 || len(b.removed) != 0 {
		t.Fatal("deleted before the cycle ended")
	}
	b.advance(time.Millisecond)
	if !slices.Equal(b.deleted, []string{"l2tp-tunnel-1"}) || !slices.Equal(b.removed, []string{"l2tp-tunnel-1"}) {
		t.Errorf("record deletions %v, entity deletions %v", b.deleted, b.removed)
	}
	b.before("delete entity", "delete record")
	if until := b.cfg.ids.held[0x0102]; !until.Equal(b.clock.Add(47 * time.Second)) {
		t.Errorf("the tunnel id is held until %s, want one cycle more", until)
	}
}

// L2TP-118: 6.4, "all active sessions are implicitly cleared (without
// sending any explicit call control messages)".
func TestAStopCcnEndsEverySessionWithoutACdn(t *testing.T) {
	t.Run("received", func(t *testing.T) {
		b := newBed(t)
		b.establish()
		b.connect("a", 0x7001)
		b.connect("b", 0x7002)
		b.call("c")
		b.take()
		b.peer(0, msgStopCCN, avpU16(attrAssignedTunnelID, lnsTunnelID),
			avpResult(result{code: 2, hasErr: true, err: 4, message: "full\xff"}))
		b.none()
		want := callEnd{cause: lostService, result: result{code: 2, hasErr: true, err: 4, message: "full�"}, received: true, by: endedByStopCCN}
		if b.down["a"] != want || b.down["b"] != want {
			t.Errorf("the sessions ended with %+v and %+v, want %+v", b.down["a"], b.down["b"], want)
		}
		// Row R2: no dead time, and a call still in its exchange hears
		// the tunnel closed.
		if b.failed["c"] != failTunnelClosed || b.ended[0] != failTunnelClosed {
			t.Errorf("c failed with %d, the tunnel ended %v", b.failed["c"], b.ended)
		}
		if s := b.tun.snapshot(); s.sessions != 0 {
			t.Errorf("%d sessions left", s.sessions)
		}
		if b.counts["calls-cleared"] != 3 {
			t.Errorf("calls-cleared %d, want 3", b.counts["calls-cleared"])
		}
	})
	t.Run("sent", func(t *testing.T) {
		b := newBed(t)
		b.establish()
		b.connect("a", 0x7001)
		b.connect("b", 0x7002)
		b.do(item{kind: itemClear, reply: make(chan int, 1)})
		b.one(msgStopCCN)
		if len(b.down) != 2 || b.down["a"] != (callEnd{cause: lostService, by: endedByClear}) {
			t.Errorf("the sessions ended with %+v", b.down)
		}
	})
	// A StopCCN that is itself malformed still ends the tunnel and is
	// not answered (reading 18).
	t.Run("malformed", func(t *testing.T) {
		b := newBed(t)
		b.establish()
		b.connect("a", 0x7001)
		b.peer(0, msgStopCCN, avpU16(attrAssignedTunnelID, lnsTunnelID))
		b.none()
		b.state(tunnelStopped)
		if b.down["a"] != (callEnd{cause: lostService, by: endedByStopCCN}) {
			t.Errorf("the session ended with %+v", b.down["a"])
		}
	})
}

// L2TP-137, L2TP-60: 6.4's three AVPs, and 4.4.3's "the Assigned
// Tunnel ID AVP MUST be the same as the Assigned Tunnel ID AVP first
// sent to the receiving peer", in a StopCCN sent before the peer's id
// is known and in one sent after.
func stopCCNCarriesOurID(t *testing.T) {
	b := newBed(t)
	b.open()
	sccrq := b.one(msgSCCRQ)
	first, _ := sccrq.m.u16(attrAssignedTunnelID)
	// The peer has acknowledged the SCCRQ and not yet answered it.
	b.ack()
	b.do(item{kind: itemClear, reply: make(chan int, 1)})
	w := b.one(msgStopCCN)
	if w.h.tunnelID != 0 {
		t.Errorf("the header's tunnel id is %d before the peer assigned one", w.h.tunnelID)
	}
	wantU16(t, w, attrAssignedTunnelID, first)
	wantResult(t, w, result{code: 1})
	if len(w.m.avps) != 2 {
		t.Errorf("the StopCCN carries %d AVPs, want Assigned Tunnel ID and Result Code", len(w.m.avps))
	}

	b = newBed(t)
	b.establish()
	b.do(item{kind: itemClear, reply: make(chan int, 1)})
	w = b.one(msgStopCCN)
	if w.h.tunnelID != lnsTunnelID {
		t.Errorf("the header's tunnel id is %d, want the peer's", w.h.tunnelID)
	}
	wantU16(t, w, attrAssignedTunnelID, 0x0102)
}

func TestAStopCcnCarriesTheAssignedTunnelIdAndAResultCode(t *testing.T) { stopCCNCarriesOurID(t) }

// L2TP-159, L2TP-164, row C14, row S19.
func TestTheClearActionSendsAStopCcnAndEndsEverySession(t *testing.T) {
	b := newBed(t)
	b.establish()
	b.connect("a", 0x7001)
	b.call("b")
	b.take()
	reply := make(chan int, 1)
	b.do(item{kind: itemClear, reply: reply})
	if got := <-reply; got != 2 {
		t.Errorf("sessions-ended %d, want 2", got)
	}
	wantResult(t, b.one(msgStopCCN), result{code: 1})
	if b.down["a"].cause != lostService || b.failed["b"] != failTunnelClosed {
		t.Errorf("a ended %+v, b failed %d", b.down["a"], b.failed["b"])
	}
	// A second clear finds nothing to do.
	b.do(item{kind: itemClear, reply: reply})
	if got := <-reply; got != 0 {
		t.Errorf("a second clear ended %d sessions", got)
	}
	b.none()
	// A call that asks afterwards hears why the tunnel ended.
	b.call("late")
	if b.failed["late"] != failTunnelClosed {
		t.Errorf("the late call failed with %d", b.failed["late"])
	}
	b.none()
}

// 5.6, ADR 0075 point 4, row S20: an empty tunnel is closed at once,
// or after idle-timeout when it is set.
func TestAnEmptyTunnelIsClosedAfterTheIdleTimeout(t *testing.T) {
	t.Run("unset: at once", func(t *testing.T) {
		b := newBed(t)
		b.cfg.profile.idleTimeout = 0
		b.open()
		b.call("a")
		b.take()
		b.peer(0, msgSCCRP, sccrpAVPs()...)
		b.peer(b.local("a"), msgICRP, avpU16(attrAssignedSessionID, 0x7001))
		b.ack()
		b.take()
		b.do(item{kind: itemRelease, key: "a", cause: journalv1.TerminateCause_TERMINATE_CAUSE_USER_REQUEST})
		got := b.take()
		if names(got) != "[CDN StopCCN]" {
			t.Fatalf("transmitted %s, want the CDN and the StopCCN", names(got))
		}
		wantResult(t, got[1], result{code: 1})
		b.state(tunnelStopped)
	})
	t.Run("unset: a tunnel that comes up with no call", func(t *testing.T) {
		b := newBed(t)
		b.cfg.profile.idleTimeout = 0
		b.open()
		b.call("a")
		b.do(item{kind: itemRelease, key: "a"})
		b.take()
		b.peer(0, msgSCCRP, sccrpAVPs()...)
		if got := b.take(); names(got) != "[SCCCN StopCCN]" {
			t.Errorf("transmitted %s", names(got))
		}
	})
	t.Run("set: after the timeout, and a new call stops the clock", func(t *testing.T) {
		b := newBed(t)
		// No Hello in the way.
		b.cfg.profile.helloInterval = time.Hour
		b.establish()
		b.connect("a", 0x7001)
		b.do(item{kind: itemRelease, key: "a"})
		b.one(msgCDN)
		b.ack()
		b.advance(200 * time.Second)
		b.connect("b", 0x7002)
		b.advance(200 * time.Second)
		b.state(tunnelEstablished)
		b.do(item{kind: itemRelease, key: "b"})
		b.ack()
		b.take()
		b.advance(300*time.Second - time.Millisecond)
		b.none()
		b.advance(time.Millisecond)
		wantResult(t, b.one(msgStopCCN), result{code: 1})
	})
}

// A header that breaks 3.1 is discarded and counted (reading 21).
func TestAMalformedHeaderIsCountedAndDiscarded(t *testing.T) {
	b := newBed(t)
	b.establish()
	b.do(item{kind: itemDatagram, b: []byte{0xc8, 0x02, 0x00}, port: lnsPort})
	b.advance(time.Second)
	if b.drops["short"] != 1 || len(b.sent) != 0 {
		t.Errorf("drops %v, transmitted %d", b.drops, len(b.sent))
	}
}

// 7.1: an AVP with M clear that cannot be read is ignored and the
// message accepted.
func TestAMalformedOptionalAvpIsIgnored(t *testing.T) {
	b := newBed(t)
	b.open()
	// Firmware Revision with a value of one octet.
	bad := avp{typ: attrFirmwareRevision, value: []byte{1}}
	m, _ := message{typ: msgSCCRP, avps: sccrpAVPs()}.marshal(header{}, nil)
	b.peerAVPs(appendAVP(m[headerLen:], bad, false, bad.value))
	b.state(tunnelEstablished)
}

// The open questions of a failed journal write and a failed entity
// placement: the tunnel closes and every call's owner is told.
func TestAFailedWriteClosesTheTunnelAndTellsEveryOwner(t *testing.T) {
	boom := errors.New("journal closed")
	t.Run("the first record", func(t *testing.T) {
		b := newBed(t)
		b.appendErr = boom
		b.open()
		b.none()
		if !b.tun.gone || len(b.facts) != 0 || b.ended[0] != failLocal || len(b.removed) != 1 {
			t.Errorf("gone %t, applied %d, ended %v", b.tun.gone, len(b.facts), b.ended)
		}
	})
	t.Run("the entity", func(t *testing.T) {
		b := newBed(t)
		b.applyErr = boom
		b.open()
		b.none()
		if !b.tun.gone || b.ended[0] != failLocal || len(b.deleted) != 1 {
			t.Errorf("gone %t, ended %v, record deletions %d", b.tun.gone, b.ended, len(b.deleted))
		}
	})
	t.Run("the entity when the peer's port is learned", func(t *testing.T) {
		b := newBed(t)
		b.open()
		b.call("waiting")
		b.take()
		b.applyErr = boom
		b.peer(0, msgSCCRP, sccrpAVPs()...)
		b.none()
		if !b.tun.gone || b.failed["waiting"] != failLocal {
			t.Errorf("gone %t, the waiting call failed with %d", b.tun.gone, b.failed["waiting"])
		}
	})
	t.Run("a message of ours", func(t *testing.T) {
		b := newBed(t)
		b.establish()
		b.connect("a", 0x7001)
		b.call("b")
		b.take()
		b.appendErr = boom
		b.deleteErr = boom
		b.call("c")
		b.none()
		if !b.tun.gone || b.down["a"].cause != lostService || b.failed["b"] != failLocal || b.failed["c"] != failLocal {
			t.Errorf("gone %t, a ended %+v, b failed %d, c failed %d", b.tun.gone, b.down["a"], b.failed["b"], b.failed["c"])
		}
		if len(b.removed) != 1 {
			t.Error("the entity was not deleted")
		}
	})
	t.Run("an acknowledgement", func(t *testing.T) {
		b := newBed(t)
		b.establish()
		b.connect("a", 0x7001)
		b.appendErr = boom
		b.peer(0, msgHello)
		b.advance(zlbDelay)
		if len(b.sent) != 0 {
			t.Error("an acknowledgement left without its record")
		}
		if !b.tun.gone || b.down["a"].cause != lostService || b.ended[0] != failLocal {
			t.Errorf("gone %t, a ended %+v, ended %v", b.tun.gone, b.down["a"], b.ended)
		}
	})
	t.Run("the SCCCN, with calls waiting", func(t *testing.T) {
		b := newBed(t)
		b.open()
		b.call("w1")
		b.call("w2")
		b.take()
		b.appendErr = boom
		b.peer(0, msgSCCRP, sccrpAVPs()...)
		b.none()
		if b.failed["w1"] != failLocal || b.failed["w2"] != failLocal {
			t.Errorf("the waiting calls failed with %v", b.failed)
		}
	})
	t.Run("the first ICRQ of several waiting", func(t *testing.T) {
		b := newBed(t)
		b.open()
		b.call("w1")
		b.call("w2")
		b.take()
		// The SCCCN's record is written, the next one is not.
		b.cfg.journal = &failAfter{bed: b, left: 1}
		b.tun.cfg.journal = b.cfg.journal
		b.peer(0, msgSCCRP, sccrpAVPs()...)
		if got := b.take(); names(got) != "[SCCCN]" {
			t.Errorf("transmitted %s, want the SCCCN alone", names(got))
		}
		if b.failed["w1"] != failLocal || b.failed["w2"] != failLocal || !b.tun.gone {
			t.Errorf("the waiting calls failed with %v, gone %t", b.failed, b.tun.gone)
		}
	})
	t.Run("a Hello", func(t *testing.T) {
		b := newBed(t)
		b.establish()
		b.appendErr = boom
		b.advance(60 * time.Second)
		b.none()
		if !b.tun.gone || b.counts["hellos-sent"] != 0 {
			t.Errorf("gone %t, hellos-sent %d", b.tun.gone, b.counts["hellos-sent"])
		}
	})
	t.Run("the StopCCN", func(t *testing.T) {
		b := newBed(t)
		b.establish()
		b.connect("a", 0x7001)
		b.appendErr = boom
		b.do(item{kind: itemClear, reply: make(chan int, 1)})
		b.none()
		if !b.tun.gone || len(b.down) != 1 || len(b.ended) != 1 {
			t.Errorf("gone %t, ended sessions %d, tunnel ended %v", b.tun.gone, len(b.down), b.ended)
		}
	})
	t.Run("an acknowledgement in the retention", func(t *testing.T) {
		b := newBed(t)
		b.establish()
		b.appendErr = boom
		b.peer(0, msgStopCCN, stopCCN(stopGeneralRequest)...)
		b.advance(zlbDelay)
		if !b.tun.gone || len(b.ended) != 1 {
			t.Errorf("gone %t, ended %v", b.tun.gone, b.ended)
		}
	})
	// The codec refusing a message of ours ends the tunnel the same
	// way: a profile with no host-name cannot build an SCCRQ.
	t.Run("an SCCRQ that cannot be built", func(t *testing.T) {
		b := newBed(t)
		b.cfg.profile.hostName = ""
		b.open()
		b.none()
		if !b.tun.gone || b.counts["tunnels-opened"] != 0 {
			t.Errorf("gone %t, tunnels-opened %d", b.tun.gone, b.counts["tunnels-opened"])
		}
	})
}

// failAfter is a journal that takes left more writes of the tunnel,
// each its record and the message and call records ahead of it (ADR
// 0103), and then fails.
type failAfter struct {
	*bed
	left int
}

func (f *failAfter) Append(rec *journalv1.Record) (uint64, error) {
	if f.left == 0 {
		return 0, errors.New("journal closed")
	}
	if rec.GetKind() == journalv1.Kind_KIND_L2TP_TUNNEL {
		f.left--
	}
	return f.bed.Append(rec)
}

// The snapshot is what the state list shows, without a lock: the
// channel's counters and the sessions.
func TestTheSnapshotFollowsEveryItem(t *testing.T) {
	b := newBed(t)
	b.open()
	if s := b.tun.snapshot(); s.state != tunnelWaitReply || s.channel.sent != 1 || s.sessions != 0 || s.peerReceiveWindow != 4 {
		t.Errorf("after the open %+v", s)
	}
	b.call("a")
	b.advance(time.Second)
	if s := b.tun.snapshot(); s.sessions != 1 || s.channel.retransmissions != 1 {
		t.Errorf("after a retransmission %+v", s)
	}
	b.peer(0, msgSCCRP, sccrpAVPs()...)
	// The peer sends its next message twice and then one ahead.
	raw, _ := message{typ: msgHello}.marshal(header{tunnelID: b.tun.localID, ns: b.peerNs, nr: b.peerNr}, nil)
	b.peerRaw(slices.Clone(raw))
	b.do(item{kind: itemDatagram, b: raw, port: lnsPort})
	ahead, _ := message{typ: msgHello}.marshal(header{tunnelID: b.tun.localID, ns: b.peerNs + 3, nr: b.peerNr}, nil)
	b.do(item{kind: itemDatagram, b: ahead, port: lnsPort})
	s := b.tun.snapshot()
	if s.channel.duplicates != 1 || s.channel.outOfOrder != 1 || s.channel.received != 2 || s.channel.sent != 3 {
		t.Errorf("channel counters %+v", s.channel)
	}
	if b.counts["retransmissions"] != 1 || b.counts["duplicates-received"] != 1 || b.counts["out-of-order-received"] != 1 {
		t.Errorf("component counters %v", b.counts)
	}
}

// ADR 0070 point 3: the goroutine is a loop over handle and nothing
// else. Wired once: the queue, the timer, the end.
func TestTheGoroutineHandlesItemsAndTimersInOrder(t *testing.T) {
	// A clock that stands still: nothing is due, so only items move
	// the tunnel.
	b := newBed(t)
	b.events = make(chan string, 256)
	await := func(want string) {
		t.Helper()
		for got := range b.events {
			if strings.HasPrefix(got, want) {
				return
			}
		}
	}
	tun, _ := newTunnel(b.cfg, b, b.clock)
	b.tun = tun
	go tun.run()
	await("transmit SCCRQ")
	raw, _ := message{typ: msgSCCRP, avps: sccrpAVPs()}.marshal(header{tunnelID: tun.localID, nr: 1}, nil)
	if !tun.deliver(raw, lnsPort) {
		t.Fatal("the SCCRP was not queued")
	}
	await("transmit SCCCN")
	if !tun.open("a", nil, speed) {
		t.Fatal("the call was not queued")
	}
	await("transmit ICRQ")
	if !tun.release("a", lostService) {
		t.Fatal("the release was not queued")
	}
	// The CDN is recorded and waits for the window: this peer has
	// acknowledged nothing since its SCCRP.
	await("record state=ESTABLISHED ns=4")
	if n, ok := tun.clear(); !ok || n != 0 {
		t.Errorf("clear ended %d sessions, ok %t", n, ok)
	}
	// The goroutine is held at the clock while the stop and a call
	// behind it are queued: the call is never handled, and is answered.
	hold := make(chan struct{})
	b.mu.Lock()
	b.hold = hold
	b.mu.Unlock()
	tun.queue.put(item{kind: itemHalt})
	if !tun.open("late", nil, speed) {
		t.Fatal("the late call was not queued")
	}
	close(hold)
	tun.halt()
	if b.failed["late"] != failTunnelClosed {
		t.Errorf("the call queued behind the stop was answered with %d", b.failed["late"])
	}
	if got := tun.snapshot().state; got != tunnelStopped {
		t.Errorf("the snapshot's state is %d after the clear", got)
	}
	// Row S21: a stop deletes nothing.
	if len(b.deleted) != 0 || len(b.removed) != 0 {
		t.Error("a halted tunnel deleted its record or its entity")
	}
	if tun.open("b", nil, speed) || tun.deliver(raw, lnsPort) || tun.release("a", lostService) || tun.collide(nil) {
		t.Error("a tunnel that is gone took an item")
	}
	if _, ok := tun.clear(); ok {
		t.Error("a tunnel that is gone took a clear")
	}

	// A clock that jumps a minute at every reading: every wait is over
	// before it starts, so the timer alone drives the SCCRQ through its
	// retransmissions to exhaustion and the goroutine ends by itself.
	b = newBed(t)
	b.events = make(chan string, 256)
	b.step = time.Minute
	tun, _ = newTunnel(b.cfg, b, b.clock)
	b.tun = tun
	go tun.run()
	<-tun.done
	close(b.events)
	sent := 0
	for e := range b.events {
		if e == "transmit SCCRQ" {
			sent++
		}
	}
	if sent != 6 || !slices.Equal(b.ended, []failure{failExhausted}) {
		t.Errorf("the SCCRQ left %d times and the tunnel ended %v; want 6 and exhaustion", sent, b.ended)
	}
}

// What the goroutine never handled is answered when it ends.
func TestItemsLeftInTheQueueAreAnswered(t *testing.T) {
	b := newBed(t)
	b.establish()
	reply := make(chan int, 1)
	b.tun.open("late", nil, speed)
	b.tun.queue.put(item{kind: itemClear, reply: reply})
	b.tun.deliver(nil, 0)
	for _, it := range b.tun.queue.close() {
		b.tun.abandon(it)
	}
	if b.failed["late"] != failTunnelClosed || <-reply != 0 {
		t.Errorf("the open was answered with %d", b.failed["late"])
	}
}

// No tunnel id free: the open is refused before anything exists.
func TestATunnelIsNotMadeWithoutAnId(t *testing.T) {
	b := newBed(t)
	for id := 1; id <= 0xffff; id++ {
		b.cfg.ids.claim(uint16(id))
	}
	if _, ok := newTunnel(b.cfg, b, b.clock); ok {
		t.Error("a tunnel was made with every id in use")
	}
}
