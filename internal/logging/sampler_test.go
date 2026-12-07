// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package logging

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func sampled(t *testing.T, level slog.Level) (*Sampler, *bytes.Buffer, *time.Time) {
	t.Helper()
	var buf bytes.Buffer
	s := NewSampler(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: level})))
	now := time.Unix(1000, 0)
	s.now = func() time.Time { return now }
	return s, &buf, &now
}

func lines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if l == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	return out
}

// Rule 4: a storm of one message is one line per interval at info,
// carrying the count it stood for; another message is its own key.
func TestSamplerOneLinePerMessagePerInterval(t *testing.T) {
	s, buf, now := sampled(t, slog.LevelInfo)
	for i := 0; i < 1000; i++ {
		s.Warn("admission refused", "reason", "radius timeout")
	}
	s.Error("inject failed")
	*now = now.Add(SampleInterval)
	s.Warn("admission refused", "reason", "radius timeout")
	got := lines(t, buf)
	if len(got) != 3 {
		t.Fatalf("%d lines: %v", len(got), got)
	}
	if got[0]["msg"] != "admission refused" || got[0]["level"] != "WARN" || got[0]["suppressed"] != nil {
		t.Fatalf("first %v", got[0])
	}
	if got[1]["msg"] != "inject failed" || got[1]["level"] != "ERROR" {
		t.Fatalf("second %v", got[1])
	}
	if got[2]["suppressed"] != float64(999) || got[2]["reason"] != "radius timeout" {
		t.Fatalf("third %v", got[2])
	}
}

// What the interval holds back is logged at debug, so a lab running
// debug counts every event.
func TestSamplerSuppressedAtDebug(t *testing.T) {
	s, buf, _ := sampled(t, slog.LevelDebug)
	for i := 0; i < 3; i++ {
		s.Warn("admission refused")
	}
	got := lines(t, buf)
	if len(got) != 3 || got[0]["level"] != "WARN" || got[1]["level"] != "DEBUG" || got[2]["level"] != "DEBUG" {
		t.Fatalf("%v", got)
	}
}

// Disabled debug costs no allocation for a suppressed event.
func TestSamplerSuppressedAllocatesNothingAtInfo(t *testing.T) {
	s, _, _ := sampled(t, slog.LevelInfo)
	s.Warn("admission refused")
	if n := testing.AllocsPerRun(100, func() { s.Warn("admission refused") }); n != 0 {
		t.Fatalf("%v allocations per suppressed event", n)
	}
}
