// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package dhcpv6

import (
	"bytes"
	"encoding/binary"
	"net"
	"testing"
)

var (
	clientMAC = net.HardwareAddr{2, 0, 0, 0, 0, 7}
	clientLL  = net.ParseIP("fe80::ff:fe00:7")
	gateway   = net.ParseIP("2001:db8:1::1")
	clientDU  = []byte{0, 3, 0, 1, 2, 0, 0, 0, 0, 7} // DUID-LL (11.4)
	serverDU  = DUID(VeesixEnterprise, "lab-bng")
)

// clientMessage builds a client message body (8): the type, a fixed
// transaction-id and the options given.
func clientMessage(typ uint8, opts ...[]byte) []byte {
	out := []byte{typ, 0xab, 0xcd, 0xef}
	for _, o := range opts {
		out = append(out, o...)
	}
	return out
}

// frame wraps a message as the client sends it (7.1, 7.2): from the
// link-local to ff02::1:2, UDP 546 to 547, the Ethernet header with a
// dot1q tag, the checksum computed as Datagram does.
func frame(msg []byte, src, dst net.IP, dstMAC net.HardwareAddr) []byte {
	ip := Datagram(src, dst, ClientPort, ServerPort, msg)
	// Datagram's hop limit is a server's; a client's is its own.
	eth := append([]byte{}, dstMAC...)
	eth = append(eth, clientMAC...)
	eth = append(eth, 0x81, 0x00, 0x00, 100, 0x86, 0xdd)
	return append(eth, ip...)
}

func multicastFrame(msg []byte) []byte {
	return frame(msg, clientLL, AllRelayAgentsAndServers, net.HardwareAddr{0x33, 0x33, 0, 1, 0, 2})
}

func u16(v uint16) []byte { return []byte{byte(v >> 8), byte(v)} }

// DH6-1, DH6-20, DH6-28, DH6-30, DH6-151, DH6-152, DH6-155, DH6-168,
// DH6-225: the codec reads the header, every option the engine uses,
// repeated IAs apart, the IA_TA as seen and ignored, unknown options
// skipped, the arrival's addresses and MACs and tags; the client's T1,
// T2 and lifetimes are read and left for the engine to ignore.
func TestParseReadsTheClientMessage(t *testing.T) {
	iaaddr := IAAddrOption(net.ParseIP("2001:db8:1::100"), 7, 9)
	iana := IAOption(OptIANA, 1, 11, 22, iaaddr)
	iapd := IAOption(OptIAPD, 2, 0, 0, IAPrefixOption(&net.IPNet{IP: net.ParseIP("::"), Mask: net.CIDRMask(56, 128)}, 0, 0))
	status := StatusOption(StatusNoAddrsAvail, "none")
	msg := clientMessage(TypeSolicit,
		Option(OptClientID, clientDU),
		Option(OptElapsedTime, u16(150)),
		Option(OptORO, append(u16(OptDNSServers), u16(OptDomainList)...)),
		Option(OptRapidCommit, nil),
		iana,
		IAOption(OptIANA, 3, 0, 0),
		Option(OptIATA, []byte{0, 0, 0, 9}),
		iapd,
		Option(OptReconfAccept, nil),
		Option(OptVendorClass, append([]byte{0, 0, 0x01, 0x12}, append(u16(5), []byte("blast")...)...)),
		Option(OptUserClass, append(u16(3), []byte("abc")...)),
		Option(OptClientFQDN, append([]byte{0}, 3, 'c', 'p', 'e', 7, 'e', 'x', 'a', 'm', 'p', 'l', 'e', 0)),
		Option(OptPreference, []byte{200}),
		Option(OptUnicast, make([]byte, 16)),
		Option(9999, []byte{1, 2, 3}),
		Option(OptStatusCode, status[4:]),
	)
	m, err := Parse(multicastFrame(msg))
	if err != nil {
		t.Fatal(err)
	}
	if m.Type != TypeSolicit || m.XID != 0xabcdef || !bytes.Equal(m.ClientID, clientDU) || m.ServerID != nil {
		t.Fatalf("header %+v", m)
	}
	if m.ElapsedTime != 150 || !m.RapidCommit || !m.ReconfigureAccept || m.VendorClass != "blast" || m.UserClass != "abc" || m.ClientFQDN != "cpe.example" || !m.HasPreference || m.Preference != 200 {
		t.Fatalf("options %+v", m)
	}
	if len(m.ORO) != 2 || m.ORO[0] != OptDNSServers || m.ORO[1] != OptDomainList {
		t.Fatalf("oro %v", m.ORO)
	}
	if len(m.IANA) != 2 || m.IANA[0].IAID != 1 || m.IANA[0].T1 != 11 || m.IANA[0].T2 != 22 || len(m.IANA[0].Addresses) != 1 || !m.IANA[0].Addresses[0].Address.Equal(net.ParseIP("2001:db8:1::100")) || m.IANA[0].Addresses[0].Preferred != 7 || m.IANA[0].Addresses[0].Valid != 9 || m.IANA[1].IAID != 3 {
		t.Fatalf("ia_na %+v", m.IANA)
	}
	if m.IATA != 1 {
		t.Fatalf("ia_ta %d", m.IATA)
	}
	if len(m.IAPD) != 1 || m.IAPD[0].IAID != 2 || len(m.IAPD[0].Prefixes) != 1 || m.IAPD[0].Prefixes[0].Prefix.String() != "::/56" {
		t.Fatalf("ia_pd %+v", m.IAPD)
	}
	if m.Status == nil || m.Status.Code != StatusNoAddrsAvail || m.Status.Message != "none" {
		t.Fatalf("status %+v", m.Status)
	}
	if !m.SrcIP.Equal(clientLL) || !m.DstIP.Equal(AllRelayAgentsAndServers) || m.SrcMAC.String() != clientMAC.String() || m.SrcPort != ClientPort || m.DstPort != ServerPort || m.OuterVlan != 100 || m.InnerVlan != 0 {
		t.Fatalf("arrival %+v", m)
	}
	if m.Unicast() || m.Relayed() {
		t.Fatal("a multicast client message read as unicast or relayed")
	}
	if !bytes.Equal(m.Raw, msg) {
		t.Fatal("raw is not the message as received")
	}
	// A multicast source MAC parses (14: the L2 address is not checked).
	f := multicastFrame(clientMessage(TypeSolicit, Option(OptClientID, clientDU)))
	f[6] = 0x33
	if _, err := Parse(f); err != nil {
		t.Fatalf("multicast source mac refused: %v", err)
	}
	// A unicast destination is seen as such (16).
	u, err := Parse(frame(clientMessage(TypeSolicit, Option(OptClientID, clientDU)), clientLL, gateway, net.HardwareAddr{2, 0, 0x5e, 0, 1, 1}))
	if err != nil || !u.Unicast() {
		t.Fatalf("unicast %v %v", u, err)
	}
	// A relay header (9): the level is kept and the inner message is
	// what the Message describes.
	relay := append([]byte{TypeRelayForw, 3}, append(gateway.To16(), clientLL.To16()...)...)
	relay = append(relay, Option(OptInterfaceID, []byte("port1"))...)
	relay = append(relay, Option(OptRelayMsg, msg)...)
	r, err := ParseMessage(relay)
	if err != nil || !r.Relayed() || len(r.Relays) != 1 || r.Relays[0].HopCount != 3 || !r.Relays[0].LinkAddress.Equal(gateway) || !r.Relays[0].PeerAddress.Equal(clientLL) || string(r.Relays[0].InterfaceID) != "port1" || !bytes.Equal(r.Relays[0].Message, msg) || r.Type != TypeSolicit || r.XID != 0xabcdef || !bytes.Equal(r.Raw, relay) {
		t.Fatalf("relay %+v %v", r, err)
	}
}

// DH6-93, DH6-148, DH6-265, DH6-6, DH6-131, DH6-164, DH6-5, DH6-138:
// a chain of two Relay-forwards parses outermost first with each
// level's header, Interface-Id, other options verbatim and inner
// bytes, the client's own fields from the innermost message; WrapReply
// rebuilds the chain in reverse as Relay-replies with the headers
// copied and the Interface-Id echoed; RelayForward puts the Relay
// Message first and the relay's options after it; a level without a
// Relay Message and a chain deeper than the limit are refused.
func TestRelayChainParsesAndRebuilds(t *testing.T) {
	msg := clientMessage(TypeSolicit, Option(OptClientID, clientDU), IAOption(OptIANA, 1, 0, 0))
	zero := net.IPv6unspecified
	ldra := RelayForward(0, zero, clientLL, msg, Option(OptInterfaceID, []byte("olt 0/1")), RemoteIDOption(3561, []byte("DEV-1")), Option(9999, []byte{7}))
	ours := RelayForward(1, gateway, clientLL, ldra, Option(OptInterfaceID, []byte("ac-1")), ClientLinkLayerOption(clientMAC))
	m, err := ParseMessage(ours)
	if err != nil {
		t.Fatal(err)
	}
	if m.Type != TypeSolicit || m.XID != 0xabcdef || len(m.Relays) != 2 || !bytes.Equal(m.Raw, ours) {
		t.Fatalf("chain %+v", m)
	}
	o, i := m.Relays[0], m.Relays[1]
	if o.HopCount != 1 || !o.LinkAddress.Equal(gateway) || string(o.InterfaceID) != "ac-1" || !bytes.Equal(o.ClientLinkLayer, []byte{0, 1, 2, 0, 0, 0, 0, 7}) || !bytes.Equal(o.Message, ldra) || len(o.Extra) != 0 {
		t.Fatalf("outer level %+v", o)
	}
	if i.HopCount != 0 || !i.LinkAddress.IsUnspecified() || !i.PeerAddress.Equal(clientLL) || string(i.InterfaceID) != "olt 0/1" || string(i.RemoteIDText()) != "DEV-1" || binary.BigEndian.Uint32(i.RemoteID[:4]) != 3561 || !bytes.Equal(i.Extra, Option(9999, []byte{7})) || !bytes.Equal(i.Message, msg) {
		t.Fatalf("inner level %+v", i)
	}
	// The Relay Message is first in a Relay-forward of ours (9.1).
	if binary.BigEndian.Uint16(ours[relayHeaderLen:relayHeaderLen+2]) != OptRelayMsg {
		t.Fatal("relay message not first")
	}
	// WrapReply: innermost first, so the outer Relay-reply carries the
	// inner one; headers copied, Interface-Id echoed, nothing else of
	// the level (the Remote-ID and option 9999 are not returned).
	reply := Build(Reply{Type: TypeReply, XID: 0xabcdef, ServerID: serverDU, ClientID: clientDU})
	wrapped := WrapReply(m.Relays, reply)
	w, err := ParseMessage(wrapped)
	if err != nil || w.Type != TypeReply || len(w.Relays) != 2 {
		t.Fatalf("wrapped %+v %v", w, err)
	}
	if w.Relays[0].Type != TypeRelayRepl || w.Relays[0].HopCount != 1 || !w.Relays[0].LinkAddress.Equal(gateway) || !w.Relays[0].PeerAddress.Equal(clientLL) || string(w.Relays[0].InterfaceID) != "ac-1" || w.Relays[0].ClientLinkLayer != nil {
		t.Fatalf("outer relay-reply %+v", w.Relays[0])
	}
	if w.Relays[1].Type != TypeRelayRepl || w.Relays[1].HopCount != 0 || !w.Relays[1].LinkAddress.IsUnspecified() || string(w.Relays[1].InterfaceID) != "olt 0/1" || w.Relays[1].RemoteID != nil || len(w.Relays[1].Extra) != 0 || !bytes.Equal(w.Relays[1].Message, reply) {
		t.Fatalf("inner relay-reply %+v", w.Relays[1])
	}
	// A level's extra options ride a rebuilt Relay-reply when asked.
	kept := RelayReply(i, reply, i.Extra)
	k, err := ParseMessage(kept)
	if err != nil || !bytes.Equal(k.Relays[0].Extra, Option(9999, []byte{7})) {
		t.Fatalf("extra not kept %+v %v", k, err)
	}
	// Refusals: no Relay Message; a truncated option at the relay
	// level; too deep.
	if _, err := ParseMessage(append(relayHeader(TypeRelayForw, 0, zero, clientLL), Option(OptInterfaceID, []byte("x"))...)); err == nil {
		t.Error("a relay message without a Relay Message option accepted")
	}
	if _, err := ParseMessage(append(relayHeader(TypeRelayForw, 0, zero, clientLL), 0, 18, 0, 9, 'x')); err == nil {
		t.Error("a truncated relay-level option accepted")
	}
	deep := msg
	for i := 0; i <= HopCountLimit+1; i++ {
		deep = RelayForward(uint8(i), zero, clientLL, deep)
	}
	if _, err := ParseMessage(deep); err == nil {
		t.Error("a chain deeper than the limit accepted")
	}
	if ll, err := LinkLocalOf(net.HardwareAddr{2, 0, 0x5e, 0, 1, 1}); err != nil || ll.String() != "fe80::5eff:fe00:101" {
		t.Fatalf("link-local %v %v", ll, err)
	}
	if _, err := LinkLocalOf(net.HardwareAddr{1}); err == nil {
		t.Error("a short mac derived a link-local")
	}
}

// DH6-164, DH6-184, DH6-185, DH6-187, DH6-190: the relay options are
// read at a relay level and skipped by length in a client message.
func TestRelayLevelOptionsAreReadAtTheRelayLevelOnly(t *testing.T) {
	opts := [][]byte{Option(OptInterfaceID, []byte("x")), RemoteIDOption(1, []byte("r")), Option(OptSubscriberID, []byte("s")), ClientLinkLayerOption(clientMAC)}
	bare := clientMessage(TypeSolicit, append([][]byte{Option(OptClientID, clientDU)}, opts...)...)
	m, err := ParseMessage(bare)
	if err != nil || m.Relayed() || !bytes.Equal(m.ClientID, clientDU) {
		t.Fatalf("bare %+v %v", m, err)
	}
	relayed := RelayForward(0, net.IPv6unspecified, clientLL, bare, opts...)
	r, err := ParseMessage(relayed)
	if err != nil || len(r.Relays) != 1 || string(r.Relays[0].InterfaceID) != "x" || string(r.Relays[0].RemoteIDText()) != "r" || string(r.Relays[0].SubscriberID) != "s" || len(r.Relays[0].ClientLinkLayer) != 8 || (&Relay{}).RemoteIDText() != nil {
		t.Fatalf("relayed %+v %v", r, err)
	}
	// Rewrite: the identifier replaced, the preference added, an option
	// dropped, the IAs' lifetimes and timers rewritten, the rest intact.
	reply := Build(Reply{Type: TypeAdvertise, XID: 0xabcdef, ServerID: []byte("kea"), ClientID: clientDU, Options: [][]byte{
		IAOption(OptIANA, 1, 1800, 2880, IAAddrOption(net.ParseIP("2001:db8:1::100"), 3600, 7200)),
		IAOption(OptIAPD, 2, 1800, 2880, IAPrefixOption(&net.IPNet{IP: net.ParseIP("2001:db8:100::"), Mask: net.CIDRMask(56, 128)}, 3600, 7200), StatusOption(StatusSuccess, "ok")),
		IAOption(OptIANA, 3, 0, 0, StatusOption(StatusNoAddrsAvail, "none")),
		Option(OptUnicast, make([]byte, 16)),
		DNSServersOption([]net.IP{net.ParseIP("2001:db8::53")}),
	}})
	cap := func(p, v uint32) (uint32, uint32, uint32, uint32) { return p / 2, v / 2, p / 4, p / 3 }
	out := Rewrite(reply, func(code uint16, value []byte) ([]byte, bool) {
		switch code {
		case OptServerID:
			return serverDU, true
		case OptUnicast:
			return nil, false
		case OptIANA, OptIAPD:
			return RewriteIA(value, cap), true
		}
		return nil, true
	}, map[uint16][]byte{OptPreference: {255}, OptClientID: []byte("never")})
	w, err := ParseMessage(out)
	if err != nil || w.Type != TypeAdvertise || w.XID != 0xabcdef || !bytes.Equal(w.ServerID, serverDU) || !bytes.Equal(w.ClientID, clientDU) || !w.HasPreference || w.Preference != 255 || len(w.DNS) != 1 {
		t.Fatalf("rewritten %+v %v", w, err)
	}
	if len(w.IANA) != 2 || w.IANA[0].T1 != 900 || w.IANA[0].T2 != 1200 || w.IANA[0].Addresses[0].Preferred != 1800 || w.IANA[0].Addresses[0].Valid != 3600 || w.IANA[1].Status == nil || w.IANA[1].T1 != 0 {
		t.Fatalf("ia_na %+v", w.IANA)
	}
	if len(w.IAPD) != 1 || w.IAPD[0].T1 != 900 || w.IAPD[0].Prefixes[0].Valid != 3600 || w.IAPD[0].Status == nil {
		t.Fatalf("ia_pd %+v", w.IAPD)
	}
	if bytes.Contains(out, Option(OptUnicast, make([]byte, 16))) {
		t.Fatal("the dropped option survived")
	}
	if got := Rewrite([]byte{1}, nil, nil); !bytes.Equal(got, []byte{1}) {
		t.Fatal("a short message was not returned as it is")
	}
	if got := RewriteIA([]byte{1, 2}, cap); !bytes.Equal(got, []byte{1, 2}) {
		t.Fatal("a short IA was not returned as it is")
	}
}

// rfc8200 8.1 and the frame walk: a zero UDP checksum, a wrong one, a
// truncated option, a message to another port, an IPv4 frame and an
// extension header are refused by name; the caller counts and drops.
func TestParseRefusesBadChecksumAndTruncation(t *testing.T) {
	good := multicastFrame(clientMessage(TypeSolicit, Option(OptClientID, clientDU)))
	off := 18 + 40 // ethernet with one tag, then the ipv6 header
	zero := append([]byte{}, good...)
	zero[off+6], zero[off+7] = 0, 0
	bad := append([]byte{}, good...)
	bad[off+6] ^= 0xff
	other := append([]byte{}, good...)
	other[off+3] = 0x47
	truncated := multicastFrame(append(clientMessage(TypeSolicit), 0, 1, 0, 20, 1, 2))
	ext := append([]byte{}, good...)
	ext[18+6] = 0 // hop-by-hop
	v4 := append([]byte{}, good...)
	v4[16], v4[17] = 0x08, 0x00
	for name, f := range map[string][]byte{"zero checksum": zero, "bad checksum": bad, "other port": other, "truncated option": truncated, "extension header": ext, "ipv4": v4, "short": good[:30]} {
		if _, err := Parse(f); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := Parse(good); err != nil {
		t.Fatalf("the good frame refused: %v", err)
	}
}

// DH6-31, DH6-90, DH6-91, DH6-130, DH6-161, DH6-219, DH6-220: a built
// Reply carries the transaction-id, the Server Identifier first and the
// Client Identifier second, the options in order and a status text
// without a NUL; the datagram goes from the gateway to the client's
// source, 547 to 546, with a checksum the parser accepts; the whole
// stays under the IPv6 minimum MTU with every option the server sends.
func TestBuildAndDatagramRoundTrip(t *testing.T) {
	dns := make([]net.IP, 8)
	for i := range dns {
		dns[i] = net.ParseIP("2001:db8::53")
	}
	names := make([]string, 0, 10)
	for i := 0; i < 10; i++ {
		names = append(names, "aaaaaaaaaaaaaaaaaaaa.bbbbbbbbbbbbbbbbbbbb.example")
	}
	dl, err := EncodeDomainList(names[:4])
	if err != nil {
		t.Fatal(err)
	}
	reply := Build(Reply{Type: TypeReply, XID: 0xabcdef, ServerID: serverDU, ClientID: clientDU, Options: [][]byte{
		Option(OptRapidCommit, nil),
		IAOption(OptIANA, 1, 1800, 2880, IAAddrOption(net.ParseIP("2001:db8:1::100"), 3600, 7200)),
		IAOption(OptIAPD, 2, 1800, 2880, IAPrefixOption(&net.IPNet{IP: net.ParseIP("2001:db8:100::"), Mask: net.CIDRMask(56, 128)}, 3600, 7200)),
		DNSServersOption(dns),
		Option(OptDomainList, dl),
		StatusOption(StatusSuccess, "ok"),
		U32Option(OptInfoRefreshTime, IRTDefault),
	}})
	dg := Datagram(gateway, clientLL, ServerPort, ClientPort, reply)
	if len(dg) > 1280 {
		t.Fatalf("a full reply is %d octets, over the IPv6 minimum MTU", len(dg))
	}
	// Parse accepts a server datagram when it is addressed to the server
	// port, which the client's reply is not; swap the ports to check the
	// checksum and the header.
	swapped := append([]byte{}, dg...)
	copy(swapped[40:42], u16(ClientPort))
	copy(swapped[42:44], u16(ServerPort))
	// Recompute the checksum for the swapped ports.
	swapped[46], swapped[47] = 0, 0
	sum := udpChecksum(gateway, clientLL, swapped[40:])
	binary.BigEndian.PutUint16(swapped[46:48], sum)
	eth := append(append([]byte{}, clientMAC...), net.HardwareAddr{2, 0, 0x5e, 0, 1, 1}...)
	eth = append(eth, 0x86, 0xdd)
	m, err := Parse(append(eth, swapped...))
	if err != nil {
		t.Fatal(err)
	}
	if m.Type != TypeReply || m.XID != 0xabcdef || !bytes.Equal(m.ServerID, serverDU) || !bytes.Equal(m.ClientID, clientDU) || !m.RapidCommit {
		t.Fatalf("reply %+v", m)
	}
	if len(m.IANA) != 1 || m.IANA[0].T1 != 1800 || m.IANA[0].Addresses[0].Valid != 7200 || len(m.IAPD) != 1 || m.IAPD[0].Prefixes[0].Prefix.String() != "2001:db8:100::/56" || m.IAPD[0].Prefixes[0].Preferred != 3600 {
		t.Fatalf("ias %+v %+v", m.IANA, m.IAPD)
	}
	if len(m.DNS) != 8 || len(m.DomainList) != 4 || m.DomainList[0] != names[0] || m.InfoRefreshTime != IRTDefault || m.Status.Message != "ok" {
		t.Fatalf("parameters %+v", m)
	}
	// The option order: Server Identifier, Client Identifier, then the
	// engine's (18.3); the status text carries no NUL (21.13).
	if binary.BigEndian.Uint16(reply[4:6]) != OptServerID || binary.BigEndian.Uint16(reply[4+4+len(serverDU):4+4+len(serverDU)+2]) != OptClientID {
		t.Fatal("identifiers not first")
	}
	if so := StatusOption(StatusSuccess, "ok"); so[len(so)-1] != 'k' || binary.BigEndian.Uint16(so[2:4]) != 4 {
		t.Fatalf("status option %x", so)
	}
	// The header: version 6, payload length, UDP, hop limit 64, the
	// addresses, the UDP length.
	if dg[0]>>4 != 6 || int(binary.BigEndian.Uint16(dg[4:6])) != len(dg)-40 || dg[6] != 17 || dg[7] != 64 || !net.IP(dg[8:24]).Equal(gateway) || !net.IP(dg[24:40]).Equal(clientLL) || int(binary.BigEndian.Uint16(dg[44:46])) != len(dg)-40 {
		t.Fatalf("header %x", dg[:48])
	}
	// A Reply to a client that sent no Client Identifier carries none.
	if bytes.Contains(Build(Reply{Type: TypeReply, ServerID: serverDU}), Option(OptClientID, nil)) {
		t.Fatal("empty client identifier emitted")
	}
}

// DH6-7, DH6-178: the Domain Search List is rfc1035 3.1 labels, never
// compressed, a zero octet ending each name; bad labels are refused.
func TestDomainListEncoding(t *testing.T) {
	b, err := EncodeDomainList([]string{"lab.example", "corp.example."})
	if err != nil {
		t.Fatal(err)
	}
	want := []byte{3, 'l', 'a', 'b', 7, 'e', 'x', 'a', 'm', 'p', 'l', 'e', 0, 4, 'c', 'o', 'r', 'p', 7, 'e', 'x', 'a', 'm', 'p', 'l', 'e', 0}
	if !bytes.Equal(b, want) {
		t.Fatalf("encoded %v", b)
	}
	names := decodeDomainList(b)
	if len(names) != 2 || names[0] != "lab.example" || names[1] != "corp.example" {
		t.Fatalf("decoded %v", names)
	}
	for _, bad := range [][]string{{""}, {"a..b"}, {string(make([]byte, 64)) + ".x"}} {
		if _, err := EncodeDomainList(bad); err == nil {
			t.Errorf("%q encoded", bad)
		}
	}
}

// DH6-9, DH6-10, DH6-12: DUID-EN is type 2, the enterprise number and
// the operator's identifier, the same bytes for the same leaf.
func TestDUIDEN(t *testing.T) {
	d := DUID(VeesixEnterprise, "lab-bng")
	if !bytes.Equal(d[:6], []byte{0, 2, 0, 1, 0x03, 0xa7}) || string(d[6:]) != "lab-bng" {
		t.Fatalf("duid %x", d)
	}
	if !bytes.Equal(d, DUID(VeesixEnterprise, "lab-bng")) {
		t.Fatal("not stable")
	}
}

// PP-105: ParseDatagram is Parse from the IPv6 header on, for a message
// that arrived inside a PPP frame (rfc5072 sec 2): the same addresses,
// ports and options, no MACs or tags, and the same refusals.
func TestParseDatagramIsParseWithoutTheEthernetWalk(t *testing.T) {
	msg := clientMessage(TypeSolicit, Option(OptClientID, clientDU), Option(OptRapidCommit, nil))
	ip := Datagram(clientLL, AllRelayAgentsAndServers, ClientPort, ServerPort, msg)
	m, err := ParseDatagram(ip)
	if err != nil {
		t.Fatal(err)
	}
	whole, _ := Parse(multicastFrame(msg))
	if m.Type != whole.Type || m.XID != whole.XID || !m.SrcIP.Equal(whole.SrcIP) || !m.DstIP.Equal(whole.DstIP) || m.SrcPort != whole.SrcPort || m.DstPort != whole.DstPort || !m.RapidCommit || string(m.ClientID) != string(clientDU) {
		t.Fatalf("datagram %+v, frame %+v", m, whole)
	}
	if m.SrcMAC != nil || m.OuterVlan != 0 {
		t.Fatalf("a datagram carries no link layer: %v %d", m.SrcMAC, m.OuterVlan)
	}
	bad := append([]byte{}, ip...)
	bad[6] = 6 // next header TCP
	if _, err := ParseDatagram(bad); err == nil {
		t.Fatal("a tcp datagram parsed")
	}
	if _, err := ParseDatagram(ip[:40]); err == nil {
		t.Fatal("a truncated datagram parsed")
	}
	toClient := Datagram(clientLL, AllRelayAgentsAndServers, ServerPort, ClientPort, msg)
	if _, err := ParseDatagram(toClient); err == nil {
		t.Fatal("a datagram to the client port parsed as a client message")
	}
}
