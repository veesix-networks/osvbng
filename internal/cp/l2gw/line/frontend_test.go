// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package line

import (
	"encoding/binary"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/l2gw"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

type fakeSessions []pipeline.SessionRef

func (f fakeSessions) Sessions(string) []pipeline.SessionRef { return f }

// frame is an Ethernet frame from 02:00:00:00:00:07 with an 802.1ad
// outer and an 802.1Q inner tag (none when inner is 0), then body.
func frame(outer, inner uint16, etype uint16, body []byte) []byte {
	f := []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 2, 0, 0, 0, 0, 7}
	f = binary.BigEndian.AppendUint16(f, 0x88a8)
	f = binary.BigEndian.AppendUint16(f, outer)
	if inner != 0 {
		f = binary.BigEndian.AppendUint16(f, 0x8100)
		f = binary.BigEndian.AppendUint16(f, inner)
	}
	f = binary.BigEndian.AppendUint16(f, etype)
	return append(f, body...)
}

// dhcp6 is an IPv6 datagram to the server port carrying msg.
func dhcp6(msg []byte) []byte {
	ip := make([]byte, 48)
	ip[0], ip[6] = 0x60, 17
	binary.BigEndian.PutUint16(ip[42:], 547)
	return append(ip, msg...)
}

// L2GW-2, L2GW-3, L2GW-16, L2GW-20: a packet circuit's trigger is any
// frame and its evidence the arrival alone; a DHCP circuit's is a
// DHCPv6 SOLICIT or REQUEST, directly or in an LDRA's RELAY-FORW with
// its Interface-Id and Remote-Id (rfc8415 9, rfc4649 3), and anything
// else is no trigger; the tags are the frame's, the MAC recorded.
func TestATriggerIsReadFromItsFrame(t *testing.T) {
	arp := frame(150, 42, 0x0806, make([]byte, 28))
	tr, err := parse(arp, "PACKET")
	if err != nil || tr.outer != 150 || tr.inner != 42 || tr.mac != "02:00:00:00:00:07" || tr.evidence != (pipeline.Evidence{}) {
		t.Fatalf("packet trigger %+v %v", tr, err)
	}
	if _, err := parse(arp, "DHCP"); err != errNotTrigger {
		t.Fatalf("an ARP frame on a DHCP circuit: %v", err)
	}
	if _, err := parse(frame(150, 0, 0x86dd, dhcp6([]byte{1, 0, 0, 1})), "DHCP"); err != nil {
		t.Fatalf("a SOLICIT: %v", err)
	}
	if _, err := parse(frame(150, 0, 0x86dd, dhcp6([]byte{11, 0, 0, 1})), "DHCP"); err != errNotTrigger {
		t.Fatalf("an INFORMATION-REQUEST: %v", err)
	}
	relay := append([]byte{12, 0}, make([]byte, 32)...)
	opt := func(code uint16, v []byte) []byte {
		b := binary.BigEndian.AppendUint16(nil, code)
		b = binary.BigEndian.AppendUint16(b, uint16(len(v)))
		return append(b, v...)
	}
	relay = append(relay, opt(18, []byte("olt1 1/1/3"))...)
	relay = append(relay, opt(37, append([]byte{0, 0, 0x0d, 0xe9}, "sub-9"...))...)
	relay = append(relay, opt(9, []byte{3, 0, 0, 2})...)
	tr, err = parse(frame(150, 42, 0x86dd, dhcp6(relay)), "DHCP")
	if err != nil || tr.evidence.CircuitID != "olt1 1/1/3" || tr.evidence.RemoteID != "sub-9" {
		t.Fatalf("relayed REQUEST %+v %v", tr, err)
	}
	if _, err := parse(append(make([]byte, 12), 0x08, 0x00, 0, 0, 0, 0), "PACKET"); err == nil {
		t.Fatal("an untagged frame was a trigger")
	}
}

// rfc8415 9 and 18.2: a DHCPv6 datagram is a trigger only when it is
// whole, UDP to the server port and a client's SOLICIT or REQUEST,
// directly or inside a RELAY-FORW whose options are whole; anything
// cut short or of another shape is no trigger rather than a guess.
func TestAMalformedDhcpv6DatagramIsNoTrigger(t *testing.T) {
	opt := func(code uint16, v []byte) []byte {
		b := binary.BigEndian.AppendUint16(nil, code)
		b = binary.BigEndian.AppendUint16(b, uint16(len(v)))
		return append(b, v...)
	}
	relay := func(opts ...[]byte) []byte {
		m := append([]byte{12, 0}, make([]byte, 32)...)
		for _, o := range opts {
			m = append(m, o...)
		}
		return m
	}
	notUDP := dhcp6([]byte{1, 0, 0, 1})
	notUDP[6] = 6
	otherPort := dhcp6([]byte{1, 0, 0, 1})
	binary.BigEndian.PutUint16(otherPort[42:], 546)
	for name, ip := range map[string][]byte{
		"a header cut short":              make([]byte, 40),
		"not UDP":                         notUDP,
		"not to the server port":          otherPort,
		"no message":                      dhcp6(nil),
		"a relay header cut short":        dhcp6([]byte{12, 0, 0}),
		"a relayed option cut short":      dhcp6(relay(opt(9, []byte{1, 0, 0, 1})[:6])),
		"a relayed INFORMATION-REQUEST":   dhcp6(relay(opt(9, []byte{11, 0, 0, 1}))),
		"a relay with no relayed message": dhcp6(relay(opt(18, []byte("olt1")))),
	} {
		if _, err := parse(frame(150, 0, 0x86dd, ip), "DHCP"); err != errNotTrigger {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A Remote-Id of an enterprise number alone carries no remote id
	// (rfc4649 3); the relayed SOLICIT is still the trigger.
	tr, err := parse(frame(150, 0, 0x86dd, dhcp6(relay(opt(37, []byte{0, 0, 0x0d, 0xe9}), opt(9, []byte{1, 0, 0, 1})))), "DHCP")
	if err != nil || tr.evidence.RemoteID != "" {
		t.Fatalf("an empty Remote-Id: %+v %v", tr, err)
	}
	if _, err := parse(make([]byte, 17), "PACKET"); err == nil || err.Error() != "short frame: 17 bytes" {
		t.Fatalf("a frame shorter than a tagged header: %v", err)
	}
}

// L2GW-4, L2GW-15: AAA's pair as given, refused when another line holds
// it; AAA's S with the lowest free C; else the lowest free S then C; a
// group with no C range is a one-tag egress, one line per S; the pairs
// held are rebuilt from the core's records once, and Ending frees one.
func TestTheAllocatorGivesEachLineItsOwnPair(t *testing.T) {
	held := &journalv1.SessionContext{L2Gw: &journalv1.L2GwEvidence{HandoffPort: "handoff0", EgressOuterVlan: 200, EgressInnerVlan: 1}}
	f := New(slog.Default(), nil, fakeSessions{{Key: "old", Context: held}})
	g := l2gw.HandoffGroup{Name: "blue", ParentType: "PORT", Port: "handoff0", SvlanFirst: 200, SvlanLast: 201, CvlanFirst: 1, CvlanLast: 2}
	got := func(key string, s, c uint32) pair {
		t.Helper()
		p, err := f.allocate(g, key, s, c)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if p := got("a", 0, 0); p != (pair{200, 2}) {
		t.Fatalf("first free %v, want 200.2 (200.1 is the restored line's)", p)
	}
	if p := got("b", 0, 0); p != (pair{201, 1}) {
		t.Fatalf("next %v", p)
	}
	if p := got("c", 201, 0); p != (pair{201, 2}) {
		t.Fatalf("AAA's S %v", p)
	}
	if _, err := f.allocate(g, "d", 200, 1); err == nil || !strings.Contains(err.Error(), "held by old") {
		t.Fatalf("a held pair: %v", err)
	}
	if _, err := f.allocate(g, "d", 0, 0); err == nil || !strings.Contains(err.Error(), "no free egress pair") {
		t.Fatalf("exhausted: %v", err)
	}
	f.Ending(held, journalv1.TerminateCause_TERMINATE_CAUSE_IDLE_TIMEOUT)
	if p := got("d", 0, 0); p != (pair{200, 1}) {
		t.Fatalf("after the old line ended %v", p)
	}
	one := l2gw.HandoffGroup{Name: "green", ParentType: "PORT", Port: "handoff1", SvlanFirst: 300, SvlanLast: 300}
	if p, err := f.allocate(one, "e", 0, 0); err != nil || p != (pair{300, 0}) {
		t.Fatalf("one-tag egress %v %v", p, err)
	}
	if _, err := f.allocate(one, "f", 0, 0); err == nil {
		t.Fatal("a second line on a one-S, one-tag group")
	}
	// keep-cvlan: the access C (the caller's), each line the lowest S
	// with that C free.
	keep := l2gw.HandoffGroup{Name: "keep", ParentType: "PORT", Port: "handoff2", SvlanFirst: 400, SvlanLast: 401, KeepCvlan: true}
	for _, c := range []struct {
		key    string
		access uint32
		want   pair
	}{{"k1", 10, pair{400, 10}}, {"k2", 11, pair{400, 11}}, {"k3", 10, pair{401, 10}}} {
		if p, err := f.allocate(keep, c.key, 0, c.access); err != nil || p != c.want {
			t.Fatalf("keep-cvlan %s: %v %v, want %v", c.key, p, err, c.want)
		}
	}
	if _, err := f.allocate(keep, "k4", 0, 10); err == nil {
		t.Fatal("a third line on C 10 over two S-VLANs")
	}
	if _, err := f.allocate(l2gw.HandoffGroup{Name: "none", ParentType: "PORT", Port: "x"}, "g", 0, 0); err == nil ||
		!strings.Contains(err.Error(), "no S-VLAN range and AAA gave no") {
		t.Fatalf("no range: %v", err)
	}
}

// L2GW-5: a refused line's next triggers are not admitted for 30 s
// (v0's backoff), so a refused tuple costs no Access-Request per
// retransmission; past it the key triggers again.
func TestARefusedLineBacksOff(t *testing.T) {
	f := New(slog.Default(), nil, nil)
	now := time.Unix(1000, 0)
	f.now = func() time.Time { return now }
	if f.backingOff("dh/100.10") {
		t.Fatal("a key never refused backs off")
	}
	f.refuse("dh/100.10", "test", errors.New("refused"))
	now = now.Add(29 * time.Second)
	if !f.backingOff("dh/100.10") {
		t.Fatal("inside the backoff, admitted")
	}
	now = now.Add(2 * time.Second)
	if f.backingOff("dh/100.10") {
		t.Fatal("past the backoff, still held")
	}
}

// The line is its record alone: the access tuple, the handoff and its
// egress stack and TPID, the group and the client MAC (decision 2).
func TestTheLineIsBuiltFromItsRecord(t *testing.T) {
	f := New(slog.Default(), nil, nil)
	sc := &journalv1.SessionContext{OuterVlan: 150, InnerVlan: 42, L2Gw: &journalv1.L2GwEvidence{
		HandoffVxlanTerminator: "t-isp", EgressOuterVlan: 210, EgressInnerVlan: 9, EgressOuterDot1Q: true}}
	l := f.Entity(sc, pipeline.EntityCommon{ID: "s1", Circuit: "wh", SrgID: "g1", ClientMAC: "02:00:00:00:00:07"}).GetL2GwCircuit()
	st := l.GetHandoff().GetStack()
	if l.GetId() != "s1" || l.GetAccessAcId() != "wh" || l.GetAccessOuterVlan() != 150 || l.GetAccessInnerVlan() != 42 ||
		l.GetHandoff().GetVxlanTerminator() != "t-isp" || len(st) != 2 || st[0].GetVid() != 210 ||
		st[0].GetTpid() != upv1.Tpid_TPID_DOT1Q || st[1].GetVid() != 9 || l.GetSrgId() != "g1" || l.GetClientMac() != "02:00:00:00:00:07" {
		t.Fatalf("line %v", l)
	}
	if f.Changeable() || !f.LinkHeld(sc) || f.LinkMTU(sc) != 0 || f.Narrowed(sc) {
		t.Fatal("a line's frontend answers")
	}
}

// L2GW-14: a line whose handoff's outer tag is one of the two older
// QinQ types leaves with that type, whatever the DOT1Q flag an earlier
// release's record carries says.
func TestTheLinesOuterTagTypeIsItsHandoffs(t *testing.T) {
	f := New(slog.Default(), nil, nil)
	for tpid, want := range map[uint32]upv1.Tpid{0x9100: upv1.Tpid_TPID_QINQ_9100, 0x9200: upv1.Tpid_TPID_QINQ_9200, 0: upv1.Tpid_TPID_DOT1AD} {
		sc := &journalv1.SessionContext{OuterVlan: 150, InnerVlan: 42, L2Gw: &journalv1.L2GwEvidence{
			HandoffPort: "core0", EgressOuterVlan: 210, EgressOuterTpid: tpid}}
		st := f.Entity(sc, pipeline.EntityCommon{ID: "s1", Circuit: "wh"}).GetL2GwCircuit().GetHandoff().GetStack()
		if len(st) != 1 || st[0].GetTpid() != want || st[0].GetVid() != 210 {
			t.Errorf("tpid %#x: stack %v, want %v", tpid, st, want)
		}
	}
}
