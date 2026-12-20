// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package radius

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"math"
	"net"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"layeh.com/radius"
	"layeh.com/radius/rfc2865"
	"layeh.com/radius/rfc2869"
	"layeh.com/radius/rfc6911"

	"github.com/veesix-networks/osvbng/internal/cp/template"
)

// Attribute maps (ADR 0123, design/radius-attribute-maps.md): a server
// group's map turns another vendor's attributes into osvbng's own on
// the way in and adds them on the way out. A reply rule's match is
// rewritten into the attribute the reader already reads for its
// target, so the reader, its refusals and the CoA table stay the one
// table for every attribute (RAM-2); nothing here writes an
// AuthResult field.

// The directions of a rule, as the schema spells them.
const (
	dirReply      = "REPLY"
	dirRequest    = "REQUEST"
	dirAccounting = "ACCOUNTING"
)

const (
	formatText    = "TEXT"
	formatInteger = "INTEGER"
)

// The Microsoft vendor and its DNS pair (rfc2548 2.7.6, 2.7.7), the
// IPv4 DNS attributes the reader reads.
const (
	microsoftVendorID       = 311
	msPrimaryDNSServer      = 28
	msSecondaryDNSServer    = 29
	maxAttributeValue       = 253 // rfc2865 5: an attribute's value is at most 253 octets
	vsaHeader               = 6   // Vendor-Id, vendor type and vendor length (rfc2865 5.26)
	vendorSpecificMinTriple = 2
)

// The kinds of a target's native attribute: text (a name), a 32-bit
// integer, an IPv4 address (rfc2865 5).
type valueKind int

const (
	kindText valueKind = iota
	kindInteger
	kindAddress
)

// targetSpec is where a target's value lands: a standard attribute
// type, or a sub-type of the Veesix or Microsoft vendor.
type targetSpec struct {
	kind   valueKind
	std    radius.Type
	vendor uint32
	sub    byte
	rate   bool
}

// targets is ADR 0123 point 3's table. The rate VSAs are kbit/s on
// the wire, so a rule's unit converts into kbit/s here and the reader
// converts to bits per second once, as for the native attribute.
var targets = map[string]targetSpec{
	"SERVICE_PROFILE": {kind: kindText, vendor: veesixVendorID, sub: veesixServiceProfile},
	"IPV4_POOL":       {kind: kindText, std: rfc2869.FramedPool_Type},
	"IPV6_POOL":       {kind: kindText, std: rfc6911.StatefulIPv6AddressPool_Type},
	"PD_POOL":         {kind: kindText, std: rfc6911.DelegatedIPv6PrefixPool_Type},
	"NAT_POOL":        {kind: kindText, vendor: veesixVendorID, sub: veesixNatPool},
	"UPSTREAM_RATE":   {kind: kindInteger, vendor: veesixVendorID, sub: veesixUpstreamRate, rate: true},
	"DOWNSTREAM_RATE": {kind: kindInteger, vendor: veesixVendorID, sub: veesixDownstreamRate, rate: true},
	"BFD":             {kind: kindInteger, vendor: veesixVendorID, sub: veesixBfd},
	"SESSION_TIMEOUT": {kind: kindInteger, std: rfc2865.SessionTimeout_Type},
	"IDLE_TIMEOUT":    {kind: kindInteger, std: rfc2865.IdleTimeout_Type},
	"DNS_PRIMARY":     {kind: kindAddress, vendor: microsoftVendorID, sub: msPrimaryDNSServer},
	"DNS_SECONDARY":   {kind: kindAddress, vendor: microsoftVendorID, sub: msSecondaryDNSServer},
	// ADR 0124: the instance (an identification in a Disconnect or a
	// CoA) and the QoS policy by name.
	"NETWORK_INSTANCE":     {kind: kindText, vendor: veesixVendorID, sub: veesixNetworkInstance},
	"UPSTREAM_POLICER":     {kind: kindText, vendor: veesixVendorID, sub: veesixUpstreamPolicer},
	"DOWNSTREAM_POLICER":   {kind: kindText, vendor: veesixVendorID, sub: veesixDownstreamPolicer},
	"DOWNSTREAM_SCHEDULER": {kind: kindText, vendor: veesixVendorID, sub: veesixDownstreamScheduler},
}

// dictEntry is one dictionary attribute.
type dictEntry struct {
	name   string
	vendor uint32
	typ    byte
	format string
}

// mapRule is one compiled rule; key prefixes its counters.
type mapRule struct {
	id                          uint32
	direction                   string
	attr                        dictEntry
	prefix, target, unit, value string
	key                         string
}

type vendorType struct {
	vendor uint32
	typ    byte
}

// attrMap is one compiled map: the reply rules by vendor and type in
// id order, the request and accounting rules in id order.
type attrMap struct {
	name                string
	reply               map[vendorType][]*mapRule
	request, accounting []*mapRule
}

// The configuration the view and the verifier decode, as plain JSON
// has it.
type dictionaryConfig struct {
	Attribute []struct {
		Config struct {
			Name       string `json:"name"`
			VendorID   uint32 `json:"vendor-id"`
			VendorType uint8  `json:"vendor-type"`
			Format     string `json:"format"`
		} `json:"config"`
	} `json:"attribute"`
}

type attributeMapsConfig struct {
	AttributeMap []struct {
		Config struct {
			Name string `json:"name"`
		} `json:"config"`
		Rules struct {
			Rule []ruleConfig `json:"rule"`
		} `json:"rules"`
	} `json:"attribute-map"`
}

type ruleConfig struct {
	Config struct {
		ID        uint32 `json:"id"`
		Direction string `json:"direction"`
		Attribute string `json:"attribute"`
		Prefix    string `json:"prefix"`
		Target    string `json:"target"`
		Unit      string `json:"unit"`
		Value     string `json:"value"`
	} `json:"config"`
}

// compileMaps builds every map of a verified configuration. The
// verifier refused what does not compile, so a rule naming no entry
// (impossible past the leafref) is skipped rather than guessed at.
func compileMaps(dict dictionaryConfig, maps attributeMapsConfig) map[string]*attrMap {
	entries := map[string]dictEntry{}
	for _, a := range dict.Attribute {
		c := a.Config
		entries[c.Name] = dictEntry{name: c.Name, vendor: c.VendorID, typ: c.VendorType, format: c.Format}
	}
	out := map[string]*attrMap{}
	for _, am := range maps.AttributeMap {
		m := &attrMap{name: am.Config.Name, reply: map[vendorType][]*mapRule{}}
		rules := slices.Clone(am.Rules.Rule)
		slices.SortFunc(rules, func(a, b ruleConfig) int { return cmp.Compare(a.Config.ID, b.Config.ID) })
		for _, rc := range rules {
			c := rc.Config
			e, ok := entries[c.Attribute]
			if !ok { // covskip: the leafref refuses a rule naming no entry
				continue
			}
			r := &mapRule{id: c.ID, direction: c.Direction, attr: e, prefix: c.Prefix, target: c.Target, unit: c.Unit, value: c.Value,
				key: "map/" + m.name + "/" + strconv.FormatUint(uint64(c.ID), 10) + "/"}
			switch c.Direction {
			case dirReply:
				k := vendorType{e.vendor, e.typ}
				m.reply[k] = append(m.reply[k], r)
			case dirRequest:
				m.request = append(m.request, r)
			case dirAccounting:
				m.accounting = append(m.accounting, r)
			}
		}
		out[m.name] = m
	}
	return out
}

// mapEvents is what a translation did: the counter keys to increment
// and whether a matched value could not be used, which a CoA answers
// 407 (RAM-6).
type mapEvents struct {
	counts   []string
	unusable bool
}

// translate returns the packet with every matched vendor sub-attribute
// replaced by its target's native attribute (design/
// radius-attribute-maps.md "Translation"). Every triple of a mapped
// vendor is offered (RAM-1, rfc2865 5.26); an unmatched one stays in
// the packet, so the reader skips it and a CoA's table refuses it as
// before. A target the packet carries natively, or a lower rule set,
// is shadowed (RAM-5). A nil map, or a packet with nothing mapped,
// returns the packet itself.
func (m *attrMap) translate(p *radius.Packet) (*radius.Packet, mapEvents) {
	var ev mapEvents
	if m == nil || len(m.reply) == 0 {
		return p, ev
	}
	out := &radius.Packet{Code: p.Code, Identifier: p.Identifier, Authenticator: p.Authenticator, Secret: p.Secret}
	// The matches are collected first and decided in rule order, so the
	// lower rule wins whatever order the server put the attributes in.
	type candidate struct {
		r    *mapRule
		body []byte
	}
	var cands []candidate
	for _, avp := range p.Attributes {
		if avp.Type != rfc2865.VendorSpecific_Type {
			out.Attributes = append(out.Attributes, avp)
			continue
		}
		vendor, value, err := radius.VendorSpecific(avp.Attribute)
		if err != nil || !m.mapsVendor(vendor) {
			out.Attributes = append(out.Attributes, avp)
			continue
		}
		triples, ok := splitTriples(value)
		if !ok {
			// Not vendor type, length, value triples (rfc2865 5.26 says
			// SHOULD): nothing to match, kept for the reader as it was.
			out.Attributes = append(out.Attributes, avp)
			continue
		}
		var kept []byte
		for _, t := range triples {
			r, body := m.match(vendor, t.typ, t.body)
			if r == nil {
				kept = append(kept, t.raw...)
				continue
			}
			cands = append(cands, candidate{r, body})
		}
		if len(kept) > 0 {
			vsa, err := radius.NewVendorSpecific(vendor, kept)
			if err == nil {
				out.Attributes = append(out.Attributes, &radius.AVP{Type: rfc2865.VendorSpecific_Type, Attribute: vsa})
			}
		}
	}
	if len(cands) == 0 {
		return p, ev
	}
	slices.SortStableFunc(cands, func(a, b candidate) int { return cmp.Compare(a.r.id, b.r.id) })
	set := map[string]bool{}
	for _, c := range cands {
		spec := targets[c.r.target]
		native, ok := convert(c.r, spec, c.body)
		switch {
		case !ok:
			ev.counts = append(ev.counts, c.r.key+"unusable")
			ev.unusable = true
		case set[c.r.target] || present(p, spec):
			ev.counts = append(ev.counts, c.r.key+"shadowed")
		default:
			set[c.r.target] = true
			ev.counts = append(ev.counts, c.r.key+"matched")
			addNative(out, spec, native)
		}
	}
	return out, ev
}

func (m *attrMap) mapsVendor(vendor uint32) bool {
	for k := range m.reply {
		if k.vendor == vendor {
			return true
		}
	}
	return false
}

// match is the lowest rule on the vendor and type whose prefix the
// value starts with, and the value after the prefix.
func (m *attrMap) match(vendor uint32, typ byte, body []byte) (*mapRule, []byte) {
	for _, r := range m.reply[vendorType{vendor, typ}] {
		if bytes.HasPrefix(body, []byte(r.prefix)) {
			return r, body[len(r.prefix):]
		}
	}
	return nil, nil
}

type triple struct {
	typ       byte
	body, raw []byte
}

// splitTriples reads a Vendor-Specific's String as vendor type, vendor
// length, value triples (rfc2865 5.26), false when it is not one.
func splitTriples(value []byte) ([]triple, bool) {
	var out []triple
	for len(value) > 0 {
		if len(value) < vendorSpecificMinTriple || int(value[1]) < vendorSpecificMinTriple || int(value[1]) > len(value) {
			return nil, false
		}
		n := int(value[1])
		out = append(out, triple{typ: value[0], body: value[2:n], raw: value[:n]})
		value = value[n:]
	}
	return out, true
}

// convert reads a matched value for its target's native kind (RAM-10,
// rfc2865 5): text as non-empty UTF-8; an integer as four octets of an
// INTEGER attribute or a decimal number of a TEXT one, a rate's unit
// converted to kbit/s; an address as four octets or a dotted quad.
// false is a value that cannot be used (RAM-3).
func convert(r *mapRule, spec targetSpec, body []byte) ([]byte, bool) {
	switch spec.kind {
	case kindText:
		if len(body) == 0 || !utf8.Valid(body) {
			return nil, false
		}
		return slices.Clone(body), true
	case kindInteger:
		var n uint64
		if r.attr.format == formatInteger {
			if len(body) != 4 {
				return nil, false
			}
			n = uint64(binary.BigEndian.Uint32(body))
		} else {
			v, err := strconv.ParseUint(string(body), 10, 32)
			if err != nil {
				return nil, false
			}
			n = v
		}
		if spec.rate && r.unit == "MBPS" {
			n *= 1000
		}
		if n > math.MaxUint32 {
			return nil, false
		}
		return binary.BigEndian.AppendUint32(nil, uint32(n)), true
	default: // kindAddress
		if r.attr.format == formatInteger {
			if len(body) != 4 {
				return nil, false
			}
			return slices.Clone(body), true
		}
		ip := net.ParseIP(string(body)).To4()
		if ip == nil || strings.Contains(string(body), ":") {
			return nil, false
		}
		return []byte(ip), true
	}
}

// present says whether the packet carries a target's native attribute.
func present(p *radius.Packet, spec targetSpec) bool {
	if spec.vendor == 0 {
		_, ok := p.Lookup(spec.std)
		return ok
	}
	for _, avp := range p.Attributes {
		if avp.Type != rfc2865.VendorSpecific_Type {
			continue
		}
		vendor, value, err := radius.VendorSpecific(avp.Attribute)
		if err != nil || vendor != spec.vendor {
			continue
		}
		triples, _ := splitTriples(value)
		for _, t := range triples {
			if t.typ == spec.sub {
				return true
			}
		}
	}
	return false
}

// addNative appends a target's native attribute.
func addNative(p *radius.Packet, spec targetSpec, body []byte) {
	if spec.vendor == 0 {
		p.Add(spec.std, body)
		return
	}
	addVendor(p, spec.vendor, spec.sub, body)
}

// addVendor appends one sub-attribute in a Vendor-Specific of its own.
func addVendor(p *radius.Packet, vendor uint32, typ byte, body []byte) {
	vsa, err := radius.NewVendorSpecific(vendor, append([]byte{typ, byte(len(body) + 2)}, body...))
	if err != nil { // covskip: callers bound the body to the attribute's 247 octets
		return
	}
	p.Add(rfc2865.VendorSpecific_Type, vsa)
}

// addRules adds a direction's rules to an outgoing packet (RAM-7) and
// returns the counter keys: each rule's template rendered over the
// session's variables, omitted when a variable it names has no value
// (RAM-8, rfc2865 5: no zero-length value) or when the attribute would
// pass 253 octets (RAM-9), unusable when an INTEGER attribute's value
// is not a decimal number.
func addRules(p *radius.Packet, rules []*mapRule, lookup func(string) string) []string {
	var counts []string
	for _, r := range rules {
		if !allValued(r.value, lookup) {
			counts = append(counts, r.key+"omitted")
			continue
		}
		s := template.Expand(r.value, lookup)
		body := []byte(s)
		if r.attr.format == formatInteger {
			n, err := strconv.ParseUint(s, 10, 32)
			if err != nil {
				counts = append(counts, r.key+"unusable")
				continue
			}
			body = binary.BigEndian.AppendUint32(nil, uint32(n))
		}
		if len(body) == 0 || vsaHeader+len(body) > maxAttributeValue {
			counts = append(counts, r.key+"omitted")
			continue
		}
		addVendor(p, r.attr.vendor, r.attr.typ, body)
		counts = append(counts, r.key+"matched")
	}
	return counts
}

// allValued says whether every variable a template names has a value.
func allValued(format string, lookup func(string) string) bool {
	parts := strings.Split(format, "$")
	for i := 1; i < len(parts); i += 2 {
		if lookup(parts[i]) == "" {
			return false
		}
	}
	return true
}

// countAll increments a translation's or a send's rule counters.
func (pr *Provider) countAll(keys []string) {
	if len(keys) == 0 {
		return
	}
	pr.mu.Lock()
	for _, k := range keys {
		pr.counts[k]++
	}
	pr.mu.Unlock()
}
