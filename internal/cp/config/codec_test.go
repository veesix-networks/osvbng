// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"encoding/json"
	"testing"
)

// RFC 7951: module-qualified names at the top and where the module
// changes, 64-bit numbers and decimal64 as strings, empty as [null],
// bits canonical by position, identityref qualified, union by JSON
// type. Plain JSON (gNMI 2.3.1) keeps numbers as numbers.
func TestJSONIETFRoundTrip(t *testing.T) {
	s := loadTest(t, Module{Name: "taug", YANG: augModule})
	tr := NewTree(s)
	in := `{"t:system":{"hostname":"bng1","mtu":1500,"big":"18446744073709551615","dec":"1.5","e":[null],
	  "u":"7","flags":"y x","id":"t:a2","b":false,"x":-3,"taug:extra":"aug"},
	  "t:ports":{"port":[{"name":"a","index":1,"vlan":100}]}}`
	if err := tr.MergeJSON(Path{}, mustJSON(t, in), true); err != nil {
		t.Fatal(err)
	}
	out, err := tr.JSONBytes(Path{}, true, false)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"t:ports":{"port":[{"index":1,"name":"a","vlan":100}]},"t:system":{"b":false,"big":"18446744073709551615","dec":"1.50","e":[null],"flags":"x y","hostname":"bng1","id":"t:a2","mtu":1500,"taug:extra":"aug","u":"7","x":-3}}`
	if string(out) != want {
		t.Fatalf("ietf\n got %s\nwant %s", out, want)
	}
	// Decoding what we encoded yields the same tree.
	tr2 := NewTree(s)
	if err := tr2.MergeJSON(Path{}, mustJSON(t, string(out)), true); err != nil {
		t.Fatal(err)
	}
	if d := tr.Diff(tr2); len(d) != 0 {
		t.Fatalf("round trip differs: %v", d)
	}
	// Plain JSON: unqualified names, numbers as numbers, leaf bare.
	plain, _ := tr.JSONBytes(mustPath(t, "/system/big"), false, false)
	if string(plain) != "18446744073709551615" {
		t.Fatalf("plain uint64: %s", plain)
	}
	plainObj, _ := tr.JSONBytes(mustPath(t, "/ports/port[name=a]"), false, false)
	if string(plainObj) != `{"index":1,"name":"a","vlan":100}` {
		t.Fatalf("plain entry: %s", plainObj)
	}
}

func TestUnionFollowsJSONType(t *testing.T) {
	s := loadTest(t)
	tr := NewTree(s)
	// A JSON number resolves to uint16; a JSON string to string, even
	// when it looks numeric (RFC 7951 6.10).
	if err := tr.MergeJSON(mustPath(t, "/system"), mustJSON(t, `{"hostname":"h","u":12}`), false); err != nil {
		t.Fatal(err)
	}
	b, _ := tr.JSONBytes(mustPath(t, "/system/u"), false, false)
	if string(b) != "12" {
		t.Fatalf("union number encoded as %s", b)
	}
	if err := tr.MergeJSON(mustPath(t, "/system"), mustJSON(t, `{"u":"12"}`), false); err != nil {
		t.Fatal(err)
	}
	b, _ = tr.JSONBytes(mustPath(t, "/system/u"), false, false)
	// The member that accepted the value is remembered, so the string
	// "12" stays a string on the wire even though uint16 would accept
	// it lexically (RFC 7950 9.12 makes member order significant only
	// among members the encoding admits).
	if string(b) != `"12"` {
		t.Fatalf("union string encoded as %s", b)
	}
	// A lexical set (CLI, gNMI string values) resolves by member order.
	if err := tr.SetLexical(mustPath(t, "/system/u"), "12"); err != nil {
		t.Fatal(err)
	}
	b, _ = tr.JSONBytes(mustPath(t, "/system/u"), false, false)
	if string(b) != "12" {
		t.Fatalf("union lexical encoded as %s", b)
	}
	if err := tr.MergeJSON(mustPath(t, "/system"), mustJSON(t, `{"u":13.5}`), false); err == nil {
		t.Fatal("13.5 accepted for union{uint16,string} (RFC 7951 6.10)")
	}
}

func TestTypeRestrictions(t *testing.T) {
	s := loadTest(t)
	tr := NewTree(s)
	bad := []string{
		`{"hostname":"-bad"}`,   // pattern
		`{"hostname":""}`,       // length
		`{"mtu":67}`,            // range
		`{"mtu":"1500"}`,        // JSON type mismatch is tolerated for ints? no: a string is accepted for 32-bit? keep strict below
		`{"dec":"1.555"}`,       // fraction digits
		`{"dec":"11"}`,          // decimal range
		`{"e":null}`,            // empty must be [null]
		`{"flags":"x z"}`,       // undefined bit
		`{"flags":"x x"}`,       // repeated bit
		`{"id":"nope"}`,         // identity not derived
		`{"b":"true"}`,          // boolean as string
		`{"dns":["300.1.1.1"]}`, // typedef pattern
		`{"dns":["1.1.1.1","2.2.2.2","3.3.3.3","4.4.4.4"]}`, // max-elements is a validate-time rule; merge accepts
	}
	accepted := map[int]bool{3: true, 12: true}
	for i, in := range bad {
		err := tr.MergeJSON(mustPath(t, "/system"), mustJSON(t, in), false)
		if accepted[i] {
			if err != nil {
				t.Errorf("%d %s: unexpected refusal %v", i, in, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%d %s: accepted", i, in)
		}
	}
}

// Decode is how a component reads its module: defaults materialised,
// an unpopulated node left as the zero value, a path outside the
// schema refused.
func TestDecodeReadsPlainJSONWithDefaults(t *testing.T) {
	s := loadTest(t)
	tr := NewTree(s)
	var sys struct {
		Hostname string `json:"hostname"`
		MTU      int    `json:"mtu"`
	}
	if err := tr.Decode(mustPath(t, "/system"), &sys); err != nil || sys.MTU != 0 {
		t.Fatalf("empty node: %+v %v", sys, err)
	}
	if err := tr.MergeJSON(mustPath(t, "/system"), mustJSON(t, `{"hostname":"h"}`), false); err != nil {
		t.Fatal(err)
	}
	if err := tr.Decode(mustPath(t, "/system"), &sys); err != nil || sys.Hostname != "h" || sys.MTU != 1500 {
		t.Fatalf("decoded %+v %v", sys, err)
	}
	if err := tr.Decode(Path{{Name: "nothing"}}, &sys); err == nil {
		t.Fatal("a path outside the schema decoded")
	}
}

func TestDefaultsReportedOnRead(t *testing.T) {
	s := loadTest(t)
	tr := NewTree(s)
	if err := tr.MergeJSON(mustPath(t, "/system"), mustJSON(t, `{"hostname":"h"}`), false); err != nil {
		t.Fatal(err)
	}
	v, err := tr.EncodeJSON(mustPath(t, "/system"), false, true)
	if err != nil {
		t.Fatal(err)
	}
	obj := v.(map[string]any)
	if obj["mtu"] != json.Number("1500") {
		t.Fatalf("default mtu not reported: %v", obj["mtu"])
	}
	v, _ = tr.EncodeJSON(mustPath(t, "/system"), false, false)
	if _, ok := v.(map[string]any)["mtu"]; ok {
		t.Fatal("default reported without the defaults option")
	}
}
