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
//
// The formats:
//
//  1. v1.0.0's.
//  2. An L2TP tunnel's queued messages and its calls in their exchange
//     are journal records of their own (ADR 0103). A format 1 journal
//     is read as it is: the l2tp restore writes a tunnel record of
//     before in the new shape when it meets one, so the way forward
//     is no step here, only the stamp. The way back is
//     l2tp.ToFormat1, which the CP runs for `-convert-data-to 1`.
const Current = 2

// File is the stamp's name in the data directory.
const File = "FORMAT"

// Check stamps a data directory that has no stamp (a new one, or one
// written before stamps existed, which is format 1), moves the stamp
// of an earlier format this CP reads as it is to Current, and refuses
// one whose stamp this CP does not know.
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
	case n < Current:
		// Every earlier format is read as it is (the list above), and
		// from here on this CP writes its own.
		return os.WriteFile(path, []byte(strconv.Itoa(Current)+"\n"), 0o644)
	}
	return nil
}

// Back takes the data in dir to an earlier format, one format at a
// time: step converts the data from the format it is handed to the
// one below, and the stamp follows each step. It is run on the data
// of a stopped CP, by the release that wrote it, before the packages
// of an older release go back (ADR 0098 point 7). Data with no stamp
// was never opened by a CP that stamps and has nothing to convert.
func Back(dir string, to int, step func(from int) error) error {
	if to < 1 || to > Current {
		return fmt.Errorf("data format %d: this osvbng converts to formats 1 to %d", to, Current)
	}
	path := filepath.Join(dir, File)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || n < 1 || n > Current {
		return fmt.Errorf("%s holds %q, not a data format this osvbng converts", path, strings.TrimSpace(string(data)))
	}
	for ; n > to; n-- {
		if err := step(n); err != nil {
			return fmt.Errorf("data format %d to %d: %w", n, n-1, err)
		}
		if err := os.WriteFile(path, []byte(strconv.Itoa(n-1)+"\n"), 0o644); err != nil {
			return err
		}
	}
	return nil
}
