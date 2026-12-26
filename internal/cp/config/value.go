// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/openconfig/goyang/pkg/yang"
)

// Leaf values are stored in their canonical lexical form (RFC 7950
// section 9 per type), so equality and diffs are string compares and
// every encoder starts from one representation. This file turns JSON
// values (RFC 7951 section 6) and lexical strings into that form and
// back, enforcing the type restrictions on the way in (RFC 7950 8.1:
// range, length, pattern, enum and bit names, identity derivation).

type input struct {
	json bool
	val  any    // decoded JSON (UseNumber) when json
	lex  string // lexical when !json
	// stored: the value is read back from a stored generation or a
	// seed, which an earlier revision of a module may have written
	// (Tree.MergeStored).
	stored bool
}

// parseJSONValue canonicalizes a JSON value for leaf e. The int is
// the union member that accepted the value (0 for other types), kept
// with the value because "7" the string and 7 the uint16 are different
// values of union{uint16,string} and encode differently. stored says
// the value is read under MergeStored.
func (s *Schema) parseJSONValue(e *yang.Entry, v any, stored bool) (string, int, error) {
	return s.canon(e, e.Type, input{json: true, val: v, stored: stored})
}

// parseLexical canonicalizes a lexical string for leaf e.
func (s *Schema) parseLexical(e *yang.Entry, lex string) (string, int, error) {
	return s.canon(e, e.Type, input{lex: lex})
}

// LexicalJSON is a value typed as text for leaf e, as the plain JSON the
// CP takes it in: what a client with only the text (the CLI) sends.
func (s *Schema) LexicalJSON(e *yang.Entry, lex string) (any, error) {
	canon, member, err := s.parseLexical(e, lex)
	if err != nil {
		return nil, err
	}
	return s.encodeValue(e, e.Type, canon, member, false), nil
}

func (s *Schema) canon(e *yang.Entry, t *yang.YangType, in input) (string, int, error) {
	fail := func(format string, args ...any) (string, int, error) {
		return "", 0, fmt.Errorf("%s: %s", e.Path(), fmt.Sprintf(format, args...))
	}
	switch t.Kind {
	case yang.Yint8, yang.Yint16, yang.Yint32, yang.Yint64,
		yang.Yuint8, yang.Yuint16, yang.Yuint32, yang.Yuint64:
		lex, ok := in.scalarText()
		if !ok {
			return fail("%s needs a number", t.Kind)
		}
		n, err := parseYANGInt(lex)
		if err != nil {
			return fail("%q is not a valid %s", lex, t.Kind)
		}
		if !inRange(n, t.Range) {
			return fail("%s is outside range %s", lex, t.Range)
		}
		return n.String(), 0, nil
	case yang.Ydecimal64:
		lex, ok := in.scalarText()
		if !ok {
			return fail("decimal64 needs a number")
		}
		n, err := yang.ParseDecimal(lex, uint8(t.FractionDigits))
		if err != nil {
			return fail("%q is not a valid decimal64 with %d fraction digits", lex, t.FractionDigits)
		}
		if !inRange(n, t.Range) {
			return fail("%s is outside range %s", lex, t.Range)
		}
		return n.String(), 0, nil
	case yang.Ystring:
		lex, ok := in.stringText()
		if !ok {
			return fail("string needs a JSON string")
		}
		if len(t.Length) > 0 && !inRange(yang.FromUint(uint64(utf8.RuneCountInString(lex))), t.Length) {
			return fail("length %d is outside %s", utf8.RuneCountInString(lex), t.Length)
		}
		for _, re := range s.patterns[t] {
			if !re.MatchString(lex) {
				return fail("%q does not match pattern %s", lex, re.String())
			}
		}
		if err := structure(t, lex); err != nil {
			return fail("%v", err)
		}
		return lex, 0, nil
	case yang.Ybool:
		if in.json {
			b, ok := in.val.(bool)
			if !ok {
				return fail("boolean needs true or false")
			}
			if b {
				return "true", 0, nil
			}
			return "false", 0, nil
		}
		if in.lex == "true" || in.lex == "false" {
			return in.lex, 0, nil
		}
		return fail("%q is not a boolean", in.lex)
	case yang.Yenum:
		lex, ok := in.stringText()
		if !ok || !t.Enum.IsDefined(lex) {
			return fail("%v is not one of %v", in.text(), t.Enum.Names())
		}
		return lex, 0, nil
	case yang.Ybits:
		lex, ok := in.stringText()
		if !ok {
			return fail("bits needs a string")
		}
		names := strings.Fields(lex)
		seen := map[string]bool{}
		for _, n := range names {
			if !t.Bit.IsDefined(n) {
				return fail("bit %q is not one of %v", n, t.Bit.Names())
			}
			if seen[n] {
				return fail("bit %q repeated", n)
			}
			seen[n] = true
		}
		sort.Slice(names, func(i, j int) bool { return t.Bit.Value(names[i]) < t.Bit.Value(names[j]) })
		return strings.Join(names, " "), 0, nil
	case yang.Ybinary:
		lex, ok := in.stringText()
		if !ok {
			return fail("binary needs a base64 string")
		}
		raw, err := base64.StdEncoding.DecodeString(lex)
		if err != nil {
			return fail("%q is not base64", lex)
		}
		if len(t.Length) > 0 && !inRange(yang.FromUint(uint64(len(raw))), t.Length) {
			return fail("length %d is outside %s", len(raw), t.Length)
		}
		return base64.StdEncoding.EncodeToString(raw), 0, nil
	case yang.Yempty:
		if in.json {
			arr, ok := in.val.([]any)
			if !ok || len(arr) != 1 || arr[0] != nil {
				return fail("empty is encoded as [null] (RFC 7951 6.9)")
			}
			return "", 0, nil
		}
		if in.lex != "" {
			return fail("empty takes no value")
		}
		return "", 0, nil
	case yang.Yidentityref:
		lex, ok := in.stringText()
		if !ok {
			return fail("identityref needs a string")
		}
		mod, name, qualified := strings.Cut(lex, ":")
		if !qualified {
			name, mod = lex, ""
		}
		if t.IdentityBase == nil { // covskip: goyang refuses an identityref without a base
			return fail("identityref has no base")
		}
		for _, id := range t.IdentityBase.Values {
			idMod := identityModule(id)
			if id.Name == name && (mod == "" || mod == idMod) {
				return idMod + ":" + id.Name, 0, nil
			}
		}
		if in.stored && qualified {
			// An identity that moved to another module between two
			// revisions (vbng #554: the PPP_AUTHENTICATION identities
			// went from osvbng-pppoe to osvbng-ppp, ADR 0082) is stored
			// under the module that held it. Under the leaf's base the
			// name alone says which one was meant, as long as one
			// module derives it; the next commit stores the current
			// qualification. A frontend's write is held to the schema.
			var found []string
			for _, id := range t.IdentityBase.Values {
				if id.Name == name {
					found = append(found, identityModule(id)+":"+id.Name)
				}
			}
			if len(found) == 1 {
				return found[0], 0, nil
			}
		}
		return fail("%q is not an identity derived from %s", lex, t.IdentityBase.Name)
	case yang.Yleafref:
		target := s.leafrefs[e]
		if target == nil { // covskip: Load resolves every leafref or refuses the schema
			return fail("leafref target unresolved")
		}
		return s.canon(target, target.Type, in)
	case yang.Yunion:
		// RFC 7951 6.10: the JSON type narrows the member set; RFC
		// 7950 9.12: the first member that accepts the value wins.
		var firstErr error
		var tried []string
		for i, m := range t.Type {
			if in.json && !unionMemberAdmitsJSON(m, in.val) {
				continue
			}
			lex, _, err := s.canon(e, m, in)
			if err == nil {
				return lex, i, nil
			}
			if firstErr == nil {
				firstErr = err
			}
			tried = append(tried, m.Name)
		}
		if firstErr == nil {
			return fail("no union member accepts %v", in.text())
		}
		// One member's own refusal says more than a list of names; with
		// several, the first member's alone (an IPv4 pattern for a
		// mistyped IPv6 address) misleads.
		if len(tried) > 1 {
			return fail("%v is none of %s", in.text(), strings.Join(tried, ", "))
		}
		return "", 0, firstErr
	}
	return fail("unsupported type %s", t.Kind) // covskip: checkType refuses the kinds not handled above at load
}

// structure is the half of osvbng-types' ipv6-address and ipv6-prefix
// their patterns leave out: the pattern admits the character set and
// "a Go verifier checks the structure, which a regular expression
// cannot do readably". That check is the type's, so it is made here,
// where every frontend's value is typed, and not left to each
// component to remember at commit: `999.100.0.11` was taken as an
// L2TP server-endpoint, a union of the two address types, because its
// characters are an IPv6 address's.
func structure(t *yang.YangType, lex string) error {
	name := t.Name
	if i := strings.LastIndex(name, ":"); i >= 0 {
		name = name[i+1:]
	}
	switch name {
	case "ipv6-address":
		if a, err := netip.ParseAddr(lex); err != nil || !a.Is6() || a.Zone() != "" {
			return fmt.Errorf("%q is not an IPv6 address", lex)
		}
	case "ipv6-prefix":
		if p, err := netip.ParsePrefix(lex); err != nil || !p.Addr().Is6() {
			return fmt.Errorf("%q is not an IPv6 prefix", lex)
		}
	}
	return nil
}

// parseYANGInt reads an integer in YANG's lexical form (RFC 7950
// 9.2.1): an optional sign and decimal digits only. goyang's ParseInt
// takes base-0 input, which would read "0200" as octal 128 and "0x10"
// as 16; both are invalid YANG integers.
func parseYANGInt(lex string) (yang.Number, error) {
	s := strings.TrimPrefix(lex, "+")
	if s == "" || strings.HasPrefix(s, "+") {
		return yang.Number{}, fmt.Errorf("not an integer")
	}
	if strings.HasPrefix(s, "-") {
		i, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return yang.Number{}, err
		}
		return yang.FromInt(i), nil
	}
	u, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return yang.Number{}, err
	}
	return yang.FromUint(u), nil
}

// unionMemberAdmitsJSON applies RFC 7951 6.10: a JSON number can only
// be a numeric member encoded as a number (the 32-bit and smaller
// integers); a JSON string can be any member encoded as a string,
// which includes the 64-bit integers and decimal64; true/false only a
// boolean; [null] only empty.
func unionMemberAdmitsJSON(m *yang.YangType, v any) bool {
	switch v.(type) {
	case json.Number:
		switch m.Kind {
		case yang.Yint8, yang.Yint16, yang.Yint32, yang.Yuint8, yang.Yuint16, yang.Yuint32:
			return true
		}
		return false
	case string:
		switch m.Kind {
		case yang.Ybool, yang.Yempty,
			yang.Yint8, yang.Yint16, yang.Yint32, yang.Yuint8, yang.Yuint16, yang.Yuint32:
			// These are JSON numbers on the wire, so a JSON string can
			// not be one of them: "1" in union{uint16,string} is the
			// string (RFC 7951 6.10).
			return false
		}
		return true
	case bool:
		return m.Kind == yang.Ybool
	case []any:
		return m.Kind == yang.Yempty
	}
	return false
}

func (in input) scalarText() (string, bool) {
	if !in.json {
		return in.lex, true
	}
	switch v := in.val.(type) {
	case json.Number:
		return v.String(), true
	case string:
		return v, true
	}
	return "", false
}

func (in input) stringText() (string, bool) {
	if !in.json {
		return in.lex, true
	}
	v, ok := in.val.(string)
	return v, ok
}

func (in input) text() string {
	if in.json {
		return fmt.Sprintf("%v", in.val)
	}
	return in.lex
}

func inRange(n yang.Number, ranges yang.YangRange) bool {
	if len(ranges) == 0 { // covskip: goyang fills the built-in range of every numeric type, and the length callers guard the empty case
		return true
	}
	for _, r := range ranges {
		if !n.Less(r.Min) && !r.Max.Less(n) {
			return true
		}
	}
	return false
}

func identityModule(id *yang.Identity) string {
	if r := yang.RootNode(id); r != nil {
		return r.Name
	}
	return "" // covskip: an identity goyang resolved always sits in a module
}

// encodeValue renders a canonical value as a JSON value. JSON_IETF
// follows RFC 7951 section 6: 64-bit integers and decimal64 as
// strings, empty as [null], identityref module-qualified. Plain JSON
// (gNMI 2.3.1) renders numbers as numbers. member selects the union
// member the value was parsed as; a leaf-list of unions has no
// per-value member and encodes by the first lexical match.
func (s *Schema) encodeValue(e *yang.Entry, t *yang.YangType, lex string, member int, ietf bool) any {
	switch t.Kind {
	case yang.Yint8, yang.Yint16, yang.Yint32, yang.Yuint8, yang.Yuint16, yang.Yuint32:
		return json.Number(lex)
	case yang.Yint64, yang.Yuint64, yang.Ydecimal64:
		if ietf {
			return lex
		}
		return json.Number(lex)
	case yang.Ybool:
		return lex == "true"
	case yang.Yempty:
		return []any{nil}
	case yang.Yidentityref:
		if ietf {
			return lex
		}
		return simpleName(lex)
	case yang.Yleafref:
		if target := s.leafrefs[e]; target != nil {
			return s.encodeValue(target, target.Type, lex, member, ietf)
		}
		return lex // covskip: Load resolves every leafref or refuses the schema
	case yang.Yunion:
		if member >= 0 && member < len(t.Type) {
			if _, _, err := s.canon(e, t.Type[member], input{lex: lex}); err == nil {
				return s.encodeValue(e, t.Type[member], lex, 0, ietf)
			}
		}
		for _, m := range t.Type {
			if _, _, err := s.canon(e, m, input{lex: lex}); err == nil {
				return s.encodeValue(e, m, lex, 0, ietf)
			}
		}
		return lex // covskip: a stored value was accepted by some member when it was parsed
	}
	return lex
}
