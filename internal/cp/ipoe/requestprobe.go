// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build requestprobe

package ipoe

import (
	"fmt"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv4"
	"github.com/veesix-networks/osvbng/internal/cp/dhcpv6"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The probe reads what no release has kept as evidence: the codes of
// the DHCPREQUEST's options (rfc2131 4.1), and the Option Request
// option of the client's DHCPv6 message (rfc8415 21.7). See
// pipeline.RequestProbes.
func init() {
	pipeline.RequestProbes["IPOE"] = func(sc *journalv1.SessionContext) []any {
		out := []any{"protocol", "IPOE"}
		if req := sc.GetDhcpv4().GetRequest(); len(req) > 0 {
			out = append(out, "dhcpv4_options", fmt.Sprint(dhcpv4Codes(req)))
		}
		if req := sc.GetDhcpv6().GetRequest(); len(req) > 0 {
			if m, err := dhcpv6.ParseMessage(req); err == nil {
				out = append(out, "dhcpv6_oro", fmt.Sprint(m.ORO))
			} else {
				out = append(out, "dhcpv6_err", err.Error())
			}
		}
		return out
	}
}

// dhcpv4Codes is the codes of an options field in order (rfc2131 4.1,
// rfc2132 2: a code, a length and the value; 0 is a pad, 255 the end).
func dhcpv4Codes(opts []byte) []int {
	var codes []int
	for len(opts) >= 2 && opts[0] != dhcpv4.OptEnd {
		if opts[0] == 0 {
			opts = opts[1:]
			continue
		}
		n := int(opts[1])
		if len(opts) < 2+n {
			break
		}
		codes = append(codes, int(opts[0]))
		opts = opts[2+n:]
	}
	return codes
}
