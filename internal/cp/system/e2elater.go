// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build e2elater

package system

import (
	_ "embed"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

//go:embed yang/osvbng-e2e-later.yang
var e2eLaterYANG string

func init() {
	LaterModules = append(LaterModules, config.Module{Name: "osvbng-e2e-later", YANG: e2eLaterYANG})
}
