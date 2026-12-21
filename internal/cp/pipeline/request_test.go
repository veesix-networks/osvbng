// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"bytes"
	"testing"
)

// ADR 0128: a session keeps its own copy of the request, its first
// RequestCap bytes, and says when it cut one short.
func TestAKeptRequestIsACopyWithinTheCap(t *testing.T) {
	in := []byte{1, 2, 3}
	kept, cut := KeptRequest(in)
	in[0] = 9
	if !bytes.Equal(kept, []byte{1, 2, 3}) || cut {
		t.Fatalf("kept %x, cut %v", kept, cut)
	}
	long := bytes.Repeat([]byte{7}, RequestCap+1)
	if kept, cut := KeptRequest(long); len(kept) != RequestCap || !cut {
		t.Fatalf("kept %d bytes, cut %v", len(kept), cut)
	}
	if kept, cut := KeptRequest(long[:RequestCap]); len(kept) != RequestCap || cut {
		t.Fatalf("at the cap: kept %d bytes, cut %v", len(kept), cut)
	}
	if kept, cut := KeptRequest(nil); kept != nil || cut {
		t.Fatalf("nothing: kept %x, cut %v", kept, cut)
	}
}
