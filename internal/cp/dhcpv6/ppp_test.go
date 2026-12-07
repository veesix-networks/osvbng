// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package dhcpv6

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"strings"
	"testing"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/ppp"
	"github.com/veesix-networks/osvbng/internal/logging"
)

// pppFake is a frontend's session as the in-band server acts on it:
// what it was sent, counted and dropped, the arm it was bound with and
// the narrows it was asked for. refuse is a Commit the journal refuses.
type pppFake struct {
	sent     [][]byte
	protocol uint16
	counts   map[string]int
	drops    map[string]int
	refuse   bool
	ev       *journalv1.Dhcpv6Evidence
	bind     pipeline.Binding
	narrows  []string
}

func (f *pppFake) Send(protocol uint16, info []byte) {
	f.protocol, f.sent = protocol, append(f.sent, info)
}
func (f *pppFake) Count(leaf string)  { f.counts[leaf]++ }
func (f *pppFake) Drop(reason string) { f.drops[reason]++ }
func (f *pppFake) BindDhcpv6(ev *journalv1.Dhcpv6Evidence, bind pipeline.Binding) bool {
	if f.refuse {
		return false
	}
	f.ev, f.bind = ev, bind
	return true
}
func (f *pppFake) NarrowDhcpv6(cause journalv1.TerminateCause, what string) {
	f.narrows = append(f.narrows, what+" "+cause.String())
}

// over is a client message as a PPP link hands it over: the datagram
// from a source to All_DHCP_Relay_Agents_and_Servers, 546 to 547.
func over(src net.IP, typ uint8, opts ...[]byte) []byte {
	return Datagram(src, AllRelayAgentsAndServers, ClientPort, ServerPort, clientMessage(typ, opts...))
}

// answer reads the one datagram the session was sent since the last
// call: the IPv6 addresses, the UDP ports and the message.
func (f *pppFake) answer(t *testing.T) *Message {
	t.Helper()
	if len(f.sent) != 1 || f.protocol != ppp.ProtoIPv6 {
		t.Fatalf("%d frames sent, protocol %#x", len(f.sent), f.protocol)
	}
	raw := f.sent[0]
	f.sent = nil
	m, err := ParseMessage(raw[ipv6HeaderLen+udpHeaderLen:])
	if err != nil {
		t.Fatal(err)
	}
	m.SrcIP, m.DstIP = net.IP(raw[8:24]), net.IP(raw[24:40])
	m.SrcPort, m.DstPort = binary.BigEndian.Uint16(raw[40:42]), binary.BigEndian.Uint16(raw[42:44])
	return m
}

// PP-105, L2TP-V6-10 to L2TP-V6-13 (rfc5072 Appendix A; rfc9915 11,
// 13.1, 16, 18.3.10; rfc6939 sec 6): the in-band server every PPP
// frontend shares. A datagram that does not parse, one whose source is
// not the peer's link-local, one the receipt checks of 16 discard and
// one the engine has no answer for are dropped by a counted reason and
// nothing is sent. An Advertise and a Reply leave as protocol 0x0057
// from our link-local to the message's source, 547 to 546. A Reply
// that binds an IA hands the session the DHCPv6 evidence (the DUID,
// opaque, the IAIDs, the peer's link-local, the Client FQDN and the
// Vendor Class) with the binding, and is not sent when the session's
// Commit fails. A Release and a Decline are answered, counted and
// narrow the session with their causes. The Accept's IPv6 DNS servers
// replace the profile's. No message carries or is given a link-layer
// address.
func TestInBandOverPppServesTheLinksPeerAlone(t *testing.T) {
	r := newRig(t)
	var logged bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ours, peer := net.ParseIP("fe80::5eff:fe00:101"), net.ParseIP("fe80::200:0:0:9")
	d := r.d
	d.Gateway = ours
	link := PPPLink{Log: log, Sample: logging.NewSampler(log), Key: "tg-1/t.1", Circuit: "tg-1", SubscriberProfile: "dual", Profile: "lns",
		Peer: peer, Delivery: d, Admission: &pipeline.Admission{}, Allocator: r.a}
	f := &pppFake{counts: map[string]int{}, drops: map[string]int{}}
	// A DUID-EN (rfc9915 11.3): it holds no link-layer address.
	duid := []byte{0, 2, 0, 0, 0x7a, 0x69, 'c', 'p', 'e'}
	client := Option(OptClientID, duid)

	for reason, info := range map[string][]byte{
		"dhcpv6 unparseable": {0x60, 0, 0},
		"dhcpv6 dropped: source is not the peer's link-local": over(net.ParseIP("fe80::9"), TypeSolicit, client, iaNA(1)),
		"dhcpv6 dropped: no server identifier":                over(peer, TypeRequest, client, iaNA(1)),
		"dhcpv6 dropped":                                      over(peer, TypeSolicit, client),
	} {
		r.s.ServePPP(t0, info, link, f)
		if f.drops[reason] != 1 || len(f.sent) != 0 {
			t.Fatalf("%s: drops %v, %d sent", reason, f.drops, len(f.sent))
		}
	}
	if len(f.drops) != 4 || len(f.counts) != 0 {
		t.Fatalf("drops %v, counts %v", f.drops, f.counts)
	}

	r.s.ServePPP(t0, over(peer, TypeSolicit, client, iaNA(1), iaPD(2)), link, f)
	adv := f.answer(t)
	if adv.Type != TypeAdvertise || !adv.SrcIP.Equal(ours) || !adv.DstIP.Equal(peer) || adv.SrcPort != ServerPort || adv.DstPort != ClientPort ||
		!bytes.Equal(adv.ClientID, duid) || len(adv.IANA) != 1 || len(adv.IAPD) != 1 || f.counts["dhcpv6-advertises"] != 1 || f.ev != nil {
		t.Fatalf("the Advertise %+v, counts %v", adv, f.counts)
	}
	addr, pfx := adv.IANA[0].Addresses[0].Address, adv.IAPD[0].Prefixes[0].Prefix
	request := over(peer, TypeRequest, client, Option(OptServerID, adv.ServerID), iaNA(1, addr), iaPD(2, pfx),
		Option(OptVendorClass, append([]byte{0, 0, 0x7a, 0x69, 0, 3}, "cpe"...)))

	// The session's Commit fails: nothing is announced (RS-2).
	f.refuse = true
	r.s.ServePPP(t0, request, link, f)
	f.refuse = false
	if len(f.sent) != 0 || f.counts["dhcpv6-replies"] != 0 || f.ev != nil {
		t.Fatalf("a Reply the journal does not hold: %d sent, counts %v", len(f.sent), f.counts)
	}
	r.s.ServePPP(t0, request, link, f)
	rep := f.answer(t)
	if rep.Type != TypeReply || !rep.DstIP.Equal(peer) || f.counts["dhcpv6-replies"] != 1 || !f.bind.NA.Address.Equal(addr) || f.bind.PD.Prefix.String() != pfx.String() {
		t.Fatalf("the Reply %+v, counts %v, binding %+v", rep, f.counts, f.bind)
	}
	if ev := f.ev; ev.GetProfile() != "lns" || ev.GetDuid() != hex.EncodeToString(duid) || ev.GetIaidNa() != 1 || ev.GetIaidPd() != 2 ||
		ev.GetLinkLocal() != peer.String() || ev.GetVendorClass() != "cpe" {
		t.Fatalf("the evidence %+v", f.ev)
	}
	if b, _ := r.a.Lookup("tg-1/t.1"); b.NA == nil || !b.NA.Bound || !bytes.Equal(b.NA.DUID, duid) || b.PD == nil || !b.PD.Bound {
		t.Fatalf("the binding is not the session's key's: %+v", b)
	}

	// A Reply that binds nothing, with the Accept's DNS servers over
	// the profile's.
	link.Admission = &pipeline.Admission{AuthResult: pipeline.AuthResult{DNS6: []net.IP{net.ParseIP("2001:db8::99")}}}
	r.s.ServePPP(t0, over(peer, TypeInfoRequest, client, oro), link, f)
	if info := f.answer(t); info.Type != TypeReply || len(info.DNS) != 1 || !info.DNS[0].Equal(net.ParseIP("2001:db8::99")) || f.counts["dhcpv6-replies"] != 2 {
		t.Fatalf("the Information-request's Reply %+v", info)
	}

	r.s.ServePPP(t0, over(peer, TypeRelease, client, Option(OptServerID, adv.ServerID), iaPD(2, pfx)), link, f)
	if rel := f.answer(t); rel.Type != TypeReply || f.counts["dhcpv6-releases"] != 1 || f.counts["dhcpv6-replies"] != 3 ||
		len(f.narrows) != 1 || f.narrows[0] != "release TERMINATE_CAUSE_USER_REQUEST" {
		t.Fatalf("the Release: counts %v, narrows %v", f.counts, f.narrows)
	}
	r.s.ServePPP(t0, over(peer, TypeDecline, client, Option(OptServerID, adv.ServerID), iaNA(1, addr)), link, f)
	if dec := f.answer(t); dec.Type != TypeReply || f.counts["dhcpv6-declines"] != 1 || f.counts["dhcpv6-replies"] != 4 ||
		len(f.narrows) != 2 || f.narrows[1] != "decline TERMINATE_CAUSE_USER_ERROR" {
		t.Fatalf("the Decline: counts %v, narrows %v", f.counts, f.narrows)
	}
	if _, held := r.a.Lookup("tg-1/t.1"); held {
		t.Fatal("an arm outlived its Release and its Decline")
	}

	// No Client Link-Layer Address option is made (rfc6939 sec 6), and
	// the lines a lab reads name the session by its key.
	for _, m := range []*Message{adv, rep} {
		if err := walkOptions(m.Raw[clientHeaderLen:], func(code uint16, _ []byte) error {
			if code == OptClientLinkLayer {
				return errors.New("option 79")
			}
			return nil
		}); err != nil {
			t.Fatalf("a reply carries %v", err)
		}
	}
	for _, line := range []string{
		`msg="dhcpv6 over ppp not parseable" key=tg-1/t.1`,
		`msg="dhcpv6 over ppp dropped" key=tg-1/t.1 type=3 reason="no server identifier"`,
		`msg="dhcpv6 over ppp reply" type=advertise key=tg-1/t.1 ipv6=` + addr.String() + ` prefix=` + pfx.String(),
		`msg="dhcpv6 over ppp reply" type=reply key=tg-1/t.1`,
		`msg="ipv6 address declined by the peer, withheld" key=tg-1/t.1`,
	} {
		if !strings.Contains(logged.String(), line) {
			t.Fatalf("no line %s in:\n%s", line, logged.String())
		}
	}
}
