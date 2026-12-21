// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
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

// ADR 0128 point 5: a build with a probe for a protocol reads each
// restored session of it, and the restore logs what the probe read.
func TestARestoreLogsWhatAProbeReadsOfEachSession(t *testing.T) {
	r := newRig(t)
	sc := r.bound(t, 1, "alice", AuthResult{})
	for _, e := range r.store.entities {
		r.store.has[e.GetIpoeSession().GetId()] = true
	}
	RequestProbes["IPOE"] = func(sc *journalv1.SessionContext) []any { return []any{"user", sc.GetUsername()} }
	t.Cleanup(func() { delete(RequestProbes, "IPOE") })
	r2 := rigOver(t, r.ds, r.j, r.redis.Addr())
	r2.store.has = r.store.has
	var logged bytes.Buffer
	r2.p.log = slog.New(slog.NewTextHandler(&logged, nil))
	if _, _, err := r2.p.Restore(); err != nil {
		t.Fatal(err)
	}
	if want := `msg="request probe" key=` + sc.GetSubscriberKey() + " user=alice"; !strings.Contains(logged.String(), want) {
		t.Fatalf("the log has no %q:\n%s", want, logged.String())
	}
}
