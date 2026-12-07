// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package radius

import (
	"context"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"layeh.com/radius"

	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

type clearer struct {
	got     []string
	dropped string
	err     error
}

func (c *clearer) ClearAccounting(id string) (string, error) {
	c.got = append(c.got, id)
	return c.dropped, c.err
}

// OS-32 (ADR 0033 point 5, ADR 0044 point 8): Drop takes every queued
// record of the session out of the provider's queue (a Start, an
// interim and a Stop alike) and leaves another session's; the handler
// passes the entry's id to the core and maps its answers onto the
// RPC's codes.
func TestClearAccountingDropsTheQueue(t *testing.T) {
	srv := newFakeServer(t, "testing123", answer(radius.CodeAccountingResponse))
	pr, _, _ := newProvider(t, acctJSON("LOCAL", srv))
	sc := acctContext()
	other := acctContext()
	other.AccountingSessionId = "sess-other"
	pr.mu.Lock()
	for _, kind := range []pipeline.AckKind{pipeline.AckStart, pipeline.AckInterim, pipeline.AckStop} {
		pr.queue[queueKey(kind, sc.GetAccountingSessionId())] = &pending{kind: kind, sc: sc}
	}
	pr.queue[queueKey(pipeline.AckStop, other.GetAccountingSessionId())] = &pending{kind: pipeline.AckStop, sc: other}
	pr.mu.Unlock()
	pr.Drop(sc.GetAccountingSessionId())
	pr.mu.Lock()
	n := len(pr.queue)
	_, kept := pr.queue[queueKey(pipeline.AckStop, other.GetAccountingSessionId())]
	pr.mu.Unlock()
	if n != 1 || !kept {
		t.Fatalf("%d records left, other kept %v", n, kept)
	}

	c := &clearer{dropped: "STOP"}
	h := ClearAccountingAction(c)
	if h.Action().String() != "/subscriber-management/subscribers/subscriber/state/accounting/clear" {
		t.Fatalf("path %s", h.Action())
	}
	call := config.ActionCall{Path: config.MustParsePath("/subscriber-management/subscribers/subscriber[id=s1]/state/accounting/clear")}
	out, err := h.Invoke(context.Background(), call)
	if err != nil || out["dropped"] != "STOP" || c.got[0] != "s1" {
		t.Fatalf("%v %v %v", out, err, c.got)
	}
	for err, want := range map[error]codes.Code{pipeline.ErrNothingPending: codes.FailedPrecondition, pipeline.ErrNoEntry: codes.NotFound} {
		c.err = err
		if _, got := h.Invoke(context.Background(), call); status.Code(got) != want {
			t.Fatalf("%v: %v", err, got)
		}
	}
}
