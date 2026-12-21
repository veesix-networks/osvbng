// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build e2econf

package vpp

// The option a later release adds: the log level VPP's own logging
// starts at (src/vlib/log.c, the "logging" section's
// default-log-level), which changes nothing a subscriber sees.
func init() { laterStartupConf = "logging { default-log-level info }\n" }
