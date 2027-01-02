// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"
)

// AppendJSON writes what encoding/json decodes back to the same
// value, for every shape a row holds and every kind of character a
// string can carry, and hands any other shape to encoding/json.
func TestAppendJSONIsWhatEncodingJSONReadsBack(t *testing.T) {
	row := map[string]any{
		"id": "sess-ac-1-020000000001",
		"state": map[string]any{
			"username":     "alice \"the\" \\ first\n\ttab\rreturn \x01\x1f control",
			"unicode":      "caf\u00e9 \u4e16\u754c \U0001F600",
			"not-utf8":     "bad \xff byte",
			"empty":        "",
			"up":           true,
			"down":         false,
			"absent":       nil,
			"count":        json.Number("18446744073709551615"),
			"no-number":    json.Number(""),
			"logical-port": []any{"access0", "access1"},
			"none":         []any{},
			"counters":     map[string]any{"in-octets": json.Number("1200"), "nested": map[string]any{}},
		},
	}
	got, err := AppendJSON(nil, []any{row, "a string", json.Number("-1.5e3")})
	if err != nil {
		t.Fatal(err)
	}
	want, err := json.Marshal([]any{row, "a string", json.Number("-1.5e3")})
	if err != nil {
		t.Fatal(err)
	}
	decode := func(raw []byte) any {
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		var v any
		if err := d.Decode(&v); err != nil {
			t.Fatalf("%v: %s", err, raw)
		}
		return v
	}
	if a, b := decode(got), decode(want); !reflect.DeepEqual(a, b) {
		t.Fatalf("decoded\n %v\nwant\n %v", a, b)
	}
	// Names in order, and the bytes encoding/json writes where nothing
	// is escaped for HTML.
	plain := map[string]any{"b": json.Number("2"), "a": "x", "c": []any{true, nil}}
	if got, _ := AppendJSON([]byte("page:"), plain); string(got) != `page:{"a":"x","b":2,"c":[true,null]}` {
		t.Fatalf("%s", got)
	}
	// A shape a row does not hold goes through encoding/json, and its
	// refusal is the error.
	if got, err := AppendJSON(nil, map[string]any{"n": int8(7), "s": struct {
		A int `json:"a"`
	}{1}}); err != nil || string(got) != `{"n":7,"s":{"a":1}}` {
		t.Fatalf("%s %v", got, err)
	}
	// What a provider hands a page as it rendered it: the integer
	// kinds and a string list.
	raw := map[string]any{"a": uint64(18446744073709551615), "b": uint32(7), "c": int64(-9), "d": -1, "e": []string{"x", "y\"z"}, "f": []string{}}
	if got, _ := AppendJSON(nil, raw); string(got) != `{"a":18446744073709551615,"b":7,"c":-9,"d":-1,"e":["x","y\"z"],"f":[]}` {
		t.Fatalf("%s", got)
	}
	for _, bad := range []any{make(chan int), map[string]any{"c": make(chan int)}, []any{make(chan int)}} {
		if _, err := AppendJSON(nil, bad); err == nil {
			t.Fatalf("%T was encoded", bad)
		}
	}
}
