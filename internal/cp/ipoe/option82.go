// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"strconv"

	"github.com/veesix-networks/osvbng/internal/cp/template"
)

// Our own relay agent information (rfc3046 2.1, ADR 0039 point 6): a
// profile's option-82 formats, each sub-option added only when its
// format is set, rendered from portable names only (rule 5, DH4-48).
// v0 rendered a VPP interface name into the circuit id (its D9), so
// the value the upstream recorded changed when the subscriber moved to
// the other member; nothing here can name a member.
//
// The variables, in the aaa username-format's spelling where the two
// overlap: $circuit$ (the circuit id), $port$ (the port's role name,
// DataplanePort.name), $svlan$ and $cvlan$ (the arrival's tags, empty
// when the arrival has none) and $mac-address$ (the client's chaddr).

// formatVariables is what a format may name; the verifier refuses any
// other $...$ at commit, so a typo never renders as literal text on the
// wire.
var formatVariables = map[string]bool{"circuit": true, "port": true, "svlan": true, "cvlan": true, "mac-address": true}

// formatVars is one request's values for the variables.
type formatVars struct {
	circuit, port, mac string
	svlan, cvlan       uint32
}

// verifyFormat checks a format names our variables only, under the
// shared template rule (template.Check): an empty format is "not
// added" and always valid; a lone $ is refused, since a literal dollar
// has no place in an opaque circuit id and accepting it would hide the
// typo it almost certainly is.
func verifyFormat(format string) error {
	return template.Check(format, func(name string) bool { return formatVariables[name] })
}

// renderFormat expands a verified format under the shared separator
// rule (template.Expand, #316): a tag the arrival did not carry renders
// empty rather than as 0, so an untagged circuit's id does not claim a
// VLAN 0, and the separator beside it goes with it, so
// $port$:$svlan$.$cvlan$ is "access0" untagged and "access0:300"
// single-tagged, never "access0:." or "access0:300.". The value stays
// one opaque string per circuit shape for the server's exact match
// (rfc3046 3.1, 3.2).
func renderFormat(format string, v formatVars) string {
	tag := func(n uint32) string {
		if n == 0 {
			return ""
		}
		return strconv.FormatUint(uint64(n), 10)
	}
	return template.Expand(format, func(name string) string {
		switch name {
		case "circuit":
			return v.circuit
		case "port":
			return v.port
		case "svlan":
			return tag(v.svlan)
		case "cvlan":
			return tag(v.cvlan)
		case "mac-address":
			return v.mac
		}
		return "" // covskip: verifyFormat admits formatVariables only
	})
}
