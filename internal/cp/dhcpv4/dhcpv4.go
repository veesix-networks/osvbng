// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package dhcpv4 is the DHCPv4 wire format, stdlib-only: osvbng's analog of
// v0's pkg/dhcp4 (the codec, no server logic; the server engine is the
// ipoe frontend's, cp-admission-pipeline.md). Parse reads a punted
// frame, which starts at the Ethernet header per the CPRi contract, and
// Build renders the IP-up reply the UP frames (the CP is L2-ignorant).
// Every rule here cites rfc2131, rfc2132, rfc3046 or rfc3442 from
// context/research/specs (rule 3); the choices the specs leave open are
// research/dhcpv4-ipoe.md's.
package dhcpv4

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net"
)

const (
	ServerPort = 67
	ClientPort = 68

	opRequest = 1
	opReply   = 2

	// Fixed BOOTP header, then the four-octet cookie (rfc2131 2, 3).
	headerLen = 236
	// rfc2131 2: a client MUST accept an options field of at least 312
	// octets, which is a 576 octet message; rfc2132 9.10 lets the client
	// raise the maximum.
	minMessageSize = 576
	// rfc951 sec 3: a BOOTP message is 300 octets, the least a DHCP
	// message is sent as (rfc1542 2.1).
	minBootpLen = 300

	// rfc2132 option codes.
	OptSubnetMask     = 1  // 3.3
	OptRouter         = 3  // 3.5
	OptDNS            = 6  // 3.8
	OptHostname       = 12 // 3.14
	OptDomainName     = 15 // 3.17
	OptBroadcast      = 28 // 5.3
	OptRequestedIP    = 50 // 9.1
	OptLeaseTime      = 51 // 9.2
	OptOverload       = 52 // 9.3
	OptMessageType    = 53 // 9.6
	OptServerID       = 54 // 9.7
	OptParamRequest   = 55 // 9.8
	OptMessage        = 56 // 9.9
	OptMaxMessageSize = 57 // 9.10
	OptRenewalT1      = 58 // 9.11
	OptRebindingT2    = 59 // 9.12
	OptVendorClass    = 60 // 9.13
	OptClientID       = 61 // 9.14
	OptRelayAgent     = 82 // rfc3046 2.0
	OptClasslessRoute = 121
	OptEnd            = 255

	// MaxOptionLen is the most one length octet carries (rfc2132 2,
	// rfc3046 2.0): an option's value and a sub-option's alike.
	MaxOptionLen = 255

	// rfc3046 2.0 sub-options.
	subCircuitID = 1
	subRemoteID  = 2

	// rfc2132 9.6 message types.
	TypeDiscover = 1
	TypeOffer    = 2
	TypeRequest  = 3
	TypeDecline  = 4
	TypeAck      = 5
	TypeNak      = 6
	TypeRelease  = 7
	TypeInform   = 8

	// rfc2131 2: the BROADCAST flag is the top bit of 'flags'.
	flagBroadcast = 0x8000
)

var MagicCookie = []byte{99, 130, 83, 99}

// Message is the parsed view of a client message: the fixed fields the
// server copies or acts on (rfc2131 4.3.1 Table 3) and the options the
// engine reads. Unread options are dropped, which is the specified
// behaviour for options a server does not understand (rfc3046 2.2).
type Message struct {
	Type      uint8
	Xid       uint32
	Flags     uint16
	HType     uint8
	HLen      uint8
	Hops      uint8
	ClientIP  net.IP // ciaddr
	YourIP    net.IP // yiaddr; a reply's assigned address (rfc1542 4.1.2)
	GatewayIP net.IP // giaddr; set means a relay agent forwarded it
	ClientMAC net.HardwareAddr
	// SourceMAC is the Ethernet source of the punted frame: the client,
	// or the relay agent when giaddr is set. The L2 destination of a
	// reply to a relayed message (rfc2131 4.1 sends it to giaddr).
	SourceMAC net.HardwareAddr
	// SourceIP is the IP source of the punted frame: 0.0.0.0 for a
	// client without an address (rfc1542 4.1), the server for a reply
	// redirected from the core, which is how the relay counts per
	// server (DH4-64).
	SourceIP net.IP

	RequestedIP    net.IP // 50
	LeaseTime      uint32 // 51, what the client asked for
	ServerID       net.IP // 54
	ParamRequest   []byte // 55, in the client's order
	MaxMessageSize uint16 // 57, zero when absent
	ClientID       []byte // 61, opaque (rfc2132 9.14)
	Hostname       string // 12
	VendorClass    string // 60
	RelayAgent     []byte // 82, the whole option value, echoed back (rfc3046 2.2)

	// A reply's parameters, read by the relay (rfc1542 4.1.2, ADR 0039
	// point 7): the mask (1) and DNS servers (6) the grant carries, the
	// renewal (58) and rebinding (59) times the proxy caps.
	SubnetMask net.IPMask
	// Router is the first address of the router option (3), the one the
	// client prefers (rfc2132 3.5: listed in order of preference); nil
	// when the reply carries none or a malformed one.
	Router      net.IP
	DNS         []net.IP
	RenewalT1   uint32
	RebindingT2 uint32

	// Raw is the DHCP payload as received, op through the end of the
	// UDP payload: what a relay forwards, modifying only giaddr, hops
	// and the relay agent information (rfc1542 4.1.1, DH4-34) or, on a
	// reply, nothing but the options the proxy rewrites.
	Raw []byte

	// Arrival tags as seen on the frame; identity comes from the CPRi
	// circuit reference, never from these.
	OuterVlan, InnerVlan uint16
}

// Fixed-field offsets in Raw (rfc2131 section 2).
const (
	RawHops   = 3
	RawGiaddr = 24
)

// Broadcast reports the rfc2131 4.1 BROADCAST bit.
func (m *Message) Broadcast() bool { return m.Flags&flagBroadcast != 0 }

// ClientIdentity is the identifier the server MUST bind the client by:
// the client identifier option when present, else chaddr (rfc2131 4.2).
// The two namespaces never collide: an option 61 identity is prefixed.
func (m *Message) ClientIdentity() string {
	if len(m.ClientID) > 0 {
		return "id:" + hex.EncodeToString(m.ClientID)
	}
	return m.ClientMAC.String()
}

// Evidence is what the exchange says about the client beyond its
// identity: the ipoe module's dhcpv4 block on the session (osvbng-ipoe,
// journal Dhcpv4Evidence). Option 82's circuit id and remote id are
// identification evidence only; the circuit is the arrival context
// (rfc3046 3.1, 3.2; DH4-21).
type Evidence struct {
	ClientIdentifier string // option 61 hex, empty when chaddr identifies the client
	Hostname         string
	VendorClass      string
	AgentCircuitID   string
	AgentRemoteID    string
}

// RawOptions is the options field of the message as received, after the
// magic cookie (rfc2131 3: the first four octets of the options field
// are the cookie), what a session keeps of its request (ADR 0128); nil
// for a message too short to carry one.
func (m *Message) RawOptions() []byte {
	if len(m.Raw) <= headerLen+4 {
		return nil
	}
	return m.Raw[headerLen+4:]
}

// Evidence extracts the session evidence from the message. Sub-options
// are opaque values (rfc3046 3.1, 3.2: "SHOULD NOT be internally
// parsed"); they are kept as the bytes the access node inserted.
func (m *Message) Evidence() Evidence {
	e := Evidence{Hostname: m.Hostname, VendorClass: m.VendorClass}
	if len(m.ClientID) > 0 {
		e.ClientIdentifier = hex.EncodeToString(m.ClientID)
	}
	// rfc3046 2.0: SubOpt, Len, Value tuples with no pad and no end,
	// so a truncated tuple ends the walk.
	rest := m.RelayAgent
	for len(rest) >= 2 {
		code, n := rest[0], int(rest[1])
		if len(rest) < 2+n {
			break
		}
		switch code {
		case subCircuitID:
			e.AgentCircuitID = string(rest[2 : 2+n])
		case subRemoteID:
			e.AgentRemoteID = string(rest[2 : 2+n])
		}
		rest = rest[2+n:]
	}
	return e
}

// Parse walks an Ethernet frame to a DHCPv4 client message. Frames that
// are not DHCP toward a server return an error; the caller counts and
// drops, it never guesses.
func Parse(frame []byte) (*Message, error) {
	return parse(frame, opRequest)
}

// ParseReply walks an Ethernet frame to a server's BOOTREPLY addressed
// to a relay agent: the server sends it to giaddr on the server port
// (rfc2131 4.1, rfc1542 4.1.2), so the port check is the same as a
// request's. OFFER, ACK and NAK are the replies a relay forwards.
func ParseReply(frame []byte) (*Message, error) {
	return parse(frame, opReply)
}

func parse(frame []byte, op byte) (*Message, error) {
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
	if len(frame) < off+2 || binary.BigEndian.Uint16(frame[off:off+2]) != 0x0800 {
		return nil, fmt.Errorf("not ipv4")
	}
	off += 2

	if len(frame) < off+20 {
		return nil, fmt.Errorf("truncated ipv4 header")
	}
	ihl := int(frame[off]&0x0f) * 4
	if frame[off]>>4 != 4 || ihl < 20 || len(frame) < off+ihl+8 {
		return nil, fmt.Errorf("bad ipv4 header")
	}
	if frame[off+9] != 17 {
		return nil, fmt.Errorf("not udp")
	}
	udp := off + ihl
	if binary.BigEndian.Uint16(frame[udp+2:udp+4]) != ServerPort {
		return nil, fmt.Errorf("not to the dhcp server port")
	}

	d := udp + 8
	if len(frame) < d+headerLen+4 {
		return nil, fmt.Errorf("truncated dhcp payload")
	}
	if frame[d] != op {
		if op == opRequest {
			return nil, fmt.Errorf("not a bootp request")
		}
		return nil, fmt.Errorf("not a bootp reply")
	}
	hlen := frame[d+2]
	if hlen == 0 || hlen > 16 {
		return nil, fmt.Errorf("bad hlen %d", hlen)
	}
	// The UDP length bounds the payload: a frame padded to the
	// Ethernet minimum carries bytes that are not the message.
	end := len(frame)
	if n := udp + int(binary.BigEndian.Uint16(frame[udp+4:udp+6])); n >= d+headerLen+4 && n < end {
		end = n
	}

	m := &Message{
		HType:     frame[d+1],
		HLen:      hlen,
		Hops:      frame[d+3],
		Xid:       binary.BigEndian.Uint32(frame[d+4 : d+8]),
		Flags:     binary.BigEndian.Uint16(frame[d+10 : d+12]),
		ClientIP:  ipIfSet(frame[d+12 : d+16]),
		YourIP:    ipIfSet(frame[d+16 : d+20]),
		GatewayIP: ipIfSet(frame[d+24 : d+28]),
		ClientMAC: net.HardwareAddr(append([]byte{}, frame[d+28:d+28+int(hlen)]...)),
		SourceMAC: net.HardwareAddr(append([]byte{}, frame[6:12]...)),
		SourceIP:  net.IP(append([]byte{}, frame[off+12:off+16]...)),
		Raw:       append([]byte{}, frame[d:end]...),
		OuterVlan: outer,
		InnerVlan: inner,
	}

	opts := frame[d+headerLen : end]
	if !bytes.Equal(opts[:4], MagicCookie) {
		return nil, fmt.Errorf("no dhcp magic cookie")
	}
	// rfc2131 4.1: the 'options' field is interpreted first so that an
	// option overload can be seen, then 'file', then 'sname' (rfc2132
	// 9.3: 1 is file, 2 is sname, 3 both).
	overload, err := m.readOptions(opts[4:])
	if err != nil {
		return nil, err
	}
	if overload&1 != 0 {
		if _, err := m.readOptions(frame[d+108 : d+236]); err != nil {
			return nil, err
		}
	}
	if overload&2 != 0 {
		if _, err := m.readOptions(frame[d+44 : d+108]); err != nil {
			return nil, err
		}
	}
	switch m.Type {
	case TypeDiscover, TypeRequest, TypeDecline, TypeRelease, TypeInform:
		if op == opRequest {
			return m, nil
		}
	case TypeOffer, TypeAck, TypeNak:
		if op == opReply {
			return m, nil
		}
	}
	return nil, fmt.Errorf("unhandled dhcp message type %d", m.Type)
}

// readOptions reads one options field (rfc2131 4.1: each option entirely
// inside its field, ended by the end option, pads skipped) and returns
// the overload value it carried, if any.
func (m *Message) readOptions(opts []byte) (byte, error) {
	var overload byte
	for len(opts) >= 1 {
		code := opts[0]
		if code == OptEnd {
			break
		}
		if code == 0 { // pad
			opts = opts[1:]
			continue
		}
		if len(opts) < 2 || len(opts) < 2+int(opts[1]) {
			return 0, fmt.Errorf("truncated option %d", code)
		}
		length := int(opts[1])
		value := opts[2 : 2+length]
		switch code {
		case OptMessageType:
			if length == 1 {
				m.Type = value[0]
			}
		case OptRequestedIP:
			if length == 4 {
				m.RequestedIP = net.IP(append([]byte{}, value...))
			}
		case OptLeaseTime:
			if length == 4 {
				m.LeaseTime = binary.BigEndian.Uint32(value)
			}
		case OptOverload:
			if length == 1 {
				overload = value[0]
			}
		case OptServerID:
			if length == 4 {
				m.ServerID = net.IP(append([]byte{}, value...))
			}
		case OptParamRequest:
			m.ParamRequest = append([]byte{}, value...)
		case OptMaxMessageSize:
			if length == 2 {
				m.MaxMessageSize = binary.BigEndian.Uint16(value)
			}
		case OptClientID:
			m.ClientID = append([]byte{}, value...)
		case OptHostname:
			m.Hostname = string(value)
		case OptVendorClass:
			m.VendorClass = string(value)
		case OptRelayAgent:
			m.RelayAgent = append([]byte{}, value...)
		case OptSubnetMask:
			if length == 4 {
				m.SubnetMask = net.IPMask(append([]byte{}, value...))
			}
		case OptRouter:
			// rfc2132 3.5: at least 4 octets and always a multiple of 4.
			if length >= 4 && length%4 == 0 {
				m.Router = net.IP(append([]byte{}, value[:4]...))
			}
		case OptDNS:
			for i := 0; i+4 <= length; i += 4 {
				m.DNS = append(m.DNS, net.IP(append([]byte{}, value[i:i+4]...)))
			}
		case OptRenewalT1:
			if length == 4 {
				m.RenewalT1 = binary.BigEndian.Uint32(value)
			}
		case OptRebindingT2:
			if length == 4 {
				m.RebindingT2 = binary.BigEndian.Uint32(value)
			}
		}
		opts = opts[2+length:]
	}
	return overload, nil
}

// Edit rewrites the main options field of a DHCP payload: the options
// in set replace their namesakes in place or, when absent, are added
// before End; the codes in drop are removed; everything else is copied
// in its order. A relay agent information option present and kept
// stays the last option (rfc3046 2.1, 2.2), after any option added.
// The fixed fields and the cookie are untouched; sname and file are
// never edited (rfc3046 2.1: the agent SHALL NOT use them), so a
// server that overloaded its reply keeps what it put there. Every value
// in set is at most MaxOptionLen octets; the caller bounds one it
// renders (agentInformation, #319), as Edit has no way to refuse.
func Edit(raw []byte, set map[byte][]byte, drop map[byte]bool) []byte {
	out := make([]byte, 0, len(raw)+64)
	out = append(out, raw[:headerLen+4]...)
	opts := raw[headerLen+4:]
	done := map[byte]bool{}
	var relayAgent []byte
	for len(opts) >= 1 && opts[0] != OptEnd {
		code := opts[0]
		if code == 0 {
			opts = opts[1:]
			continue
		}
		if len(opts) < 2 || len(opts) < 2+int(opts[1]) {
			break
		}
		length := int(opts[1])
		value := opts[2 : 2+length]
		opts = opts[2+length:]
		switch {
		case drop[code]:
			continue
		case code == OptRelayAgent:
			relayAgent = value
			continue
		}
		if v, ok := set[code]; ok {
			value, done[code] = v, true
		}
		out = append(out, code, byte(len(value)))
		out = append(out, value...)
	}
	// Added options in code order, so the output is the same on every
	// call for the same input.
	for code := 0; code < 256; code++ {
		v, ok := set[byte(code)]
		if !ok || done[byte(code)] || byte(code) == OptRelayAgent {
			continue
		}
		out = append(out, byte(code), byte(len(v)))
		out = append(out, v...)
	}
	if v, ok := set[OptRelayAgent]; ok {
		relayAgent = v
	}
	if relayAgent != nil {
		out = append(out, OptRelayAgent, byte(len(relayAgent)))
		out = append(out, relayAgent...)
	}
	return append(out, OptEnd)
}

func ipIfSet(b []byte) net.IP {
	if b[0] == 0 && b[1] == 0 && b[2] == 0 && b[3] == 0 {
		return nil
	}
	return net.IP(append([]byte{}, b...))
}

// Option is one option in a reply, in the order the engine chose.
type Option struct {
	Code byte
	Data []byte
}

// U32 renders a seconds or size value as an option payload.
func U32(v uint32) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, v)
	return b
}

// IPs renders an address list option payload (rfc2132 3.5, 3.8: a
// multiple of four octets).
func IPs(ips []net.IP) []byte {
	out := make([]byte, 0, 4*len(ips))
	for _, ip := range ips {
		out = append(out, ip.To4()...)
	}
	return out
}

// ClasslessRoute renders one rfc3442 route: the mask width, the
// significant octets of the destination (width/8 rounded up), the
// router. A default route is one octet of width then the router.
func ClasslessRoute(dst *net.IPNet, router net.IP) []byte {
	ones, _ := dst.Mask.Size()
	out := []byte{byte(ones)}
	out = append(out, dst.IP.To4()[:(ones+7)/8]...)
	return append(out, router.To4()...)
}

// Reply is what the engine decided; Build renders it per rfc2131 4.3.1
// Table 3 and 4.1. xid, flags, giaddr, htype, hlen and chaddr come from
// the request (DH4-18); secs and hops are zero.
type Reply struct {
	Type     uint8
	YourIP   net.IP // yiaddr; nil on NAK and on an INFORM's ACK (4.3.5)
	ClientIP net.IP // ciaddr, "from DHCPREQUEST or 0" on an ACK
	// ServerID is the server identifier, the reply's IP source and the
	// router: the circuit's gateway address (4.1, DH4-12).
	ServerID net.IP
	// Options after message type and server identifier, in order. The
	// engine applies Table 3; Build adds nothing but the end option
	// and the echoed relay agent information.
	Options []Option
	// RelayAgent is option 82 from the request, echoed whole as the
	// last option (rfc3046 2.2).
	RelayAgent []byte
}

// Build renders the IP-up reply payload. Returns the payload and
// whether the relay agent information was left out because it did not
// fit the client's maximum message size (rfc3046 2.2: "send the
// response without the Relay Information Field, and SHOULD increment
// an error counter"). The server never overloads sname or file (4.1,
// rfc3046 2.2), so the size budget is the client's maximum (option 57,
// else the 576 every client accepts) less the headers.
func Build(req *Message, r Reply) (payload []byte, dropped82 bool) {
	dhcp := make([]byte, headerLen, 400)
	dhcp[0] = opReply
	dhcp[1] = req.HType
	dhcp[2] = req.HLen
	binary.BigEndian.PutUint32(dhcp[4:8], req.Xid)
	flags := req.Flags
	if r.Type == TypeNak && req.GatewayIP != nil {
		// 4.3.2: a NAK through a relay MUST have the broadcast bit set
		// so the relay broadcasts it to a client that may not answer
		// ARP for an address it no longer holds.
		flags |= flagBroadcast
	}
	binary.BigEndian.PutUint16(dhcp[10:12], flags)
	if r.ClientIP != nil {
		copy(dhcp[12:16], r.ClientIP.To4())
	}
	if r.YourIP != nil {
		copy(dhcp[16:20], r.YourIP.To4())
	}
	// siaddr is "IP address of next bootstrap server" (Table 3); the
	// BNG is none, so it stays zero.
	if req.GatewayIP != nil {
		copy(dhcp[24:28], req.GatewayIP.To4())
	}
	copy(dhcp[28:28+int(req.HLen)], req.ClientMAC)

	dhcp = append(dhcp, MagicCookie...)
	dhcp = append(dhcp, OptMessageType, 1, r.Type)
	dhcp = append(dhcp, OptServerID, 4)
	dhcp = append(dhcp, r.ServerID.To4()...)
	// rfc6842 sec 3, which updates Table 3: a client identifier the
	// client sent MUST be returned unaltered in the OFFER, ACK and NAK,
	// and MUST NOT be sent to a client that sent none. A client drops a
	// reply whose identifier is not its own.
	if len(req.ClientID) > 0 {
		dhcp = append(dhcp, OptClientID, byte(len(req.ClientID)))
		dhcp = append(dhcp, req.ClientID...)
	}
	for _, o := range r.Options {
		dhcp = append(dhcp, o.Code, byte(len(o.Data)))
		dhcp = append(dhcp, o.Data...)
	}
	if len(r.RelayAgent) > 0 {
		budget := int(req.MaxMessageSize)
		if budget < minMessageSize {
			budget = minMessageSize
		}
		budget -= 20 + 8 // IP and UDP headers count toward the maximum (rfc2132 9.10)
		if len(dhcp)+2+len(r.RelayAgent)+1 <= budget {
			dhcp = append(dhcp, OptRelayAgent, byte(len(r.RelayAgent)))
			dhcp = append(dhcp, r.RelayAgent...)
		} else {
			dropped82 = true
		}
	}
	dhcp = append(dhcp, OptEnd)

	dstPort := uint16(ClientPort)
	// 4.1: a relayed message is answered to the relay's server port.
	if req.GatewayIP != nil {
		dstPort = ServerPort
	}

	// 4.1 destination: giaddr when set; else NAK broadcasts; ciaddr
	// when set (RENEWING, INFORM); the broadcast bit; else yiaddr. The
	// UP maps an IP broadcast to an L2 broadcast.
	dst := net.IPv4bcast
	switch {
	case req.GatewayIP != nil:
		dst = req.GatewayIP
	case r.Type == TypeNak:
	case req.ClientIP != nil:
		dst = req.ClientIP
	case req.Broadcast():
	case r.YourIP != nil:
		dst = r.YourIP
	}
	return Datagram(r.ServerID, dst, ServerPort, dstPort, dhcp), dropped82
}

// Datagram wraps a DHCP payload in the IP and UDP headers of an IP-up
// payload the UP frames: the reply of Build, a relay's forward toward
// a server (rfc1542 4.1.1) and its delivery of a reply to the client
// (4.1.2). The UDP checksum is 0, legal for IPv4 (rfc768), which both
// sections allow by asking for a recalculation only "if the message
// has a checksum"; the IP checksum is computed.
//
// No message leaves shorter than a BOOTP message (rfc951 sec 3: 300
// octets, the fixed fields and a 64 octet vendor area): rfc1542 2.1 has
// clients, servers and relay agents discard a shorter one, so a short
// payload is filled with pad options after its end option (rfc2132
// 3.2). That holds for what Build renders and for what a relay passes
// on, whose sender's padding Edit and Parse do not keep.
func Datagram(src, dst net.IP, srcPort, dstPort uint16, dhcp []byte) []byte {
	if short := minBootpLen - len(dhcp); short > 0 {
		dhcp = append(dhcp[:len(dhcp):len(dhcp)], make([]byte, short)...)
	}
	udp := make([]byte, 8, 8+len(dhcp))
	binary.BigEndian.PutUint16(udp[0:2], srcPort)
	binary.BigEndian.PutUint16(udp[2:4], dstPort)
	binary.BigEndian.PutUint16(udp[4:6], uint16(8+len(dhcp)))
	udp = append(udp, dhcp...)

	ip := make([]byte, 20, 20+len(udp))
	ip[0] = 0x45
	binary.BigEndian.PutUint16(ip[2:4], uint16(20+len(udp)))
	ip[8] = 64 // ttl
	ip[9] = 17 // udp
	copy(ip[12:16], src.To4())
	copy(ip[16:20], dst.To4())
	binary.BigEndian.PutUint16(ip[10:12], ipChecksum(ip[:20]))
	return append(ip, udp...)
}

func ipChecksum(header []byte) uint16 {
	var sum uint32
	for i := 0; i+1 < len(header); i += 2 {
		if i == 10 {
			continue
		}
		sum += uint32(binary.BigEndian.Uint16(header[i : i+2]))
	}
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	return ^uint16(sum)
}
