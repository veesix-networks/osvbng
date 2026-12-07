// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package journal

import (
	"testing"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
)

// ADR 0062: the nat pool and mapping records are kinds of their own and
// replay with the rest. tests/36 found a pool that never reached a UP
// because the kind table did not name their bodies.
func TestNatRecordsRoundTrip(t *testing.T) {
	j, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	mustAppend(t, j, &journalv1.Record{Kind: journalv1.Kind_KIND_NAT_POOL, Key: "cgn-1",
		Body: &journalv1.Record_NatPool{NatPool: &journalv1.NatPoolRecord{Name: "cgn-1", PortKey: 7}}})
	mustAppend(t, j, &journalv1.Record{Kind: journalv1.Kind_KIND_NAT_MAPPING, Key: "sess-1",
		Body: &journalv1.Record_NatMapping{NatMapping: &journalv1.NatMappingRecord{Pool: "cgn-1", InsideAddress: "10.1.1.11"}}})
	if got := replay(t, j, journalv1.Kind_KIND_NAT_POOL); len(got) != 1 || got[0].GetNatPool().GetPortKey() != 7 {
		t.Fatalf("pool records %v", got)
	}
	if got := replay(t, j, journalv1.Kind_KIND_NAT_MAPPING); len(got) != 1 || got[0].GetNatMapping().GetPool() != "cgn-1" {
		t.Fatalf("mapping records %v", got)
	}
}
