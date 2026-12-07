// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package ipfix encodes the IPFIX messages the nat component exports
// (ADR 0062 point 12; context/design/cgnat.md, the fourth section's
// "The event record and the exporter"): rfc7011's message header
// (3.1), template and options template sets (3.3, 3.4.1, 3.4.2) and
// data sets (3.4.3), the five templates of rfc8158 4.6.5, 4.6.6,
// 4.6.7.3 and 4.6.10 and rfc7422 3's configuration record as an
// options record, with the IANA elements by id and the Veesix elements
// under PEN 66471 (rfc7012 4). No I/O and no clock: the exporter owns
// the transport, the sequence number and the export time, and the
// golden tests own a decoder. Every integer is network byte order
// (rfc7011 6.1.1); a string is rfc7011 7's variable-length form with the
// one-octet length, every name here being under 255 octets.
package ipfix

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"time"
)

// Version is the IPFIX message header's version (rfc7011 3.1).
const Version = 10

// The IANA information elements the templates use (rfc7012; rfc8158
// 4.2 Table 1 and 6.1), by id.
const (
	IEProtocolIdentifier          = 4
	IESourceIPv4Address           = 8
	IEPostNATSourceIPv4Address    = 225
	IENatEvent                    = 230
	IENatPoolID                   = 283
	IEObservationTimeMilliseconds = 323
	IEPortRangeStart              = 361
	IEPortRangeEnd                = 362
	IENatInstanceID               = 463
	IENatQuotaExceededEvent       = 466
	IEMaxEntriesPerUser           = 473
)

// PEN is the Veesix Networks private enterprise number the enterprise
// elements are registered under (rfc7012 4; rfc8158 4.2's vendor
// extension point).
const PEN = 66471

// The Veesix elements (rfc7012 4: an id under the PEN with the
// enterprise bit set in the field specifier). This is the one place
// they are named; design/cgnat.md's fourth section is their registry.
const (
	// VEInsideNetworkInstance is the inside network instance's name
	// ("default" for the default instance), so a collector tells two
	// instances' 10.1.2.3 apart; the IANA ingressVRFID is a node-local
	// table number and would break rule 5. String.
	VEInsideNetworkInstance = 1
	// The deterministic configuration record's variables (rfc7422 3):
	// I with its mask per instance as `instance:prefix` comma
	// separated, O with its mask and the excluded addresses, D, M, A
	// (0 SEQUENTIAL, as rfc7422 3's example numbers it) and R as port
	// ranges.
	VEDeterministicInsidePrefixes  = 2
	VEDeterministicOutsidePrefixes = 3
	VEDeterministicDynamicFactor   = 4
	VEDeterministicMaxPorts        = 5
	VEDeterministicAlgorithm       = 6
	VEDeterministicReservedPorts   = 7
)

// The natEvent values (rfc8158 4.3 Table 2) and the quota event type
// (6.1.4) the records carry.
const (
	EventAddressesExhausted    = 3
	EventPortsExhausted        = 12
	EventQuotaExceeded         = 13
	EventPortBlockAllocation   = 16
	EventPortBlockDeallocation = 17

	QuotaMaxEntriesPerUser = 3
)

// The template ids (rfc7011 3.4.1: 256 and above, unique per transport
// session and observation domain).
const (
	TemplateBlock              = 256
	TemplateAddressesExhausted = 257
	TemplatePortsExhausted     = 258
	TemplateQuota              = 259
	TemplateConfiguration      = 260
)

// VariableLength is the field length that says the element is encoded
// with its own length (rfc7011 3.2, 7).
const VariableLength = 65535

// Field is one field specifier of a template (rfc7011 3.2): an element
// id, its length, and the PEN when the element is an enterprise one.
type Field struct {
	ID         uint16
	Length     uint16
	Enterprise uint32
}

// Template is one template record (rfc7011 3.4.1) or options template
// record (3.4.2): Scope is the number of leading fields that are scope
// fields, 0 for a plain template.
type Template struct {
	ID     uint16
	Scope  int
	Fields []Field
}

func iana(id, length uint16) Field   { return Field{ID: id, Length: length} }
func veesix(id, length uint16) Field { return Field{ID: id, Length: length, Enterprise: PEN} }
func veesixString(id uint16) Field   { return veesix(id, VariableLength) }
func (t Template) isOptions() bool   { return t.Scope > 0 }

// Templates is the set the exporter sends ahead of the data (rfc7011
// 8), in id order.
var Templates = []Template{
	// rfc8158 4.6.10 Table 21: natEvent 16 and 17.
	{ID: TemplateBlock, Fields: []Field{
		iana(IEObservationTimeMilliseconds, 8), iana(IENatEvent, 1), iana(IESourceIPv4Address, 4),
		iana(IEPostNATSourceIPv4Address, 4), iana(IEPortRangeStart, 2), iana(IEPortRangeEnd, 2),
		iana(IENatInstanceID, 4), veesixString(VEInsideNetworkInstance)}},
	// rfc8158 4.6.5 Table 9: natEvent 3.
	{ID: TemplateAddressesExhausted, Fields: []Field{
		iana(IEObservationTimeMilliseconds, 8), iana(IENatEvent, 1), iana(IENatPoolID, 4), iana(IENatInstanceID, 4)}},
	// rfc8158 4.6.6 Table 10: natEvent 12.
	{ID: TemplatePortsExhausted, Fields: []Field{
		iana(IEObservationTimeMilliseconds, 8), iana(IENatEvent, 1), iana(IEPostNATSourceIPv4Address, 4),
		iana(IEProtocolIdentifier, 1), iana(IENatInstanceID, 4)}},
	// rfc8158 4.6.7.3 Table 13: natEvent 13, natQuotaExceededEvent 3.
	{ID: TemplateQuota, Fields: []Field{
		iana(IEObservationTimeMilliseconds, 8), iana(IENatEvent, 1), iana(IENatQuotaExceededEvent, 4),
		iana(IEMaxEntriesPerUser, 4), iana(IESourceIPv4Address, 4), iana(IENatInstanceID, 4),
		veesixString(VEInsideNetworkInstance)}},
	// rfc7422 3 as an options record scoped by the NAT instance.
	{ID: TemplateConfiguration, Scope: 1, Fields: []Field{
		iana(IENatInstanceID, 4), iana(IEObservationTimeMilliseconds, 8),
		veesixString(VEDeterministicInsidePrefixes), veesixString(VEDeterministicOutsidePrefixes),
		veesix(VEDeterministicDynamicFactor, 4), veesix(VEDeterministicMaxPorts, 2),
		veesix(VEDeterministicAlgorithm, 1), veesixString(VEDeterministicReservedPorts)}},
}

// TemplateByID is the template of an id, false for an unknown one.
func TemplateByID(id uint16) (Template, bool) {
	for _, t := range Templates {
		if t.ID == id {
			return t, true
		}
	}
	return Template{}, false
}

// Configuration is rfc7422 3's record as the options template carries
// it (the Veesix elements 2 to 7).
type Configuration struct {
	InsidePrefixes  string
	OutsidePrefixes string
	DynamicFactor   uint32
	MaxPorts        uint16
	Algorithm       uint8
	ReservedPorts   string
}

// Event is one data record before encoding: which template, the
// instant, and the fields the template reads. Unused fields are
// ignored.
type Event struct {
	Template uint16
	At       time.Time
	// NatEvent is the natEvent value (rfc8158 4.3) for the four event
	// templates; the configuration template has none.
	NatEvent uint8
	// PoolID is natInstanceID and, for Addresses Exhausted, natPoolID:
	// one pool is one NAT instance (design/cgnat.md, the fourth
	// section).
	PoolID         uint32
	Inside         netip.Addr
	Outside        netip.Addr
	PortStart      uint16
	PortEnd        uint16
	Protocol       uint8
	Limit          uint32
	InsideInstance string
	Configuration  *Configuration
}

// Message is one IPFIX message under construction: the header fields
// the exporter supplies and the sets appended in order. Len is kept as
// sets are added so the exporter can stop at its size bound before an
// append.
type Message struct {
	domain     uint32
	sequence   uint32
	exportTime time.Time
	sets       [][]byte
	length     int
}

// HeaderLength is rfc7011 3.1's 16 octets.
const HeaderLength = 16

// NewMessage starts a message for the observation domain with the
// sequence number its first data record carries and the export time of
// the send (rfc7011 3.1, 5.1: the export time is the message's, each
// record carries its own observation time).
func NewMessage(domain, sequence uint32, exportTime time.Time) *Message {
	return &Message{domain: domain, sequence: sequence, exportTime: exportTime, length: HeaderLength}
}

// Len is the message's length as it stands, header included.
func (m *Message) Len() int { return m.length }

// AddTemplates appends one Template Set (set id 2) holding the plain
// templates and one Options Template Set (set id 3) holding the scoped
// ones (rfc7011 3.3.2, 3.4.1, 3.4.2), in the order given.
func (m *Message) AddTemplates(ts ...Template) {
	var plain, options []byte
	for _, t := range ts {
		rec := make([]byte, 0, 6+8*len(t.Fields))
		rec = binary.BigEndian.AppendUint16(rec, t.ID)
		rec = binary.BigEndian.AppendUint16(rec, uint16(len(t.Fields)))
		if t.isOptions() {
			rec = binary.BigEndian.AppendUint16(rec, uint16(t.Scope))
		}
		for _, f := range t.Fields {
			id := f.ID
			if f.Enterprise != 0 {
				id |= 0x8000
			}
			rec = binary.BigEndian.AppendUint16(rec, id)
			rec = binary.BigEndian.AppendUint16(rec, f.Length)
			if f.Enterprise != 0 {
				rec = binary.BigEndian.AppendUint32(rec, f.Enterprise)
			}
		}
		if t.isOptions() {
			options = append(options, rec...)
		} else {
			plain = append(plain, rec...)
		}
	}
	if len(plain) > 0 {
		m.addSet(2, plain)
	}
	if len(options) > 0 {
		m.addSet(3, options)
	}
}

// AddRecords appends one data set per template among the events
// (rfc7011 3.3.2: the set id is the template id), the records in the
// order given within a set. Events of several templates make several
// sets.
func (m *Message) AddRecords(events ...Event) error {
	var order []uint16
	bodies := map[uint16][]byte{}
	for _, e := range events {
		t, ok := TemplateByID(e.Template)
		if !ok {
			return fmt.Errorf("ipfix: no template %d", e.Template)
		}
		if _, seen := bodies[t.ID]; !seen {
			order = append(order, t.ID)
		}
		bodies[t.ID] = append(bodies[t.ID], e.record(t)...)
	}
	for _, id := range order {
		m.addSet(id, bodies[id])
	}
	return nil
}

// RecordLength is the encoded length of one event's data record, for
// the exporter's size bound.
func RecordLength(e Event) int {
	t, ok := TemplateByID(e.Template)
	if !ok {
		return 0
	}
	return len(e.record(t))
}

func (m *Message) addSet(id uint16, body []byte) {
	set := make([]byte, 4, 4+len(body))
	binary.BigEndian.PutUint16(set, id)
	binary.BigEndian.PutUint16(set[2:], uint16(4+len(body)))
	set = append(set, body...)
	m.sets = append(m.sets, set)
	m.length += len(set)
}

// Bytes renders the message: the header (version 10, the length, the
// export time in seconds since 1970, the sequence number, the
// observation domain id; rfc7011 3.1) and the sets.
func (m *Message) Bytes() []byte {
	out := make([]byte, HeaderLength, m.length)
	binary.BigEndian.PutUint16(out, Version)
	binary.BigEndian.PutUint16(out[2:], uint16(m.length))
	binary.BigEndian.PutUint32(out[4:], uint32(m.exportTime.Unix()))
	binary.BigEndian.PutUint32(out[8:], m.sequence)
	binary.BigEndian.PutUint32(out[12:], m.domain)
	for _, s := range m.sets {
		out = append(out, s...)
	}
	return out
}

// record encodes one event against its template, field by field, every
// value in network byte order; a string as rfc7011 7's one-octet length
// form, truncated at 254 octets (the YANG types bound every name well
// under it).
func (e Event) record(t Template) []byte {
	var out []byte
	for _, f := range t.Fields {
		switch {
		case f.Enterprise == PEN:
			out = e.appendVeesix(out, f)
		default:
			out = e.appendIANA(out, f)
		}
	}
	return out
}

func (e Event) appendIANA(out []byte, f Field) []byte {
	switch f.ID {
	case IEObservationTimeMilliseconds:
		// dateTimeMilliseconds (rfc7011 6.1.10): milliseconds since the
		// UNIX epoch in 64 bits.
		return binary.BigEndian.AppendUint64(out, uint64(e.At.UnixMilli()))
	case IENatEvent:
		return append(out, e.NatEvent)
	case IESourceIPv4Address:
		return append(out, as4(e.Inside)...)
	case IEPostNATSourceIPv4Address:
		return append(out, as4(e.Outside)...)
	case IEPortRangeStart:
		return binary.BigEndian.AppendUint16(out, e.PortStart)
	case IEPortRangeEnd:
		return binary.BigEndian.AppendUint16(out, e.PortEnd)
	case IENatInstanceID, IENatPoolID:
		return binary.BigEndian.AppendUint32(out, e.PoolID)
	case IEProtocolIdentifier:
		return append(out, e.Protocol)
	case IENatQuotaExceededEvent:
		return binary.BigEndian.AppendUint32(out, QuotaMaxEntriesPerUser)
	case IEMaxEntriesPerUser:
		return binary.BigEndian.AppendUint32(out, e.Limit)
	}
	return append(out, make([]byte, f.Length)...) // covskip: every IANA field of Templates is a case above
}

func (e Event) appendVeesix(out []byte, f Field) []byte {
	c := e.Configuration
	if c == nil {
		c = &Configuration{}
	}
	switch f.ID {
	case VEInsideNetworkInstance:
		return appendString(out, e.InsideInstance)
	case VEDeterministicInsidePrefixes:
		return appendString(out, c.InsidePrefixes)
	case VEDeterministicOutsidePrefixes:
		return appendString(out, c.OutsidePrefixes)
	case VEDeterministicDynamicFactor:
		return binary.BigEndian.AppendUint32(out, c.DynamicFactor)
	case VEDeterministicMaxPorts:
		return binary.BigEndian.AppendUint16(out, c.MaxPorts)
	case VEDeterministicAlgorithm:
		return append(out, c.Algorithm)
	case VEDeterministicReservedPorts:
		return appendString(out, c.ReservedPorts)
	}
	return append(out, make([]byte, f.Length)...) // covskip: every Veesix field of Templates is a case above
}

// appendString is rfc7011 7's variable-length encoding with a one-octet
// length (a length of 255 would announce the three-octet form, so the
// value is cut at 254).
func appendString(out []byte, s string) []byte {
	if len(s) > 254 {
		s = s[:254]
	}
	out = append(out, byte(len(s)))
	return append(out, s...)
}

func as4(a netip.Addr) []byte {
	if !a.Is4() {
		return []byte{0, 0, 0, 0}
	}
	b := a.As4()
	return b[:]
}
