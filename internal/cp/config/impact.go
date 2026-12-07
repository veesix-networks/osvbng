// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"fmt"
	"sort"
	"strings"
)

// Impact is what realizing one change costs the dataplane (ADR 0022,
// CFG-45). Every reconciler-owning component classifies the changes
// in its subtree; anything unclassified is hitless.
type Impact int

const (
	// Hitless: applied in place, forwarding never pauses.
	Hitless Impact = iota
	// EntityDisruptive: the named entities drop and re-establish.
	EntityDisruptive
	// DataplaneRestart: a startup knob; takes effect only with a new
	// dataplane process, so the commit stages it (CFG-45).
	DataplaneRestart
)

func (i Impact) String() string {
	switch i {
	case Hitless:
		return "hitless"
	case EntityDisruptive:
		return "entity-disruptive"
	case DataplaneRestart:
		return "dataplane-restart"
	}
	return "?"
}

// ParseImpact reads the wire form used in acknowledgements.
func ParseImpact(s string) (Impact, bool) {
	switch s {
	case "hitless":
		return Hitless, true
	case "entity-disruptive":
		return EntityDisruptive, true
	case "dataplane-restart":
		return DataplaneRestart, true
	}
	return 0, false
}

// Classifier reports the impact of one change and what it affects
// (an entity name the operator recognizes). A classifier that does
// not own the change's subtree returns Hitless with an empty entity
// and no opinion; the highest answer wins.
type Classifier func(c Change) (Impact, string)

// Assessment is one change with its impact, as shown in Diff and in
// an ErrImpact.
type Assessment struct {
	Change Change
	Impact Impact
	Entity string
}

// ErrImpact is a commit refused because it carries disruptive changes
// the principal did not acknowledge. It lists what would drop so the
// operator decides with the facts (ADR 0022).
type ErrImpact struct {
	Unacknowledged []Assessment
}

func (e *ErrImpact) Error() string {
	classes := map[Impact]bool{}
	var parts []string
	for _, a := range e.Unacknowledged {
		classes[a.Impact] = true
		parts = append(parts, fmt.Sprintf("%s (%s: %s)", a.Change.Path, a.Impact, a.Entity))
	}
	names := make([]string, 0, len(classes))
	for c := range classes {
		names = append(names, c.String())
	}
	sort.Strings(names)
	return fmt.Sprintf("commit carries %s changes not acknowledged: %s",
		strings.Join(names, " and "), strings.Join(parts, ", "))
}

func assess(changes []Change, classifiers []Classifier) []Assessment {
	out := make([]Assessment, 0, len(changes))
	for _, c := range changes {
		a := Assessment{Change: c, Impact: Hitless}
		for _, cl := range classifiers {
			if impact, entity := cl(c); impact > a.Impact {
				a.Impact, a.Entity = impact, entity
			}
		}
		out = append(out, a)
	}
	return out
}
