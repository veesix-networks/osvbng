// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"context"
	"sort"
	"strings"
	"testing"

	"github.com/openconfig/goyang/pkg/yang"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// everyNode walks every data node of the built-in schema, a list by
// one entry whose keys' values are the keys' names, and calls fn with
// the node's path.
func everyNode(s *config.Schema, fn func(p config.Path, e *yang.Entry)) {
	var walk func(p config.Path, e *yang.Entry)
	walk = func(p config.Path, e *yang.Entry) {
		kids := s.Children(e)
		names := make([]string, 0, len(kids))
		for n := range kids {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			c := kids[n]
			el := config.Elem{Name: n}
			if c.IsList() {
				el.Keys = map[string]string{}
				for _, k := range strings.Fields(c.Key) {
					el.Keys[k] = k
				}
			}
			cp := append(append(config.Path{}, p...), el)
			fn(cp, c)
			if c.IsDir() {
				walk(cp, c)
			}
		}
	}
	walk(nil, nil)
}

// YCLI-8 (ADR 0121 point 3): with `config` and `state` not typed, no
// node of any built-in module offers one word for two nodes, to write
// or to show. A module that adds a container named as a leaf of the
// same node's config fails here, with the node, and renames one.
func TestNoWordNamesTwoNodes(t *testing.T) {
	s := builtinSchema(t)
	check := func(p config.Path, e *yang.Entry) {
		for _, show := range []bool{false, true} {
			if _, clash := offers(s, e, show); len(clash) > 0 {
				t.Errorf("%s (show %v): two nodes answer to %v", p, show, clash)
			}
		}
	}
	check(nil, nil)
	everyNode(s, func(p config.Path, e *yang.Entry) {
		if e.IsDir() {
			check(p, e)
		}
	})
}

// YCLI-2, YCLI-3: every configuration leaf and leaf-list of every
// built-in module is reached by its words, and the words end at the
// path the datastore knows it by. The words are written here from the
// path by the grammar's rule (no config, a list's keys after its
// name), so the resolver is held to the whole model.
func TestEveryConfigurationLeafIsReachedByItsWords(t *testing.T) {
	s := builtinSchema(t)
	leaves := 0
	everyNode(s, func(p config.Path, e *yang.Entry) {
		if e.IsDir() || !s.IsConfig(e) {
			return
		}
		// A list's own key leaf is said by the entry's words.
		if n := len(p); n >= 2 {
			parent := p[n-2]
			if p[n-1].Name != "" && parent.Name == "config" && n >= 3 {
				if _, key := p[n-3].Keys[p[n-1].Name]; key {
					return
				}
			}
			if _, key := parent.Keys[p[n-1].Name]; key {
				return
			}
		}
		var words []string
		for _, el := range p {
			if el.Name == "config" {
				continue
			}
			words = append(words, el.Name)
			list, _ := s.Resolve(p[:indexOf(p, el)+1])
			if list != nil && list.IsList() {
				for _, k := range strings.Fields(list.Key) {
					words = append(words, el.Keys[k])
				}
			}
		}
		r, err := resolve(s, nil, false, words)
		if err != nil {
			t.Errorf("%s as %q: %v", p, strings.Join(words, " "), err)
			return
		}
		if r.path.String() != p.String() || r.entry != e || len(r.rest) != 0 {
			t.Errorf("%q resolved to %s, want %s", strings.Join(words, " "), r.path, p)
		}
		leaves++
	})
	if leaves < 300 {
		t.Fatalf("only %d configuration leaves walked: the walk is not reaching the model", leaves)
	}
}

func indexOf(p config.Path, el config.Elem) int {
	for i := range p {
		if &p[i] == &el || (p[i].Name == el.Name && len(p[i].Keys) == len(el.Keys)) {
			same := true
			for k, v := range el.Keys {
				if p[i].Keys[k] != v {
					same = false
				}
			}
			if same {
				return i
			}
		}
	}
	return -1
}

// ADR 0121 points 1, 3 and 6 on the verbs: what each form of `set`,
// `delete` and `show` sends, and what is refused before anything is.
func TestWordsBecomeTheVerbsPaths(t *testing.T) {
	s := builtinSchema(t)
	lo := "/network-instances/network-instance[name=default]/interfaces/interface[id=lo-subs]"
	for _, c := range []struct {
		words, path, value string
	}{
		// A leaf under config, with config not typed.
		{"network-instances network-instance default interfaces interface lo-subs mtu 1400", lo + "/config/mtu", "1400"},
		// A leaf-list takes one entry.
		{"network-instances network-instance default interfaces interface lo-subs ipv4-address 10.1.1.1/24", lo + "/config/ipv4-address", "10.1.1.1/24"},
		// An entry with its keys alone.
		{"user-planes user-plane up-1", "/user-planes/user-plane[name=up-1]", "{}"},
		// A list keyed by a number, and a leaf below a container
		// below the entry.
		{"access circuits circuit olt1 handover tags tag 1 vid 100", "/access/circuits/circuit[id=olt1]/handover/tags/tag[position=1]/config/vid", "100"},
		// A JSON document for a node, at the top too.
		{`subscriber-management ipv4-pools ipv4-pool homes {"config":{"prefix":"10.1.1.0/24"}}`, "/subscriber-management/ipv4-pools/ipv4-pool[name=homes]", `{"config":{"prefix":"10.1.1.0/24"}}`},
		{`{"system":{}}`, "/", `{"system":{}}`},
	} {
		p, _, value, err := setTarget(s, nil, strings.Fields(c.words))
		if err != nil || p.String() != c.path || value != c.value {
			t.Errorf("set %s: %s %q %v, want %s %q", c.words, p, value, err, c.path, c.value)
		}
	}
	for words, want := range map[string]string{
		"network-instances network-instance default interfaces interface lo-subs mtu":                      lo + "/config/mtu",
		"network-instances network-instance default interfaces interface lo-subs ipv4-address":             lo + "/config/ipv4-address",
		"network-instances network-instance default interfaces interface lo-subs ipv4-address 10.1.1.1/24": lo + "/config/ipv4-address[.=10.1.1.1/24]",
		"network-instances network-instance default interfaces interface lo-subs":                          lo,
		"network-instances network-instance default interfaces interface":                                  "/network-instances/network-instance[name=default]/interfaces/interface",
	} {
		p, err := deleteTarget(s, nil, strings.Fields(words))
		if err != nil || p.String() != want {
			t.Errorf("delete %s: %s %v, want %s", words, p, err, want)
		}
	}
	// To show, a leaf is its state's, and a list with no key is the
	// whole list.
	for words, want := range map[string]string{
		"subscriber-management subscribers subscriber s-1 status": "/subscriber-management/subscribers/subscriber[id=s-1]/state/status",
		"subscriber-management subscribers subscriber":            "/subscriber-management/subscribers/subscriber",
		"system converged": "/system/state/converged",
	} {
		p, err := showTarget(s, nil, strings.Fields(words))
		if err != nil || p.String() != want {
			t.Errorf("show %s: %s %v, want %s", words, p, err, want)
		}
	}
	// The shell's place is where the words start.
	place, _ := config.ParsePath(lo)
	if p, _, v, err := setTarget(s, place, []string{"mtu", "1400"}); err != nil || p.String() != lo+"/config/mtu" || v != "1400" {
		t.Errorf("set from a place: %s %q %v", p, v, err)
	}

	for words, want := range map[string]string{
		"network-instances bogus":                          `network-instances has no "bogus": it takes network-instance`,
		"network-instances network-instance default mtu 9": `has no "mtu"`,
		"access circuits circuit olt1 handover tags tag":   "is not a leaf",
		"system name":     "needs a value",
		"system name a b": "takes one value, not 2",
		"network-instances network-instance default config type": `has no "config"`,
		"user-planes user-plane up-1 name up-2":                  `has no "name"`,
		"subscriber-management subscribers subscriber s-1":       `has no "subscribers"`,
	} {
		if _, _, _, err := setTarget(s, nil, strings.Fields(words)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("set %s: %v, want %q", words, err, want)
		}
	}
	if _, err := deleteTarget(s, nil, strings.Fields("system name bng-1")); err == nil {
		t.Error("delete of a leaf took a value")
	}
	if _, err := showTarget(s, nil, strings.Fields("system converged true")); err == nil {
		t.Error("show of a leaf took a value")
	}
}

// YCLI-5 for the schema's half: `?` after the words prints what may
// come next with what it is and the description's first sentence, and
// sends nothing; the same words without it reach the CP as the path.
func TestAskAndTheWordFormOverTheWire(t *testing.T) {
	f := &fake{}
	addr := serve(t, f, nil)
	ctx := context.Background()
	run := func(args ...string) (string, string, int) {
		return run(t, ctx, append([]string{"-addr", addr}, args...)...)
	}
	out, errw, code := run("set", "network-instances", "network-instance", "default", "interfaces", "interface", "lo-subs", "?")
	if code != 0 || !strings.Contains(out, "mtu ") || !strings.Contains(out, "uint16 68..9216") || !strings.Contains(out, "The L3 MTU.") ||
		strings.Contains(out, "config") || strings.Contains(out, "\nid ") {
		t.Fatalf("? at an interface: %d %q %s", code, out, errw)
	}
	if out, _, code := run("set", "network-instances", "network-instance", "default", "interfaces", "interface", "lo-subs", "type", "?"); code != 0 || !strings.Contains(out, "one of LOOPBACK, UPLINK") {
		t.Fatalf("? at a leaf: %d %q", code, out)
	}
	if out, _, code := run("show", "subscriber-management", "subscribers", "subscriber", "?"); code != 0 || !strings.Contains(out, "<id>") {
		t.Fatalf("? at a list: %d %q", code, out)
	}
	if _, errw, code := run("set", "nosuch", "?"); code != 1 || !strings.Contains(errw, `the top has no "nosuch"`) {
		t.Fatalf("? after a word the schema lacks: %d %q", code, errw)
	}
	if len(f.edits) != 0 || len(f.gets) != 0 {
		t.Fatalf("? reached the CP: %v %v", f.edits, f.gets)
	}

	lo := "/network-instances/network-instance[name=default]/interfaces/interface[id=lo-subs]"
	if out, errw, code := run("set", "network-instances", "network-instance", "default", "interfaces", "interface", "lo-subs", "ipv4-address", "10.1.1.1/24"); code != 0 || out != "set "+lo+"/config/ipv4-address\n" {
		t.Fatalf("set by words: %d %q %s", code, out, errw)
	}
	if e := f.edits[0]; e.GetPath() != lo+"/config/ipv4-address" || e.GetValue() != `["10.1.1.1/24"]` {
		t.Fatalf("the edit sent: %v", e)
	}
	if _, errw, code := run("delete", "network-instances", "network-instance", "default", "interfaces", "interface", "lo-subs", "ipv4-address", "10.1.1.1/24"); code != 0 {
		t.Fatalf("delete by words: %d %s", code, errw)
	}
	if got := f.deletes[0]; got != lo+"/config/ipv4-address[.=10.1.1.1/24]" {
		t.Fatalf("the delete sent: %s", got)
	}
	// A value the leaf's type refuses, and a word the schema lacks,
	// never reach the CP.
	edits := len(f.edits)
	if _, errw, code := run("set", "network-instances", "network-instance", "default", "interfaces", "interface", "lo-subs", "mtu", "big"); code != 1 || !strings.Contains(errw, "takes a number") {
		t.Fatalf("a value of the wrong type: %d %q", code, errw)
	}
	if _, errw, code := run("set", "network-instances", "network-instance", "default", "interfaces", "interface", "lo-subs", "mtv", "1400"); code != 1 || !strings.Contains(errw, `has no "mtv"`) {
		t.Fatalf("a word the schema lacks: %d %q", code, errw)
	}
	if len(f.edits) != edits {
		t.Fatal("a refused set reached the CP")
	}
	// A view keeps its name; the same word followed by more is the
	// grammar's.
	if _, errw, code := run("show", "user-planes", "user-plane", "up-9"); code != 1 || !strings.Contains(errw, "NotFound") {
		t.Fatalf("show of an absent entry by words: %d %q", code, errw)
	}
	if got := fromGNMI(nil, f.gets[len(f.gets)-1].Path[0]).String(); got != "/user-planes/user-plane[name=up-9]" {
		t.Fatalf("the show read %s", got)
	}
}
