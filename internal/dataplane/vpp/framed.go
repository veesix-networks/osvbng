// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"fmt"
	"net/netip"
	"sort"
	"strings"

	"github.com/veesix-networks/osvbng/internal/dataplane/vpp/binapi/ip_types"
)

// framedRoutesText is the entity's framed routes (RADIUS Framed-Route
// and Framed-IPv6-Route, rfc2865 5.22, rfc3162 2.5; TR-459 R-15) as
// the session records hold them: each prefix masked, the set sorted and
// space-joined, so two records with the same set compare equal whatever
// order the Accept gave them and a re-assert programs nothing. The
// plugins route each to the session's DPO and admit its sources by
// lookup (osvbng-vpp bng_ipoe 1.4, bng_pppoe 1.5); a plugin without the
// capability is refused by name, as the MSS clamp is, since the CP has
// no gate for it and the EntityStatus is what shows it (ADR 0038 point
// 4 puts the cover rule in the CP; the driver installs what it is
// given). An unparsable prefix is the CP's error and refused too.
func framedRoutesText(list []string, supported bool, plugin string) (string, error) {
	if len(list) == 0 {
		return "", nil
	}
	if !supported {
		return "", fmt.Errorf("framed routes on a %s that cannot hold them (no framed_routes capability)", plugin)
	}
	out := make([]string, 0, len(list))
	for _, r := range list {
		p, err := netip.ParsePrefix(r)
		if err != nil {
			return "", fmt.Errorf("framed route %q: %w", r, err)
		}
		out = append(out, p.Masked().String())
	}
	sort.Strings(out)
	return strings.Join(out, " "), nil
}

// framedRoutesArg is the record's text as the add message carries it.
func framedRoutesArg(text string) ([]ip_types.Prefix, error) {
	if text == "" {
		return nil, nil
	}
	var out []ip_types.Prefix
	for _, r := range strings.Fields(text) {
		p, err := ip_types.ParsePrefix(r)
		if err != nil {
			return nil, fmt.Errorf("framed route %q: %w", r, err)
		}
		out = append(out, p)
	}
	return out, nil
}

// framedRoutesOf is the dump's list as the record holds it, in the
// record's canonical order.
func framedRoutesOf(list []ip_types.Prefix) string {
	if len(list) == 0 {
		return ""
	}
	out := make([]string, 0, len(list))
	for _, p := range list {
		out = append(out, p.String())
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}
