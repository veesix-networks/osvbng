// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	_ "embed"
)

//go:embed yang/osvbng-extensions.yang
var extensionsYANG string

//go:embed yang/osvbng-types.yang
var typesYANG string

// ExtensionsModule is the name of the module that declares osvbng's
// extension statements; Schema.Ext looks extensions up under it.
const ExtensionsModule = "osvbng-extensions"

// BaseModules are the two modules every schema starts from: the
// extension declarations and the shared types. Components append
// their own modules to this list when registering.
func BaseModules() []Module {
	// Both define no data node: the library lists them as import-only
	// (rfc7950 5.6.5).
	return []Module{
		{Name: ExtensionsModule, YANG: extensionsYANG, ImportOnly: true},
		{Name: "osvbng-types", YANG: typesYANG, ImportOnly: true},
	}
}
