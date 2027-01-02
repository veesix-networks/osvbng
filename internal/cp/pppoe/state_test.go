// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pppoe

import (
	"context"
	"testing"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

type fakeRecords []pipeline.Record

func (f fakeRecords) EachRecord(prefix config.Path, fn func(pipeline.Record)) {
	id := pipeline.SubscriberOf(prefix)
	for _, r := range f {
		if id == "" || r.ID == id {
			fn(r)
		}
	}
}

// OS-23: the pppoe block is the record's evidence arm, every leaf of
// pppoe-session-state, the same on every member (the SESSION_ID and
// the Interface-Identifiers are the record's); absent for another
// protocol's session, and an empty leaf stays absent.
func TestPppoeBlockFromTheEvidence(t *testing.T) {
	comp := startComponent(t)
	full := &journalv1.SessionContext{AccessProtocol: "PPPOE", SubscriberKey: "ac-1/02:00:00:00:00:01", Evidence: &journalv1.SessionContext_Pppoe{Pppoe: &journalv1.PppoeEvidence{
		Profile: "ppp-std", SessionId: 77, ServiceName: "internet", HostUniq: "0a0b", AgentCircuitId: "olt1 eth 1/1/1", AgentRemoteId: "DEV-1",
		LocalMru: 1492, PeerMru: 1480, LocalMagic: 7, PeerMagic: 9, AuthenticationProtocol: "CHAP", AuthenticationOutcome: "ACCEPTED",
		IpcpOpened: true, Ipv6CpOpened: true, LocalInterfaceId: "0000005efffe000101", PeerInterfaceId: "0200000000000001"}}}
	full.GetPppoe().LocalInterfaceId = "00005efffe000101"
	early := &journalv1.SessionContext{AccessProtocol: "PPPOE", SubscriberKey: "ac-1/02:00:00:00:00:02", Evidence: &journalv1.SessionContext_Pppoe{Pppoe: &journalv1.PppoeEvidence{SessionId: 78, AuthenticationProtocol: "NONE"}}}
	ipoe := &journalv1.SessionContext{AccessProtocol: "IPOE", SubscriberKey: "ac-1/02:00:00:00:00:03", Evidence: &journalv1.SessionContext_Dhcpv4{Dhcpv4: &journalv1.Dhcpv4Evidence{Profile: "dhcp"}}}
	records := fakeRecords{
		{ID: "sess-a", Key: full.GetSubscriberKey(), Context: full},
		{ID: "sess-b", Key: early.GetSubscriberKey(), Context: early},
		{ID: "sess-c", Key: ipoe.GetSubscriberKey(), Context: ipoe},
		{ID: "sess-d", Key: "ac-1/02:00:00:00:00:04"},
	}
	if err := comp.AddProviders(NewStateProvider(records)); err != nil {
		t.Fatal(err)
	}
	rowsAreTheTree(t, comp, "sess-a", "sess-b", "sess-c", "sess-d")
	tree, err := comp.State(context.Background(), nil, []config.Path{pipeline.SubscribersPath})
	if err != nil {
		t.Fatal(err)
	}
	leaf := func(p string) string {
		n, err := tree.Get(config.MustParsePath("/subscriber-management/subscribers/subscriber" + p))
		if err != nil {
			return "<absent>"
		}
		return n.Lexical()
	}
	for p, want := range map[string]string{
		"[id=sess-a]/state/pppoe/profile":                 "ppp-std",
		"[id=sess-a]/state/pppoe/session-id":              "77",
		"[id=sess-a]/state/pppoe/service-name":            "internet",
		"[id=sess-a]/state/pppoe/host-uniq":               "0a0b",
		"[id=sess-a]/state/pppoe/agent-circuit-id":        "olt1 eth 1/1/1",
		"[id=sess-a]/state/pppoe/agent-remote-id":         "DEV-1",
		"[id=sess-a]/state/pppoe/local-mru":               "1492",
		"[id=sess-a]/state/pppoe/peer-mru":                "1480",
		"[id=sess-a]/state/pppoe/local-magic":             "7",
		"[id=sess-a]/state/pppoe/peer-magic":              "9",
		"[id=sess-a]/state/pppoe/authentication-protocol": "CHAP",
		"[id=sess-a]/state/pppoe/authentication-outcome":  "ACCEPTED",
		"[id=sess-a]/state/pppoe/ipcp-opened":             "true",
		"[id=sess-a]/state/pppoe/ipv6cp-opened":           "true",
		"[id=sess-a]/state/pppoe/local-interface-id":      "00005efffe000101",
		"[id=sess-a]/state/pppoe/peer-interface-id":       "0200000000000001",
		"[id=sess-b]/state/pppoe/session-id":              "78",
		"[id=sess-b]/state/pppoe/authentication-protocol": "NONE",
		"[id=sess-b]/state/pppoe/authentication-outcome":  "<absent>",
		"[id=sess-b]/state/pppoe/ipcp-opened":             "false",
		"[id=sess-b]/state/pppoe/local-interface-id":      "<absent>",
		"[id=sess-c]/state/pppoe/session-id":              "<absent>",
		"[id=sess-d]/state/pppoe/session-id":              "<absent>",
	} {
		if got := leaf(p); got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
}
