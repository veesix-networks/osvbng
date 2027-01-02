// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package config is the CP's configuration datastore (ADR 0019,
// context/design/cp-config-and-reconcile.md, requirement ledger in
// context/research/config-datastore.md).
//
// This file assembles the schema. Every component embeds its YANG
// modules and hands them over at construction; goyang parses them into
// one schema, and the loader refuses what osvbng modules may not use so
// a bad module fails startup rather than a commit:
//
//   - must and when (the research note's option: cross-node rules are
//     Go verifiers named by osvbng:validate, because no trusted XPath
//     evaluator over YANG data exists in Go);
//   - an extension statement nothing declares (CFG-44);
//   - if-feature expressions beyond one feature name;
//   - instance-identifier and leafref paths with predicates;
//   - anydata and anyxml;
//   - a config list without keys (RFC 7950 7.8.2);
//   - a cross-module augment that adds a mandatory node (CFG-43, which
//     RFC 7950 7.17 allows only under a when, and when is refused);
//   - two top-level data nodes with the same simple name, so a plain
//     JSON path or a gNMI path without module prefix is unambiguous;
//   - a pattern RE2 cannot compile (patterns are anchored and compiled
//     here, once).
package config

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"sort"
	"strings"

	"github.com/openconfig/goyang/pkg/yang"
)

// Module is one YANG module's text, embedded by the component that
// owns it. Name is the module name and must match the text.
//
// Standard marks a published IETF module implemented as it stands
// (ietf-netconf-monitoring, ietf-yang-library and what they import;
// design/cp-config-and-reconcile.md "The NETCONF frontend"): the ADR
// 0030 conventions are the rules for the modules we write and are not
// applied to it, and its must and when statements are accepted as the
// module's own constraints, honoured by the code that fills its nodes
// (the frontend that implements it), while the loader's other
// refusals (anydata, instance-identifier) apply as to every module,
// so a construct the datastore cannot carry still fails at start. A
// standard module that needs one is deviated by the module that
// implements it, never edited.
//
// ImportOnly marks a module loaded for what others import from it
// (typedefs, groupings, identities, extensions) and for get-schema:
// its data nodes are not in the tree, it is not implemented (rfc7950
// 5.6.5), and the YANG library lists it as import-only. The modules
// ietf-subscribed-notifications pulls in (ietf-interfaces,
// ietf-network-instance and their imports) are the case: nothing of
// theirs is served, and ietf-network-instance's top-level node would
// collide with osvbng's own.
type Module struct {
	Name       string
	YANG       string
	Standard   bool
	ImportOnly bool
}

// ModuleInfo is what gNMI Capabilities reports per module (CFG-8) and
// what the YANG library lists (rfc8525 3; ImportOnly selects the
// import-only-module list).
type ModuleInfo struct {
	Name      string
	Namespace string
	Revision  string
	// Organization is the module's own organization statement, so the
	// IETF modules the CP loads are not reported as ours.
	Organization string
	ImportOnly   bool
}

// Schema is the assembled, checked schema of every registered module.
type Schema struct {
	ms       *yang.Modules
	modules  []ModuleInfo
	entries  map[string]*yang.Entry
	top      map[string]*yang.Entry
	kids     map[*yang.Entry]map[string]*yang.Entry
	caseOf   map[*yang.Entry]*yang.Entry
	patterns map[*yang.YangType][]*regexp.Regexp
	leafrefs map[*yang.Entry]*yang.Entry
	// actions are the rfc7950 action nodes by the data node that holds
	// them and the action's name, kept out of the child map so no data
	// path ever reaches one (action.go).
	actions  map[*yang.Entry]map[string]*yang.Entry
	features map[string]bool
	extDecl  map[string]map[string]bool
	// standard names the modules loaded as Module.Standard, which the
	// conventions skip; texts keeps each module's source for
	// get-schema; nsOf and modOf map a module to its namespace and back
	// for the XML codec.
	standard map[string]bool
	texts    map[string]string
	nsOf     map[string]string
	modOf    map[string]string
	prefixOf map[string]string
	// conventions applies CheckConventions at load (WithConventions).
	conventions bool
}

// ErrSchema wraps every loader refusal.
var ErrSchema = errors.New("schema")

// Option adjusts loading.
type Option func(*Schema)

// WithFeatures enables YANG features; nodes conditional on a feature
// not listed are pruned from the schema (RFC 7950 7.20.1, 8.1).
func WithFeatures(names ...string) Option {
	return func(s *Schema) {
		for _, n := range names {
			s.features[n] = true
		}
	}
}

// Load parses and checks the modules in order. The base modules
// (BaseModules) must be among them; components append theirs.
func Load(mods []Module, opts ...Option) (*Schema, error) {
	s := &Schema{
		ms:       yang.NewModules(),
		entries:  map[string]*yang.Entry{},
		top:      map[string]*yang.Entry{},
		kids:     map[*yang.Entry]map[string]*yang.Entry{},
		caseOf:   map[*yang.Entry]*yang.Entry{},
		patterns: map[*yang.YangType][]*regexp.Regexp{},
		leafrefs: map[*yang.Entry]*yang.Entry{},
		actions:  map[*yang.Entry]map[string]*yang.Entry{},
		features: map[string]bool{},
		extDecl:  map[string]map[string]bool{},
		standard: map[string]bool{},
		texts:    map[string]string{},
		nsOf:     map[string]string{},
		modOf:    map[string]string{},
		prefixOf: map[string]string{},
	}
	for _, o := range opts {
		o(s)
	}
	seen := map[string]bool{}
	for _, m := range mods {
		if seen[m.Name] {
			// CFG-10: one revision per module, so one text per name.
			return nil, fmt.Errorf("%w: module %s given twice", ErrSchema, m.Name)
		}
		seen[m.Name] = true
		if m.Standard {
			s.standard[m.Name] = true
		}
		s.texts[m.Name] = m.YANG
		if err := s.ms.Parse(m.YANG, m.Name+".yang"); err != nil {
			return nil, fmt.Errorf("%w: parse %s: %v", ErrSchema, m.Name, err)
		}
	}
	if errs := s.ms.Process(); len(errs) > 0 {
		return nil, fmt.Errorf("%w: %w", ErrSchema, errors.Join(errs...))
	}
	for name, m := range s.ms.Modules {
		decl := map[string]bool{}
		for _, x := range m.Extension {
			decl[x.Name] = true
		}
		s.extDecl[name] = decl
	}
	var pendingLeafrefs []*yang.Entry
	for _, m := range mods {
		mm, ok := s.ms.Modules[m.Name]
		if !ok {
			return nil, fmt.Errorf("%w: module text for %s declares another name", ErrSchema, m.Name)
		}
		rev := ""
		if len(mm.Revision) > 0 {
			rev = mm.Revision[0].Name
		}
		org := ""
		if mm.Organization != nil {
			org = mm.Organization.Name
		}
		s.modules = append(s.modules, ModuleInfo{Name: m.Name, Namespace: mm.Namespace.Name, Revision: rev, Organization: org, ImportOnly: m.ImportOnly})
		s.nsOf[m.Name] = mm.Namespace.Name
		s.modOf[mm.Namespace.Name] = m.Name
		if mm.Prefix != nil { // covskip: goyang refuses a module without a prefix statement
			s.prefixOf[m.Name] = mm.Prefix.Name
		}
		// The entry Process above made, from goyang's cache. Not
		// Modules.GetModule: it runs Process again on every call, which
		// drops the cache and converts every module anew, so a schema
		// of forty modules was built forty-one times, 300 ms and 310 MB
		// of allocation at every start of the CLI and of the CP where
		// one build is 10 ms (osvbng #785).
		s.entries[m.Name] = yang.ToEntry(mm)
	}
	// Every module's entry exists before any is walked: a uses-augment
	// in one module may land in another's tree through a module
	// augment, and the walk prunes and checks what is there by then.
	for _, m := range mods {
		if err := s.applyUsesAugments(s.entries[m.Name], nil, map[*yang.Entry]bool{}); err != nil {
			return nil, err
		}
	}
	for _, m := range mods {
		if m.ImportOnly {
			// Parsed and processed so its definitions resolve for the
			// modules that import it; its data nodes are never walked,
			// so they stay out of the child maps, the tree and the
			// top-level name check.
			continue
		}
		if err := s.walk(s.entries[m.Name], &pendingLeafrefs); err != nil {
			return nil, err
		}
	}
	// Top-level names are settled before leafrefs resolve: a leafref
	// into a colliding name would otherwise land on whichever module
	// the map handed out first and report a misleading "no such node"
	// instead of the collision.
	for _, m := range mods {
		e := s.entries[m.Name]
		for name, child := range s.kids[e] {
			if other, dup := s.top[name]; dup {
				return nil, fmt.Errorf("%w: top-level node %q defined by both %s and %s",
					ErrSchema, name, s.moduleOf(other), m.Name)
			}
			s.top[name] = child
		}
	}
	for _, e := range pendingLeafrefs {
		target, err := s.resolveLeafrefSchema(e, e.Type.Path)
		if err != nil {
			return nil, err
		}
		s.leafrefs[e] = target
	}
	if s.conventions {
		names := make([]string, 0, len(mods))
		for _, m := range mods {
			if !m.Standard {
				names = append(names, m.Name)
			}
		}
		if err := s.CheckConventions(names); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// WithConventions applies the ADR 0030 modeling conventions to every
// module loaded (CheckConventions). The config component always sets
// it; tests that exercise the datastore's constructs load without it.
func WithConventions() Option {
	return func(s *Schema) { s.conventions = true }
}

// walk checks every data node under e, prunes feature-gated nodes
// and builds the flattened child map that hides choice and case.
func (s *Schema) walk(e *yang.Entry, leafrefs *[]*yang.Entry) error {
	names := make([]string, 0, len(e.Dir))
	for n := range e.Dir {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		c := e.Dir[name]
		if _, action := c.Node.(*yang.Action); action {
			// An action (rfc7950 7.15), known by its statement: goyang
			// gives one with neither input nor output no RPC block, so
			// that block cannot tell it from a container. Kept beside the
			// tree for the handlers (action.go), out of the child map so
			// no data path, Get, Set or assembly sees it; checked by the
			// conventions as a node of its own.
			if c.RPC == nil {
				c.RPC = &yang.RPCEntry{}
			}
			delete(e.Dir, name)
			if s.conventions && !s.standard[s.moduleOf(c)] {
				if err := s.checkAction(c); err != nil {
					return err
				}
			}
			if s.actions[e] == nil {
				s.actions[e] = map[string]*yang.Entry{}
			}
			s.actions[e][name] = c
			continue
		}
		if c.RPC != nil || c.Kind == yang.NotificationEntry || c.Kind == yang.InputEntry || c.Kind == yang.OutputEntry {
			delete(e.Dir, name)
			continue
		}
		// Under the conventions a feature-gated node is refused before
		// pruning could hide it (YM-14): a UP's capabilities are
		// runtime, advertised over the SCi, never schema.
		if s.conventions && len(c.Extra["if-feature"]) > 0 && !s.standard[s.moduleOf(c)] {
			return fmt.Errorf("%w: %s: if-feature is not used, a UP's capabilities are runtime (YM-14)", ErrSchema, c.Path())
		}
		prune, err := s.featurePrunes(c)
		if err != nil {
			return err
		}
		if prune {
			delete(e.Dir, name)
			continue
		}
		if err := s.check(c, leafrefs); err != nil {
			return err
		}
		if c.IsDir() {
			if err := s.walk(c, leafrefs); err != nil {
				return err
			}
		}
	}
	if e.IsDir() && !e.IsChoice() && !e.IsCase() {
		kids := map[string]*yang.Entry{}
		s.flatten(e, kids, nil)
		s.kids[e] = kids
	}
	return nil
}

// applyUsesAugments applies the augment substatements of uses
// statements (rfc7950 7.13.2), which goyang drops when it builds a
// grouping into its parent: ietf-subscribed-notifications puts a
// subscription's stream leaf there and ietf-yang-push the sync-on-start
// and excluded-change of on-change. The AST is walked beside the
// entries: for an entry, the uses of its own node, of the augments
// merged into it and, transitively, of the groupings those uses name
// are read, each augment's target resolved relative to the entry and
// the augment's children copied into it; then the children recurse.
// extra are AST nodes whose children stand beside e.Node's (the
// grouping a parent's uses named); seen guards the shared entries a
// grouping used twice produces.
func (s *Schema) applyUsesAugments(e *yang.Entry, extra []yang.Node, seen map[*yang.Entry]bool) error {
	if e == nil || !e.IsDir() || seen[e] {
		return nil
	}
	seen[e] = true
	var nodes []yang.Node
	if e.Node != nil {
		nodes = append(nodes, e.Node)
	}
	for _, a := range e.Augmented {
		if a.Node != nil {
			nodes = append(nodes, a.Node)
		}
	}
	nodes = append(nodes, extra...)
	children := map[string][]yang.Node{}
	visited := map[yang.Node]bool{}
	var visit func(n yang.Node) error
	visit = func(n yang.Node) error {
		if n == nil || visited[n] {
			return nil
		}
		visited[n] = true
		for _, u := range nodeUses(n) {
			if u.Augment != nil {
				if err := s.applyUsesAugment(e, u.Augment); err != nil {
					return err
				}
			}
			if g := yang.FindGrouping(u, u.Name, map[string]bool{}); g != nil {
				if err := visit(g); err != nil {
					return err
				}
			}
		}
		for _, c := range nodeDataChildren(n) {
			children[c.NName()] = append(children[c.NName()], c)
		}
		return nil
	}
	for _, n := range nodes {
		if err := visit(n); err != nil {
			return err
		}
	}
	names := make([]string, 0, len(e.Dir))
	for name := range e.Dir {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := s.applyUsesAugments(e.Dir[name], children[name], seen); err != nil {
			return err
		}
	}
	return nil
}

// applyUsesAugment adds one uses-augment's children under its target,
// a descendant schema node identifier relative to e (7.13.2: the
// path's nodes may be choice and case names).
func (s *Schema) applyUsesAugment(e *yang.Entry, aug *yang.Augment) error {
	target := e
	for _, seg := range strings.Split(strings.Trim(aug.Name, "/"), "/") {
		target = target.Dir[simpleName(seg)]
		if target == nil {
			return fmt.Errorf("%w: %s: uses augment %q names a node the grouping does not have", ErrSchema, e.Path(), aug.Name)
		}
	}
	ae := yang.ToEntry(aug)
	if len(ae.Errors) > 0 { // covskip: goyang reports an augment's own errors at Process, before this runs
		return fmt.Errorf("%w: %s: uses augment %q: %w", ErrSchema, e.Path(), aug.Name, errors.Join(ae.Errors...))
	}
	for name, c := range ae.Dir {
		if _, dup := target.Dir[name]; dup { // covskip: one grouping used twice under one node, which no module does (YANG refuses the duplicate names it would make)
			continue
		}
		target.Dir[name] = copyEntry(c, target)
	}
	return nil
}

// copyEntry duplicates an entry's tree under a new parent: one uses
// may be reached from several places and each target needs its own
// children.
func copyEntry(c *yang.Entry, parent *yang.Entry) *yang.Entry {
	nc := *c
	nc.Parent = parent
	if c.Dir != nil {
		nc.Dir = make(map[string]*yang.Entry, len(c.Dir))
		for name, g := range c.Dir {
			nc.Dir[name] = copyEntry(g, &nc)
		}
	}
	return &nc
}

// nodeUses are the uses statements of an AST node, and nodeDataChildren
// its container, list, choice and case statements, read as goyang reads
// the AST: by the struct's fields.
func nodeUses(n yang.Node) []*yang.Uses {
	if f, ok := nodeField(n, "Uses"); ok {
		if us, ok := f.Interface().([]*yang.Uses); ok {
			return us
		}
	}
	return nil
}

func nodeDataChildren(n yang.Node) []yang.Node {
	var out []yang.Node
	for _, field := range []string{"Container", "List", "Choice", "Case"} {
		f, ok := nodeField(n, field)
		if !ok {
			continue
		}
		for i := 0; i < f.Len(); i++ {
			if c, ok := f.Index(i).Interface().(yang.Node); ok {
				out = append(out, c)
			}
		}
	}
	return out
}

func nodeField(n yang.Node, name string) (reflect.Value, bool) {
	v := reflect.ValueOf(n)
	if v.Kind() != reflect.Pointer || v.IsNil() { // covskip: every goyang AST node is a pointer to a struct
		return reflect.Value{}, false
	}
	v = v.Elem()
	if v.Kind() != reflect.Struct { // covskip: as above
		return reflect.Value{}, false
	}
	f := v.FieldByName(name)
	if !f.IsValid() {
		return reflect.Value{}, false
	}
	return f, true
}

// flatten collects the data children of dir, descending through
// choice and case nodes, which are schema-only: data paths never name
// them (RFC 7950 7.9). caseOf remembers the nearest case of each data
// node for the one-case-per-choice check.
func (s *Schema) flatten(dir *yang.Entry, into map[string]*yang.Entry, cs *yang.Entry) {
	for name, c := range dir.Dir {
		switch {
		case c.IsChoice():
			for _, k := range c.Dir {
				if k.IsCase() {
					s.flatten(k, into, k)
				} else { // covskip: goyang wraps a shorthand case in a case entry of its own; kept for a parser that does not
					// Shorthand case (7.9.2): the node is its own case.
					into[k.Name] = k
					s.caseOf[k] = k
				}
			}
		case c.IsCase(): // covskip: a case only ever sits under a choice, which the branch above descends
			s.flatten(c, into, c)
		default:
			into[name] = c
			if cs != nil {
				s.caseOf[c] = cs
			}
		}
	}
}

func (s *Schema) featurePrunes(c *yang.Entry) (bool, error) {
	for _, raw := range c.Extra["if-feature"] {
		v, ok := raw.(*yang.Value)
		if !ok { // covskip: goyang stores if-feature as a Value
			continue
		}
		expr := strings.TrimSpace(v.Name)
		if strings.ContainsAny(expr, " ()") {
			return false, fmt.Errorf("%w: %s: if-feature expression %q not supported, one feature name only",
				ErrSchema, c.Path(), expr)
		}
		if i := strings.IndexByte(expr, ':'); i >= 0 {
			expr = expr[i+1:]
		}
		if !s.features[expr] {
			return true, nil
		}
	}
	return false, nil
}

func (s *Schema) check(c *yang.Entry, leafrefs *[]*yang.Entry) error {
	if (len(c.Extra["must"]) > 0 || len(c.Extra["when"]) > 0) && !s.standard[s.moduleOf(c)] {
		// A standard module's must and when are its own constraints,
		// kept by the frontend that implements it (Module.Standard);
		// osvbng modules state theirs as osvbng:validate verifiers.
		return fmt.Errorf("%w: %s: must and when are not accepted in osvbng modules; use osvbng:validate (research/config-datastore.md)",
			ErrSchema, c.Path())
	}
	if c.Kind == yang.AnyDataEntry || c.Kind == yang.AnyXMLEntry {
		return fmt.Errorf("%w: %s: anydata and anyxml are not supported", ErrSchema, c.Path())
	}
	for _, x := range c.Exts {
		prefix, kw, ok := strings.Cut(x.Keyword, ":")
		if !ok { // covskip: an extension statement is always prefixed in YANG syntax
			continue
		}
		mod := s.prefixModule(c, prefix)
		if mod == "" || !s.extDecl[mod][kw] {
			return fmt.Errorf("%w: %s: extension %s declared by no module (CFG-44)", ErrSchema, c.Path(), x.Keyword)
		}
	}
	if c.IsLeaf() || c.IsLeafList() {
		if err := s.checkType(c, c.Type, true); err != nil {
			return err
		}
		if c.Type.Kind == yang.Yleafref {
			*leafrefs = append(*leafrefs, c)
		}
	}
	if c.IsList() && c.Key == "" && s.configTrue(c) {
		return fmt.Errorf("%w: %s: config list has no key (RFC 7950 7.8.2)", ErrSchema, c.Path())
	}
	mod := s.moduleOf(c)
	for _, a := range c.Augmented {
		am := ""
		if a.Node != nil {
			if r := yang.RootNode(a.Node); r != nil {
				am = r.Name
			}
		}
		if am != "" && am != mod && containsMandatory(a) {
			return fmt.Errorf("%w: %s: augment from %s adds a mandatory node, which RFC 7950 7.17 allows only under a when (CFG-43)",
				ErrSchema, c.Path(), am)
		}
	}
	return nil
}

func containsMandatory(e *yang.Entry) bool {
	if e.Mandatory == yang.TSTrue {
		return true
	}
	if e.ListAttr != nil && e.ListAttr.MinElements > 0 {
		return true
	}
	for _, c := range e.Dir {
		if containsMandatory(c) {
			return true
		}
	}
	return false
}

func (s *Schema) checkType(c *yang.Entry, t *yang.YangType, top bool) error {
	switch t.Kind {
	case yang.YinstanceIdentifier:
		return fmt.Errorf("%w: %s: instance-identifier is not supported", ErrSchema, c.Path())
	case yang.Yleafref:
		if !top {
			return fmt.Errorf("%w: %s: leafref inside a union is not supported", ErrSchema, c.Path())
		}
		if strings.ContainsAny(t.Path, "[(") {
			return fmt.Errorf("%w: %s: leafref path %q with predicates or functions is not supported", ErrSchema, c.Path(), t.Path)
		}
	case yang.Yunion:
		for _, m := range t.Type {
			if err := s.checkType(c, m, false); err != nil {
				return err
			}
		}
	case yang.Ystring:
		pats := t.POSIXPattern
		if len(pats) == 0 {
			pats = t.Pattern
		}
		for _, p := range pats {
			re, err := regexp.Compile("^(?:" + p + ")$")
			if err != nil {
				return fmt.Errorf("%w: %s: pattern %q is not RE2: %v", ErrSchema, c.Path(), p, err)
			}
			s.patterns[t] = append(s.patterns[t], re)
		}
	}
	return nil
}

// resolveLeafrefSchema finds the schema node a leafref path names,
// from the referring leaf. Supported: ".." steps and names with an
// optional prefix, absolute or relative; predicates were refused.
func (s *Schema) resolveLeafrefSchema(from *yang.Entry, path string) (*yang.Entry, error) {
	path = strings.TrimSpace(path)
	// The context node of a relative leafref path is the leaf itself
	// (RFC 7950 9.9.2), so the first ".." names its parent.
	var cur *yang.Entry
	segs := strings.Split(strings.Trim(path, "/"), "/")
	if strings.HasPrefix(path, "/") {
		cur = nil
	} else {
		cur = from
	}
	for _, seg := range segs {
		if seg == ".." {
			if cur == nil {
				return nil, fmt.Errorf("%w: %s: leafref %q climbs above the root", ErrSchema, from.Path(), path)
			}
			cur = s.dataParent(cur)
			continue
		}
		name := simpleName(seg)
		var next *yang.Entry
		if cur == nil {
			// Absolute: top-level node of any module; the schema is
			// not fully indexed yet, so search module entries.
			for _, me := range s.entries {
				if n, ok := s.kids[me][name]; ok {
					next = n
					break
				}
			}
		} else {
			next = s.kids[cur][name]
		}
		if next == nil {
			return nil, fmt.Errorf("%w: %s: leafref %q names no schema node at %q", ErrSchema, from.Path(), path, seg)
		}
		cur = next
	}
	if cur == nil || !(cur.IsLeaf() || cur.IsLeafList()) {
		return nil, fmt.Errorf("%w: %s: leafref %q does not name a leaf", ErrSchema, from.Path(), path)
	}
	if cur.Type.Kind == yang.Yleafref {
		return nil, fmt.Errorf("%w: %s: leafref to a leafref is not supported", ErrSchema, from.Path())
	}
	return cur, nil
}

// dataParent climbs to the nearest ancestor that is a data node,
// skipping choice and case; the module entry is the root (nil).
func (s *Schema) dataParent(e *yang.Entry) *yang.Entry {
	p := e.Parent
	for p != nil && (p.IsChoice() || p.IsCase()) {
		p = p.Parent
	}
	if p == nil || p.Parent == nil {
		return nil
	}
	return p
}

// configTrue is the effective config statement (RFC 7950 7.21.1):
// inherited from the parent, true at the top.
func (s *Schema) configTrue(e *yang.Entry) bool {
	for x := e; x != nil; x = x.Parent {
		switch x.Config {
		case yang.TSFalse:
			return false
		case yang.TSTrue:
			return true
		}
	}
	return true
}

// prefixModule resolves a prefix used in e's module to a module name.
func (s *Schema) prefixModule(e *yang.Entry, prefix string) string {
	if e.Node == nil { // covskip: an entry built from YANG text keeps its node
		return ""
	}
	m := yang.RootNode(e.Node)
	if m == nil { // covskip: an entry built from YANG text sits in a module
		return ""
	}
	if m.Prefix != nil && m.Prefix.Name == prefix {
		return m.Name
	}
	for _, imp := range m.Import {
		if imp.Prefix != nil && imp.Prefix.Name == prefix {
			return imp.Name
		}
	}
	return ""
}

// moduleOf is the module a data node belongs to for naming purposes
// (RFC 7951 section 4): the augmenting module for augmented nodes.
func (s *Schema) moduleOf(e *yang.Entry) string {
	if m, err := e.InstantiatingModule(); err == nil && m != "" {
		return m
	}
	if e.Node != nil { // covskip: InstantiatingModule answers for every entry goyang builds; kept for one it cannot place
		if r := yang.RootNode(e.Node); r != nil { // covskip: as above
			return r.Name
		}
	}
	return "" // covskip: as above
}

func simpleName(n string) string {
	if i := strings.IndexByte(n, ':'); i >= 0 {
		return n[i+1:]
	}
	return n
}

// Modules lists the loaded modules with revisions, in load order.
func (s *Schema) Modules() []ModuleInfo {
	return append([]ModuleInfo(nil), s.modules...)
}

// ModuleText is the YANG text a module was loaded from, for
// get-schema (rfc6022 3.1): the EMS fetches exactly what the CP runs.
func (s *Schema) ModuleText(name string) (string, bool) {
	text, ok := s.texts[name]
	return text, ok
}

// Namespace is a module's XML namespace, empty for a module not
// loaded; ModuleByNamespace is the inverse. The XML codec names every
// element by its module's namespace (rfc7950 7.1.3).
func (s *Schema) Namespace(module string) string { return s.nsOf[module] }

// Prefix is a module's own prefix statement, for an instance-identifier
// whose node names a frontend must qualify and declare (rfc7950
// 9.13.2).
func (s *Schema) Prefix(module string) string { return s.prefixOf[module] }

// ModuleOf is the module a data node belongs to for naming purposes
// (RFC 7951 4: the augmenting module for an augmented node), for a
// frontend that qualifies node names by module (an instance-identifier,
// a RESTCONF data resource identifier, rfc8040 3.5.3).
func (s *Schema) ModuleOf(e *yang.Entry) string { return s.moduleOf(e) }

func (s *Schema) ModuleByNamespace(ns string) (string, bool) {
	m, ok := s.modOf[ns]
	return m, ok
}

// Children are the data children of a container or list entry by
// simple name, with choice and case hidden.
func (s *Schema) Children(e *yang.Entry) map[string]*yang.Entry {
	if e == nil {
		return s.top
	}
	return s.kids[e]
}

// Ext returns the argument of an osvbng-extensions statement on e.
func (s *Schema) Ext(e *yang.Entry, name string) (string, bool) {
	exts, err := yang.MatchingEntryExtensions(e, ExtensionsModule, name)
	if err != nil || len(exts) == 0 {
		return "", false
	}
	return exts[0].Argument, true
}

// IsConfig reports the effective config statement of a node.
func (s *Schema) IsConfig(e *yang.Entry) bool { return s.configTrue(e) }

// LeafrefTarget is the leaf a leafref resolves to (Load resolved every
// leafref or refused the schema); nil for a leaf of any other type.
func (s *Schema) LeafrefTarget(e *yang.Entry) *yang.Entry { return s.leafrefs[e] }

// ErrNoSchemaNode is returned when a path names nothing in the schema;
// the gNMI layer maps it to InvalidArgument or NotFound per CFG-13 and
// CFG-25.
var ErrNoSchemaNode = errors.New("no such schema node")

// Resolve maps a path onto the schema, checking that list elements
// carry either no keys (the whole list) or exactly the list's keys
// (CFG-22). Module prefixes on element names are accepted and must
// match the node's module.
func (s *Schema) Resolve(p Path) (*yang.Entry, error) {
	var cur *yang.Entry
	for i, el := range p {
		next := s.Children(cur)[simpleName(el.Name)]
		if next == nil {
			return nil, fmt.Errorf("%w: %s", ErrNoSchemaNode, p[:i+1])
		}
		if mod, _, ok := strings.Cut(el.Name, ":"); ok && mod != s.moduleOf(next) {
			return nil, fmt.Errorf("%w: %s is not in module %s", ErrNoSchemaNode, p[:i+1], mod)
		}
		if _, entry := el.Keys["."]; entry && next.IsLeafList() {
			// One entry of a leaf-list (ParsePath, rfc7950 9.13.4):
			// it names nothing below itself, and no other key.
			if len(el.Keys) != 1 || i != len(p)-1 {
				return nil, fmt.Errorf("%w: %s: a leaf-list entry is named by its value alone, and last", ErrNoSchemaNode, p[:i+1])
			}
		} else if len(el.Keys) > 0 {
			if !next.IsList() {
				return nil, fmt.Errorf("%w: %s: keys given on a non-list node", ErrNoSchemaNode, p[:i+1])
			}
			want := strings.Fields(next.Key)
			if len(el.Keys) != len(want) {
				return nil, fmt.Errorf("%w: %s: list %s needs keys %v", ErrNoSchemaNode, p[:i+1], next.Name, want)
			}
			for _, k := range want {
				if _, ok := el.Keys[k]; !ok {
					return nil, fmt.Errorf("%w: %s: list %s needs keys %v", ErrNoSchemaNode, p[:i+1], next.Name, want)
				}
			}
		} else if next.IsList() && i < len(p)-1 {
			return nil, fmt.Errorf("%w: %s: list %s needs keys to descend", ErrNoSchemaNode, p[:i+1], next.Name)
		}
		cur = next
	}
	return cur, nil
}
