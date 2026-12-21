// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build requestprobe

package pppoe

import (
	"fmt"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// The probe reads the PADR's tags (rfc2516 5.3) with the frontend's own
// parser and logs their types. See pipeline.RequestProbes.
func init() {
	pipeline.RequestProbes["PPPOE"] = func(sc *journalv1.SessionContext) []any {
		tags, err := parseTags(sc.GetPppoe().GetDiscoveryTags())
		if err != nil {
			return []any{"protocol", "PPPOE", "pppoe_err", err.Error()}
		}
		types := make([]string, len(tags))
		for i, t := range tags {
			types[i] = fmt.Sprintf("0x%04x", t.Type)
		}
		return []any{"protocol", "PPPOE", "pppoe_tags", fmt.Sprint(types)}
	}
}
