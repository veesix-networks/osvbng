// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package journal

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/vfs"
	"github.com/cockroachdb/pebble/vfs/errorfs"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
)

// failing is a filesystem that works until armed, then fails every
// operation of the given kinds: a disk going bad under a running CP.
type failing struct {
	armed atomic.Bool
	ops   map[errorfs.Op]bool
}

func (f *failing) MaybeError(op errorfs.Op, _ string) error {
	if f.armed.Load() && f.ops[op] {
		return errorfs.ErrInjected
	}
	return nil
}

func openFailing(t *testing.T, ops ...errorfs.Op) (*Journal, *failing) {
	t.Helper()
	f := &failing{ops: map[errorfs.Op]bool{}}
	for _, op := range ops {
		f.ops[op] = true
	}
	j, err := open(t.TempDir(), errorfs.Wrap(vfs.NewMem(), f))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	return j, f
}

func TestOpenRefusesAPathItCannotUse(t *testing.T) {
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Open(file)
	if err == nil || !strings.HasPrefix(err.Error(), "open journal:") {
		t.Fatalf("err = %v", err)
	}
}

func TestReplayStopsAtTheCallbacksError(t *testing.T) {
	j := openT(t, t.TempDir())
	for i := 0; i < 3; i++ {
		mustAppend(t, j, lease("k", "a"))
	}
	stop := errors.New("enough")
	seen := 0
	err := j.Replay(journalv1.Kind_KIND_LEASE, func(rec *journalv1.Record) error {
		seen++
		if rec.GetGeneration() == 2 {
			return stop
		}
		return nil
	})
	if !errors.Is(err, stop) || seen != 2 {
		t.Fatalf("replay: err %v after %d records", err, seen)
	}
}

func TestGetMetaReportsAReadFailure(t *testing.T) {
	j, f := openFailing(t, errorfs.OpFileRead, errorfs.OpFileReadAt)
	if err := j.SetMeta("epoch", []byte{1}); err != nil {
		t.Fatal(err)
	}
	// Flushed to an sstable so the read goes to the disk, not the
	// memtable.
	if err := j.db.Flush(); err != nil {
		t.Fatal(err)
	}
	f.armed.Store(true)
	if _, _, err := j.GetMeta("epoch"); !errors.Is(err, errorfs.ErrInjected) {
		t.Fatalf("get on a failing disk: %v", err)
	}
}

// syncedBuffer is a logger sink the background compaction writes to
// while the test polls it.
type syncedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// A compaction that cannot read the log reports it: directly when
// called, through the logger when the threshold ran it.
func TestCompactionReportsAReadFailure(t *testing.T) {
	j, f := openFailing(t, errorfs.OpFileRead, errorfs.OpFileReadAt)
	logs := &syncedBuffer{}
	j.Logger = slog.New(slog.NewTextHandler(logs, nil))
	j.CompactAfter = 2
	mustAppend(t, j, lease("k", "a"))
	if err := j.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := j.db.Flush(); err != nil {
		t.Fatal(err)
	}
	f.armed.Store(true)
	if err := j.Compact(); !errors.Is(err, errorfs.ErrInjected) {
		t.Fatalf("compact on a failing disk: %v", err)
	}
	mustAppend(t, j, lease("k", "a"))
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logs.String(), "journal compaction failed") {
		if time.Now().After(deadline) {
			t.Fatalf("the threshold compaction's failure was not logged: %q", logs.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}
