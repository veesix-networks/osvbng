// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package userplanes

import (
	"context"
	"errors"
	"strings"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/contract"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// Source is what the association server knows of a UP, read at state
// time (ADR 0044 point 6; cp.Server implements it): the association,
// the Hello's capabilities, the last StatusReport (with the pending
// restart the UP reports, ADR 0048 point 7) and the last audit.
type Source interface {
	Associated(logicalUP string) bool
	AssociationEpoch(logicalUP string) (uint64, bool)
	Capabilities(logicalUP string) (*upv1.Capabilities, bool)
	UpStatus(logicalUP string) *upv1.StatusReport
	LastAudit(logicalUP string) (at time.Time, mismatched []string)
	// Refusals is what the UP does not hold of what is placed on it.
	Refusals(logicalUP string) []contract.Refusal
	// DesiredGeneration is the shard's SCi generation, the newest
	// Apply journaled for any UP of the shard: what every associated
	// UP is driven towards (design/operational-state.md "The
	// user-plane state and the port's link").
	DesiredGeneration() uint64
	// Load asks the UP how its dataplane's work is shared (load.go).
	Load(ctx context.Context, logicalUP string) (*upv1.DataplaneLoad, error)
}

var listPath = config.MustParsePath("/user-planes/user-plane")

// provider fills user-plane[name]/state and ports/port[name]/state
// (design/operational-state.md "The user-plane state and the port's
// link"): a UP that is not associated has no state at all (OS-19),
// an associated one carries what the server knows of it.
type provider struct{ src Source }

func (provider) Prefix() config.Path { return root }

func (p provider) Provide(ctx context.Context, prefix config.Path, v *config.View) error {
	errs := []error{p.provideLoad(ctx, prefix, v)}
	for _, entry := range v.Entries(listPath) {
		name := entry[len(entry)-1].Keys["name"]
		if len(prefix) > 1 && prefix[1].Keys["name"] != "" && prefix[1].Keys["name"] != name {
			continue // the request named another UP
		}
		state := append(append(config.Path(nil), entry...), config.Elem{Name: "state"})
		if p.src == nil || !p.src.Associated(name) {
			errs = append(errs, v.Delete(state))
			for _, port := range v.Entries(append(append(config.Path(nil), entry...), config.Elem{Name: "ports"}, config.Elem{Name: "port"})) {
				errs = append(errs, v.Delete(append(append(config.Path(nil), port...), config.Elem{Name: "state"})))
				errs = append(errs, v.Delete(append(append(config.Path(nil), port...), config.Elem{Name: "aggregation"}, config.Elem{Name: "state"})))
			}
			continue
		}
		errs = append(errs, v.Merge(state, p.upState(name)))
		report := p.src.UpStatus(name)
		for _, port := range v.Entries(append(append(config.Path(nil), entry...), config.Elem{Name: "ports"}, config.Elem{Name: "port"})) {
			ps := portStatus(report, port[len(port)-1].Keys["name"])
			if ps == nil {
				continue // the UP did not report the port: its link is not in use
			}
			errs = append(errs, v.Merge(append(append(config.Path(nil), port...), config.Elem{Name: "state"}),
				map[string]any{"link-up": ps.GetLinkUp(), "speed-mbps": ps.GetSpeedMbps()}))
			// An aggregated port's members (ADR 0111, AGG-11), each
			// by its position in the node's binding.
			if len(ps.GetMembers()) > 0 {
				errs = append(errs, v.Merge(append(append(config.Path(nil), port...), config.Elem{Name: "aggregation"}, config.Elem{Name: "members"}),
					map[string]any{"member": members(ps)}))
			}
		}
	}
	return errors.Join(errs...)
}

// upState renders one associated UP's leaves.
func (p provider) upState(name string) map[string]any {
	obj := map[string]any{"associated": true}
	if epoch, ok := p.src.AssociationEpoch(name); ok {
		obj["association-epoch"] = epoch
	}
	if caps, ok := p.src.Capabilities(name); ok {
		obj["dataplane"] = caps.GetDataplane()
		obj["capabilities"] = capabilities(caps)
	}
	obj["desired-generation"] = p.src.DesiredGeneration()
	if r := p.src.UpStatus(name); r != nil {
		obj["applied-generation"] = r.GetAppliedGeneration().GetValue()
		obj["mirror-generation"] = r.GetMirrorGeneration().GetValue()
		obj["dataplane-epoch"] = r.GetDataplaneEpoch()
		// UPS-17, ADR 0048 point 7: the UP is the one party that knows
		// whether its running dataplane started with the launch
		// settings it holds; the restart is the acknowledgement.
		obj["pending-dataplane-restart"] = r.GetDataplaneRestartPending()
		if exit := r.GetDataplaneLastExit(); exit != "" {
			obj["last-dataplane-exit"] = exit
		}
		// ADR 0113 point 5: shown, and nothing here acts on them.
		if found := r.GetHostFindings(); len(found) > 0 {
			obj["host-findings"] = found
		}
		// ADR 0127 point 4: what a port's device is chosen from.
		if devs := r.GetDevices(); len(devs) > 0 {
			obj["devices"] = map[string]any{"device": hostDevices(devs)}
		}
	}
	if at, mismatched := p.src.LastAudit(name); !at.IsZero() {
		obj["last-audit-at"] = at.UnixNano()
		obj["last-audit-clean"] = len(mismatched) == 0
	}
	refused := p.src.Refusals(name)
	obj["refused-entities"] = len(refused)
	if len(refused) > 0 {
		obj["refusals"] = map[string]any{"refusal": refusals(refused)}
	}
	return obj
}

// members renders an aggregated port's members as the list's entries.
// The partner's leaves are absent until the partner has spoken.
func members(ps *upv1.PortStatus) []any {
	out := make([]any, 0, len(ps.GetMembers()))
	for _, m := range ps.GetMembers() {
		st := map[string]any{"index": m.GetIndex(), "link-up": m.GetLinkUp(), "in-aggregate": m.GetInAggregate()}
		if id := m.GetPartnerSystemId(); id != "" {
			st["partner-system-id"] = id
			st["partner-key"] = m.GetPartnerKey()
		}
		out = append(out, map[string]any{"index": m.GetIndex(), "state": st})
	}
	return out
}

// hostDevices renders the devices a UP reported, each keyed by its PCI
// address or, off PCI, its kernel name; an absent leaf is left out.
func hostDevices(devs []*upv1.HostDevice) []map[string]any {
	out := make([]map[string]any, 0, len(devs))
	for _, d := range devs {
		name := d.GetPciAddress()
		if name == "" {
			name = d.GetKernelName()
		}
		st := map[string]any{"name": name, "numa-node": d.GetNumaNode()}
		// The kernel's view of the link: a device it cannot see (on
		// vfio-pci) has none, and false there would read as a port
		// down that the dataplane has up (#853). The port's own state
		// says its link.
		if d.GetKernelName() != "" {
			st["link-up"] = d.GetLinkUp()
		}
		for leaf, v := range map[string]string{"pci-address": d.GetPciAddress(), "kernel-name": d.GetKernelName(),
			"driver": d.GetDriver(), "mac": d.GetMac(), "port": d.GetPort()} {
			if v != "" {
				st[leaf] = v
			}
		}
		out = append(out, map[string]any{"name": name, "state": st})
	}
	return out
}

func refusals(refused []contract.Refusal) []map[string]any {
	out := make([]map[string]any, 0, len(refused))
	for _, r := range refused {
		out = append(out, map[string]any{"type": r.Type, "id": r.ID, "state": map[string]any{
			"type": r.Type, "id": r.ID, "reason": r.Reason, "since": r.Since.UnixNano()}})
	}
	return out
}

func portStatus(r *upv1.StatusReport, port string) *upv1.PortStatus {
	for _, ps := range r.GetPorts() {
		if ps.GetPort() == port {
			return ps
		}
	}
	return nil
}

// capabilities renders the Hello's capabilities the CP's gates read;
// the enum names lose their type prefix (ACCESS_TECHNOLOGY_IPOE reads
// IPOE) so the model carries the contract's vocabulary, not protobuf's.
func capabilities(c *upv1.Capabilities) map[string]any {
	obj := map[string]any{
		"contract-version":  c.GetContractVersion(),
		"agent-version":     c.GetAgentVersion(),
		"ipv6":              c.GetIpv6(),
		"nd-offload":        c.GetNdOffload(),
		"lcp-echo-offload":  c.GetLcpEchoOffload(),
		"mpls":              c.GetMpls(),
		"server-cpri":       c.GetServerCpri(),
		"srg-virtual-mac":   c.GetSrgVirtualMac(),
		"max-sessions":      c.GetMaxSessions(),
		"dataplane-restart": c.GetDataplaneRestart(),
		"vxlan-evpn":        c.GetVxlanEvpn(),
		"port-aggregation":  c.GetPortAggregation(),
		"port-devices":      c.GetPortDevices(),
		"port-descriptors":  c.GetPortDescriptors(),
	}
	if names := enumNames(len(c.GetAccessTechnologies()), func(i int) string { return c.GetAccessTechnologies()[i].String() }, "ACCESS_TECHNOLOGY_"); len(names) > 0 {
		obj["access-technology"] = names
	}
	if names := enumNames(len(c.GetTransports()), func(i int) string { return c.GetTransports()[i].String() }, "TRANSPORT_"); len(names) > 0 {
		obj["transport"] = names
	}
	if names := enumNames(len(c.GetRoutingProtocols()), func(i int) string { return c.GetRoutingProtocols()[i].String() }, "ROUTING_PROTOCOL_"); len(names) > 0 {
		obj["routing-protocol"] = names
	}
	return obj
}

func enumNames(n int, at func(int) string, prefix string) []string {
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, strings.TrimPrefix(at(i), prefix))
	}
	return out
}
