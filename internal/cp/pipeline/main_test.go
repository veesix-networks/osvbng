// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"log/slog"
	"os"
	"testing"
)

// TestMain runs the package's tests with slog's default logger at
// debug, so the per-event lines behind their Enabled gates run under
// test (design/cp-performance-and-logging.md logging rule 3).
func TestMain(m *testing.M) {
	slog.SetLogLoggerLevel(slog.LevelDebug)
	os.Exit(m.Run())
}
