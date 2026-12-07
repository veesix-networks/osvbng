// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"testing"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// live is the journal's live records of one kind by key.
func (l *lab) live(t *testing.T, kind journalv1.Kind) map[string]*journalv1.Record {
	t.Helper()
	out := map[string]*journalv1.Record{}
	if err := l.j.Replay(kind, func(rec *journalv1.Record) error {
		if rec.GetDeleted() {
			delete(out, rec.GetKey())
		} else {
			out[rec.GetKey()] = rec
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// sessionContext is the key's installed session context from the
// journal.
func (l *lab) sessionContext(t *testing.T, key string) *journalv1.SessionContext {
	t.Helper()
	rec := l.live(t, journalv1.Kind_KIND_SESSION_CONTEXT)[pipeline.SessionID(key)]
	if rec == nil {
		t.Fatalf("no session context for %s", key)
	}
	return rec.GetSessionContext()
}

// commitDelete removes one path from the running tree.
func commitDelete(t *testing.T, ds *config.Datastore, path string) error {
	t.Helper()
	_, err := ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.Delete(config.MustParsePath(path))
	})
	return err
}
