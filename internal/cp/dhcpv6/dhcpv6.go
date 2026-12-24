// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package dhcpv6 is the DHCPv6 wire format and the server engine, the
// ipoe frontend's second engine beside internal/cp/dhcpv4 (ADR 0040
// point 1; design/dhcpv6-ipoe.md, "The dhcpv6 engine"). Parse reads a
// punted frame, which starts at the Ethernet header per the CPRi
// contract, and Build renders the reply the UP frames (the CP is
// L2-ignorant). The engine (server.go) decides per message type
// against the pipeline's Address stage and one circuit's Delivery; it
// names no circuit shape and no frame, so the pppoe frontend drives it
// in-band later (rfc5072). Every rule cites rfc9915 or rfc3646 from
// context/research/specs/rfc (rule 3); the choices the specs leave
// open are ADR 0040's and research/dhcpv6-ipoe.md's.
package dhcpv6

import (
	"encoding/binary"
	"fmt"
	"net"
	"strings"
)

const (
	// rfc9915 7.2.
	ServerPort = 547
	ClientPort = 546

	// rfc9915 7.3.
	TypeSolicit     = 1
	TypeAdvertise   = 2
	TypeRequest     = 3
	TypeConfirm     = 4
	TypeRenew       = 5
	TypeRebind      = 6
	TypeReply       = 7
	TypeRelease     = 8
	TypeDecline     = 9
	TypeReconfigure = 10
	TypeInfoRequest = 11
	TypeRelayForw   = 12
	TypeRelayRepl   = 13

	// rfc9915 21 and the option RFCs the ledger names.
	OptClientID        = 1  // 21.2
	OptServerID        = 2  // 21.3
	OptIANA            = 3  // 21.4
	OptIATA            = 4  // 21.5, obsoleted
	OptIAAddr          = 5  // 21.6
	OptORO             = 6  // 21.7
	OptPreference      = 7  // 21.8
	OptElapsedTime     = 8  // 21.9
	OptRelayMsg        = 9  // 21.10
	OptAuth            = 11 // 21.11
	OptUnicast         = 12 // 21.12, obsoleted
	OptStatusCode      = 13 // 21.13
	OptRapidCommit     = 14 // 21.14
	OptUserClass       = 15 // 21.15
	OptVendorClass     = 16 // 21.16
	OptVendorOpts      = 17 // 21.17
	OptInterfaceID     = 18 // 21.18
	OptReconfMsg       = 19 // 21.19
	OptReconfAccept    = 20 // 21.20
	OptDNSServers      = 23 // rfc3646 3
	OptDomainList      = 24 // rfc3646 4
	OptIAPD            = 25 // 21.21
	OptIAPrefix        = 26 // 21.22
	OptInfoRefreshTime = 32 // 21.23
	OptRemoteID        = 37 // rfc4649 3
	OptSubscriberID    = 38 // rfc4580 2
	OptClientFQDN      = 39 // rfc4704 4.1
	OptClientLinkLayer = 79 // rfc6939 4
	OptSolMaxRT        = 82 // 21.24
	OptInfMaxRT        = 83 // 21.25

	// rfc9915 21.13 Table 3; UseMulticast (5) is obsoleted.
	StatusSuccess       = 0
	StatusUnspecFail    = 1
	StatusNoAddrsAvail  = 2
	StatusNoBinding     = 3
	StatusNotOnLink     = 4
	StatusNoPrefixAvail = 6

	// rfc9915 7.6: the Information Refresh Time's bounds (21.23).
	IRTDefault = 86400
	IRTMinimum = 600

	// rfc9915 11.3: DUID-EN is type 2; the enterprise number is
	// veesix ::networks' PEN (research/radius.md Decisions 3).
	duidEN           = 2
	VeesixEnterprise = 66471

	// Header sizes: the client/server header (8) and the relay header
	// (9), the IPv6 and UDP headers the datagram wraps the message in.
	clientHeaderLen = 4
	relayHeaderLen  = 34
	ipv6HeaderLen   = 40
	udpHeaderLen    = 8
)

// AllRelayAgentsAndServers is ff02::1:2 (rfc9915 7.1), the destination
// of every client message (5, 16).
var AllRelayAgentsAndServers = net.ParseIP("ff02::1:2")

// Status is a Status Code option (21.13), at the top level of a message
// or inside an IA.
type Status struct {
	Code    uint16
	Message string
}

// IAAddress is an IA Address option (21.6) inside an IA_NA.
type IAAddress struct {
	Address   net.IP
	Preferred uint32
	Valid     uint32
	Status    *Status
}

// IAPrefix is an IA Prefix option (21.22) inside an IA_PD.
type IAPrefix struct {
	Prefix    *net.IPNet
	Preferred uint32
	Valid     uint32
	Status    *Status
}

// IANA is an IA_NA option (21.4) with its encapsulated options.
type IANA struct {
	IAID      uint32
	T1, T2    uint32
	Addresses []IAAddress
	Status    *Status
}

// IAPD is an IA_PD option (21.21) with its encapsulated options.
type IAPD struct {
	IAID     uint32
	T1, T2   uint32
	Prefixes []IAPrefix
	Status   *Status
}

// Message is the parsed view of one DHCPv6 message as punted: the
// header fields, the options the engine and the relay read, and the
// arrival (addresses, MACs, ports, tags) the rules of 16 and 18.3.10
// need. Unread options are skipped by length (16: "MUST NOT discard
// messages that contain unknown options").
type Message struct {
	// Type and XID are the innermost message's: a Relay-forward or
	// Relay-reply chain (9) is unwrapped at the parse and kept in
	// Relays, outermost first, so the client-level fields below always
	// describe the client's or server's own message (#204; design/
	// dhcpv6-ipoe.md, "The codec's relay half").
	Type uint8
	XID  uint32 // the 3-octet transaction-id (8)
	// Relays is the chain the message arrived in, outermost first;
	// empty for a bare message.
	Relays []Relay

	ClientID []byte // 21.2, the DUID, opaque (11)
	ServerID []byte // 21.3
	IANA     []IANA // 21.4, in order; a message may carry several (21)
	IAPD     []IAPD // 21.21
	// IATA counts the IA_TA options seen and ignored (21.5).
	IATA int
	ORO  []uint16 // 21.7
	// Preference is the option's value; HasPreference says it was
	// present (absence means 0, 21.8).
	Preference        uint8
	HasPreference     bool
	ElapsedTime       uint16 // 21.9, hundredths of a second
	RapidCommit       bool   // 21.14
	ReconfigureAccept bool   // 21.20, recorded and never acted on
	UserClass         string // 21.15, the first class as text (evidence)
	VendorClass       string // 21.16, the first vendor-class-data as text (evidence)
	Status            *Status
	DNS               []net.IP // rfc3646 3
	DomainList        []string // rfc3646 4
	InfoRefreshTime   uint32   // 21.23
	ClientFQDN        string   // rfc4704 4.1, the domain name (hostname evidence)

	// The arrival. SrcIP is the reply's destination (18.3.10), SrcMAC
	// the frame's source (the unified key's MAC, ADR 0040 point 2;
	// behind an LDRA the client's, rfc6221 6.1), DstIP what the unicast
	// rule of 16 reads, DstMAC the frame's destination.
	SrcIP, DstIP     net.IP
	SrcMAC, DstMAC   net.HardwareAddr
	SrcPort, DstPort uint16
	// Arrival tags as seen on the frame; identity comes from the CPRi
	// circuit reference, never from these.
	OuterVlan, InnerVlan uint16

	// Raw is the DHCPv6 message as received at the outermost level,
	// msg-type through the end of the UDP payload: what a relay
	// forwards whole inside its own Relay Message option (19.1.2, 19.4)
	// and what a server records for the return path (19.3).
	Raw []byte
}

// Unicast reports whether the client sent the message to a unicast
// destination (16: "Servers SHOULD NOT accept unicast traffic from
// clients"; the Server Unicast option is obsoleted, 21.12).
func (m *Message) Unicast() bool { return !m.DstIP.IsMulticast() }

// Relayed reports a message that arrived inside at least one
// Relay-forward or Relay-reply (9).
func (m *Message) Relayed() bool { return len(m.Relays) > 0 }

// Parse walks an Ethernet frame to a DHCPv6 message addressed to a
// server: the tags, the IPv6 header, UDP to the server port with its
// checksum verified (rfc8200 8.1: a UDP checksum is mandatory over
// IPv6 and a zero one is discarded), then the message. Frames that are
// not DHCPv6 toward a server return an error; the caller counts and
// drops, it never guesses.
func Parse(frame []byte) (*Message, error) {
	if len(frame) < 14 {
		return nil, fmt.Errorf("short frame: %d bytes", len(frame))
	}
	off := 12
	var outer, inner uint16
	for i := 0; i < 2; i++ {
		et := binary.BigEndian.Uint16(frame[off : off+2])
		if et != 0x8100 && et != 0x88a8 && et != 0x9100 && et != 0x9200 {
			break
		}
		if len(frame) < off+4 {
			return nil, fmt.Errorf("truncated vlan tag")
		}
		tag := binary.BigEndian.Uint16(frame[off+2:off+4]) & 0x0fff
		if i == 0 {
			outer = tag
		} else {
			inner = tag
		}
		off += 4
	}
	if len(frame) < off+2 || binary.BigEndian.Uint16(frame[off:off+2]) != 0x86dd {
		return nil, fmt.Errorf("not ipv6")
	}
	off += 2
	m, err := ParseDatagram(frame[off:])
	if err != nil {
		return nil, err
	}
	m.SrcMAC = net.HardwareAddr(append([]byte{}, frame[6:12]...))
	m.DstMAC = net.HardwareAddr(append([]byte{}, frame[0:6]...))
	m.OuterVlan, m.InnerVlan = outer, inner
	return m, nil
}

// ParseDatagram reads a DHCPv6 message from the IPv6 header onward: the
// IPv6 and UDP rules of Parse without the Ethernet walk, for a message
// that arrived inside a PPP frame (rfc5072 sec 2, protocol 0x0057; the
// pppoe frontend's in-band DHCPv6, research/pppoe.md PP-105). The MACs
// and tags are the caller's to set.
func ParseDatagram(ip []byte) (*Message, error) {
	if len(ip) < ipv6HeaderLen+udpHeaderLen {
		return nil, fmt.Errorf("truncated ipv6 header")
	}
	if ip[0]>>4 != 6 {
		return nil, fmt.Errorf("bad ipv6 version")
	}
	// The client messages the design accepts carry no extension header
	// (rfc8200 4): anything but UDP as the next header is refused.
	if ip[6] != 17 {
		return nil, fmt.Errorf("not udp")
	}
	payloadLen := int(binary.BigEndian.Uint16(ip[4:6]))
	if payloadLen < udpHeaderLen || len(ip) < ipv6HeaderLen+payloadLen {
		return nil, fmt.Errorf("ipv6 payload length %d does not fit the frame", payloadLen)
	}
	src := net.IP(append([]byte{}, ip[8:24]...))
	dst := net.IP(append([]byte{}, ip[24:40]...))
	udp := ip[ipv6HeaderLen : ipv6HeaderLen+payloadLen]
	srcPort := binary.BigEndian.Uint16(udp[0:2])
	dstPort := binary.BigEndian.Uint16(udp[2:4])
	if dstPort != ServerPort {
		return nil, fmt.Errorf("not to the dhcpv6 server port")
	}
	udpLen := int(binary.BigEndian.Uint16(udp[4:6]))
	if udpLen < udpHeaderLen || udpLen > len(udp) {
		return nil, fmt.Errorf("udp length %d does not fit the payload", udpLen)
	}
	udp = udp[:udpLen]
	if binary.BigEndian.Uint16(udp[6:8]) == 0 {
		return nil, fmt.Errorf("udp checksum zero (rfc8200 8.1)")
	}
	if udpChecksum(src, dst, udp) != 0 {
		return nil, fmt.Errorf("udp checksum mismatch")
	}
	m, err := ParseMessage(udp[udpHeaderLen:])
	if err != nil {
		return nil, err
	}
	m.SrcIP, m.DstIP = src, dst
	m.SrcPort, m.DstPort = srcPort, dstPort
	return m, nil
}

// ParseMessage reads a DHCPv6 message from msg-type onward (8, 9): a
// punted datagram's payload. A Relay-forward or Relay-reply is
// unwrapped level by level into Relays and the innermost message is
// what the Message describes; Raw is the outermost bytes.
func ParseMessage(raw []byte) (*Message, error) {
	m, err := parseLevel(raw, 0)
	if err != nil {
		return nil, err
	}
	m.Raw = append([]byte{}, raw...)
	return m, nil
}

// parseLevel reads one level: a relay header (9) with its options and
// the encapsulated message it recurses into, or the client-level
// message (8). depth counts the relay levels above this one; a chain
// deeper than HOP_COUNT_LIMIT plus one is malformed (7.6: no
// conformant chain is longer).
func parseLevel(raw []byte, depth int) (*Message, error) {
	if len(raw) < 1 {
		return nil, fmt.Errorf("empty dhcpv6 message")
	}
	switch raw[0] {
	case TypeRelayForw, TypeRelayRepl:
		if depth > HopCountLimit {
			return nil, fmt.Errorf("relay chain deeper than %d levels", HopCountLimit+1)
		}
		// 9: msg-type, hop-count, link-address, peer-address, options.
		if len(raw) < relayHeaderLen {
			return nil, fmt.Errorf("truncated relay header")
		}
		level := Relay{Type: raw[0], HopCount: raw[1],
			LinkAddress: net.IP(append([]byte{}, raw[2:18]...)),
			PeerAddress: net.IP(append([]byte{}, raw[18:34]...))}
		if err := level.readOptions(raw[relayHeaderLen:]); err != nil {
			return nil, err
		}
		if level.Message == nil {
			// 9.1, 9.2: a relay message MUST include a Relay Message
			// option.
			return nil, fmt.Errorf("relay message without a Relay Message option")
		}
		inner, err := parseLevel(level.Message, depth+1)
		if err != nil {
			return nil, err
		}
		inner.Relays = append([]Relay{level}, inner.Relays...)
		return inner, nil
	}
	// 8: msg-type, the 3-octet transaction-id, options.
	if len(raw) < clientHeaderLen {
		return nil, fmt.Errorf("truncated dhcpv6 header")
	}
	m := &Message{Type: raw[0], XID: uint32(raw[1])<<16 | uint32(raw[2])<<8 | uint32(raw[3])}
	if err := m.readOptions(raw[clientHeaderLen:]); err != nil {
		return nil, err
	}
	return m, nil
}

// readOptions walks one options area (21.1: code, length, data, no
// padding, no end marker; a truncated option is a malformed message).
func (m *Message) readOptions(opts []byte) error {
	for len(opts) > 0 {
		if len(opts) < 4 {
			return fmt.Errorf("truncated option header")
		}
		code := binary.BigEndian.Uint16(opts[0:2])
		length := int(binary.BigEndian.Uint16(opts[2:4]))
		if len(opts) < 4+length {
			return fmt.Errorf("truncated option %d", code)
		}
		value := opts[4 : 4+length]
		opts = opts[4+length:]
		switch code {
		case OptClientID:
			m.ClientID = append([]byte{}, value...)
		case OptServerID:
			m.ServerID = append([]byte{}, value...)
		case OptIANA:
			ia, err := parseIANA(value)
			if err != nil {
				return err
			}
			m.IANA = append(m.IANA, ia)
		case OptIATA:
			// 21.5: "When the server receives an IA_TA option, the
			// option SHOULD be ignored and the message processing
			// should continue as usual."
			m.IATA++
		case OptIAPD:
			ia, err := parseIAPD(value)
			if err != nil {
				return err
			}
			m.IAPD = append(m.IAPD, ia)
		case OptORO:
			for i := 0; i+2 <= length; i += 2 {
				m.ORO = append(m.ORO, binary.BigEndian.Uint16(value[i:i+2]))
			}
		case OptPreference:
			if length == 1 {
				m.Preference, m.HasPreference = value[0], true
			}
		case OptElapsedTime:
			if length == 2 {
				m.ElapsedTime = binary.BigEndian.Uint16(value)
			}
		case OptStatusCode:
			m.Status = parseStatus(value)
		case OptRapidCommit:
			m.RapidCommit = true
		case OptUserClass:
			// 21.15: user-class-data is length-prefixed fields; the
			// first is kept as text evidence.
			if length >= 2 {
				if n := int(binary.BigEndian.Uint16(value[0:2])); 2+n <= length {
					m.UserClass = string(value[2 : 2+n])
				}
			}
		case OptVendorClass:
			// 21.16: enterprise-number then length-prefixed
			// vendor-class-data fields; the first is kept as text.
			if length >= 6 {
				if n := int(binary.BigEndian.Uint16(value[4:6])); 6+n <= length {
					m.VendorClass = string(value[6 : 6+n])
				}
			}
		case OptReconfAccept:
			m.ReconfigureAccept = true
		case OptDNSServers:
			// rfc3646 3: a multiple of 16 octets.
			for i := 0; i+16 <= length; i += 16 {
				m.DNS = append(m.DNS, net.IP(append([]byte{}, value[i:i+16]...)))
			}
		case OptDomainList:
			m.DomainList = decodeDomainList(value)
		case OptInfoRefreshTime:
			if length == 4 {
				m.InfoRefreshTime = binary.BigEndian.Uint32(value)
			}
		case OptClientFQDN:
			// rfc4704 4.1: flags, then the domain name as rfc1035 3.1
			// labels (a partial name has no terminating zero).
			if length >= 1 {
				names := decodeDomainList(value[1:])
				if len(names) > 0 {
					m.ClientFQDN = names[0]
				}
			}
		}
		// OptAuth, OptUnicast (21.12: "SHOULD be ignored"), OptVendorOpts,
		// OptReconfMsg, OptSolMaxRT, OptInfMaxRT and anything unknown
		// are skipped by length (16). So are the relay options at this
		// level: Interface-Id "MUST NOT appear in any message except a
		// Relay-forward or Relay-reply" (21.18), option 79 anywhere but
		// a Relay-forward is silently ignored (rfc6939 6), and Remote-ID
		// and Subscriber-ID are relay options (rfc4649 3, rfc4580 2);
		// Relay.readOptions reads them where they belong.
	}
	return nil
}

func parseStatus(value []byte) *Status {
	if len(value) < 2 {
		return nil
	}
	return &Status{Code: binary.BigEndian.Uint16(value[0:2]), Message: string(value[2:])}
}

// parseIANA: 21.4 (IAID, T1, T2, then the IA_NA-options: IA Address
// and Status Code).
func parseIANA(value []byte) (IANA, error) {
	if len(value) < 12 {
		return IANA{}, fmt.Errorf("truncated IA_NA")
	}
	ia := IANA{IAID: binary.BigEndian.Uint32(value[0:4]), T1: binary.BigEndian.Uint32(value[4:8]), T2: binary.BigEndian.Uint32(value[8:12])}
	err := walkOptions(value[12:], func(code uint16, v []byte) error {
		switch code {
		case OptIAAddr:
			// 21.6: 16 octets of address, preferred, valid, then the
			// IAaddr-options.
			if len(v) < 24 {
				return fmt.Errorf("truncated IA Address")
			}
			a := IAAddress{Address: net.IP(append([]byte{}, v[0:16]...)), Preferred: binary.BigEndian.Uint32(v[16:20]), Valid: binary.BigEndian.Uint32(v[20:24])}
			_ = walkOptions(v[24:], func(c uint16, s []byte) error {
				if c == OptStatusCode {
					a.Status = parseStatus(s)
				}
				return nil
			})
			ia.Addresses = append(ia.Addresses, a)
		case OptStatusCode:
			ia.Status = parseStatus(v)
		}
		return nil
	})
	return ia, err
}

// parseIAPD: 21.21 (IAID, T1, T2, then the IA_PD-options: IA Prefix
// and Status Code).
func parseIAPD(value []byte) (IAPD, error) {
	if len(value) < 12 {
		return IAPD{}, fmt.Errorf("truncated IA_PD")
	}
	ia := IAPD{IAID: binary.BigEndian.Uint32(value[0:4]), T1: binary.BigEndian.Uint32(value[4:8]), T2: binary.BigEndian.Uint32(value[8:12])}
	err := walkOptions(value[12:], func(code uint16, v []byte) error {
		switch code {
		case OptIAPrefix:
			// 21.22: preferred, valid, prefix-length, 16 octets of
			// prefix, then the IAprefix-options.
			if len(v) < 25 {
				return fmt.Errorf("truncated IA Prefix")
			}
			p := IAPrefix{Preferred: binary.BigEndian.Uint32(v[0:4]), Valid: binary.BigEndian.Uint32(v[4:8])}
			bits := int(v[8])
			if bits > 128 {
				return fmt.Errorf("IA Prefix length %d", bits)
			}
			p.Prefix = &net.IPNet{IP: net.IP(append([]byte{}, v[9:25]...)), Mask: net.CIDRMask(bits, 128)}
			_ = walkOptions(v[25:], func(c uint16, s []byte) error {
				if c == OptStatusCode {
					p.Status = parseStatus(s)
				}
				return nil
			})
			ia.Prefixes = append(ia.Prefixes, p)
		case OptStatusCode:
			ia.Status = parseStatus(v)
		}
		return nil
	})
	return ia, err
}

func walkOptions(opts []byte, fn func(code uint16, value []byte) error) error {
	for len(opts) > 0 {
		if len(opts) < 4 {
			return fmt.Errorf("truncated option header")
		}
		code := binary.BigEndian.Uint16(opts[0:2])
		length := int(binary.BigEndian.Uint16(opts[2:4]))
		if len(opts) < 4+length {
			return fmt.Errorf("truncated option %d", code)
		}
		if err := fn(code, opts[4:4+length]); err != nil {
			return err
		}
		opts = opts[4+length:]
	}
	return nil
}

// decodeDomainList reads rfc1035 3.1 labels (rfc9915 10, rfc3646 4),
// one name per terminating zero; a name without the terminator (a
// partial FQDN) is still returned.
func decodeDomainList(b []byte) []string {
	var names []string
	var labels []string
	for len(b) > 0 {
		n := int(b[0])
		b = b[1:]
		if n == 0 {
			names = append(names, strings.Join(labels, "."))
			labels = nil
			continue
		}
		if n > 63 || len(b) < n {
			break
		}
		labels = append(labels, string(b[:n]))
		b = b[n:]
	}
	if len(labels) > 0 {
		names = append(names, strings.Join(labels, "."))
	}
	return names
}

// EncodeDomainList is the rfc1035 3.1 wire form of a name list (rfc9915
// 10: "The message compression scheme ... MUST NOT be used"): a length
// octet then the label, a zero octet ending each name. The RA's DNSSL
// shares the shape (rfc8106 5.2).
func EncodeDomainList(names []string) ([]byte, error) {
	var out []byte
	for _, name := range names {
		name = strings.TrimSuffix(name, ".")
		if name == "" {
			return nil, fmt.Errorf("domain list: an empty name")
		}
		for _, label := range strings.Split(name, ".") {
			if len(label) == 0 || len(label) > 63 {
				return nil, fmt.Errorf("domain list %q: a label is outside 1 to 63 octets (rfc1035 2.3.4)", name)
			}
			out = append(out, byte(len(label)))
			out = append(out, label...)
		}
		out = append(out, 0)
	}
	return out, nil
}

// Option renders one option in the 21.1 shape.
func Option(code uint16, data []byte) []byte {
	out := make([]byte, 4, 4+len(data))
	binary.BigEndian.PutUint16(out[0:2], code)
	binary.BigEndian.PutUint16(out[2:4], uint16(len(data)))
	return append(out, data...)
}

// StatusOption: 21.13, the message UTF-8 and never NUL-terminated.
func StatusOption(code uint16, message string) []byte {
	b := make([]byte, 2, 2+len(message))
	binary.BigEndian.PutUint16(b, code)
	return Option(OptStatusCode, append(b, message...))
}

// IAAddrOption: 21.6.
func IAAddrOption(ip net.IP, preferred, valid uint32) []byte {
	b := make([]byte, 24)
	copy(b[0:16], ip.To16())
	binary.BigEndian.PutUint32(b[16:20], preferred)
	binary.BigEndian.PutUint32(b[20:24], valid)
	return Option(OptIAAddr, b)
}

// IAPrefixOption: 21.22.
func IAPrefixOption(prefix *net.IPNet, preferred, valid uint32) []byte {
	b := make([]byte, 25)
	binary.BigEndian.PutUint32(b[0:4], preferred)
	binary.BigEndian.PutUint32(b[4:8], valid)
	ones, _ := prefix.Mask.Size()
	b[8] = byte(ones)
	copy(b[9:25], prefix.IP.To16())
	return Option(OptIAPrefix, b)
}

// IAOption renders an IA_NA (21.4) or IA_PD (21.21) with its IAID, T1,
// T2 and the encapsulated options given.
func IAOption(code uint16, iaid, t1, t2 uint32, sub ...[]byte) []byte {
	b := make([]byte, 12)
	binary.BigEndian.PutUint32(b[0:4], iaid)
	binary.BigEndian.PutUint32(b[4:8], t1)
	binary.BigEndian.PutUint32(b[8:12], t2)
	for _, s := range sub {
		b = append(b, s...)
	}
	return Option(code, b)
}

// DNSServersOption: rfc3646 3, in the configured order.
func DNSServersOption(ips []net.IP) []byte {
	b := make([]byte, 0, 16*len(ips))
	for _, ip := range ips {
		b = append(b, ip.To16()...)
	}
	return Option(OptDNSServers, b)
}

// U32Option renders a 4-octet value: the Information Refresh Time
// (21.23).
func U32Option(code uint16, v uint32) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, v)
	return Option(code, b)
}

// DUID renders the server's DUID-EN (11.3): type 2, the enterprise
// number, the identifier the operator set (ADR 0040 point 4). The
// identifier is 1 to 128 octets (11.1), which the module's leaf holds.
func DUID(enterprise uint32, identifier string) []byte {
	b := make([]byte, 6, 6+len(identifier))
	binary.BigEndian.PutUint16(b[0:2], duidEN)
	binary.BigEndian.PutUint32(b[2:6], enterprise)
	return append(b, identifier...)
}

// Reply is what the engine decided; Build renders it (8, 18.3): the
// type, the client's transaction-id, the Server Identifier, the Client
// Identifier when the client sent one (18.3: "MUST always contain the
// Server Identifier option ... and the Client Identifier option from
// the client message if one was present"), then the options in the
// engine's order.
type Reply struct {
	Type     uint8
	XID      uint32
	ServerID []byte
	ClientID []byte
	Options  [][]byte
}

// Build renders the message from msg-type onward.
func Build(r Reply) []byte {
	out := []byte{r.Type, byte(r.XID >> 16), byte(r.XID >> 8), byte(r.XID)}
	out = append(out, Option(OptServerID, r.ServerID)...)
	if len(r.ClientID) > 0 {
		out = append(out, Option(OptClientID, r.ClientID)...)
	}
	for _, o := range r.Options {
		out = append(out, o...)
	}
	return out
}

// Datagram wraps a message in the UDP and IPv6 headers of an IP-up
// payload the UP frames: a server's Advertise or Reply to the client's
// source address (18.3.10) from the circuit's gateway, ports 547 to
// 546 (7.2), hop limit 64, with the UDP checksum over the pseudo-header
// (rfc8200 8.1). The UP builds the Ethernet header from the client MAC
// and its own identity.
func Datagram(src, dst net.IP, srcPort, dstPort uint16, msg []byte) []byte {
	udp := make([]byte, udpHeaderLen, udpHeaderLen+len(msg))
	binary.BigEndian.PutUint16(udp[0:2], srcPort)
	binary.BigEndian.PutUint16(udp[2:4], dstPort)
	binary.BigEndian.PutUint16(udp[4:6], uint16(udpHeaderLen+len(msg)))
	udp = append(udp, msg...)
	sum := udpChecksum(src, dst, udp)
	if sum == 0 {
		// rfc8200 8.1: a computed zero is transmitted as all ones.
		sum = 0xffff
	}
	binary.BigEndian.PutUint16(udp[6:8], sum)

	ip := make([]byte, ipv6HeaderLen, ipv6HeaderLen+len(udp))
	ip[0] = 0x60
	binary.BigEndian.PutUint16(ip[4:6], uint16(len(udp)))
	ip[6] = 17
	ip[7] = 64
	copy(ip[8:24], src.To16())
	copy(ip[24:40], dst.To16())
	return append(ip, udp...)
}

// udpChecksum is the one's complement sum over the rfc8200 8.1
// pseudo-header (source, destination, the upper-layer length as 32
// bits, three zero octets, next header 17) and the UDP header and
// payload with the checksum field as it stands: zero while computing,
// the sender's value while verifying, when the result is zero.
func udpChecksum(src, dst net.IP, udp []byte) uint16 {
	var sum uint32
	add := func(b []byte) {
		for i := 0; i+1 < len(b); i += 2 {
			sum += uint32(binary.BigEndian.Uint16(b[i : i+2]))
		}
		if len(b)%2 == 1 {
			sum += uint32(b[len(b)-1]) << 8
		}
	}
	add(src.To16())
	add(dst.To16())
	var length [4]byte
	binary.BigEndian.PutUint32(length[:], uint32(len(udp)))
	add(length[:])
	add([]byte{0, 0, 0, 17})
	add(udp)
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	return ^uint16(sum)
}
