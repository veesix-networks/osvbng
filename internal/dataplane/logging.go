// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package dataplane

import (
	"context"
	"log/slog"

	cpriv1 "github.com/veesix-networks/osvbng/gen/cpri/v1"
	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// Logged traces every reconciliation decision and every injected frame
// of a driver, whichever dataplane is underneath; it knows nothing
// about any of them. The lab suites and the compose rig read the
// "apply", "delete" and "inject" lines.
func Logged(log *slog.Logger, d Driver) Driver {
	return &logged{log: log, Driver: d}
}

type logged struct {
	log *slog.Logger
	Driver
}

// debug gates every trace: the lines are per entity and per frame, so
// at debug only, and a disabled level builds no attributes
// (design/cp-performance-and-logging.md logging rule 3).
func (l *logged) debug() bool { return l.log.Enabled(context.Background(), slog.LevelDebug) }

func (l *logged) ApplyEntity(typeName, id string, e *upv1.Entity) error {
	if l.debug() {
		l.log.Debug("apply", "type", typeName, "id", id)
	}
	return l.Driver.ApplyEntity(typeName, id, e)
}

func (l *logged) DeleteEntity(typeName, id string) error {
	if l.debug() {
		l.log.Debug("delete", "type", typeName, "id", id)
	}
	return l.Driver.DeleteEntity(typeName, id)
}

func (l *logged) Inject(f *cpriv1.CpFrame) error {
	if !l.debug() {
		return l.Driver.Inject(f)
	}
	if ni, ok := f.GetTarget().(*cpriv1.CpFrame_NetworkInstance); ok {
		l.log.Debug("inject", "network_instance", ni.NetworkInstance, "bytes", len(f.GetPayload()))
	} else {
		l.log.Debug("inject", "ac", f.GetCircuit().GetAcId(), "bytes", len(f.GetPayload()))
	}
	return l.Driver.Inject(f)
}
