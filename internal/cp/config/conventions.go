// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/openconfig/goyang/pkg/yang"
)

// The modeling conventions of ADR 0030, checked when the product's
// modules load so a module that breaks them never starts (YM-24).
// They are OpenConfig's structural rules (research/yang-modeling.md,
// ledger YM-1 to YM-17) applied to our own modules: a list sits alone
// in a wrapper container; every data-bearing container and list entry
// has a config container and a config false state container, the
// state one re-exporting the config leaves; a list key is a leafref
// to the same-named leaf inside config (inside state for a config
// false list, which has no config container); containers inside
// state hold operational leaves freely; no choice, presence or
// if-feature; enum and identity names upper case; every data node
// described; every module versioned. pyang is not in CI (the minutes
// policy); this is the gate, and it is unit tested per rule.

var upperName = regexp.MustCompile(`^[A-Z0-9][A-Z0-9_.]*$`)

// CheckConventions reports the first breach among the named modules.
func (s *Schema) CheckConventions(modules []string) error {
	for _, name := range modules {
		root := s.entries[name]
		if root == nil { // covskip: Load passes the names it loaded
			return fmt.Errorf("%w: conventions: module %s not loaded", ErrSchema, name)
		}
		if !s.hasVersion(name) {
			return fmt.Errorf("%w: %s: no osvbng:version (YM-17)", ErrSchema, name)
		}
		if err := s.checkHeader(name); err != nil {
			return err
		}
		if err := s.checkIdentities(name); err != nil {
			return err
		}
		for _, top := range sortedEntries(root.Dir) {
			if mandatoryOutsideList(top) {
				return fmt.Errorf("%w: %s: top-level node %s is mandatory (RFC 8407 4.10, YM-2)",
					ErrSchema, name, top.Name)
			}
			if err := s.checkNode(top); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Schema) hasVersion(module string) bool {
	m := s.ms.Modules[module]
	if m == nil { // covskip: Load passes the names it loaded
		return false
	}
	for _, x := range m.Extensions {
		if _, kw, ok := strings.Cut(x.Keyword, ":"); ok && kw == "version" && strings.TrimSpace(x.Argument) != "" {
			return true
		}
	}
	return false
}

var lowerName = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// checkHeader: module and prefix lowercase with hyphens, under the
// v6n namespace, with organization, description and a described
// revision (RFC 8407 4.1, 4.2, 4.8, 4.9; YM-3, YM-4).
func (s *Schema) checkHeader(module string) error {
	m := s.ms.Modules[module]
	if !lowerName.MatchString(m.Name) || m.Prefix == nil || !lowerName.MatchString(m.Prefix.Name) {
		return fmt.Errorf("%w: %s: module name and prefix are lowercase with hyphens (YM-3)", ErrSchema, module)
	}
	if m.Namespace == nil || !strings.HasPrefix(m.Namespace.Name, "urn:v6n:osvbng:") {
		return fmt.Errorf("%w: %s: namespace is urn:v6n:osvbng:<module> (YM-3)", ErrSchema, module)
	}
	if m.Organization == nil || m.Contact == nil || m.Description == nil || len(m.Revision) == 0 {
		return fmt.Errorf("%w: %s: organization, contact, description and a revision are required (YM-4)", ErrSchema, module)
	}
	for _, r := range m.Revision {
		if r.Description == nil || r.Reference == nil {
			return fmt.Errorf("%w: %s: revision %s needs a description and a reference (YM-4)", ErrSchema, module, r.Name)
		}
	}
	return nil
}

func (s *Schema) checkIdentities(module string) error {
	for _, id := range s.ms.Modules[module].Identities() {
		if !upperName.MatchString(id.Name) {
			return fmt.Errorf("%w: %s: identity %s is not UPPER_CASE (YM-13)", ErrSchema, module, id.Name)
		}
	}
	return nil
}

// mandatoryOutsideList: a mandatory leaf or min-elements list under a
// top-level node that is not itself inside a list entry makes the
// empty datastore invalid.
func mandatoryOutsideList(e *yang.Entry) bool {
	if e.Mandatory == yang.TSTrue {
		return true
	}
	if e.IsList() {
		return e.ListAttr != nil && e.ListAttr.MinElements > 0
	}
	for _, c := range e.Dir {
		if mandatoryOutsideList(c) {
			return true
		}
	}
	return false
}

func (s *Schema) checkNode(e *yang.Entry) error {
	if e.Description == "" {
		return fmt.Errorf("%w: %s: no description (RFC 8407 4.14, YM-1)", ErrSchema, e.Path())
	}
	if !e.IsChoice() && !e.IsCase() && !lowerName.MatchString(e.Name) {
		return fmt.Errorf("%w: %s: identifiers are lowercase with hyphens (YM-3)", ErrSchema, e.Path())
	}
	if e.IsChoice() || e.IsCase() {
		return fmt.Errorf("%w: %s: choice is not used, model an explicit type leaf (YM-14)", ErrSchema, e.Path())
	}
	if len(e.Extra["presence"]) > 0 {
		return fmt.Errorf("%w: %s: presence container is not used, model an enabled leaf (YM-14)", ErrSchema, e.Path())
	}
	// if-feature is refused by the loader's walk before pruning could
	// hide the node (schema.go), so it never reaches here.
	if (e.IsLeaf() || e.IsLeafList()) && e.Type != nil && e.Type.Kind == yang.Yenum && e.Type.Enum != nil {
		for _, n := range e.Type.Enum.Names() {
			if !upperName.MatchString(n) {
				return fmt.Errorf("%w: %s: enum %s is not UPPER_CASE (YM-13)", ErrSchema, e.Path(), n)
			}
		}
	}
	switch {
	case e.IsList():
		if err := s.checkList(e); err != nil {
			return err
		}
	case e.IsContainer():
		if err := s.checkContainer(e); err != nil {
			return err
		}
	}
	for _, c := range sortedEntries(e.Dir) {
		if err := s.checkNode(c); err != nil {
			return err
		}
	}
	return nil
}

// isWrapper: a container whose only child is one list (YM-10).
func isWrapper(e *yang.Entry) bool {
	if !e.IsContainer() || len(e.Dir) != 1 {
		return false
	}
	for _, c := range e.Dir {
		return c.IsList()
	}
	return false // covskip: the single child above always returns
}

func (s *Schema) checkList(l *yang.Entry) error {
	p := l.Parent
	if p == nil || !isWrapper(p) {
		return fmt.Errorf("%w: %s: a list sits alone in a wrapper container (YM-10)", ErrSchema, l.Path())
	}
	if gp := p.Parent; gp != nil {
		if _, clash := gp.Dir[l.Name]; clash {
			return fmt.Errorf("%w: %s: list name clashes with a sibling of its wrapper (YM-10)", ErrSchema, l.Path())
		}
	}
	keys := strings.Fields(l.Key)
	// A state-only list (the subscribers tree, OpenConfig's shape for
	// operational lists such as the AFT entries) has a state container
	// and no config one; its key mirrors ../state/<key>.
	holder := "config"
	if !s.configTrue(l) {
		holder = "state"
		if l.Dir["config"] != nil {
			return fmt.Errorf("%w: %s: a config false list has no config container (YM-11)", ErrSchema, l.Path())
		}
	}
	cfg := l.Dir[holder]
	if cfg == nil {
		return fmt.Errorf("%w: %s: list entry without a %s container (YM-11)", ErrSchema, l.Path(), holder)
	}
	for _, k := range keys {
		kl := l.Dir[k]
		if kl == nil || !kl.IsLeaf() || kl.Type == nil || kl.Type.Kind != yang.Yleafref ||
			strings.TrimSpace(kl.Type.Path) != "../"+holder+"/"+k {
			return fmt.Errorf("%w: %s: key %s must be a leafref to ../%s/%s (YM-11)", ErrSchema, l.Path(), k, holder, k)
		}
		if c := cfg.Dir[k]; c == nil || !c.IsLeaf() { // covskip: the key leafref resolved to <holder>/<key> at load, so it exists and is a leaf
			return fmt.Errorf("%w: %s: %s has no leaf %s for the key (YM-11)", ErrSchema, l.Path(), holder, k)
		}
	}
	isKeyLeaf := func(name string) bool {
		for _, k := range keys {
			if k == name {
				return true
			}
		}
		return false
	}
	for name, c := range l.Dir {
		if isKeyLeaf(name) || name == "config" || name == "state" || c.IsChoice() || c.IsCase() {
			continue
		}
		if !c.IsContainer() {
			return fmt.Errorf("%w: %s: %s must live inside config or state (YM-11)", ErrSchema, l.Path(), name)
		}
	}
	return s.checkConfigState(l)
}

// underState: the container sits inside a state container, where
// OpenConfig groups operational leaves freely (a counters container,
// a protocol's own block of session state).
func underState(e *yang.Entry) bool {
	for p := e.Parent; p != nil; p = p.Parent {
		if p.Name == "state" && p.IsContainer() {
			return true
		}
	}
	return false
}

func (s *Schema) checkContainer(c *yang.Entry) error {
	if c.Name == "config" || c.Name == "state" || isWrapper(c) {
		return s.checkConfigStateContainer(c)
	}
	if underState(c) {
		return nil
	}
	for name, k := range c.Dir {
		// Lists report their own wrapping rule, choice and case their
		// own ban, when the walk reaches them.
		if name == "config" || name == "state" || k.IsList() || k.IsChoice() || k.IsCase() {
			continue
		}
		if !k.IsContainer() {
			return fmt.Errorf("%w: %s: %s must live inside config or state (YM-11)", ErrSchema, c.Path(), name)
		}
	}
	return s.checkConfigState(c)
}

// checkConfigStateContainer: config holds config true leaves only,
// state is config false and holds leaves and counters containers.
func (s *Schema) checkConfigStateContainer(c *yang.Entry) error {
	switch c.Name {
	case "config":
		if !s.configTrue(c) {
			return fmt.Errorf("%w: %s: config container is config false (YM-11)", ErrSchema, c.Path())
		}
		for _, k := range c.Dir {
			if !k.IsLeaf() && !k.IsLeafList() {
				return fmt.Errorf("%w: %s: config holds leaves only (YM-11)", ErrSchema, c.Path())
			}
		}
	case "state":
		if s.configTrue(c) {
			return fmt.Errorf("%w: %s: state container must be config false (YM-11)", ErrSchema, c.Path())
		}
	}
	return nil
}

// checkConfigState: a node that has config has state too, and state
// re-exports every config leaf (YM-11); a node with neither holds
// containers only, which the callers already enforced.
func (s *Schema) checkConfigState(e *yang.Entry) error {
	cfg, st := e.Dir["config"], e.Dir["state"]
	if cfg == nil && (st == nil || !s.configTrue(e)) {
		return nil
	}
	if cfg == nil || st == nil {
		return fmt.Errorf("%w: %s: config and state come together (YM-11)", ErrSchema, e.Path())
	}
	for name, leaf := range cfg.Dir {
		sl := st.Dir[name]
		if sl == nil || sl.Kind != leaf.Kind {
			return fmt.Errorf("%w: %s: state does not re-export config leaf %s (YM-11)", ErrSchema, e.Path(), name)
		}
	}
	return nil
}

func sortedEntries(dir map[string]*yang.Entry) []*yang.Entry {
	names := make([]string, 0, len(dir))
	for n := range dir {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]*yang.Entry, 0, len(names))
	for _, n := range names {
		out = append(out, dir[n])
	}
	return out
}
