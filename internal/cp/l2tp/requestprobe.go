// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build requestprobe

package l2tp

import (
	"fmt"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The probe reads an LNS call's ICRQ and ICCN AVPs (rfc2661 6.6, 6.8)
// with the codec's own reader and logs their types. See
// pipeline.RequestProbes.
func init() {
	pipeline.RequestProbes[accessProtocol] = func(sc *journalv1.SessionContext) []any {
		var types []int
		for rest := sc.GetL2Tp().GetCallAvps(); len(rest) > 0; {
			a, _, next, ok := nextAVP(rest)
			if !ok {
				break
			}
			types = append(types, int(a.typ))
			rest = next
		}
		return []any{"protocol", accessProtocol, "l2tp_avps", fmt.Sprint(types)}
	}
}
