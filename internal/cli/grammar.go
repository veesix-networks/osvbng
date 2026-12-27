// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/openconfig/goyang/pkg/yang"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// The grammar of ADR 0121 (context/design/cli-grammar.md, "Words to a
// path"): a command's words after the verb are walked against the
// schema built into the binary and become the datastore path the verb
// already takes. Nothing here is written per module, so a module added
// to the built-in list is commands with no CLI code (YCLI-2), and the
// word form cannot behave differently from the path form, since both
// end in the same path (YCLI-6).

// offer is one word a node takes next: the schema node it names and
// the container that is not typed on the way to it, `config` when
// writing and `state` when showing (ADR 0121 point 3).
type offer struct {
	entry *yang.Entry
	via   string
}

// offers is the words the node takes next. A child container or list
// is its own name. The leaves an operator sets live in the node's
// `config` container and the ones they read in its `state` container,
// and are offered as the node's own: to write, `config`'s children; to
// show, `state`'s, or `config`'s where the node has no state. A list
// entry's key leaves are not offered, the entry's words already said
// them.
//
// clash names every word two nodes would both answer to when writing,
// which the build refuses (YCLI-8, TestNoWordNamesTwoNodes): a module
// renames one. To show, a child node keeps its word over a state leaf
// of the same name (ADR 0121's amendment of 2026-12-19: a user plane's
// `dataplane` is its launch settings, and the state leaf of that name,
// in the model since 1.0.0, is read in the entry's own show and by its
// path), so no state leaf can break the build or a reader of its path.
func offers(s *config.Schema, e *yang.Entry, show bool) (out map[string]offer, clash []string) {
	out = map[string]offer{}
	keys := map[string]bool{}
	if e != nil && e.IsList() {
		for _, k := range strings.Fields(e.Key) {
			keys[k] = true
		}
	}
	kids := s.Children(e)
	inner := "config"
	if show && kids["state"] != nil {
		inner = "state"
	}
	for name, c := range kids {
		if name == "config" || name == "state" || keys[name] || (!show && !s.IsConfig(c)) {
			continue
		}
		out[name] = offer{entry: c}
	}
	var leaves map[string]*yang.Entry
	if c := kids[inner]; c != nil { // Children of no node is the top
		leaves = s.Children(c)
	}
	for name, leaf := range leaves {
		if keys[name] {
			continue
		}
		if _, taken := out[name]; taken {
			if !show { // covskip: TestNoWordNamesTwoNodes holds every node of the model to no such word
				clash = append(clash, name)
			}
			continue
		}
		out[name] = offer{entry: leaf, via: inner}
	}
	sort.Strings(clash)
	return out, clash
}

// resolved is where a command's words end: the path, its schema node
// and the words left over, which are a leaf's value, a leaf-list's
// entry or a JSON document for the verb to judge.
type resolved struct {
	path  config.Path
	entry *yang.Entry
	rest  []string
}

// resolve walks the words from the place (the shell's edit mode; the
// root for a one-shot command). A list's name is followed by its keys'
// values in the order its key statement gives them, one word each; a
// list's name as the last word is the whole list. The walk stops at a
// leaf or a leaf-list, and at a word that begins a JSON document.
func resolve(s *config.Schema, place config.Path, show bool, words []string) (resolved, error) {
	cur, err := s.Resolve(place)
	if err != nil {
		return resolved{}, err
	}
	path := append(config.Path{}, place...)
	for len(words) > 0 {
		if cur != nil && !cur.IsDir() {
			break
		}
		word := words[0]
		if strings.HasPrefix(word, "{") || strings.HasPrefix(word, "[") {
			break
		}
		at, _ := offers(s, cur, show)
		o, ok := at[word]
		if !ok {
			return resolved{}, fmt.Errorf("%s has no %q: it takes %s", where(path), word, some(at))
		}
		words = words[1:]
		if o.via != "" {
			path = append(path, config.Elem{Name: o.via})
		}
		el := config.Elem{Name: word}
		if o.entry.IsList() && len(words) > 0 {
			names := strings.Fields(o.entry.Key)
			if len(words) < len(names) {
				return resolved{}, fmt.Errorf("%s is named by %s: %d of %d given", word, strings.Join(names, " and "), len(words), len(names))
			}
			el.Keys = map[string]string{}
			for i, k := range names {
				el.Keys[k] = words[i]
			}
			words = words[len(names):]
		}
		path = append(path, el)
		cur = o.entry
	}
	return resolved{path: path, entry: cur, rest: words}, nil
}

// where names a path in the words an operator typed to reach it.
func where(p config.Path) string {
	if len(p) == 0 {
		return "the top"
	}
	return strings.Join(wordsOf(p), " ")
}

// wordsOf is a path as the words that resolve to it: `config` and
// `state` dropped, a list's keys after its name in the order the path
// string gives them (which is the key statement's, since every path
// here came from resolve or from a schema walk).
func wordsOf(p config.Path) []string {
	var out []string
	for _, el := range p {
		if el.Name == "config" || el.Name == "state" {
			continue
		}
		out = append(out, el.Name)
		for _, k := range sortedKeys(el.Keys) {
			out = append(out, el.Keys[k])
		}
	}
	return out
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// some lists up to eight of the offered words, and how many more.
func some(at map[string]offer) string {
	names := make([]string, 0, len(at))
	for n := range at {
		names = append(names, n)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return "nothing here"
	}
	const shown = 8
	if len(names) <= shown {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more (? lists them)", strings.Join(names[:shown], ", "), len(names)-shown)
}

// setTarget is the path and the value `set` sends for the words: a
// leaf's or a leaf-list's one value, a container's or an entry's JSON
// document, or nothing after a list entry, which makes the entry with
// its keys alone.
func setTarget(s *config.Schema, place config.Path, words []string) (config.Path, *yang.Entry, string, error) {
	r, err := resolve(s, place, false, words)
	if err != nil {
		return nil, nil, "", err
	}
	leafy := r.entry != nil && !r.entry.IsDir()
	switch {
	case len(r.rest) > 1:
		return nil, nil, "", fmt.Errorf("%s takes one value, not %d (quote a value that holds spaces)", where(r.path), len(r.rest))
	case len(r.rest) == 1:
		return r.path, r.entry, r.rest[0], nil
	case leafy && r.entry.Type != nil && r.entry.Type.Kind == yang.Yempty:
		return r.path, r.entry, "", nil
	case leafy:
		return nil, nil, "", fmt.Errorf("%s needs a value: %s", where(r.path), typeHint(s, r.entry))
	case len(r.path) > 0 && len(r.path[len(r.path)-1].Keys) > 0:
		return r.path, r.entry, "{}", nil
	}
	return nil, nil, "", fmt.Errorf("%s is not a leaf: name one of %s, or give a JSON document", where(r.path), some(firstOffers(s, r.entry)))
}

func firstOffers(s *config.Schema, e *yang.Entry) map[string]offer {
	at, _ := offers(s, e, false)
	return at
}

// deleteTarget is the path `delete` removes for the words. A value
// after a leaf-list names that one entry (ADR 0121 point 6), as
// `[.=value]` does in the path form.
func deleteTarget(s *config.Schema, place config.Path, words []string) (config.Path, error) {
	r, err := resolve(s, place, false, words)
	if err != nil {
		return nil, err
	}
	switch {
	case len(r.rest) == 0:
		return r.path, nil
	case len(r.rest) == 1 && r.entry != nil && r.entry.IsLeafList():
		r.path[len(r.path)-1].Keys = map[string]string{".": r.rest[0]}
		return r.path, nil
	}
	return nil, fmt.Errorf("delete takes no value after %s", where(r.path))
}

// showTarget is the path `show` reads for the words.
func showTarget(s *config.Schema, place config.Path, words []string) (config.Path, error) {
	r, err := resolve(s, place, true, words)
	if err != nil {
		return nil, err
	}
	if len(r.rest) > 0 {
		return nil, fmt.Errorf("%s is a leaf: nothing follows it", where(r.path))
	}
	return r.path, nil
}

// typeHint says what a leaf's value may be, for a refusal and for `?`.
func typeHint(s *config.Schema, e *yang.Entry) string {
	t := e.Type // a leaf's or a leaf-list's, which every caller hands over
	if t.Kind == yang.Yleafref {
		target := s.LeafrefTarget(e)
		if target == nil || target.Parent == nil || target.Parent.Parent == nil { // covskip: Load resolves every leafref or refuses the schema, and a leafref here points at a list's config leaf
			return "a reference"
		}
		return "the " + target.Name + " of an existing " + target.Parent.Parent.Name
	}
	switch t.Kind {
	case yang.Ybool:
		return "true or false"
	case yang.Yenum:
		return "one of " + strings.Join(t.Enum.Names(), ", ")
	case yang.Yidentityref:
		var names []string
		for _, id := range t.IdentityBase.Values {
			names = append(names, id.Name)
		}
		sort.Strings(names)
		return "one of " + strings.Join(names, ", ")
	case yang.Yempty:
		return "no value"
	}
	hint := t.Kind.String()
	if len(t.Range) > 0 {
		hint += " " + t.Range.String()
	}
	if len(t.Length) > 0 {
		hint += " of length " + t.Length.String()
	}
	return hint
}

// candidate is one word that may come next, with what it is.
type candidate struct {
	word string
	what string
	help string
}

// candidates is what may follow the words: the names the node they end
// at offers, or, once they end at a leaf, what its value may be. The
// help is the node's YANG description, its first sentence (YCLI-5).
func candidates(s *config.Schema, place config.Path, show bool, words []string) ([]candidate, error) {
	r, err := resolve(s, place, show, words)
	if err != nil {
		return nil, err
	}
	if len(r.rest) > 0 {
		return nil, fmt.Errorf("%s already has its value", where(r.path))
	}
	if r.entry != nil && !r.entry.IsDir() {
		if show {
			return nil, nil
		}
		return []candidate{{word: "<value>", what: typeHint(s, r.entry), help: firstSentence(r.entry.Description)}}, nil
	}
	if n := len(r.path); n > 0 && r.entry.IsList() && len(r.path[n-1].Keys) == 0 {
		names := strings.Fields(r.entry.Key)
		return []candidate{{word: "<" + strings.Join(names, "> <") + ">", what: "the entry's " + strings.Join(names, " and "), help: firstSentence(r.entry.Description)}}, nil
	}
	at, _ := offers(s, r.entry, show)
	out := make([]candidate, 0, len(at))
	for name, o := range at {
		c := candidate{word: name, help: firstSentence(o.entry.Description)}
		switch {
		case o.entry.IsList():
			c.what = "list by " + strings.Join(strings.Fields(o.entry.Key), ", ")
		case o.entry.IsDir():
			c.what = "container"
		case o.entry.IsLeafList():
			c.what = "values: " + typeHint(s, o.entry)
		default:
			c.what = typeHint(s, o.entry)
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].word < out[j].word })
	return out, nil
}

// fromWords turns a command given as words into the same command given
// as a path: what the verbs below it have always taken.
func (c *command) fromWords(s *config.Schema) error {
	var p config.Path
	var err error
	switch c.name {
	case "set":
		p, _, c.value, err = setTarget(s, nil, c.words)
	case "delete":
		p, err = deleteTarget(s, nil, c.words)
	default:
		p, err = showTarget(s, nil, c.words)
	}
	if err != nil {
		return err
	}
	c.arg = p.String()
	return nil
}

// ask prints what may follow the words, a line a word: the word, what
// it is, and the first sentence of its description.
func ask(s *config.Schema, verb string, words []string, w io.Writer) error {
	var cs []candidate
	var err error
	if verb == "request" {
		cs, err = requestCandidates(s, nil, words)
	} else {
		cs, err = candidates(s, nil, verb == "show", words)
	}
	if err != nil {
		return err
	}
	width := 0
	for _, c := range cs {
		if len(c.word) > width {
			width = len(c.word)
		}
	}
	for _, c := range cs {
		line := fmt.Sprintf("%-*s  %s", width, c.word, c.what)
		if c.help != "" {
			line += "  " + c.help
		}
		fmt.Fprintln(w, line)
	}
	return nil
}

// firstSentence is a description cut at its first full stop, on one
// line.
func firstSentence(d string) string {
	d = strings.Join(strings.Fields(d), " ")
	if i := strings.Index(d, ". "); i >= 0 {
		return d[:i+1]
	}
	return d
}
