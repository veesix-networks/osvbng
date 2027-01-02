// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package ipoe

import (
	"context"
	"log/slog"
	"testing"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	"github.com/veesix-networks/osvbng/internal/cp/aaa"
	"github.com/veesix-networks/osvbng/internal/cp/access"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/ipam"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/routing"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

// fakeRecords is the core's read side with a fixed set of records.
type fakeRecords []pipeline.Record

func (f fakeRecords) EachRecord(prefix config.Path, fn func(pipeline.Record)) {
	id := pipeline.SubscriberOf(prefix)
	for _, r := range f {
		if id == "" || r.ID == id {
			fn(r)
		}
	}
}

// OS-23: the dhcpv4 and dhcpv6 blocks are the evidence arms of the
// record, one per family admitted, absent for the other and for a
// session of another protocol or an admission without a context; an
// empty leaf is absent rather than refused.
func TestDhcpBlocksFromTheEvidence(t *testing.T) {
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)},
		userplanes.Registration(nil), netinst.Registration(noPlacer{}), access.Registration(noPlacer{}),
		routing.Registration(noPlacer{}), pipeline.Registration(), ipam.Registration(), aaa.Registration(), Registration())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := comp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { comp.Stop(context.Background()) })
	dual := &journalv1.SessionContext{AccessProtocol: "IPOE", SubscriberKey: "ac-1/02:00:00:00:00:01",
		Evidence: &journalv1.SessionContext_Dhcpv4{Dhcpv4: &journalv1.Dhcpv4Evidence{Profile: "dhcp-std", ClientIdentifier: "01020000000000001", Hostname: "cpe", VendorClass: "MSFT 5.0", AgentCircuitId: "olt1 eth 1/1/1", AgentRemoteId: "DEV-1"}},
		Dhcpv6:   &journalv1.Dhcpv6Evidence{Profile: "dhcp-std", Duid: "000300010200000000a1", IaidNa: 1, IaidPd: 2, LinkLocal: "fe80::1", Hostname: "cpe6"}}
	v6only := &journalv1.SessionContext{AccessProtocol: "IPOE", SubscriberKey: "ac-1/02:00:00:00:00:02", Dhcpv6: &journalv1.Dhcpv6Evidence{Profile: "dhcp-std", Duid: "0003", IaidNa: 7}}
	ppp := &journalv1.SessionContext{AccessProtocol: "PPPOE", SubscriberKey: "ac-1/02:00:00:00:00:03", Evidence: &journalv1.SessionContext_Pppoe{Pppoe: &journalv1.PppoeEvidence{SessionId: 1}}}
	records := fakeRecords{
		{ID: "sess-a", Key: dual.GetSubscriberKey(), Context: dual},
		{ID: "sess-b", Key: v6only.GetSubscriberKey(), Context: v6only},
		{ID: "sess-c", Key: ppp.GetSubscriberKey(), Context: ppp},
		{ID: "sess-d", Key: "ac-1/02:00:00:00:00:04"},
	}
	if err := comp.AddProviders(NewStateProvider(records)); err != nil {
		t.Fatal(err)
	}
	rowsAreTheTree(t, comp, "sess-a", "sess-b", "sess-c", "sess-d")
	tree, err := comp.State(ctx, nil, []config.Path{pipeline.SubscribersPath})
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
		"[id=sess-a]/state/dhcpv4/profile":           "dhcp-std",
		"[id=sess-a]/state/dhcpv4/client-identifier": "01020000000000001",
		"[id=sess-a]/state/dhcpv4/hostname":          "cpe",
		"[id=sess-a]/state/dhcpv4/vendor-class":      "MSFT 5.0",
		"[id=sess-a]/state/dhcpv4/agent-circuit-id":  "olt1 eth 1/1/1",
		"[id=sess-a]/state/dhcpv4/agent-remote-id":   "DEV-1",
		"[id=sess-a]/state/dhcpv6/duid":              "000300010200000000a1",
		"[id=sess-a]/state/dhcpv6/iaid-na":           "1",
		"[id=sess-a]/state/dhcpv6/iaid-pd":           "2",
		"[id=sess-a]/state/dhcpv6/link-local":        "fe80::1",
		"[id=sess-a]/state/dhcpv6/hostname":          "cpe6",
		"[id=sess-a]/state/dhcpv6/vendor-class":      "<absent>",
		"[id=sess-b]/state/dhcpv4/profile":           "<absent>",
		"[id=sess-b]/state/dhcpv6/iaid-na":           "7",
		"[id=sess-b]/state/dhcpv6/link-local":        "<absent>",
		"[id=sess-c]/state/dhcpv4/profile":           "<absent>",
		"[id=sess-c]/state/dhcpv6/duid":              "<absent>",
		"[id=sess-d]/state/dhcpv4/profile":           "<absent>",
	} {
		if got := leaf(p); got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
	// A narrowed read fills the one entry.
	tree, _ = comp.State(ctx, nil, []config.Path{pipeline.SubscriberEntry("sess-b")})
	if leaf("[id=sess-b]/state/dhcpv6/iaid-na") != "7" || leaf("[id=sess-a]/state/dhcpv6/iaid-na") != "<absent>" {
		t.Fatalf("narrowed read: %v", tree.Root())
	}
}
