// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package httpaaa

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// waitConverged waits for every driver to apply the running
// generation, which the re-exported entries come from.
func waitConverged(t *testing.T, comp *config.Component) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); !comp.Converged(); {
		if time.Now().After(deadline) {
			t.Fatal("the config component did not converge")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// OS-38 (ADR 0044 point 7; design/http-aaa.md "The state"): the
// endpoint's counters and dead-since under its entry, the policy's
// refused for an HTTP policy alone, the drops list by reason, read
// through the assembly; an endpoint never sent to has no counters and
// the sensitive leaves re-export as every config leaf does (the
// redaction is gNMI's, TestSensitiveLeavesAreRedacted).
func TestEndpointCountersAndDeadSince(t *testing.T) {
	srv := newFakeServer(t, func(w http.ResponseWriter, _ received) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"version": 1, "accept": true, "ipv4_netmask": "255.255.255.0", "extra": 1}`))
	})
	comp := startComponent(t)
	js := strings.Replace(labJSON("HTTP", `"authentication-endpoint": "e1"`, endpointJSON("e1", srv, ""), endpointJSON("e2", srv, "")),
		`"policies": {"policy": [`, `"policies": {"policy": [{"config": {"name": "local", "authentication-provider": "LOCAL", "username-format": "$remote-id$"}}, `, 1)
	if err := commit(t, comp.Datastore(), js); err != nil {
		t.Fatal(err)
	}
	pr := NewProvider(slog.Default(), comp.Datastore(), newAcks())
	pr.unit = 20 * time.Millisecond
	if err := comp.AddProviders(pr.StateProvider()); err != nil {
		t.Fatal(err)
	}
	waitConverged(t, comp)
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatal(err)
	}
	srv.setHandler(func(w http.ResponseWriter, _ received) { w.WriteHeader(http.StatusInternalServerError) })
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err == nil {
		t.Fatal("500 accepted")
	}
	read := func() func(p string) string {
		tree, err := comp.State(context.Background(), nil, []config.Path{aaaRoot})
		if err != nil {
			t.Fatal(err)
		}
		return func(p string) string {
			n, err := tree.Get(config.MustParsePath(p))
			if err != nil {
				return "<absent>"
			}
			return n.Lexical()
		}
	}
	e1 := "/subscriber-management/aaa/http/endpoints/endpoint[name=e1]/state/"
	leaf := read()
	for p, want := range map[string]string{
		e1 + "counters/authenticate-requests": "2", e1 + "counters/accepts": "1", e1 + "counters/failures": "1", e1 + "counters/rejects": "<absent>",
		e1 + "url": srv.url(), e1 + "token": "tok3n",
		"/subscriber-management/aaa/http/endpoints/endpoint[name=e2]/state/counters/authenticate-requests":        "<absent>",
		"/subscriber-management/aaa/http/endpoints/endpoint[name=e2]/state/nas-identifier":                        "cp1",
		"/subscriber-management/aaa/policies/policy[name=p]/http/state/counters/refused":                          "1",
		"/subscriber-management/aaa/policies/policy[name=local]/http/state/counters/refused":                      "<absent>",
		"/subscriber-management/aaa/http/drops/drop[reason=ipv4_netmask without an address ignored]/state/count":  "1",
		"/subscriber-management/aaa/http/drops/drop[reason=ipv4_netmask without an address ignored]/state/reason": "ipv4_netmask without an address ignored",
		"/subscriber-management/aaa/http/drops/drop[reason=unknown reply field ignored]/state/count":              "1",
	} {
		if got := leaf(p); got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
	if got := leaf(e1 + "dead-since"); got == "<absent>" || got == "0" {
		t.Fatalf("dead-since %q after the 500", got)
	}
	srv.setHandler(acceptAll())
	time.Sleep(60 * time.Millisecond)
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatal(err)
	}
	if leaf = read(); leaf(e1+"dead-since") != "<absent>" || leaf(e1+"counters/accepts") != "2" {
		t.Fatalf("after the recovery: dead-since %q, accepts %q", leaf(e1+"dead-since"), leaf(e1+"counters/accepts"))
	}
}

// An endpoint committed after the provider's last refresh is in the
// view before it is in the provider: nothing of it is in use until the
// provider reads the generation, and the assembly skips it.
func TestAnEndpointNotYetReadHasNoState(t *testing.T) {
	srv := newFakeServer(t, acceptAll())
	comp := startComponent(t)
	if err := commit(t, comp.Datastore(), authJSON(srv, "")); err != nil {
		t.Fatal(err)
	}
	pr := NewProvider(slog.Default(), comp.Datastore(), newAcks())
	if err := comp.AddProviders(pr.StateProvider()); err != nil {
		t.Fatal(err)
	}
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err != nil {
		t.Fatal(err)
	}
	if err := commit(t, comp.Datastore(), labJSON("HTTP", `"authentication-endpoint": "e1"`, endpointJSON("e1", srv, ""), endpointJSON("e3", srv, ""))); err != nil {
		t.Fatal(err)
	}
	waitConverged(t, comp)
	tree, err := comp.State(context.Background(), nil, []config.Path{aaaRoot})
	if err != nil {
		t.Fatal(err)
	}
	third := "/subscriber-management/aaa/http/endpoints/endpoint[name=e3]/state/"
	if _, err := tree.Get(config.MustParsePath(third + "url")); err != nil {
		t.Fatalf("the third endpoint's entry: %v", err)
	}
	if _, err := tree.Get(config.MustParsePath(third + "counters")); err == nil {
		t.Fatal("an endpoint the provider has not read has counters")
	}
}
