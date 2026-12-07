// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package replica

import (
	"encoding/json"
	"fmt"

	"github.com/veesix-networks/osvbng/internal/journal"
)

// TermMetaKey holds the terms this journal was written under (ADR
// 0055 point 4; research/cp-takeover.md Option 11): one entry per
// acquisition, the Lease's transitions count and the generation the
// term began at, the last generation allocated before it. It is
// written before the leader appends anything and ships like every
// metadata, in its place, so a follower's last entry is the term its
// tail was written under: a leader that holds the list can tell a
// tail written under a term it led from a deposed leader's window
// writes, which exist on no other replica and are repaired only by a
// snapshot (CPT-10). The term rides here rather than on every record
// because the metadata precedes the term's first record in the stream.
const TermMetaKey = "ship_term"

// maxTerms bounds the list: a tail older than the last 64 acquisitions
// is below any live leader's floor long before the list matters.
const maxTerms = 64

// Term is one entry of the list.
type Term struct {
	Term  int32  `json:"term"`
	Start uint64 `json:"start"`
}

// Terms reads the list, empty for a journal no leader with a Lease
// has written.
func Terms(j *journal.Journal) ([]Term, error) {
	raw, ok, err := j.GetMeta(TermMetaKey)
	if err != nil || !ok {
		return nil, err
	}
	var terms []Term
	if err := json.Unmarshal(raw, &terms); err != nil {
		return nil, fmt.Errorf("%s: %w", TermMetaKey, err)
	}
	return terms, nil
}

// WriteTerm records an acquisition: the term begins at the last
// generation the journal holds, so a record above it is of this term.
// The same term written twice is one entry.
func WriteTerm(j *journal.Journal, term int32) error {
	if err := j.Sync(); err != nil { // covskip: pebble treats a WAL sync failure as fatal and never returns it
		return err
	}
	terms, err := Terms(j)
	if err != nil {
		return err
	}
	if n := len(terms); n > 0 && terms[n-1].Term == term {
		return nil
	}
	terms = append(terms, Term{Term: term, Start: j.Last()})
	if len(terms) > maxTerms {
		terms = terms[len(terms)-maxTerms:]
	}
	raw, _ := json.Marshal(terms)
	return j.SetMeta(TermMetaKey, raw)
}

// lastTerm is the term a journal's tail was written under, zero for
// none.
func lastTerm(terms []Term) int32 {
	if len(terms) == 0 {
		return 0
	}
	return terms[len(terms)-1].Term
}
