// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build e2elater

package system

import (
	_ "embed"
	"fmt"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

//go:embed yang/osvbng-e2e-later.yang
var e2eLaterYANG string

// RefusedByLater is the system description the later release's rule
// refuses and the first release takes: the configuration
// tests/56-host-packages plans the later release over (#1072).
const RefusedByLater = "refused-by-later"

func init() {
	LaterModules = append(LaterModules, config.Module{Name: "osvbng-e2e-later", YANG: e2eLaterYANG})
	LaterVerifiers = map[string]config.Verifier{"e2e-later-description": func(t *config.Tree) error {
		if n, _ := t.Get(config.MustParsePath("/system/config/description")); n != nil && n.Lexical() == RefusedByLater {
			return fmt.Errorf("system description %s is refused by this release: set another", RefusedByLater)
		}
		return nil
	}}
}
