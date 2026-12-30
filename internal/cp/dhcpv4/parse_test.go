// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package dhcpv4

import (
	"bytes"
	"encoding/binary"
	"net"
	"strings"
	"testing"
)

// frame builds a punted DHCP frame the way the dataplane hands it to
// the CP: Ethernet with up to two VLAN tags, IPv4, UDP to the server
// port, a BOOTP request with the cookie and the given options. Every
// field a refusal below needs is a parameter so each test states
// what it breaks.
type frameSpec struct {
	tags    []uint16
	ethType uint16
	ipVer   byte
	ihl     byte
	proto   byte
	dstPort uint16
	op      byte
	hlen    byte
	cookie  []byte
	opts    []byte
	flags   uint16
	ciaddr  []byte
	giaddr  []byte
	sname   []byte
	file    []byte
}

func spec() frameSpec {
	return frameSpec{
		ethType: 0x0800, ipVer: 4, ihl: 5, proto: 17, dstPort: ServerPort, op: opRequest, hlen: 6,
		cookie: MagicCookie,
		opts:   []byte{OptMessageType, 1, TypeDiscover, OptEnd},
		ciaddr: []byte{0, 0, 0, 0}, giaddr: []byte{0, 0, 0, 0},
	}
}

func (s frameSpec) build() []byte {
	f := []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 2, 0, 0, 0, 0, 1}
	for _, tag := range s.tags {
		f = binary.BigEndian.AppendUint16(f, 0x8100)
		f = binary.BigEndian.AppendUint16(f, tag)
	}
	f = binary.BigEndian.AppendUint16(f, s.ethType)
	ip := make([]byte, int(s.ihl)*4)
	ip[0] = s.ipVer<<4 | s.ihl
	ip[9] = s.proto
	f = append(f, ip...)
	udp := make([]byte, 8)
	binary.BigEndian.PutUint16(udp[0:2], ClientPort)
	binary.BigEndian.PutUint16(udp[2:4], s.dstPort)
	f = append(f, udp...)
	bootp := make([]byte, 236)
	bootp[0] = s.op
	bootp[1] = 1
	bootp[2] = s.hlen
	binary.BigEndian.PutUint32(bootp[4:8], 0xdeadbeef)
	binary.BigEndian.PutUint16(bootp[10:12], s.flags)
	copy(bootp[12:16], s.ciaddr)
	copy(bootp[24:28], s.giaddr)
	copy(bootp[28:34], []byte{2, 0, 0, 0, 0, 1})
	copy(bootp[44:108], s.sname)
	copy(bootp[108:236], s.file)
	f = append(f, bootp...)
	f = append(f, s.cookie...)
	return append(f, s.opts...)
}

func TestParseReadsTagsAddressesAndOptions(t *testing.T) {
	s := spec()
	s.tags = []uint16{100, 200}
	s.flags = 0x8000
	s.ciaddr = []byte{10, 1, 1, 10}
	s.giaddr = []byte{10, 1, 1, 1}
	s.opts = []byte{
		0, 0, // pads are skipped
		OptMessageType, 1, TypeRequest,
		OptRequestedIP, 4, 10, 1, 1, 20,
		OptServerID, 4, 10, 1, 1, 1,
		OptLeaseTime, 4, 0, 0, 0x0e, 0x10,
		OptParamRequest, 3, 1, 3, 6,
		OptMaxMessageSize, 2, 0x05, 0xdc,
		OptClientID, 7, 1, 2, 0, 0, 0, 0, 1,
		OptHostname, 3, 'c', 'p', 'e',
		OptVendorClass, 2, 'v', '1',
		OptRelayAgent, 6, 1, 1, 'a', 2, 1, 'b',
		OptEnd,
		OptMessageType, 1, TypeDiscover, // after end: ignored
	}
	p, err := Parse(s.build())
	if err != nil {
		t.Fatal(err)
	}
	if p.Type != TypeRequest || p.Xid != 0xdeadbeef || !p.Broadcast() ||
		p.OuterVlan != 100 || p.InnerVlan != 200 ||
		!p.ClientIP.Equal(net.IPv4(10, 1, 1, 10)) || !p.GatewayIP.Equal(net.IPv4(10, 1, 1, 1)) ||
		!p.RequestedIP.Equal(net.IPv4(10, 1, 1, 20)) || !p.ServerID.Equal(net.IPv4(10, 1, 1, 1)) ||
		p.ClientMAC.String() != "02:00:00:00:00:01" || p.SourceMAC.String() != "02:00:00:00:00:01" ||
		p.LeaseTime != 3600 || !bytes.Equal(p.ParamRequest, []byte{1, 3, 6}) || p.MaxMessageSize != 1500 ||
		!bytes.Equal(p.ClientID, []byte{1, 2, 0, 0, 0, 0, 1}) || p.Hostname != "cpe" || p.VendorClass != "v1" ||
		!bytes.Equal(p.RelayAgent, []byte{1, 1, 'a', 2, 1, 'b'}) {
		t.Fatalf("packet %+v", p)
	}
	// Untagged, zero addresses, and an options list that simply ends.
	s = spec()
	s.opts = []byte{OptMessageType, 1, TypeInform}
	p, err = Parse(s.build())
	if err != nil || p.Type != TypeInform || p.OuterVlan != 0 || p.ClientIP != nil || p.GatewayIP != nil || p.Broadcast() {
		t.Fatalf("untagged: %+v %v", p, err)
	}
}

// rfc2131 4.1, rfc2132 9.3 (DH4-19): with option overload the 'file'
// field is read after the options, then 'sname'; each field ends at
// its own end option.
func TestParseHonoursOptionOverload(t *testing.T) {
	s := spec()
	s.opts = []byte{OptOverload, 1, 3, OptMessageType, 1, TypeRequest, OptEnd}
	s.file = []byte{OptRequestedIP, 4, 10, 1, 1, 20, OptEnd, OptHostname, 1, 'x'}
	s.sname = []byte{OptHostname, 2, 'h', 'n', OptEnd}
	p, err := Parse(s.build())
	if err != nil || !p.RequestedIP.Equal(net.IPv4(10, 1, 1, 20)) || p.Hostname != "hn" {
		t.Fatalf("overloaded fields not read: %+v %v", p, err)
	}
	// An option must sit entirely inside its field (4.1): one that runs
	// off the end of 'file' or 'sname' is truncated.
	s.file = append(make([]byte, 124), OptRequestedIP, 4, 10, 1)
	if _, err := Parse(s.build()); err == nil || !strings.Contains(err.Error(), "truncated option 50") {
		t.Fatalf("truncated option in file accepted: %v", err)
	}
	s.file = nil
	s.sname = append(make([]byte, 61), OptHostname, 9, 'h')
	if _, err := Parse(s.build()); err == nil || !strings.Contains(err.Error(), "truncated option 12") {
		t.Fatalf("truncated option in sname accepted: %v", err)
	}
}

// rfc2131 4.2 (DH4-1): the client identifier names the client when
// present, chaddr otherwise, in two namespaces that cannot collide.
func TestClientIdentityPrefersOption61(t *testing.T) {
	s := spec()
	p, _ := Parse(s.build())
	if p.ClientIdentity() != "02:00:00:00:00:01" || p.Evidence().ClientIdentifier != "" {
		t.Fatalf("chaddr identity: %q %+v", p.ClientIdentity(), p.Evidence())
	}
	s.opts = []byte{OptMessageType, 1, TypeDiscover, OptClientID, 3, 0, 'a', 'b', OptEnd}
	p, _ = Parse(s.build())
	if p.ClientIdentity() != "id:006162" || p.Evidence().ClientIdentifier != "006162" {
		t.Fatalf("option 61 identity: %q", p.ClientIdentity())
	}
}

// rfc3046 3.1, 3.2 (DH4-21): the sub-options are opaque evidence; a
// truncated tuple ends the walk without a guess.
func TestEvidenceReadsRelayAgentSubOptions(t *testing.T) {
	m := &Message{Hostname: "h", VendorClass: "v", RelayAgent: []byte{1, 2, 'c', '1', 2, 1, 'r', 9, 0, 1}}
	e := m.Evidence()
	if e.AgentCircuitID != "c1" || e.AgentRemoteID != "r" || e.Hostname != "h" || e.VendorClass != "v" {
		t.Fatalf("evidence %+v", e)
	}
	m.RelayAgent = []byte{1, 5, 'x'}
	if e := m.Evidence(); e.AgentCircuitID != "" {
		t.Fatalf("truncated sub-option read: %+v", e)
	}
}

// Every refusal names what was wrong; the caller counts and drops.
func TestParseRefusesWhatIsNotDhcpToTheServer(t *testing.T) {
	cases := []struct {
		name  string
		frame []byte
		want  string
	}{
		{"short", make([]byte, 13), "short frame"},
		{"not ipv4", func() []byte { s := spec(); s.ethType = 0x86dd; return s.build() }(), "not ipv4"},
		{"no ethertype", append(spec().build()[:12], 0x81, 0x00, 0x00, 0x64), "not ipv4"},
		{"truncated tag", append(spec().build()[:12], 0x81, 0x00, 0x00), "truncated vlan tag"},
		{"truncated ipv4", spec().build()[:20], "truncated ipv4 header"},
		{"ipv6 version byte", func() []byte { s := spec(); s.ipVer = 6; return s.build() }(), "bad ipv4 header"},
		{"ihl too small", func() []byte { s := spec(); s.ihl = 4; return s.build() }(), "bad ipv4 header"},
		{"no room for udp", spec().build()[:36], "bad ipv4 header"},
		{"tcp", func() []byte { s := spec(); s.proto = 6; return s.build() }(), "not udp"},
		{"client port", func() []byte { s := spec(); s.dstPort = ClientPort; return s.build() }(), "not to the dhcp server port"},
		{"truncated payload", spec().build()[:100], "truncated dhcp payload"},
		{"bootp reply", func() []byte { s := spec(); s.op = opReply; return s.build() }(), "not a bootp request"},
		{"hlen zero", func() []byte { s := spec(); s.hlen = 0; return s.build() }(), "bad hlen 0"},
		{"no cookie", func() []byte { s := spec(); s.cookie = []byte{1, 2, 3, 4}; return s.build() }(), "no dhcp magic cookie"},
		{"truncated option", func() []byte { s := spec(); s.opts = []byte{OptRequestedIP, 4, 10, 1}; return s.build() }(), "truncated option 50"},
		{"option with no length", func() []byte { s := spec(); s.opts = []byte{OptRequestedIP}; return s.build() }(), "truncated option 50"},
		{"offer from a client", func() []byte { s := spec(); s.opts = []byte{OptMessageType, 1, TypeOffer, OptEnd}; return s.build() }(), "unhandled dhcp message type 2"},
		{"no message type", func() []byte { s := spec(); s.opts = []byte{OptEnd}; return s.build() }(), "unhandled dhcp message type 0"},
	}
	for _, c := range cases {
		_, err := Parse(c.frame)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
}

// decoded is a built reply taken apart for assertions.
type decoded struct {
	dst, src        net.IP
	dstPort         uint16
	flags           uint16
	ciaddr, yiaddr  net.IP
	siaddr, giaddr  net.IP
	chaddr          net.HardwareAddr
	xid             uint32
	codes           []byte
	opts            map[byte][]byte
	length, ipTotal int
}

func decode(t *testing.T, payload []byte) decoded {
	t.Helper()
	d := decoded{
		dst: net.IP(payload[16:20]), src: net.IP(payload[12:16]),
		dstPort: binary.BigEndian.Uint16(payload[22:24]),
		ipTotal: int(binary.BigEndian.Uint16(payload[2:4])), length: len(payload),
		opts: map[byte][]byte{},
	}
	b := payload[28:]
	d.xid = binary.BigEndian.Uint32(b[4:8])
	d.flags = binary.BigEndian.Uint16(b[10:12])
	d.ciaddr, d.yiaddr, d.siaddr, d.giaddr = net.IP(b[12:16]), net.IP(b[16:20]), net.IP(b[20:24]), net.IP(b[24:28])
	d.chaddr = net.HardwareAddr(b[28:34])
	o := b[240:]
	for len(o) >= 1 && o[0] != OptEnd {
		code, n := o[0], int(o[1])
		d.codes = append(d.codes, code)
		d.opts[code] = o[2 : 2+n]
		o = o[2+n:]
	}
	if len(o) == 0 || o[0] != OptEnd {
		t.Fatal("reply has no end option")
	}
	return d
}

var (
	req  = &Message{Xid: 0xdeadbeef, Flags: 0x0100, HType: 1, HLen: 6, ClientMAC: net.HardwareAddr{2, 0, 0, 0, 0, 1}}
	gw   = net.IPv4(10, 1, 1, 1)
	your = net.IPv4(10, 1, 1, 10)
)

// rfc2131 4.3.1 Table 3 and 4.1 (DH4-18, DH4-11, DH4-10): the client's
// xid, flags, giaddr, hlen and chaddr come back; siaddr stays zero
// (no next bootstrap server); the destination follows 4.1.
func TestBuildCopiesClientFieldsAndAddressesPerSection41(t *testing.T) {
	// Plain OFFER: unicast to yiaddr, flags as the client set them.
	p, _ := Build(req, Reply{Type: TypeOffer, YourIP: your, ServerID: gw, Options: []Option{{Code: OptLeaseTime, Data: U32(300)}}})
	d := decode(t, p)
	if !d.dst.Equal(your) || !d.src.Equal(gw) || d.dstPort != ClientPort || d.xid != 0xdeadbeef || d.flags != 0x0100 ||
		!d.yiaddr.Equal(your) || !d.siaddr.Equal(net.IPv4zero) || !d.ciaddr.Equal(net.IPv4zero) ||
		d.chaddr.String() != "02:00:00:00:00:01" || d.ipTotal != d.length ||
		!bytes.Equal(d.codes, []byte{OptMessageType, OptServerID, OptLeaseTime}) || !bytes.Equal(d.opts[OptServerID], gw.To4()) {
		t.Fatalf("offer %+v", d)
	}
	// Broadcast bit set: IP broadcast.
	bc := *req
	bc.Flags = flagBroadcast
	if d := decode(t, first(Build(&bc, Reply{Type: TypeOffer, YourIP: your, ServerID: gw}))); !d.dst.Equal(net.IPv4bcast) {
		t.Fatalf("broadcast bit ignored: dst %v", d.dst)
	}
	// ciaddr set (RENEWING): unicast to ciaddr, ciaddr copied into the ACK.
	rn := *req
	rn.ClientIP = your
	if d := decode(t, first(Build(&rn, Reply{Type: TypeAck, YourIP: your, ClientIP: your, ServerID: gw}))); !d.dst.Equal(your) || !d.ciaddr.Equal(your) {
		t.Fatalf("renewing ack: dst %v ciaddr %v", d.dst, d.ciaddr)
	}
	// NAK with giaddr zero: broadcast, nothing of a lease.
	if d := decode(t, first(Build(&rn, Reply{Type: TypeNak, ServerID: gw}))); !d.dst.Equal(net.IPv4bcast) || !d.yiaddr.Equal(net.IPv4zero) || !d.ciaddr.Equal(net.IPv4zero) {
		t.Fatalf("nak: %+v", d)
	}
	// Relayed: to giaddr on the server port, giaddr copied, and a NAK
	// gets the broadcast bit for the relay (4.3.2).
	rl := *req
	rl.GatewayIP = net.IPv4(192, 0, 2, 1)
	d = decode(t, first(Build(&rl, Reply{Type: TypeOffer, YourIP: your, ServerID: gw})))
	if !d.dst.Equal(rl.GatewayIP) || d.dstPort != ServerPort || !d.giaddr.Equal(rl.GatewayIP) || d.flags != 0x0100 {
		t.Fatalf("relayed offer: %+v", d)
	}
	if d := decode(t, first(Build(&rl, Reply{Type: TypeNak, ServerID: gw}))); d.flags&flagBroadcast == 0 || !d.dst.Equal(rl.GatewayIP) {
		t.Fatalf("relayed nak: %+v", d)
	}
}

func first(p []byte, _ bool) []byte { return p }

// rfc6842 sec 3 (DH4-65): the client identifier a client sent comes
// back unaltered in the OFFER, the ACK and the NAK, and a client that
// sent none is sent none.
func TestBuildReturnsTheClientIdentifierTheClientSent(t *testing.T) {
	id := []byte{1, 2, 0, 0, 0, 0, 1}
	with := *req
	with.ClientID = id
	for _, typ := range []uint8{TypeOffer, TypeAck, TypeNak} {
		d := decode(t, first(Build(&with, Reply{Type: typ, YourIP: your, ServerID: gw})))
		if !bytes.Equal(d.opts[OptClientID], id) {
			t.Fatalf("type %d: client identifier %x, want %x", typ, d.opts[OptClientID], id)
		}
		if d := decode(t, first(Build(req, Reply{Type: typ, YourIP: your, ServerID: gw}))); d.opts[OptClientID] != nil {
			t.Fatalf("type %d: a client identifier was sent to a client that sent none", typ)
		}
	}
}

// rfc951 sec 3, rfc1542 2.1 (DH4-66): nothing leaves shorter than the
// 300 octets of a BOOTP message; what a short payload is filled with
// is pad options after its end option (rfc2132 3.2), and a payload
// already that long is sent as it is.
func TestNoMessageLeavesShorterThanABootpMessage(t *testing.T) {
	p, _ := Build(req, Reply{Type: TypeNak, ServerID: gw})
	dhcp := p[28:]
	if len(dhcp) != minBootpLen || int(binary.BigEndian.Uint16(p[24:26])) != 8+minBootpLen || int(binary.BigEndian.Uint16(p[2:4])) != len(p) {
		t.Fatalf("a nak of %d octets, udp length %d, ip length %d of %d", len(dhcp), binary.BigEndian.Uint16(p[24:26]), binary.BigEndian.Uint16(p[2:4]), len(p))
	}
	end := bytes.IndexByte(dhcp[headerLen+4:], OptEnd)
	if end < 0 || !bytes.Equal(dhcp[headerLen+4+end+1:], make([]byte, len(dhcp)-headerLen-4-end-1)) {
		t.Fatalf("the fill after the end option is not pad options: %x", dhcp[headerLen+4:])
	}
	// A relayed payload shorter than that is filled the same way, and
	// the caller's slice is left as it was.
	short := append(make([]byte, headerLen, headerLen+200), MagicCookie...)
	short = append(short, OptMessageType, 1, TypeDiscover, OptEnd)
	if out := Datagram(gw, your, ServerPort, ServerPort, short); len(out) != 28+minBootpLen || len(short) != headerLen+8 {
		t.Fatalf("a relayed payload of %d octets left as %d", len(short), len(out)-28)
	}
	long := make([]byte, 400)
	if out := Datagram(gw, your, ServerPort, ClientPort, long); len(out) != 28+400 {
		t.Fatalf("a 400 octet payload left as %d", len(out)-28)
	}
}

// rfc3046 2.2 (DH4-20): the whole option 82 comes back as the last
// option; when it cannot fit the client's maximum message size the
// reply goes without it and the caller counts.
func TestBuildEchoesRelayAgentLastWithinTheMaximum(t *testing.T) {
	relay := []byte{1, 2, 'c', '1'}
	p, dropped := Build(req, Reply{Type: TypeAck, YourIP: your, ServerID: gw, Options: []Option{{Code: OptSubnetMask, Data: []byte{255, 255, 255, 0}}}, RelayAgent: relay})
	d := decode(t, p)
	if dropped || d.codes[len(d.codes)-1] != OptRelayAgent || !bytes.Equal(d.opts[OptRelayAgent], relay) {
		t.Fatalf("relay agent not echoed last: %v %v", d.codes, dropped)
	}
	// 308 octets of options fit a 576 octet message; a 255 octet
	// domain plus a 100 octet circuit id do not.
	big := Reply{Type: TypeAck, YourIP: your, ServerID: gw,
		Options:    []Option{{Code: OptDomainName, Data: bytes.Repeat([]byte{'d'}, 250)}},
		RelayAgent: bytes.Repeat([]byte{1}, 100)}
	p, dropped = Build(req, big)
	if !dropped || decode(t, p).opts[OptRelayAgent] != nil || len(p) > minMessageSize {
		t.Fatalf("oversize reply kept option 82: dropped=%v len=%d", dropped, len(p))
	}
	// A client that raised its maximum (option 57) gets it.
	wide := *req
	wide.MaxMessageSize = 1500
	if p, dropped = Build(&wide, big); dropped || decode(t, p).opts[OptRelayAgent] == nil {
		t.Fatal("option 82 dropped under a raised maximum")
	}
}

// rfc3442 (DH4-23): the destination descriptor is the width then the
// significant octets, then the router.
func TestClasslessRouteEncoding(t *testing.T) {
	cases := []struct {
		cidr string
		want []byte
	}{
		{"0.0.0.0/0", []byte{0, 10, 1, 1, 1}},
		{"10.0.0.0/8", []byte{8, 10, 10, 1, 1, 1}},
		{"10.17.0.0/16", []byte{16, 10, 17, 10, 1, 1, 1}},
		{"10.229.0.128/25", []byte{25, 10, 229, 0, 128, 10, 1, 1, 1}},
		{"10.198.122.47/32", []byte{32, 10, 198, 122, 47, 10, 1, 1, 1}},
	}
	for _, c := range cases {
		_, n, _ := net.ParseCIDR(c.cidr)
		if got := ClasslessRoute(n, gw); !bytes.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.cidr, got, c.want)
		}
	}
	if got := IPs([]net.IP{gw, your}); !bytes.Equal(got, []byte{10, 1, 1, 1, 10, 1, 1, 10}) {
		t.Fatalf("IPs = %v", got)
	}
}

// A server's reply is read by ParseReply: a request frame is refused
// by op, a reply type by Parse; the UDP length bounds Raw when the
// frame is padded past the message (rfc1542 2.1 reads the lengths).
func TestParseReplyReadsABootreplyAndRawStopsAtTheUdpLength(t *testing.T) {
	if _, err := ParseReply(spec().build()); err == nil || !strings.Contains(err.Error(), "not a bootp reply") {
		t.Fatalf("a request as a reply: %v", err)
	}
	s := spec()
	s.op = opReply
	s.opts = []byte{OptMessageType, 1, TypeOffer, OptServerID, 4, 10, 100, 9, 1, OptSubnetMask, 4, 255, 255, 255, 0, OptDNS, 8, 9, 9, 9, 9, 1, 1, 1, 1, OptRenewalT1, 4, 0, 0, 0, 60, OptRebindingT2, 4, 0, 0, 0, 150, OptEnd}
	frame := s.build()
	n := len(frame)
	// The builder leaves the UDP length zero; a real datagram states it,
	// and the padding past it is not the message.
	binary.BigEndian.PutUint16(frame[14+20+4:14+20+6], uint16(n-(14+20)))
	padded := append(frame, make([]byte, 20)...)
	m, err := ParseReply(padded)
	if err != nil {
		t.Fatal(err)
	}
	if m.Type != TypeOffer || !m.ServerID.Equal(net.IPv4(10, 100, 9, 1)) || m.SubnetMask.String() != "ffffff00" || len(m.DNS) != 2 || m.RenewalT1 != 60 || m.RebindingT2 != 150 {
		t.Fatalf("reply %+v", m)
	}
	if len(m.Raw) != n-(14+20+8) {
		t.Fatalf("raw is %d bytes, the udp payload %d", len(m.Raw), n-(14+20+8))
	}
}

// rfc2132 3.5: the router option lists addresses in order of
// preference, at least one and always whole (a multiple of 4 octets).
// The reader keeps the first, the one the client will route to, and
// nothing of an option that is not whole.
func TestReplyRouterIsTheFirstOfAWholeList(t *testing.T) {
	for name, c := range map[string]struct {
		router []byte
		want   net.IP
	}{
		"one router":       {[]byte{OptRouter, 4, 10, 1, 1, 1}, net.IPv4(10, 1, 1, 1)},
		"two routers":      {[]byte{OptRouter, 8, 10, 1, 1, 1, 10, 1, 1, 254}, net.IPv4(10, 1, 1, 1)},
		"no router option": {nil, nil},
		"three octets":     {[]byte{OptRouter, 3, 10, 1, 1}, nil},
		"six octets":       {[]byte{OptRouter, 6, 10, 1, 1, 1, 10, 1}, nil},
		"an empty option":  {[]byte{OptRouter, 0}, nil},
	} {
		s := spec()
		s.op = opReply
		s.opts = append(append([]byte{OptMessageType, 1, TypeAck, OptServerID, 4, 10, 100, 9, 1}, c.router...), OptEnd)
		m, err := ParseReply(s.build())
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !m.Router.Equal(c.want) {
			t.Errorf("%s: router %v, want %v", name, m.Router, c.want)
		}
	}
}

// Edit keeps pad octets out, stops at a truncated option and places the
// relay agent information last.
func TestEditSkipsPadsAndStopsAtATruncatedOption(t *testing.T) {
	raw := make([]byte, headerLen)
	raw = append(raw, MagicCookie...)
	raw = append(raw, 0, 0, OptMessageType, 1, TypeAck, OptRelayAgent, 3, 1, 1, 'x', OptLeaseTime, 4, 0, 0, 0, 10, OptEnd)
	out := Edit(raw, map[byte][]byte{OptLeaseTime: U32(5)}, nil)
	want := append(append([]byte{}, raw[:headerLen+4]...), OptMessageType, 1, TypeAck, OptLeaseTime, 4, 0, 0, 0, 5, OptRelayAgent, 3, 1, 1, 'x', OptEnd)
	if !bytes.Equal(out, want) {
		t.Fatalf("edited\n%x\nwant\n%x", out[headerLen+4:], want[headerLen+4:])
	}
	truncated := append(append([]byte{}, raw[:headerLen+4]...), OptMessageType, 1, TypeAck, OptLeaseTime, 4, 0)
	out = Edit(truncated, nil, nil)
	if !bytes.Equal(out[headerLen+4:], []byte{OptMessageType, 1, TypeAck, OptEnd}) {
		t.Fatalf("truncated option kept: %x", out[headerLen+4:])
	}
}

// The options are what follows the fixed header and the magic cookie;
// a message that ends at the cookie has none.
func TestRawOptionsOfAMessageThatEndsAtTheCookie(t *testing.T) {
	m := &Message{Raw: make([]byte, headerLen+4)}
	if got := m.RawOptions(); got != nil {
		t.Fatalf("options %v of a message with none", got)
	}
	m.Raw = append(m.Raw, OptMessageType, 1, TypeOffer, OptEnd)
	if got := m.RawOptions(); len(got) != 4 || got[0] != OptMessageType {
		t.Fatalf("options %v", got)
	}
}
