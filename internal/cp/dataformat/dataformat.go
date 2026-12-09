// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package dataformat stamps the CP's data directory with the format
// of what is in it (ADR 0098 point 7). The journal and the
// configuration store carried no version, so nothing could stop an
// older CP from starting on data a newer one wrote, which is exactly
// what a rollback of the packages does. The stamp is one integer in a
// file: a CP refuses a higher one than it knows, `osvbng update`
// refuses to roll back to a release whose format is lower than the
// stamp, and release.yml puts Current in the bundle's manifest.
package dataformat

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Current is the format this CP reads and writes. Raise it in the
// change that alters what the journal or the configuration store
// keeps on disk, with the conversion from the format before it and
// the update hook that converts back.
const Current = 1

// File is the stamp's name in the data directory.
const File = "FORMAT"

// Check stamps a data directory that has no stamp (a new one, or one
// written before stamps existed, which is format 1) and refuses one
// whose stamp this CP does not know.
func Check(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	path := filepath.Join(dir, File)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return os.WriteFile(path, []byte(strconv.Itoa(Current)+"\n"), 0o644)
	}
	if err != nil {
		return err
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(data)))
	switch {
	case err != nil || n < 1:
		return fmt.Errorf("%s holds %q, not a data format", path, strings.TrimSpace(string(data)))
	case n > Current:
		return fmt.Errorf("the data in %s is format %d, written by a later osvbng; this one reads format %d", dir, n, Current)
	case n < Current: // covskip: no format precedes 1; the first conversion goes here
		return fmt.Errorf("the data in %s is format %d and no conversion to format %d exists", dir, n, Current)
	}
	return nil
}
