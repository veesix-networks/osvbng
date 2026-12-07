// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package profiling

import (
	"io"
	"net/http"
	"runtime"
	"strings"
	"testing"
)

func TestServeEnablesBlockAndMutexProfiles(t *testing.T) {
	s, err := Serve("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := runtime.SetMutexProfileFraction(-1); got != mutexProfileFraction {
		t.Fatalf("mutex fraction %d, want %d", got, mutexProfileFraction)
	}
	// The text form's header names each profile and, for the mutex
	// profile, the fraction in force.
	for p, want := range map[string]string{"block": "--- contention:", "mutex": "sampling period=10"} {
		resp, err := http.Get("http://" + s.addr + "/debug/pprof/" + p + "?debug=1")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), want) {
			t.Fatalf("%s profile: status %d body %.80q", p, resp.StatusCode, body)
		}
	}
}

func TestServeRefusesAnAddressInUse(t *testing.T) {
	s, err := Serve("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := Serve(s.addr); err == nil {
		t.Fatal("second listener on the same address bound")
	}
}
