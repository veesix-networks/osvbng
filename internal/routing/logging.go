// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package routing

import (
	"log/slog"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// Logged traces every entity the routing stack is handed, as
// dataplane.Logged does for the dataplane: one "apply" and "delete"
// line shape whichever side of the UP an entity lands on, so the
// compose rig and the lab suites read the routing entities the way
// they read the rest (the rig's check lost sight of the BGP neighbor
// when the routing class moved off the dataplane at step 8 part 2).
func Logged(log *slog.Logger, d Driver) Driver {
	return &logged{log: log, Driver: d}
}

type logged struct {
	log *slog.Logger
	Driver
}

func (l *logged) ApplyEntity(typeName, id string, e *upv1.Entity) error {
	l.log.Info("apply", "type", typeName, "id", id)
	return l.Driver.ApplyEntity(typeName, id, e)
}

func (l *logged) DeleteEntity(typeName, id string) error {
	l.log.Info("delete", "type", typeName, "id", id)
	return l.Driver.DeleteEntity(typeName, id)
}
