// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipfix

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"flag"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "rewrite the golden messages")

// decoded is what the test's own decoder reads back from a message:
// the header fields and every record as name=value pairs, the way a
// collector would show them (rfc7011 3.1, 3.4; the Veesix elements by
// their PEN and id).
type decoded struct {
	version, length, exportTime, sequence, domain uint32
	templates                                     map[uint16]Template
	records                                       []map[string]string
}

// decode is a collector's read of one message against the templates it
// learned from earlier messages (rfc7011 8: templates ahead of data).
func decode(t *testing.T, b []byte, known map[uint16]Template) decoded {
	t.Helper()
	if len(b) < HeaderLength {
		t.Fatalf("message of %d octets", len(b))
	}
	d := decoded{version: uint32(binary.BigEndian.Uint16(b)), length: uint32(binary.BigEndian.Uint16(b[2:])),
		exportTime: binary.BigEndian.Uint32(b[4:]), sequence: binary.BigEndian.Uint32(b[8:]), domain: binary.BigEndian.Uint32(b[12:]),
		templates: known}
	if int(d.length) != len(b) {
		t.Fatalf("header length %d, message %d", d.length, len(b))
	}
	for off := HeaderLength; off < len(b); {
		setID := binary.BigEndian.Uint16(b[off:])
		setLen := int(binary.BigEndian.Uint16(b[off+2:]))
		body := b[off+4 : off+setLen]
		switch {
		case setID == 2 || setID == 3:
			for len(body) > 0 {
				tmpl := Template{ID: binary.BigEndian.Uint16(body)}
				n := int(binary.BigEndian.Uint16(body[2:]))
				body = body[4:]
				if setID == 3 {
					tmpl.Scope = int(binary.BigEndian.Uint16(body))
					body = body[2:]
				}
				for i := 0; i < n; i++ {
					f := Field{ID: binary.BigEndian.Uint16(body) & 0x7fff, Length: binary.BigEndian.Uint16(body[2:])}
					enterprise := binary.BigEndian.Uint16(body)&0x8000 != 0
					body = body[4:]
					if enterprise {
						f.Enterprise = binary.BigEndian.Uint32(body)
						body = body[4:]
					}
					tmpl.Fields = append(tmpl.Fields, f)
				}
				d.templates[tmpl.ID] = tmpl
			}
		case setID >= 256:
			tmpl, ok := d.templates[setID]
			if !ok {
				t.Fatalf("data set %d before its template", setID)
			}
			for len(body) > 0 {
				rec := map[string]string{"template": fmt.Sprint(setID)}
				for _, f := range tmpl.Fields {
					var val []byte
					if f.isVariable() {
						n := int(body[0])
						val, body = body[1:1+n], body[1+n:]
					} else {
						val, body = body[:f.Length], body[f.Length:]
					}
					rec[fieldName(f)] = render(f, val)
				}
				d.records = append(d.records, rec)
			}
		default:
			t.Fatalf("set id %d", setID)
		}
		off += setLen
	}
	return d
}

// The decoder's view of a field: the encoder knows its variable-length
// fields by construction (veesixString) and never asks.
func (f Field) isVariable() bool { return f.Length == VariableLength }

func fieldName(f Field) string {
	if f.Enterprise != 0 {
		return fmt.Sprintf("%d/%d", f.Enterprise, f.ID)
	}
	return fmt.Sprint(f.ID)
}

func render(f Field, val []byte) string {
	switch {
	case f.isVariable():
		return string(val)
	case f.Enterprise == 0 && (f.ID == IESourceIPv4Address || f.ID == IEPostNATSourceIPv4Address):
		return netip.AddrFrom4([4]byte(val)).String()
	case len(val) == 8:
		return fmt.Sprint(binary.BigEndian.Uint64(val))
	case len(val) == 4:
		return fmt.Sprint(binary.BigEndian.Uint32(val))
	case len(val) == 2:
		return fmt.Sprint(binary.BigEndian.Uint16(val))
	}
	return fmt.Sprint(val[0])
}

func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, []byte(hex.Dump(got)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal([]byte(hex.Dump(got)), want) {
		t.Fatalf("%s differs from the encoding (go test -run %s -update to rewrite, then review):\n%s", path, t.Name(), hex.Dump(got))
	}
}

var at = time.Date(2026, 11, 24, 10, 20, 30, 456_000_000, time.UTC)

func events() []Event {
	return []Event{
		{Template: TemplateBlock, At: at, NatEvent: EventPortBlockAllocation, PoolID: 1, Inside: netip.MustParseAddr("10.1.2.3"),
			Outside: netip.MustParseAddr("100.64.0.2"), PortStart: 1024, PortEnd: 1279, InsideInstance: "default"},
		{Template: TemplateBlock, At: at.Add(time.Minute), NatEvent: EventPortBlockDeallocation, PoolID: 1, Inside: netip.MustParseAddr("10.1.2.3"),
			Outside: netip.MustParseAddr("100.64.0.2"), PortStart: 1024, PortEnd: 1279, InsideInstance: "customer-a"},
		{Template: TemplateAddressesExhausted, At: at, NatEvent: EventAddressesExhausted, PoolID: 4},
		{Template: TemplatePortsExhausted, At: at, NatEvent: EventPortsExhausted, PoolID: 2, Outside: netip.MustParseAddr("100.64.1.1"), Protocol: 17},
		{Template: TemplateQuota, At: at, NatEvent: EventQuotaExceeded, PoolID: 2, Inside: netip.MustParseAddr("10.1.2.13"), Limit: 8, InsideInstance: "default"},
		{Template: TemplateConfiguration, At: at, PoolID: 3, Configuration: &Configuration{InsidePrefixes: "default:10.1.2.0/24,default:10.1.3.0/24",
			OutsidePrefixes: "100.64.0.0/29 excluded 100.64.0.0", DynamicFactor: 2, MaxPorts: 1024, Algorithm: 0, ReservedPorts: "0-1023"}},
	}
}

// CGN-77, CGN-78, CGN-81, CGN-82, CGN-83, CGN-88 (rfc7011 3.1 to 3.4,
// 7; rfc8158 4.6.5, 4.6.6, 4.6.7.3, 4.6.10; rfc7012 4): the template
// message carries the four templates in a Template Set and the options
// template in an Options Template Set with its scope count, every
// enterprise field with the bit and the PEN; the data message carries
// one set per template with the records' elements as the templates say,
// the header's version 10, the domain, the sequence and the export
// time; both are golden and a collector's decode reads them back.
func TestGoldenMessages(t *testing.T) {
	m := NewMessage(4201, 0, at)
	m.AddTemplates(Templates...)
	templates := m.Bytes()
	golden(t, "templates.hex", templates)
	known := map[uint16]Template{}
	d := decode(t, templates, known)
	if d.version != Version || d.domain != 4201 || d.sequence != 0 || d.exportTime != uint32(at.Unix()) || len(d.records) != 0 {
		t.Fatalf("template message header %+v", d)
	}
	if len(known) != 5 || known[TemplateConfiguration].Scope != 1 || known[TemplateBlock].Fields[7].Enterprise != PEN || known[TemplateBlock].Fields[7].Length != VariableLength {
		t.Fatalf("templates learned %v", known)
	}

	data := NewMessage(4201, 7, at.Add(time.Hour))
	if err := data.AddRecords(events()...); err != nil {
		t.Fatal(err)
	}
	b := data.Bytes()
	golden(t, "records.hex", b)
	if data.Len() != len(b) {
		t.Fatalf("Len %d, Bytes %d", data.Len(), len(b))
	}
	d = decode(t, b, known)
	if d.sequence != 7 || d.exportTime != uint32(at.Add(time.Hour).Unix()) || len(d.records) != 6 {
		t.Fatalf("data message %+v", d)
	}
	ms := fmt.Sprint(at.UnixMilli())
	want := []map[string]string{
		{"template": "256", "323": ms, "230": "16", "8": "10.1.2.3", "225": "100.64.0.2", "361": "1024", "362": "1279", "463": "1", "66471/1": "default"},
		{"template": "256", "323": fmt.Sprint(at.Add(time.Minute).UnixMilli()), "230": "17", "8": "10.1.2.3", "225": "100.64.0.2", "361": "1024", "362": "1279", "463": "1", "66471/1": "customer-a"},
		{"template": "257", "323": ms, "230": "3", "283": "4", "463": "4"},
		{"template": "258", "323": ms, "230": "12", "225": "100.64.1.1", "4": "17", "463": "2"},
		{"template": "259", "323": ms, "230": "13", "466": "3", "473": "8", "8": "10.1.2.13", "463": "2", "66471/1": "default"},
		{"template": "260", "463": "3", "323": ms, "66471/2": "default:10.1.2.0/24,default:10.1.3.0/24", "66471/3": "100.64.0.0/29 excluded 100.64.0.0",
			"66471/4": "2", "66471/5": "1024", "66471/6": "0", "66471/7": "0-1023"},
	}
	for i, w := range want {
		for k, v := range w {
			if d.records[i][k] != v {
				t.Errorf("record %d field %s = %q, want %q (record %v)", i, k, d.records[i][k], v, d.records[i])
			}
		}
		if len(d.records[i]) != len(w) {
			t.Errorf("record %d has %d fields, want %d: %v", i, len(d.records[i]), len(w), d.records[i])
		}
	}
	// The two block events share one data set, the rest one each.
	sets := 0
	for off := HeaderLength; off < len(b); off += int(binary.BigEndian.Uint16(b[off+2:])) {
		sets++
	}
	if sets != 5 {
		t.Fatalf("%d data sets, want 5", sets)
	}
}

// CGN-39 (rfc6888 REQ-12; rfc8158 4.1): no template carries a
// destination address or port, and no template carries the IANA
// ingressVRFID (rule 5: the instance rides as its name).
func TestTemplatesCarryNoDestination(t *testing.T) {
	for _, tmpl := range Templates {
		for _, f := range tmpl.Fields {
			if f.Enterprise != 0 {
				continue
			}
			switch f.ID {
			case 12, 11, 226, 228, 227, 234: // destinationIPv4Address, destinationTransportPort, postNATDestinationIPv4Address, postNAPTDestinationTransportPort, postNAPTSourceTransportPort, ingressVRFID
				t.Errorf("template %d carries element %d", tmpl.ID, f.ID)
			}
		}
	}
}

// rfc7011 7: a string longer than 254 octets is cut to the one-octet
// form's bound; an unknown template is refused; a record's length is
// what RecordLength says.
func TestVariableLengthAndBounds(t *testing.T) {
	long := strings.Repeat("x", 300)
	e := Event{Template: TemplateBlock, At: at, NatEvent: 16, PoolID: 1, Inside: netip.MustParseAddr("10.0.0.1"), Outside: netip.MustParseAddr("100.64.0.1"), InsideInstance: long}
	tmpl, _ := TemplateByID(TemplateBlock)
	rec := e.record(tmpl)
	if n := len(rec); n != RecordLength(e) || n != 8+1+4+4+2+2+4+1+254 {
		t.Fatalf("record length %d", n)
	}
	if RecordLength(Event{Template: 9}) != 0 {
		t.Fatal("an unknown template has a length")
	}
	if err := NewMessage(1, 0, at).AddRecords(Event{Template: 9}); err == nil {
		t.Fatal("an unknown template was encoded")
	}
	// A v6 or unset address encodes as four zero octets rather than
	// corrupting the record's layout.
	e.Inside = netip.Addr{}
	if rec := e.record(tmpl); !bytes.Equal(rec[9:13], []byte{0, 0, 0, 0}) {
		t.Fatalf("unset address encoded as %x", rec[9:13])
	}
	if _, ok := TemplateByID(1); ok {
		t.Fatal("template 1 exists")
	}
}
