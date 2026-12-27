// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package userplanes

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// fakeSource is the association server's knowledge of one UP, "up1";
// every other name is not associated.
type fakeSource struct {
	caps    *upv1.Capabilities
	status  *upv1.StatusReport
	auditAt time.Time
	auditOK bool
	refused []contract.Refusal
	load    *upv1.DataplaneLoad
	loadErr error
	asked   int
}

func (f *fakeSource) Associated(up string) bool { return up == "up1" }
func (f *fakeSource) AssociationEpoch(up string) (uint64, bool) {
	return 3, up == "up1"
}
func (f *fakeSource) Capabilities(up string) (*upv1.Capabilities, bool) {
	return f.caps, up == "up1" && f.caps != nil
}
func (f *fakeSource) UpStatus(up string) *upv1.StatusReport {
	if up != "up1" {
		return nil
	}
	return f.status
}
func (f *fakeSource) LastAudit(up string) (time.Time, []string) {
	if f.auditOK || up != "up1" {
		return f.auditAt, nil
	}
	return f.auditAt, []string{"vrf"}
}
func (f *fakeSource) Refusals(string) []contract.Refusal { return f.refused }
func (f *fakeSource) DesiredGeneration() uint64          { return 9 }
func (f *fakeSource) Load(context.Context, string) (*upv1.DataplaneLoad, error) {
	f.asked++
	return f.load, f.loadErr
}

func leaf(t *testing.T, tree *config.Tree, p string) string {
	t.Helper()
	n, err := tree.Get(config.MustParsePath(p))
	if err != nil {
		return "<absent>"
	}
	if vals := n.Values(); len(vals) > 0 {
		return strings.Join(vals, " ")
	}
	return n.Lexical()
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

const twoUPs = `{"user-plane":[
  {"config":{"name":"up1"},"ports":{"port":[{"config":{"name":"access0"}},{"config":{"name":"core0"}}]}},
  {"config":{"name":"up2","description":"spare"},"ports":{"port":[{"config":{"name":"access0"}}]}}]}`

func start(t *testing.T, src Source, more ...config.Registration) (*config.Component, context.Context) {
	t.Helper()
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(10)}, append([]config.Registration{Registration(src)}, more...)...)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := comp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	<-comp.Ready()
	d := comp.Datastore()
	cand, _ := d.Enter("op")
	if err := cand.Tree().MergeJSON(root, mustJSON(t, twoUPs), false); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Commit(config.CommitRequest{Principal: "op", Frontend: "test"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "applied", func() bool { return comp.Statuses()["user-planes"].Generation == 1 })
	return comp, ctx
}

func mustJSON(t *testing.T, s string) any {
	t.Helper()
	v, err := config.DecodeJSON([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// OS-19, OS-22, OS-25: an associated UP's state is what the server
// knows of it; a UP that is not associated has no state at all, nor do
// its ports.
func TestUserPlaneStateFromTheServer(t *testing.T) {
	src := &fakeSource{
		caps: &upv1.Capabilities{Dataplane: "vpp", ContractVersion: "v0.1", AgentVersion: "dev", Ipv6: true, NdOffload: true, MaxSessions: 48000,
			AccessTechnologies: []upv1.AccessTechnology{upv1.AccessTechnology_ACCESS_TECHNOLOGY_IPOE, upv1.AccessTechnology_ACCESS_TECHNOLOGY_PPPOE},
			Transports:         []upv1.Transport{upv1.Transport_TRANSPORT_QINQ},
			RoutingProtocols:   []upv1.RoutingProtocol{upv1.RoutingProtocol_ROUTING_PROTOCOL_BGP}},
		status: &upv1.StatusReport{AppliedGeneration: &upv1.Generation{Value: 7}, MirrorGeneration: &upv1.Generation{Value: 7}, DataplaneEpoch: 2,
			DataplaneLastExit: "vpp died (signal: aborted)",
			HostFindings:      []string{"cpus-not-adaptive-tick", "siblings-not-isolated"},
			// A device with no PCI address, a container's veth, is
			// known by the kernel's name for it.
			Devices: []*upv1.HostDevice{{KernelName: "eth1", Driver: "veth", LinkUp: true, Port: "access0"}},
			Ports: []*upv1.PortStatus{{Port: "access0", LinkUp: true, SpeedMbps: 10000, Members: []*upv1.PortMemberStatus{
				{Index: 0, LinkUp: true, InAggregate: true, PartnerSystemId: "02:00:00:00:00:09", PartnerKey: 15},
				{Index: 1, LinkUp: true}}}}},
		auditAt: time.Now(), auditOK: true,
		refused: []contract.Refusal{{Type: "dataplane_port", ID: "spare0", Reason: "this node has no interface ens9", Since: time.Now()}},
	}
	comp, ctx := start(t, src)
	tree, err := comp.State(ctx, nil, []config.Path{root})
	if err != nil {
		t.Fatal(err)
	}
	up1 := "/user-planes/user-plane[name=up1]/state/"
	for p, want := range map[string]string{
		"associated": "true", "association-epoch": "3", "dataplane": "vpp", "name": "up1",
		"capabilities/contract-version": "v0.1", "capabilities/ipv6": "true", "capabilities/nd-offload": "true",
		"capabilities/lcp-echo-offload": "false", "capabilities/mpls": "false", "capabilities/max-sessions": "48000",
		"capabilities/access-technology": "IPOE PPPOE", "capabilities/routing-protocol": "BGP", "capabilities/transport": "QINQ",
		"applied-generation": "7", "mirror-generation": "7", "desired-generation": "9", "dataplane-epoch": "2",
		"last-audit-clean": "true", "pending-dataplane-restart": "false",
		"refused-entities":                       "1",
		"devices/device[name=eth1]/state/driver": "veth", "devices/device[name=eth1]/state/port": "access0",
		"refusals/refusal[type=dataplane_port][id=spare0]/state/reason": "this node has no interface ens9",
		"last-dataplane-exit": "vpp died (signal: aborted)",
		"host-findings":       "cpus-not-adaptive-tick siblings-not-isolated",
	} {
		if got := leaf(t, tree, up1+p); got != want {
			t.Errorf("%s = %q, want %q", p, got, want)
		}
	}
	if leaf(t, tree, up1+"last-audit-at") == "<absent>" {
		t.Error("last-audit-at absent after an audit")
	}
	ports := "/user-planes/user-plane[name=up1]/ports/port[name="
	if leaf(t, tree, ports+"access0]/state/link-up") != "true" || leaf(t, tree, ports+"access0]/state/speed-mbps") != "10000" {
		t.Fatalf("access0 link: %v", tree.Root())
	}
	// AGG-11: an aggregated port's members by their position, the
	// partner's leaves absent on a member that has not heard it.
	m := ports + "access0]/aggregation/members/member[index="
	if leaf(t, tree, m+"0]/state/in-aggregate") != "true" || leaf(t, tree, m+"0]/state/partner-system-id") != "02:00:00:00:00:09" ||
		leaf(t, tree, m+"0]/state/partner-key") != "15" || leaf(t, tree, m+"1]/state/link-up") != "true" ||
		leaf(t, tree, m+"1]/state/in-aggregate") != "false" || leaf(t, tree, m+"1]/state/partner-system-id") != "<absent>" {
		t.Fatalf("access0 members: %v", tree.Root())
	}
	if leaf(t, tree, up1+"capabilities/port-aggregation") != "false" {
		t.Fatalf("the capability as the Hello gave it: %v", tree.Root())
	}
	// core0 was not in the report: its re-export stays, its link is
	// not in use.
	if leaf(t, tree, ports+"core0]/state/name") != "core0" || leaf(t, tree, ports+"core0]/state/link-up") != "<absent>" {
		t.Fatalf("core0: %v", tree.Root())
	}
	// up2 is not associated: no state, and none for its port either,
	// though its configuration is applied.
	if leaf(t, tree, "/user-planes/user-plane[name=up2]/state/name") != "<absent>" ||
		leaf(t, tree, "/user-planes/user-plane[name=up2]/ports/port[name=access0]/state/name") != "<absent>" {
		t.Fatalf("an unassociated UP has state: %v", tree.Root())
	}
	// A request narrowed to up2 handles up2 alone, over a state-only
	// base and over running, where up1's entry is present too.
	up2 := config.Path{{Name: "user-planes"}, {Name: "user-plane", Keys: map[string]string{"name": "up2"}}}
	tree, _ = comp.State(ctx, nil, []config.Path{up2})
	if leaf(t, tree, up1+"associated") != "<absent>" || leaf(t, tree, "/user-planes/user-plane[name=up2]/state/name") != "<absent>" {
		t.Fatalf("narrowed read: %v", tree.Root())
	}
	running, _ := comp.Datastore().Running()
	tree, _ = comp.State(ctx, running, []config.Path{up2})
	if leaf(t, tree, up1+"associated") != "<absent>" || leaf(t, tree, "/user-planes/user-plane[name=up1]/config/name") != "up1" {
		t.Fatalf("narrowed read over running: %v", tree.Root())
	}
	// A mismatching audit, a UP with no report yet and no audit yet:
	// no epoch and no pending restart without a report.
	src.auditOK = false
	src.status = nil
	tree, _ = comp.State(ctx, nil, []config.Path{root})
	if leaf(t, tree, up1+"last-audit-clean") != "false" || leaf(t, tree, up1+"applied-generation") != "<absent>" ||
		leaf(t, tree, up1+"dataplane-epoch") != "<absent>" || leaf(t, tree, up1+"pending-dataplane-restart") != "<absent>" ||
		leaf(t, tree, ports+"access0]/state/link-up") != "<absent>" {
		t.Fatalf("before the first report: %v", tree.Root())
	}
	src.auditAt = time.Time{}
	src.caps = nil
	tree, _ = comp.State(ctx, nil, []config.Path{root})
	if leaf(t, tree, up1+"last-audit-at") != "<absent>" || leaf(t, tree, up1+"dataplane") != "<absent>" || leaf(t, tree, up1+"associated") != "true" {
		t.Fatalf("before the first audit: %v", tree.Root())
	}
}

// A nil source (another module's schema test) knows no UP.
func TestNoSourceNoState(t *testing.T) {
	comp, ctx := start(t, nil)
	tree, err := comp.State(ctx, nil, []config.Path{root})
	if err != nil {
		t.Fatal(err)
	}
	if leaf(t, tree, "/user-planes/user-plane[name=up1]/state/name") != "<absent>" {
		t.Fatalf("state without a source: %v", tree.Root())
	}
}

// UPS-17, OS-26, ULS-3: the leaf is the UP's report (ADR 0048 point
// 7), true while its running dataplane did not start with the launch
// settings it holds, false once a life started with them reports.
func TestPendingDataplaneRestart(t *testing.T) {
	src := &fakeSource{status: &upv1.StatusReport{DataplaneEpoch: 1}}
	comp, ctx := start(t, src)
	up1 := "/user-planes/user-plane[name=up1]/state/pending-dataplane-restart"
	tree, _ := comp.State(ctx, nil, []config.Path{root})
	if leaf(t, tree, up1) != "false" {
		t.Fatalf("pending before the UP said so: %v", tree.Root())
	}
	src.status = &upv1.StatusReport{DataplaneEpoch: 1, DataplaneRestartPending: true}
	tree, _ = comp.State(ctx, nil, []config.Path{root})
	if leaf(t, tree, up1) != "true" {
		t.Fatalf("not pending after the UP reported it: %v", tree.Root())
	}
	// The dataplane restarted with the settings.
	src.status = &upv1.StatusReport{DataplaneEpoch: 2}
	tree, _ = comp.State(ctx, nil, []config.Path{root})
	if leaf(t, tree, up1) != "false" || leaf(t, tree, "/user-planes/user-plane[name=up1]/state/dataplane-epoch") != "2" {
		t.Fatalf("still pending after the restart: %v", tree.Root())
	}
}
