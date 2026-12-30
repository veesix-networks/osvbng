// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pppoe

import (
	"bytes"
	"encoding/binary"
	"net"
	"strings"
	"testing"
	"time"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
)

// establish runs a client on a NONE-profile circuit to an installed
// session: discovery, LCP, IPCP.
func establish(t *testing.T, c *client) {
	t.Helper()
	rs := c.open()
	if len(rs) != 2 || rs[0].pkt.code != codeConfAck || rs[1].ppp != protoIPCP {
		t.Fatalf("lcp open answered with %d frames", len(rs))
	}
	if _, final := c.ipcp(rs[1]); len(final) != 1 || final[0].pkt.code != codeConfAck {
		t.Fatalf("ipcp final %+v", final)
	}
	if s := c.l.session(c.key); s == nil || !s.installed {
		t.Fatal("session not installed")
	}
}

// ADR 0065 point 3 (LB-18, LB-25; TR-459 4.4.8, 4.5.47.1; rfc2516 5.2,
// 5.3, sec 9): with the circuit's port in two groups the PADO leaves
// from the chosen group's active member naming the group, whichever
// member's copy of the PADI arrived; the AC-Cookie carries the group to
// the PADR with nothing kept in between and is authenticated, so a host
// cannot move itself; the PADS and the LCP that follows leave from the
// same group, and the copy of a PADR another member punted is dropped.
func TestDiscoveryOnAPortInTwoGroupsFollowsThePlacedGroup(t *testing.T) {
	l := rig(t)
	if err := commit(t, l.ds, `{"access": {"resilience-groups": {"resilience-group": [
	  {"config": {"name": "srg-2", "virtual-mac": "02:00:5e:00:01:02", "active-member": "up2"},
	   "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access2"]}}, {"config": {"user-plane": "up2", "logical-port": ["access2"]}}]}}]}}}`); err != nil {
		t.Fatal(err)
	}
	// raw is the frames injected since the last take, with the UP and
	// the group each names.
	raw := func() []injected {
		out := l.inj.frames
		l.inj.frames = nil
		return out
	}
	discover := func(c *client, up string, code uint8) []injected {
		tags := []Tag{{Type: tagServiceName}, {Type: tagHostUniq, Value: c.hostUniq}}
		if code == codePADR {
			tags = append(tags, Tag{Type: tagACCookie, Value: c.cookie})
		}
		l.puntFrom(up, c.acID, cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY, c.mac, BuildDiscovery(code, 0, tags))
		return raw()
	}
	cookieOf := func(in injected) []byte {
		fr, err := Parse(ether(net.HardwareAddr{2, 0, 0, 0, 0, 1}, acMAC, etherDiscovery, in.frame.GetPayload()))
		if err != nil {
			t.Fatal(err)
		}
		c, _ := fr.Tag(tagACCookie)
		return c
	}
	// The first subscriber: no session anywhere, the tie goes to srg-1.
	// The copy up2 punted is the other member's and draws nothing; up1's
	// draws the PADO.
	one := newClient(t, l, "ac-g", 1)
	if out := discover(one, "up2", codePADI); len(out) != 0 {
		t.Fatalf("the other member's padi was answered: %+v", out)
	}
	out := discover(one, "up1", codePADI)
	if len(out) != 1 || out[0].up != "up1" || out[0].frame.GetSrgId() != "srg-1" {
		t.Fatalf("pado: %+v", out)
	}
	one.cookie = cookieOf(out[0])
	if !bytes.HasSuffix(one.cookie, []byte("srg-1")) {
		t.Fatalf("the cookie carries %q", one.cookie[20:])
	}
	// The PADR's copy from up2 is another group's member's: dropped.
	if out := discover(one, "up2", codePADR); len(out) != 0 {
		t.Fatalf("the other member's padr was answered: %+v", out)
	}
	// From up1: the PADS, through up1 naming srg-1. The first LCP
	// Configure-Request waits for the host's first frame (ADR 0146).
	out = discover(one, "up1", codePADR)
	if len(out) != 1 || out[0].up != "up1" || out[0].frame.GetSrgId() != "srg-1" {
		t.Fatalf("pads: %+v", out)
	}
	if s := l.session(one.key); s == nil || s.group != "srg-1" {
		t.Fatalf("the link's group: %+v", s)
	}
	// The second host: the first link is on its way to a session in
	// srg-1 and counts, so this one is placed in srg-2, whose active
	// member's copy of the PADI is the one answered.
	two := newClient(t, l, "ac-g", 2)
	if out := discover(two, "up1", codePADI); len(out) != 0 {
		t.Fatalf("up1's copy of a padi placed in srg-2 was answered: %+v", out)
	}
	out = discover(two, "up2", codePADI)
	if len(out) != 1 || out[0].up != "up2" || out[0].frame.GetSrgId() != "srg-2" {
		t.Fatalf("pado for the second host: %+v", out)
	}
	honest := cookieOf(out[0])
	// A cookie rewritten to the other group fails its HMAC.
	two.cookie = append(append([]byte{}, honest[:20]...), "srg-1"...)
	if out := discover(two, "up1", codePADR); len(out) != 0 {
		t.Fatalf("a forged group was accepted: %+v", out)
	}
	if n := l.fe.counted()["dropped: padr cookie"]; n != 1 {
		t.Fatalf("dropped padr cookies %d", n)
	}
	// A timer's packet for the first link (a Configure-Request
	// retransmitted with no frame to answer) leaves through its group's
	// active member too.
	l.now = l.now.Add(4 * time.Second)
	l.fe.Tick(l.now)
	for _, in := range raw() {
		if in.frame.GetClientMac() == one.mac.String() && (in.up != "up1" || in.frame.GetSrgId() != "srg-1") {
			t.Fatalf("a timer's packet through %s naming %q", in.up, in.frame.GetSrgId())
		}
	}
}

// rfc2516 5.4; ADR 0065 point 3 (pendingPlacement; vbng #513): the
// Service-Name-Error ends the discovery it answers and no more. A host
// whose link of an earlier discovery is on its way keeps that link's
// placement, so the link goes on counting for its group: with one
// attempt in each group the next host's tie goes to srg-1, where a
// link that lost its placement would have left srg-2 the emptier.
func TestAServiceNameErrorLeavesALinksPlacement(t *testing.T) {
	l := rig(t)
	if err := commit(t, l.ds, twoGroups); err != nil {
		t.Fatal(err)
	}
	disc := cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY
	padi := func(c *client, up string) *reply {
		t.Helper()
		l.puntFrom(up, "ac-gl", disc, c.mac, BuildDiscovery(codePADI, 0, []Tag{{Type: tagServiceName}, {Type: tagHostUniq, Value: c.hostUniq}}))
		pado := l.inj.one(t)
		if pado.fr.Code != codePADO || pado.up != up {
			t.Fatalf("pado %+v through %s, want %s", pado.fr, pado.up, up)
		}
		return pado
	}
	padi(newClient(t, l, "ac-gl", 1), "up1")
	linked := newClient(t, l, "ac-gl", 2)
	linked.cookie, _ = padi(linked, "up2").fr.Tag(tagACCookie)
	padr := func(name string) []*reply {
		l.puntFrom("up2", "ac-gl", disc, linked.mac, BuildDiscovery(codePADR, 0, []Tag{{Type: tagServiceName, Value: []byte(name)}, {Type: tagHostUniq, Value: linked.hostUniq}, {Type: tagACCookie, Value: linked.cookie}}))
		return l.inj.take(t)
	}
	if rs := padr(""); len(rs) != 1 || rs[0].fr.Code != codePADS || rs[0].fr.SessionID == 0 {
		t.Fatalf("padr answered with %s", describe(rs))
	}
	if rs := padr("tv"); len(rs) != 1 || rs[0].fr.SessionID != 0 || rs[0].fr.count(tagServiceNameError) != 1 {
		t.Fatalf("the unlisted name answered with %s", describe(rs))
	}
	if s := l.session(linked.key); s == nil || s.group != "srg-2" {
		t.Fatalf("the link after the error: %+v", s)
	}
	padi(newClient(t, l, "ac-gl", 3), "up1")
}

// twoGroups puts access2 in a second group, srg-2 with up2 active, so
// every circuit on the port has two candidates, and adds ac-gl, a
// circuit on the port under the ACCEPT_LISTED profile.
const twoGroups = `{"access": {
  "circuits": {"circuit": [
    {"config": {"id": "ac-gl", "punt-protocol": ["PPPOE_DISCOVERY", "PPPOE_SESSION"], "unnumbered-interface": "ci-lo0", "subscriber-profile": "homes", "pppoe-profile": "listed"},
     "handover": {"config": {"parent-type": "PORT", "port": "access2"}, "tags": {"tag": [{"config": {"position": 1, "vid": 208}}]}}}]},
  "resilience-groups": {"resilience-group": [
    {"config": {"name": "srg-2", "virtual-mac": "02:00:5e:00:01:02", "active-member": "up2"},
     "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access2"]}}, {"config": {"user-plane": "up2", "logical-port": ["access2"]}}]}}]}}}`

// ADR 0065 point 3 (stage 2b; rfc2516 sec 9: the PADO holds no state,
// the AC-Cookie carries the group to the PADR): a PADR whose cookie
// names a group the circuit is no longer a candidate of, the operator
// having narrowed the circuit's resilience-groups between the PADO and
// the PADR, is refused at the place stage: nothing is sent, no link is
// made and it is counted as a refused placement, where the other
// member's copy of a frame is dropped in silence and not counted here.
func TestPadrIsRefusedWhenItsCookiesGroupIsNoLongerTheCircuits(t *testing.T) {
	l := rig(t)
	if err := commit(t, l.ds, twoGroups); err != nil {
		t.Fatal(err)
	}
	if err := commit(t, l.ds, `{"access": {"resilience-groups": {"resilience-group": [
	  {"config": {"name": "srg-3", "virtual-mac": "02:00:5e:00:01:03", "active-member": "up2"},
	   "members": {"member": [{"config": {"user-plane": "up1", "logical-port": ["access2"]}}, {"config": {"user-plane": "up2", "logical-port": ["access2"]}}]}}]}}}`); err != nil {
		t.Fatal(err)
	}
	c := newClient(t, l, "ac-g", 1)
	rs := c.padi()
	if len(rs) != 1 || rs[0].fr.Code != codePADO || rs[0].up != "up1" {
		t.Fatalf("pado: %s", describe(rs))
	}
	c.cookie, _ = rs[0].fr.Tag(tagACCookie)
	if !bytes.HasSuffix(c.cookie, []byte("srg-1")) {
		t.Fatalf("the cookie carries %q", c.cookie[20:])
	}
	if err := commit(t, l.ds, `{"access": {"circuits": {"circuit": [{"config": {"id": "ac-g", "resilience-groups": ["srg-2", "srg-3"]}}]}}}`); err != nil {
		t.Fatal(err)
	}
	if rs := c.padr(); len(rs) != 0 {
		t.Fatalf("a padr for a group the circuit left was answered: %s", describe(rs))
	}
	if n := l.fe.counted(); n["refused: placement"] != 1 || n["pads-sent"] != 0 {
		t.Fatalf("counters %v", n)
	}
	if l.session(c.key) != nil {
		t.Fatal("a refused placement made a session")
	}
}

// ADR 0065 point 3 (stage 2b, LB-25; rfc2516 5.4, 5.5, sec 6): on a
// port in two groups the copy of a frame that the member not active
// for the subscriber's group punted goes no further, whatever the
// frame: a PADR naming a service the AC does not offer draws no PADS
// with Service-Name-Error, a session frame does not reach the
// automaton and a PADT does not end the session. The same frame from
// the group's active member is served.
func TestTheOtherMembersCopyIsDroppedAtEveryStepOfALink(t *testing.T) {
	l := rig(t)
	if err := commit(t, l.ds, twoGroups); err != nil {
		t.Fatal(err)
	}
	disc, sess := cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY, cpriv1.Protocol_PROTOCOL_PPPOE_SESSION

	// The unlisted service name: placed in srg-1 by the PADI, whose
	// active is up1.
	listed := newClient(t, l, "ac-gl", 1)
	rs := listed.padi()
	if len(rs) != 1 || rs[0].fr.Code != codePADO || rs[0].up != "up1" {
		t.Fatalf("pado: %s", describe(rs))
	}
	listed.cookie, _ = rs[0].fr.Tag(tagACCookie)
	tv := BuildDiscovery(codePADR, 0, []Tag{{Type: tagServiceName, Value: []byte("tv")}, {Type: tagHostUniq, Value: listed.hostUniq}, {Type: tagACCookie, Value: listed.cookie}})
	l.puntFrom("up2", "ac-gl", disc, listed.mac, tv)
	l.inj.none(t)
	if n := l.fe.counted()["pads-service-name-errors"]; n != 0 {
		t.Fatalf("the other member's padr counted %d service name errors", n)
	}
	l.puntFrom("up1", "ac-gl", disc, listed.mac, tv)
	if pads := l.inj.one(t); pads.up != "up1" || pads.fr.Code != codePADS || pads.fr.SessionID != 0 || pads.fr.count(tagServiceNameError) != 1 {
		t.Fatalf("pads %+v", pads.fr)
	}

	// The refused discovery gave its placement back with the error
	// (vbng #513): the next host finds the port empty and the tie goes
	// to srg-1 again, where an attempt still counted for srg-1 would
	// have sent it to srg-2 and dropped up1's copy.
	next := newClient(t, l, "ac-g", 3)
	l.puntFrom("up1", "ac-g", disc, next.mac, BuildDiscovery(codePADI, 0, []Tag{{Type: tagServiceName}, {Type: tagHostUniq, Value: next.hostUniq}}))
	if pado := l.inj.one(t); pado.fr.Code != codePADO || pado.up != "up1" {
		t.Fatalf("the host after the refused one: pado %+v through %s", pado.fr, pado.up)
	}

	// A link past discovery. That host's attempt counts for srg-1, so
	// the rule places this one in srg-2, whose active is up2: here
	// up1's copy is the other member's.
	c := newClient(t, l, "ac-g", 2)
	l.puntFrom("up2", "ac-g", disc, c.mac, BuildDiscovery(codePADI, 0, []Tag{{Type: tagServiceName}, {Type: tagHostUniq, Value: c.hostUniq}}))
	pado := l.inj.one(t)
	if pado.fr.Code != codePADO || pado.up != "up2" {
		t.Fatalf("pado %+v through %s", pado.fr, pado.up)
	}
	c.cookie, _ = pado.fr.Tag(tagACCookie)
	l.puntFrom("up2", "ac-g", disc, c.mac, BuildDiscovery(codePADR, 0, []Tag{{Type: tagServiceName}, {Type: tagHostUniq, Value: c.hostUniq}, {Type: tagACCookie, Value: c.cookie}}))
	rs = l.inj.take(t)
	if len(rs) != 1 || rs[0].fr.Code != codePADS {
		t.Fatalf("padr answered with %s", describe(rs))
	}
	c.id = rs[0].fr.SessionID
	if s := l.session(c.key); s == nil || s.group != "srg-2" {
		t.Fatalf("the link's group: %+v", s)
	}

	// The client's Configure-Request: up1's copy is not answered and
	// does not bring LCP up, up2's draws our own request and the
	// Configure-Ack (ADR 0146).
	opts := []option{{typ: optMRU, data: be16(pppoeMRU)}, {typ: optMagic, data: be32(c.magic)}}
	req := BuildSession(c.id, protoLCP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions(opts)}.encode())
	l.puntFrom("up1", "ac-g", sess, c.mac, req)
	l.inj.none(t)
	l.puntFrom("up2", "ac-g", sess, c.mac, req)
	if rs = l.inj.take(t); len(rs) != 2 || rs[0].up != "up2" || rs[0].pkt.code != codeConfReq || rs[1].up != "up2" || rs[1].ppp != protoLCP || rs[1].pkt.code != codeConfAck {
		t.Fatalf("up2's configure-request answered with %s", describe(rs))
	}

	// The PADT: up1's copy leaves the session as it was, up2's ends it.
	padt := BuildDiscovery(codePADT, c.id, nil)
	l.puntFrom("up1", "ac-g", disc, c.mac, padt)
	l.inj.none(t)
	if s := l.session(c.key); s == nil || s.id != c.id {
		t.Fatalf("the other member's padt touched the session: %+v", s)
	}
	if n := l.fe.counted(); n["padt-received"] != 0 || n["dropped: padt for an unknown session"] != 0 {
		t.Fatalf("counters %v", n)
	}
	l.puntFrom("up2", "ac-g", disc, c.mac, padt)
	if l.session(c.key) != nil {
		t.Fatal("the active member's padt did not end the session")
	}
	if n := l.fe.counted()["padt-received"]; n != 1 {
		t.Fatalf("padt-received %d", n)
	}
}

// rfc2516 sec 4 and 8: VER and TYPE MUST be 0x1 and the ethertypes
// identify the protocol; LENGTH bounds the payload; a discovery frame
// never carries the session code and a session frame MUST carry
// 0x00; App A: End-Of-List MUST have length zero and a tag that runs
// beyond the payload is malformed. Every such frame is dropped and
// counted, never guessed at.
func TestDiscoveryParseRejectsBadVersionTypeAndLength(t *testing.T) {
	mac := net.HardwareAddr{2, 0, 0, 0, 0, 1}
	good := BuildDiscovery(codePADI, 0, []Tag{{Type: tagServiceName}})
	cases := []struct {
		name  string
		frame []byte
		want  string
	}{
		{"short", []byte{1, 2, 3}, "short frame"},
		{"truncated tag", append(append(append([]byte{}, mac...), mac...), 0x81, 0x00, 0x00), "truncated vlan tag"},
		{"not pppoe", ether(mac, mac, 0x0800, good), "not pppoe"},
		{"truncated header", ether(mac, mac, etherDiscovery, good[:3]), "truncated pppoe header"},
		{"version", ether(mac, mac, etherDiscovery, append([]byte{0x21}, good[1:]...)), "not pppoe version 1"},
		{"length", ether(mac, mac, etherDiscovery, append(append([]byte{}, good[:4]...), 0x10, 0x00)), "exceeds the frame"},
		{"discovery with session code", ether(mac, mac, etherDiscovery, BuildSession(1, protoLCP, nil)), "session code"},
		{"session with discovery code", ether(mac, mac, etherSession, good), "session frame with code"},
		{"tag header", ether(mac, mac, etherDiscovery, BuildDiscovery(codePADI, 0, nil)[:6]), ""},
		{"end of list with length", ether(mac, mac, etherDiscovery, append(BuildDiscovery(codePADI, 0, nil), 0, 0, 0, 1)), ""},
		{"tag beyond payload", ether(mac, mac, etherDiscovery, append(BuildDiscovery(codePADI, 0, nil), 1, 1, 0, 9, 0)), ""},
	}
	for _, c := range cases {
		_, err := Parse(c.frame)
		if c.want == "" {
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
	// The last three are malformed tag lists; their frames need a
	// correct LENGTH to reach the tag parser.
	for _, tail := range [][]byte{{1, 1, 0}, {0, 0, 0, 1}, {1, 1, 0, 9, 0}} {
		p := append(BuildDiscovery(codePADI, 0, nil), tail...)
		binary.BigEndian.PutUint16(p[4:6], uint16(len(tail)))
		if _, err := Parse(ether(mac, mac, etherDiscovery, p)); err == nil {
			t.Errorf("malformed tags %x accepted", tail)
		}
	}
	// Through the frontend each is counted and dropped.
	l := rig(t)
	l.punt("ac-1", cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY, mac, append([]byte{0x21}, good[1:]...))
	l.inj.none(t)
	if l.fe.counted()["unparseable"] != 1 {
		t.Fatal("not counted")
	}
}

// rfc2516 sec 5: a tag of unknown TAG_TYPE MUST be ignored; App A
// 0x0000: End-Of-List ends the list and is never required. A PADI with
// an unknown tag before an End-Of-List followed by anything is served
// and the unknown tag is not echoed.
func TestUnknownTagsAreIgnoredAndEndOfListEndsTheParse(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-1", 1)
	p := BuildDiscovery(codePADI, 0, []Tag{{Type: tagServiceName}, {Type: 0x7777, Value: []byte("x")}, {Type: tagHostUniq, Value: c.hostUniq}})
	p = append(p, 0, 0, 0, 0, 0xde, 0xad)
	binary.BigEndian.PutUint16(p[4:6], uint16(len(p)-headerLen))
	l.punt("ac-1", cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY, c.mac, p)
	pado := l.inj.one(t)
	if pado.fr.Code != codePADO || pado.fr.count(0x7777) != 0 {
		t.Fatalf("pado %+v", pado.fr.Tags)
	}
	if hu, _ := pado.fr.Tag(tagHostUniq); string(hu) != string(c.hostUniq) {
		t.Fatal("host-uniq after the unknown tag not echoed")
	}
}

// rfc2516 5.1: a PADI carries SESSION_ID 0, exactly one Service-Name
// and at most 1484 octets with the header; 5.3: a PADR carries
// SESSION_ID 0 and exactly one Service-Name. One failing a rule is
// dropped and counted, never answered.
func TestPadiRulesAreValidated(t *testing.T) {
	l := rig(t)
	mac := net.HardwareAddr{2, 0, 0, 0, 0, 1}
	big := make([]byte, 1480)
	for _, p := range [][]byte{
		BuildDiscovery(codePADI, 7, []Tag{{Type: tagServiceName}}),
		BuildDiscovery(codePADI, 0, []Tag{{Type: tagServiceName}, {Type: tagServiceName, Value: []byte("b")}}),
		BuildDiscovery(codePADI, 0, []Tag{{Type: tagHostUniq, Value: []byte{1}}}),
		BuildDiscovery(codePADI, 0, []Tag{{Type: tagServiceName}, {Type: tagHostUniq, Value: big}}),
		BuildDiscovery(codePADR, 7, []Tag{{Type: tagServiceName}}),
		BuildDiscovery(codePADR, 0, nil),
		BuildDiscovery(codePADO, 0, []Tag{{Type: tagServiceName}}),
	} {
		l.punt("ac-1", cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY, mac, p)
	}
	l.inj.none(t)
	if n := l.fe.counted(); n["dropped: malformed padi"] != 4 || n["dropped: malformed padr"] != 2 || n["dropped: unexpected discovery code"] != 1 {
		t.Fatalf("counters %v", n)
	}
}

// rfc2516 App A 0x0104 and sec 9: the cookie is regenerable from the
// PADR's own MAC, circuit and arrival; a PADR without one, with one
// altered, with another host's, or with one older than two buckets is
// dropped and counted; one from the previous bucket is still good.
func TestPadrNeedsAValidCookie(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-1", 1)
	c.padi()
	c.cookie = nil
	c.padr()
	l.inj.none(t)
	// No AC-Cookie tag at all, where the one above was an empty tag.
	l.punt("ac-1", cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY, c.mac, BuildDiscovery(codePADR, 0, []Tag{{Type: tagServiceName}, {Type: tagHostUniq, Value: c.hostUniq}}))
	l.inj.none(t)
	c.cookie, _ = c.padi()[0].fr.Tag(tagACCookie)
	bad := append([]byte{}, c.cookie...)
	bad[3] ^= 1
	c.cookie, bad = bad, c.cookie
	c.padr()
	l.inj.none(t)
	c.cookie = bad
	other := newClient(t, l, "ac-1", 2)
	other.cookie = c.cookie
	other.padr()
	l.inj.none(t)
	// Another circuit, same host: the circuit is in the HMAC.
	elsewhere := newClient(t, l, "ac-none", 1)
	elsewhere.cookie = c.cookie
	elsewhere.padr()
	l.inj.none(t)
	if n := l.fe.counted()["dropped: padr cookie"]; n != 5 {
		t.Fatalf("dropped %d", n)
	}
	l.now = t0.Add(60 * time.Second)
	if rs := c.padr(); len(rs) != 1 || rs[0].fr.Code != codePADS {
		t.Fatalf("previous bucket refused: %d frames", len(rs))
	}
	c2 := newClient(t, l, "ac-1", 3)
	c2.cookie, _ = c2.padi()[0].fr.Tag(tagACCookie)
	l.now = t0.Add(3 * time.Minute)
	c2.padr()
	l.inj.none(t)
}

// rfc2516 5.2, App A 0x0102, 0x0103: the PADO carries one AC-Name
// from the profile, the Service-Name identical to the PADI's, the
// cookie and the Host-Uniq unmodified; the PADS repeats the name and
// the Host-Uniq. The reply is unicast to the host's MAC as the frame's
// own protocol, the UP building the rest (PP-2).
func TestPadoCarriesAcNameServiceNameCookieAndEchoesHostUniq(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-1", 1)
	c.tags = []Tag{{Type: tagServiceName, Value: []byte("isp")}}
	p := BuildDiscovery(codePADI, 0, []Tag{{Type: tagHostUniq, Value: c.hostUniq}, {Type: tagServiceName, Value: []byte("isp")}})
	l.punt("ac-1", cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY, c.mac, p)
	pado := l.inj.one(t)
	if pado.mac != c.mac.String() || pado.acID != "ac-1" || pado.up != "up1" || pado.fr.count(tagACName) != 1 || pado.fr.count(tagServiceName) != 1 {
		t.Fatalf("pado %+v", pado)
	}
	if sn, _ := pado.fr.Tag(tagServiceName); string(sn) != "isp" {
		t.Fatalf("service name %q", sn)
	}
	c.cookie, _ = pado.fr.Tag(tagACCookie)
	p = BuildDiscovery(codePADR, 0, []Tag{{Type: tagServiceName, Value: []byte("isp")}, {Type: tagACCookie, Value: c.cookie}, {Type: tagHostUniq, Value: c.hostUniq}})
	l.punt("ac-1", cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY, c.mac, p)
	rs := l.inj.take(t)
	if len(rs) != 1 || rs[0].fr.Code != codePADS || rs[0].fr.count(tagServiceName) != 1 {
		t.Fatalf("pads %+v", rs)
	}
	if sn, _ := rs[0].fr.Tag(tagServiceName); string(sn) != "isp" {
		t.Fatal("pads service name")
	}
	if hu, _ := rs[0].fr.Tag(tagHostUniq); string(hu) != string(c.hostUniq) {
		t.Fatal("pads host-uniq")
	}
	if sc := l.session(c.key); sc.serviceName != "isp" {
		t.Fatal("service name not on the session")
	}
}

// rfc2516 App A 0x0110: a Relay-Session-Id received is included
// unmodified in the PADO and the PADS.
func TestRelaySessionIdIsEchoedUnmodified(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-1", 1)
	relay := []byte("relay-session-9")
	c.tags = []Tag{{Type: tagRelaySessionID, Value: relay}}
	pado := c.padi()[0]
	if v, _ := pado.fr.Tag(tagRelaySessionID); !bytes.Equal(v, relay) {
		t.Fatalf("pado relay %x", v)
	}
	c.cookie, _ = pado.fr.Tag(tagACCookie)
	pads := c.padr()[0]
	if v, _ := pads.fr.Tag(tagRelaySessionID); !bytes.Equal(v, relay) {
		t.Fatalf("pads relay %x", v)
	}
}

// rfc2516 5.2: when the AC cannot serve the PADI it MUST NOT respond:
// no circuit, no pppoe profile, no unnumbered interface or address
// for IPCP, a service name the listed policy refuses; each counted
// with its reason (rule 8a: nothing defaults).
func TestNoPadoWhenTheAcCannotServe(t *testing.T) {
	l := rig(t)
	mac := net.HardwareAddr{2, 0, 0, 0, 0, 1}
	padi := BuildDiscovery(codePADI, 0, []Tag{{Type: tagServiceName}})
	for _, ac := range []string{"ac-noprofile", "ac-nolo", "ac-noaddr", "ac-unknown", ""} {
		l.punt(ac, cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY, mac, padi)
	}
	l.punt("ac-listed", cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY, mac, BuildDiscovery(codePADI, 0, []Tag{{Type: tagServiceName, Value: []byte("tv")}}))
	l.inj.none(t)
	n := l.fe.counted()
	for _, reason := range []string{"circuit has no pppoe-profile", "circuit has no unnumbered-interface", "unnumbered interface ci-lo2 has no ipv4-address", "circuit is not configured", "punt matched no circuit", "service name"} {
		if n["refused: "+reason] != 1 {
			t.Errorf("%q not counted: %v", reason, n)
		}
	}
	// An inject the CPRi refuses is counted too.
	l.inj.err = errInject
	l.punt("ac-1", cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY, mac, padi)
	if l.fe.counted()["inject-failures"] != 1 {
		t.Fatal("inject failure not counted")
	}
}

// ADR 0032 point 5, TR-459 R-29: every member of the circuit's group
// must advertise lcp_echo_offload, checked at the PADI so no session
// id is consumed; a member without it, or not associated, refuses
// the PADI with a counter and a log line naming the UP, and the
// client sees silence. On a group the check covers the backup too
// (rule 10: it could not take the session over).
func TestPadiIsRefusedWithoutTheCapabilityOnEveryMember(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-g", 1)
	l.store.noOffload = map[string]bool{"up2": true}
	c.padi()
	l.inj.none(t)
	l.store.noOffload = nil
	if rs := c.padi(); len(rs) != 1 || rs[0].fr.Code != codePADO {
		t.Fatalf("pado with both members capable: %+v", rs)
	}
	if n := l.fe.counted()["refused: lcp_echo_offload missing"]; n != 1 {
		t.Fatalf("refused %d", n)
	}
	// A single-UP circuit asks its one holder.
	l.store.noOffload = map[string]bool{"up1": true}
	newClient(t, l, "ac-1", 2).padi()
	l.inj.none(t)
}

// ADR 0032 point 5 as amended 2026-11-10 (SGA-1 to SGA-3): a member of
// the group that is not associated does not refuse the PADI; the PADO
// goes out, the admission is logged and counted, and the session is
// placed as any other for the member to pick up from its full sync
// at its return. A member there without the offload still refuses.
func TestPadiAdmittedWithAMemberNotAssociated(t *testing.T) {
	l := rig(t)
	l.store.away = map[string]bool{"up2": true}
	c := newClient(t, l, "ac-g", 1)
	if rs := c.padi(); len(rs) != 1 || rs[0].fr.Code != codePADO {
		t.Fatalf("pado with a member away: %+v", rs)
	}
	cs := l.fe.counted()
	if cs["admitted: member absent"] != 1 || cs["refused: lcp_echo_offload missing"] != 0 {
		t.Fatalf("counters %v", cs)
	}
	l.store.noOffload = map[string]bool{"up1": true}
	c.padi()
	l.inj.none(t)
	if l.fe.counted()["refused: lcp_echo_offload missing"] != 1 {
		t.Fatalf("a present member without the offload admitted: %v", l.fe.counted())
	}
}

// rfc2516 sec 9, 5.2, 5.4: under ACCEPT_LISTED the PADO echoes a
// listed or empty name and advertises the others, and a PADR naming
// an unlisted service draws a PADS with Service-Name-Error and
// SESSION_ID 0 (the Host-Uniq still echoed); under ACCEPT_ANY every
// name is served and nothing else advertised.
func TestServiceNameErrorUnderAcceptListed(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-listed", 1)
	names := func(fr *Frame) []string {
		var out []string
		for _, tg := range fr.Tags {
			if tg.Type == tagServiceName {
				out = append(out, string(tg.Value))
			}
		}
		return out
	}
	pado := c.padi()[0]
	if got := names(pado.fr); strings.Join(got, ",") != ",internet,voip" {
		t.Fatalf("names %v", got)
	}
	c.tags = []Tag{{Type: tagServiceName, Value: []byte("voip")}}
	l.punt("ac-listed", cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY, c.mac, BuildDiscovery(codePADI, 0, []Tag{{Type: tagServiceName, Value: []byte("voip")}}))
	if got := names(l.inj.one(t).fr); strings.Join(got, ",") != "voip,internet" {
		t.Fatalf("names %v", got)
	}
	c.cookie, _ = pado.fr.Tag(tagACCookie)
	l.punt("ac-listed", cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY, c.mac, BuildDiscovery(codePADR, 0, []Tag{{Type: tagServiceName, Value: []byte("tv")}, {Type: tagACCookie, Value: c.cookie}, {Type: tagHostUniq, Value: c.hostUniq}}))
	pads := l.inj.one(t)
	if pads.fr.Code != codePADS || pads.fr.SessionID != 0 || pads.fr.count(tagServiceNameError) != 1 {
		t.Fatalf("pads %+v", pads.fr)
	}
	if hu, _ := pads.fr.Tag(tagHostUniq); string(hu) != string(c.hostUniq) {
		t.Fatal("host-uniq not echoed on the error")
	}
	if l.session(c.key) != nil {
		t.Fatal("a refused service name made a session")
	}
	// A PADS the CPRi refuses is counted.
	l.inj.err = errInject
	l.punt("ac-listed", cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY, c.mac, BuildDiscovery(codePADR, 0, []Tag{{Type: tagServiceName, Value: []byte("tv")}, {Type: tagACCookie, Value: c.cookie}}))
	l.inj.err = nil
	// Under ACCEPT_ANY an unlisted name is echoed as sent.
	any := newClient(t, l, "ac-1", 2)
	any.tags = []Tag{{Type: tagServiceName, Value: []byte("tv")}}
	l.punt("ac-1", cpriv1.Protocol_PROTOCOL_PPPOE_DISCOVERY, any.mac, BuildDiscovery(codePADI, 0, []Tag{{Type: tagServiceName, Value: []byte("tv")}}))
	if got := names(l.inj.one(t).fr); strings.Join(got, ",") != "tv" {
		t.Fatalf("names %v", got)
	}
	if n := l.fe.counted(); n["pads-service-name-errors"] != 1 || n["inject-failures"] != 1 {
		t.Fatalf("counters %v", n)
	}
}

// rfc2516 5.4, sec 4: the PADS carries a session id unique per
// circuit identity and host MAC pair, random in 1 to 0xfffe, never
// 0xffff; two hosts on one circuit each get their own, and the id is
// what every session frame and the entity carry (PP-1: nothing is
// allocated before the PADR, the entity at the IPCP ack).
func TestPadsAllocatesAPerPairRandomSessionId(t *testing.T) {
	l := rig(t)
	a, b := newClient(t, l, "ac-none", 1), newClient(t, l, "ac-none", 2)
	a.cookie, _ = a.padi()[0].fr.Tag(tagACCookie)
	b.cookie, _ = b.padi()[0].fr.Tag(tagACCookie)
	if len(l.fe.sessions) != 0 || len(l.alloc.Expire(t0)) != 0 {
		t.Fatal("state before the padr")
	}
	a.id = a.padr()[0].fr.SessionID
	b.id = b.padr()[0].fr.SessionID
	if a.id == 0 || b.id == 0 || a.id == sessionIDReserved || b.id == sessionIDReserved {
		t.Fatalf("ids %d %d", a.id, b.id)
	}
	if l.session(a.key).id != a.id || l.session(b.key).id != b.id {
		t.Fatal("ids not on the sessions")
	}
	// The id space is per pair: every id but one quarantined leaves
	// that one; all of them quarantined refuses the PADR with a count.
	for id := 1; id < sessionIDReserved; id++ {
		if id != 4242 {
			l.fe.quarantine[pair("ac-none", "02:00:00:00:00:03", uint16(id))] = t0.Add(time.Hour)
		}
	}
	c := newClient(t, l, "ac-none", 3)
	c.cookie, _ = c.padi()[0].fr.Tag(tagACCookie)
	if rs := c.padr(); len(rs) != 1 || rs[0].fr.SessionID != 4242 {
		t.Fatalf("the one free id not chosen: %+v", rs)
	}
	c.id = 4242
	c.padt()
	l.inj.take(t)
	d := newClient(t, l, "ac-none", 3)
	d.cookie, _ = d.padi()[0].fr.Tag(tagACCookie)
	d.padr()
	l.inj.none(t)
	if l.fe.counted()["refused: no session id"] != 1 {
		t.Fatal("exhausted id space not counted")
	}
}

// research/pppoe.md, duplicate PADR (v0 defect 7): a repeated PADR of
// the exchange that created the session re-emits the same PADS and
// starts nothing new; a PADR with another Host-Uniq is a client that
// restarted, whose old session ends with a PADT before a new one is
// admitted with a new id, also for a session installed before a CP
// restart and known from the record alone.
func TestDuplicatePadrReemitsOrReplaces(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-none", 1)
	c.cookie, _ = c.padi()[0].fr.Tag(tagACCookie)
	first := c.padr()
	c.id = first[0].fr.SessionID
	again := c.padr()
	if len(again) != 1 || !bytes.Equal(again[0].fr.Payload, first[0].fr.Payload) {
		t.Fatalf("repeated padr answered with %d frames", len(again))
	}
	c.hostUniq = []byte{9}
	rs := c.padr()
	if len(rs) != 2 || rs[0].fr.Code != codePADT || rs[0].fr.SessionID != c.id || rs[1].fr.Code != codePADS || rs[1].fr.SessionID == c.id {
		t.Fatalf("restarted client answered with %d frames", len(rs))
	}
	c.id = rs[1].fr.SessionID
	if n := l.fe.counted(); n["pads-repeated"] != 1 || n["client-restarts"] != 1 {
		t.Fatalf("counters %v", n)
	}
	// Installed, then forgotten by a restart: the record ends it.
	opts := []option{{typ: optMRU, data: be16(pppoeMRU)}, {typ: optMagic, data: be32(c.magic)}}
	rs = c.ppp(protoLCP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions(opts)})
	if len(rs) != 2 || rs[0].pkt.code != codeConfReq {
		t.Fatalf("the first configure-request after the restart answered with %s", describe(rs))
	}
	out := append(rs[1:], c.ppp(protoLCP, packet{code: codeConfAck, id: rs[0].pkt.id, data: rs[0].pkt.data})...)
	if len(out) != 2 {
		t.Fatalf("lcp open after the restart answered with %d frames; counters %v; session %+v", len(out), l.fe.counted(), l.session(c.key))
	}
	c.ipcp(out[1])
	old := c.id
	l.fe.mu.Lock()
	delete(l.fe.sessions, c.key)
	l.fe.mu.Unlock()
	c.hostUniq = []byte{10}
	rs = c.padr()
	if len(rs) != 2 || rs[0].fr.Code != codePADT || rs[0].fr.SessionID != old || rs[1].fr.Code != codePADS {
		t.Fatalf("restarted client after a cp restart answered with %d frames", len(rs))
	}
	if len(l.store.deletions) != 1 || l.store.deletions[0].GetEntityType() != "pppoe_session" {
		t.Fatalf("deletions %+v", l.store.deletions)
	}
	c.id = rs[1].fr.SessionID
	rs = c.ppp(protoLCP, packet{code: codeConfReq, id: c.ident(), data: encodeOptions(opts)})
	if len(rs) != 2 || rs[0].pkt.code != codeConfReq {
		t.Fatalf("the first configure-request after the second restart answered with %s", describe(rs))
	}
	out = append(rs[1:], c.ppp(protoLCP, packet{code: codeConfAck, id: rs[0].pkt.id, data: rs[0].pkt.data})...)
	if len(out) != 2 {
		t.Fatalf("lcp open after the second restart answered with %d frames", len(out))
	}
	c.ipcp(out[1])
	// A refused ending of the old session keeps the new PADR waiting.
	l.fe.mu.Lock()
	delete(l.fe.sessions, c.key)
	l.fe.mu.Unlock()
	l.store.err = errInject
	c.hostUniq = []byte{11}
	c.padr()
	l.inj.none(t)
}

// rfc2516 App A 0x0105, rfc4679 3.3.1, 3.3.2: the DSL Forum vendor
// tag's Agent-Circuit-Id and Agent-Remote-Id fill the Evidence, so a
// policy keyed on $remote-id$ admits the line, and a user without a
// password is admitted under PAP whatever the peer sent; any other
// vendor id is ignored.
func TestVendorTagFillsTheEvidence(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-line", 1)
	vendor := append(be32(vendorDSLForum), subCircuitID, 12)
	vendor = append(vendor, "node eth 1/2"...)
	vendor = append(vendor, subRemoteID, 6)
	vendor = append(vendor, "line-7"...)
	vendor = append(vendor, 3, 9)
	c.tags = []Tag{{Type: tagVendorSpecific, Value: vendor}}
	rs := c.open()
	if len(rs) != 1 || rs[0].pkt.code != codeConfAck {
		t.Fatalf("lcp %+v", rs)
	}
	rs = c.papRequest("whoever", "anything")
	if len(rs) != 2 || rs[0].ppp != protoPAP || rs[0].pkt.code != papAck || rs[1].ppp != protoIPCP {
		t.Fatalf("pap %+v", rs)
	}
	s := l.session(c.key)
	if s.circuitID != "node eth 1/2" || s.remoteID != "line-7" || s.adm.Username != "line-7" {
		t.Fatalf("evidence %q %q user %q", s.circuitID, s.remoteID, s.adm.Username)
	}
	other := newClient(t, l, "ac-line", 2)
	other.tags = []Tag{{Type: tagVendorSpecific, Value: append(be32(99), subRemoteID, 6, 'l', 'i', 'n', 'e', '-', '7')}}
	other.open()
	if rs := other.papRequest("x", "y"); len(rs) != 2 || rs[0].pkt.code != papNak {
		t.Fatalf("another vendor's remote id admitted: %+v", rs)
	}
}

// rfc4638 sec 4: a PPP-Max-Payload above 1492 the profile supports is
// echoed in the PADO and the PADS; one at or below 1492, above the
// profile's max-payload, or under a profile at the 1492 default is
// not, and the rfc2516 constraint stays.
func TestMaxPayloadIsEchoedWhenSupported(t *testing.T) {
	l := rig(t)
	cases := []struct {
		ac   string
		tag  uint16
		echo bool
	}{{"ac-jumbo", 1500, true}, {"ac-jumbo", 1492, false}, {"ac-jumbo", 1600, false}, {"ac-1", 1500, false}}
	for i, tc := range cases {
		c := newClient(t, l, tc.ac, byte(i+1))
		c.tags = []Tag{{Type: tagPPPMaxPayload, Value: be16(tc.tag)}}
		pado := c.padi()[0]
		v, ok := pado.fr.Tag(tagPPPMaxPayload)
		if ok != tc.echo || (ok && u16(v) != tc.tag) {
			t.Errorf("%s tag %d: echoed %v %x", tc.ac, tc.tag, ok, v)
		}
		c.cookie, _ = pado.fr.Tag(tagACCookie)
		pads := c.padr()[0]
		if _, ok := pads.fr.Tag(tagPPPMaxPayload); ok != tc.echo {
			t.Errorf("%s tag %d: pads echoed %v", tc.ac, tc.tag, ok)
		}
		if s := l.session(c.key); (s.maxPayload == tc.tag) != tc.echo {
			t.Errorf("%s tag %d: session max payload %d", tc.ac, tc.tag, s.maxPayload)
		}
	}
	// A malformed tag is no tag.
	c := newClient(t, l, "ac-jumbo", 9)
	c.tags = []Tag{{Type: tagPPPMaxPayload, Value: []byte{5}}}
	if _, ok := c.padi()[0].fr.Tag(tagPPPMaxPayload); ok {
		t.Fatal("malformed tag echoed")
	}
}

// rfc2516 5.5, sec 4: a PADT is honoured for the session its host MAC
// and id name together, with no reply at all, not even PPP
// termination; the session ends through the routine as the peer's own
// request, the entity deleted and the lease released; a PADT with
// another id, or from another host, is dropped and counted (v0
// defect 6).
func TestPadtEndsTheSessionWithNoReply(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-none", 1)
	establish(t, c)
	id := c.id
	c.id = id + 1
	c.padt()
	l.inj.none(t)
	if l.session(c.key) == nil {
		t.Fatal("a wrong id ended the session")
	}
	other := newClient(t, l, "ac-none", 2)
	other.id = id
	other.padt()
	l.inj.none(t)
	if l.session(c.key) == nil {
		t.Fatal("another host's padt ended the session")
	}
	c.id = id
	c.padt()
	l.inj.none(t)
	if l.session(c.key) != nil || len(l.store.deletions) != 1 || l.store.deletions[0].GetEntityId() != "sess-ac-none-020000000001" {
		t.Fatalf("session after the padt: %v, deletions %+v", l.session(c.key), l.store.deletions)
	}
	if _, held := l.alloc.Lookup(c.key); held {
		t.Fatal("lease survived the padt")
	}
	if _, ok := l.context(t, c.key); ok {
		t.Fatal("record survived the padt")
	}
	l.now = t0.Add(10 * time.Second)
	l.fe.Tick(l.now)
	l.inj.none(t)
	if n := l.fe.counted(); n["padt-received"] != 1 || n["dropped: padt for an unknown session"] != 2 || n["goodbye-none"] != 1 {
		t.Fatalf("counters %v", n)
	}
	// A PPP frame of the ended session is dropped and never answered
	// with a PADT (the DoS amplifier).
	c.ppp(protoLCP, packet{code: codeEchoReq, id: 1, data: be32(c.magic)})
	l.inj.none(t)
	if l.fe.counted()["dropped: frame for an unknown session"] != 1 {
		t.Fatal("frame for an ended session not counted")
	}
}

// research/pppoe.md, session id allocation: an ended session's id is
// quarantined for its pair for 60 s and the quarantine expires on the
// timer.
func TestSessionIdQuarantine(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-none", 1)
	establish(t, c)
	c.padt()
	key := pair("ac-none", c.mac.String(), c.id)
	if until, ok := l.fe.quarantine[key]; !ok || !until.Equal(t0.Add(idQuarantine)) {
		t.Fatalf("quarantine %v %v", until, ok)
	}
	l.fe.Tick(t0.Add(59 * time.Second))
	if _, ok := l.fe.quarantine[key]; !ok {
		t.Fatal("quarantine lifted early")
	}
	l.fe.Tick(t0.Add(idQuarantine))
	if _, ok := l.fe.quarantine[key]; ok {
		t.Fatal("quarantine not lifted")
	}
}

// rfc2516 sec 6, rfc1662 3.1: a session payload is the PPPoE header
// then the PPP Protocol field, no Address or Control octets; a frame
// that carries them is an unrecognized protocol (rfc1661 sec 2) and
// is Protocol-Rejected in LCP Opened (research/pppoe.md, defect 17).
func TestSessionFrameHasNoHdlcFields(t *testing.T) {
	p := BuildSession(0x1234, protoLCP, []byte{1, 2, 0, 4})
	if !bytes.Equal(p, []byte{0x11, 0x00, 0x12, 0x34, 0x00, 0x06, 0xc0, 0x21, 1, 2, 0, 4}) {
		t.Fatalf("session frame %x", p)
	}
	l := rig(t)
	c := newClient(t, l, "ac-none", 1)
	c.cookie, _ = c.padi()[0].fr.Tag(tagACCookie)
	c.id = c.padr()[0].fr.SessionID
	// Before LCP Opened nothing is rejected (rfc1661 5.7): the host's
	// first frame brings LCP up, so our Configure-Request leaves (ADR
	// 0146), and nothing else does.
	l.punt("ac-none", cpriv1.Protocol_PROTOCOL_PPPOE_SESSION, c.mac, BuildSession(c.id, 0x8057, []byte{1, 1, 0, 4}))
	if first := l.inj.one(t); first.ppp != protoLCP || first.pkt.code != codeConfReq {
		t.Fatalf("the first frame of a host was answered with %+v", first.pkt)
	}
	c = newClient(t, l, "ac-none", 2)
	establish(t, c)
	l.punt("ac-none", cpriv1.Protocol_PROTOCOL_PPPOE_SESSION, c.mac, BuildSession(c.id, 0xff03, append(be16(protoLCP), 9, 1, 0, 8, 0, 0, 0, 0)))
	rej := l.inj.one(t)
	if rej.pkt.code != codeProtoRej || u16(rej.pkt.data[0:2]) != 0xff03 {
		t.Fatalf("reject %+v", rej.pkt)
	}
	l.punt("ac-none", cpriv1.Protocol_PROTOCOL_PPPOE_SESSION, c.mac, BuildSession(c.id, 0x8057, []byte{1, 1, 0, 4}))
	if rej = l.inj.one(t); rej.pkt.code != codeProtoRej || u16(rej.pkt.data[0:2]) != 0x8057 {
		t.Fatalf("reject of an unknown protocol %+v", rej.pkt)
	}
}

type injectError struct{}

func (injectError) Error() string { return "cpri down" }

var errInject error = injectError{}

// A PADT received for a session the frontend holds no state of and
// no record of is counted and dropped; one for a session in the
// closing set ends the goodbye.
func TestPadtForTheClosingSetEndsTheGoodbye(t *testing.T) {
	l := rig(t)
	c := newClient(t, l, "ac-timed", 1)
	establish(t, c)
	// The core's clock is the wall clock: the session timeout counts
	// from the install.
	l.p.Tick(time.Now().Add(101 * time.Second))
	rs := l.inj.take(t)
	if len(rs) != 1 || rs[0].pkt.code != codeTermReq {
		t.Fatalf("session timeout goodbye %+v", rs)
	}
	c.padt()
	l.inj.none(t)
	l.fe.Tick(t0.Add(200 * time.Second))
	l.inj.none(t)
	if n := l.fe.counted()["padt-answered-goodbye"]; n != 1 {
		t.Fatal("goodbye not ended by the padt")
	}
	_ = journalv1.TerminateCause_TERMINATE_CAUSE_USER_REQUEST
}
