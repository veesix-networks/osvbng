// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package frr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/kernelnet"
)

// Config is where FRR lives on this UP. The defaults are the Debian
// packages' own paths, which the UP image installs.
type Config struct {
	// ConfPath is the integrated configuration watchfrr's daemons load
	// at start, so a daemon that restarts comes back with what was last
	// applied.
	ConfPath string
	Vtysh    string
	Reload   string
	// Netns is the dataplane namespace FRR runs in, where the kernel
	// RIB the status is read from lives.
	Netns string
}

func DefaultConfig() Config {
	return Config{
		ConfPath: "/etc/frr/frr.conf",
		Vtysh:    "/usr/bin/vtysh",
		Reload:   "/usr/lib/frr/frr-reload.py",
		Netns:    "dataplane",
	}
}

// runner executes one command and returns its combined output; a
// variable on the driver so tests script FRR.
type runner func(ctx context.Context, name string, args ...string) (string, error)

func execRunner(ctx context.Context, name string, args ...string) (string, error) {
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return out.String(), err
}

// commandTimeout bounds one vtysh or frr-reload run: a wedged daemon
// surfaces as a commit error the agent retries, never a stuck agent.
const commandTimeout = 60 * time.Second

// Driver is the FRR routing driver. Safe for concurrent use: the agent
// calls it from its apply path and the dataplane's group callback.
type Driver struct {
	log      *slog.Logger
	cfg      Config
	run      runner
	onChange func()

	mu    sync.Mutex
	st    *state
	dirty bool
	// applied is the file FRR last took, and appliedPlaced the group
	// prefixes it carried, keyed by prefixKey: what a flip is computed
	// against. Empty after an agent restart, so the first commit is a
	// reload against whatever FRR runs (an empty delta when nothing
	// changed while the agent was away).
	applied       string
	appliedPlaced map[string]placedPrefix
	// appliedRouterIDs is the router id of each OSPF and OSPFv3 process
	// FRR last took, keyed by process (ospf/<id>, ospf6/<id>): ospfd and
	// ospf6d hold the old id after a reload until the process is
	// cleared (ADR 0059 point 5, OSPF6-13), so a commit that changed one
	// clears that process after the reload.
	appliedRouterIDs map[string]igpRouterID
	errs             map[string]string
	// renderedVrfs is the VRFs the file FRR last took names, and
	// leaving those a later file dropped whose `vrf` node FRR may
	// still hold (dropLeftVrfs, osvbng #1075). Both by the name FRR
	// holds each under (state.dev), which is what leaves FRR.
	renderedVrfs map[string]bool
	leaving      map[string]bool

	tracker *kernelnet.Tracker
	// kn lists the namespace's VRF devices and keeps its EVPN mirrors
	// once Run has opened it.
	kn namespace
	// evpn is the mirrors made and the remotes learned (evpn.go).
	evpn evpnRuntime
	// sub is the subscriber routes handed over and written
	// (subroutes.go, ADR 0118).
	sub subscriberRoutes
	// reported is the status last handed to the agent per VRF id.
	reported map[string]instanceReport
	// conv is the last read of each routed VRF's protocols
	// (converge.go): why they have not converged, empty when they
	// have. A VRF absent from it has not been read; convKnown is false
	// until the first read of this agent life. convKick asks the
	// watcher for a read.
	conv      map[string]string
	convKnown bool
	convKick  chan struct{}
	// dataplaneSince is when the dataplane life that is running began
	// (DataplaneBack), zero in an agent life that found its dataplane
	// running: a BGP neighbor counts only once it has been heard from
	// after it (converge.go bgpConverged).
	dataplaneSince time.Time
	// bgpRestartUntil is the end of a local bgpd restart's hold under
	// graceful restart (converge.go, bgpRestarting): zero when none.
	bgpRestartUntil time.Time
	// bgpd reads the bgpd process that runs (readBgpd, a test's own), and
	// bgpdSeen is the one last read.
	bgpd     func() (bgpdLife, bool)
	bgpdSeen bgpdLife
	// bgpAwaited is set by a read in which an instance was held: the hold
	// ends with the read that has none, never with the first instance
	// that is back.
	bgpAwaited bool
	// protocols is the daemon set watchDaemons last read, every
	// daemonsEvery (5 s). A Hello built while watchfrr restarts a
	// daemon leaves its protocol out, and the CP refuses that UP's
	// routing until the next Hello (tests/12 saw bgpd killed across the
	// agent's re-association); the check finds the daemon back within
	// the interval and the agent re-associates.
	protocols      []upv1.RoutingProtocol
	protocolsKnown bool
	daemonsEvery   time.Duration
	// zebraGone is set while the last read of the daemons listed no
	// zebra: nothing a protocol learns reaches the kernel or the
	// dataplane then, whatever its neighbors say, and no instance is
	// connected (InstanceStatuses; osvbng #981).
	zebraGone bool
}

func New(log *slog.Logger, cfg Config, onChange func()) *Driver {
	st := newState()
	// FRR prints the system hostname; an unreadable one leaves the
	// line out, and frr-reload then shows it as the one delta.
	st.hostname, _ = os.Hostname()
	return &Driver{
		log: log, cfg: cfg, run: execRunner, onChange: onChange,
		st: st, appliedPlaced: map[string]placedPrefix{}, appliedRouterIDs: map[string]igpRouterID{}, errs: map[string]string{},
		tracker: kernelnet.NewTracker(), reported: map[string]instanceReport{},
		evpn:         newEvpnRuntime(),
		sub:          newSubscriberRoutes(),
		bgpd:         readBgpd,
		convKick:     make(chan struct{}, 1),
		daemonsEvery: 5 * time.Second,
	}
}

func (d *Driver) changed() {
	if d.onChange != nil {
		d.onChange()
	}
}

// daemonProtocols maps the daemons `show daemons` lists to what the
// Hello advertises.
var daemonProtocols = map[string]upv1.RoutingProtocol{
	"staticd": upv1.RoutingProtocol_ROUTING_PROTOCOL_STATIC,
	"bgpd":    upv1.RoutingProtocol_ROUTING_PROTOCOL_BGP,
	"ospfd":   upv1.RoutingProtocol_ROUTING_PROTOCOL_OSPF,
	"ospf6d":  upv1.RoutingProtocol_ROUTING_PROTOCOL_OSPFV3,
	"isisd":   upv1.RoutingProtocol_ROUTING_PROTOCOL_ISIS,
	"ldpd":    upv1.RoutingProtocol_ROUTING_PROTOCOL_LDP,
}

// Protocols is what watchfrr's daemons answer to (ADR 0038 point 3): a
// daemon the image did not start, or one that died and was not
// restarted, is not advertised. The set Run last read, so the agent can
// compare it on every routing callback without a vtysh run; asked of
// vtysh until Run has read it once.
func (d *Driver) Protocols() []upv1.RoutingProtocol {
	d.mu.Lock()
	known, protos := d.protocolsKnown, d.protocols
	d.mu.Unlock()
	if known {
		return slices.Clone(protos)
	}
	protos, _, _ = d.queryProtocols()
	return protos
}

// watchDaemons re-reads the daemons on daemonsEvery until ctx ends and
// tells the agent when the set changed, so a Hello that no longer
// describes the stack is replaced. The same period asks for a read of
// the protocols' neighbors (converge.go): a session lost without a
// route leaving the table is found here.
func (d *Driver) watchDaemons(ctx context.Context) {
	t := time.NewTicker(d.daemonsEvery)
	defer t.Stop()
	for {
		d.checkDaemons()
		d.kick()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// checkDaemons reads the daemons once and calls back when the set
// differs from the last read, and on the first read: the agent's first
// Hello may have gone out before FRR answered, and the agent compares
// what it advertised, so a callback that changes nothing costs nothing.
//
// A read that fails (vtysh timing out on a loaded box) is not a change:
// counting it as "no daemons" would re-associate the UP away from its
// set and straight back, two full syncs for nothing. The last set
// stands until a read succeeds.
func (d *Driver) checkDaemons() {
	protos, zebra, ok := d.queryProtocols()
	if !ok {
		return
	}
	d.mu.Lock()
	changed := !d.protocolsKnown || !slices.Equal(d.protocols, protos)
	bgp := upv1.RoutingProtocol_ROUTING_PROTOCOL_BGP
	if d.protocolsKnown && slices.Contains(d.protocols, bgp) && !slices.Contains(protos, bgp) {
		d.bgpdGoneLocked()
	}
	d.protocols, d.protocolsKnown = protos, true
	zebraMoved := d.zebraGone == zebra
	d.zebraGone = !zebra
	d.mu.Unlock()
	if zebraMoved {
		d.log.Info("zebra", "running", zebra)
	}
	if changed {
		d.log.Info("routing daemons changed", "protocols", protos)
		d.changed()
	}
	// A zebra gone or back moves every instance's status, which the
	// daemon set, the protocols' daemons alone, does not show.
	if zebraMoved {
		d.reportIfChanged()
	}
}

// queryProtocols asks vtysh; false when FRR did not answer, for which
// the Hello advertises nothing (ADR 0038 point 3).
func (d *Driver) queryProtocols() (protos []upv1.RoutingProtocol, zebra, ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := d.run(ctx, d.cfg.Vtysh, "-c", "show daemons")
	if err != nil {
		d.log.Warn("frr not answering", "err", err, "output", strings.TrimSpace(out))
		return nil, false, false
	}
	for _, f := range strings.Fields(out) {
		if p, ok := daemonProtocols[f]; ok {
			protos = append(protos, p)
		}
		zebra = zebra || f == "zebra"
	}
	slices.Sort(protos)
	return protos, zebra, true
}

func (d *Driver) ApplyEntity(typeName, id string, e *upv1.Entity) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	ch, err := d.st.apply(typeName, id, e)
	d.dirty = d.dirty || ch
	return err
}

func (d *Driver) DeleteEntity(typeName, id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	ch, err := d.st.remove(typeName, id)
	d.dirty = d.dirty || ch
	return err
}

func (d *Driver) SetGroupPrefixes(id string, prefixes []*upv1.SrgPrefix) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.dirty = d.st.setGroupPrefixes(id, prefixes) || d.dirty
}

func (d *Driver) SetGroupState(id string, active bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.dirty = d.st.setGroupState(id, active) || d.dirty
}

// DeleteGroup withdraws the group's prefixes and their blackholes on
// the next commit (TR-459 6.7.7.2: a prefix deletion before the
// sessions end is accepted and the advertisement withdrawn at once;
// RT-16).
func (d *Driver) DeleteGroup(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.dirty = d.st.deleteGroup(id) || d.dirty
}

func prefixKey(p placedPrefix) string {
	return p.group + "|" + p.vrfID + "|" + p.prefix.String()
}

// Commit renders the whole configuration and brings FRR to it (ADR
// 0038 point 6). A prefix whose advertisement only changes policy (a
// group flip) is rewritten in place over vtysh first, `network P
// route-map M` entered again, which bgpd applies to the existing
// network without a withdraw; frr-reload would delete and re-add the
// line (research/routing.md option 7). The rendered file carries the
// new line in the same step, so when nothing else changed the reload
// is skipped and `frr-reload --test` shows an empty delta. Anything
// else is `frr-reload --test` (the candidate parses) then `--reload`.
func (d *Driver) Commit() error {
	// The callback runs once d.mu is released: the agent's answer to it
	// reads Protocols, which takes d.mu (a deferred call under the lock
	// hung the agent's apply loop in tests/02).
	notify := false
	defer func() {
		if notify {
			d.changed()
		}
		// What was committed may have changed the protocols an
		// instance waits for.
		d.kick()
	}()
	d.mu.Lock()
	defer d.mu.Unlock()
	placed, errs := d.st.placePrefixes()
	if !maps.Equal(errs, d.errs) {
		d.errs = errs
		for g, e := range errs {
			d.log.Warn("group prefix not placed", "srg", g, "detail", e)
		}
		notify = true
	}
	// A VRF whose device the namespace does not hold yet is left out
	// of the file (state.missingVrfs); the driver stays dirty so the
	// batch that brings the device, a Vrf entity the dataplane applies,
	// commits again and renders it then.
	d.st.missingVrfs = d.missingVrfs(placed)
	waiting := len(d.st.missingVrfs) > 0
	// The EVPN mirrors before the configuration that announces them
	// (evpn.go); a namespace not open yet leaves the driver dirty.
	if mirrorsWaiting, err := d.syncMirrors(); err != nil {
		return err
	} else if mirrorsWaiting {
		waiting = true
	}
	// The subscriber routes are the kernel's, not the configuration's
	// (subroutes.go): brought to the groups' states before the reload,
	// whether or not the file changed.
	if subWaiting, err := d.syncSubscriberRoutes(); err != nil {
		return err
	} else if subWaiting {
		waiting = true
	}
	// A VRF an earlier reload dropped leaves FRR once its device has
	// gone, whether or not the file changed (dropLeftVrfs).
	named := d.namedVrfs(placed)
	if d.dropLeftVrfs(d.frrNames(named)) {
		waiting = true
	}
	want := render(d.st, placed)
	for _, s := range want.skipped {
		d.log.Warn("routing entity not rendered yet", "detail", s)
	}
	if want.conf == d.applied {
		d.dirty = waiting
		return nil
	}
	if d.applied == "" && d.st.empty() {
		// Nothing was ever asked of FRR in this agent life: an
		// unconfigured UP never runs frr-reload. What waits is the
		// subscriber routes' alone (an empty state holds no VRF and no
		// terminator), and the next commit retries them.
		d.dirty = waiting
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()

	newPlaced := map[string]placedPrefix{}
	for _, p := range placed {
		newPlaced[prefixKey(p)] = p
	}
	if d.applied != "" {
		var flips []placedPrefix
		mixed := make([]placedPrefix, len(placed))
		copy(mixed, placed)
		for i, p := range placed {
			old, ok := d.appliedPlaced[prefixKey(p)]
			if ok && old.advertise && p.advertise && old.policy != p.policy && old.asn == p.asn {
				flips = append(flips, p)
				mixed[i].policy = old.policy
			}
		}
		if len(flips) > 0 {
			if err := d.flip(ctx, flips); err != nil {
				return err
			}
			if render(d.st, mixed).conf == d.applied {
				// The flips were the whole change.
				if err := d.writeConf(d.cfg.ConfPath, want.conf); err != nil {
					return err
				}
				d.applied, d.appliedPlaced, d.dirty = want.conf, newPlaced, waiting
				d.log.Info("routing group flip applied in place", "prefixes", len(flips))
				return nil
			}
		}
	}

	candidate := d.cfg.ConfPath + ".candidate"
	if err := d.writeConf(candidate, want.conf); err != nil {
		return err
	}
	if out, err := d.run(ctx, d.cfg.Reload, "--test", candidate); err != nil {
		return fmt.Errorf("frr-reload --test refused the rendered configuration: %w: %s", err, lastLines(out))
	}
	if out, err := d.run(ctx, d.cfg.Reload, "--reload", candidate); err != nil {
		return fmt.Errorf("frr-reload --reload: %w: %s", err, lastLines(out))
	}
	if err := os.Rename(candidate, d.cfg.ConfPath); err != nil {
		return fmt.Errorf("frr configuration: %w", err)
	}
	// A failed clear leaves d.applied as it was, so the next commit
	// reloads again (an empty delta) and clears again.
	if err := d.clearChangedRouterIDs(ctx); err != nil {
		return err
	}
	// What this file no longer names may still have its node in FRR,
	// whose device is usually there yet: the Vrf entity is deleted
	// after the instance that ran in it. Only where the namespace can
	// be asked of the device.
	rendered := d.frrNames(named)
	if d.kn != nil {
		for name := range d.renderedVrfs {
			if !rendered[name] {
				if d.leaving == nil {
					d.leaving = map[string]bool{}
				}
				d.leaving[name] = true
			}
		}
		if d.dropLeftVrfs(rendered) {
			waiting = true
		}
	}
	d.renderedVrfs = rendered
	d.applied, d.appliedPlaced, d.dirty = want.conf, newPlaced, waiting
	d.log.Info("routing configuration reloaded", "bytes", len(want.conf))
	return nil
}

// igpRouterID is one OSPF or OSPFv3 process's router id and VRF as last
// reloaded.
type igpRouterID struct{ routerID, vrf string }

// routerIDs is the router id of every OSPF and OSPFv3 process the state
// holds, keyed as appliedRouterIDs is.
func routerIDs(s *state) map[string]igpRouterID {
	out := map[string]igpRouterID{}
	for id, o := range s.ospf {
		out["ospf/"+id] = igpRouterID{o.GetRouterId(), o.GetVrfId()}
	}
	for id, o := range s.ospf6 {
		out["ospf6/"+id] = igpRouterID{o.GetRouterId(), o.GetVrfId()}
	}
	return out
}

// clearChangedRouterIDs runs `clear ip ospf [vrf X] process` or `clear
// ipv6 ospf6 [vrf X] process` for every process whose router id the
// reload just changed (ADR 0059 point 5; measured on FRR 10.7.1: both
// daemons keep the old id and print "run the clear ... process
// command"). A process first seen by this agent life is not cleared:
// its id is what the reload wrote. Called under d.mu after a reload.
func (d *Driver) clearChangedRouterIDs(ctx context.Context) error {
	now := routerIDs(d.st)
	for _, key := range sortedKeys(now) {
		cur := now[key]
		old, known := d.appliedRouterIDs[key]
		if !known || old.routerID == cur.routerID {
			d.appliedRouterIDs[key] = cur
			continue
		}
		cmd := "clear ip ospf"
		if strings.HasPrefix(key, "ospf6/") {
			cmd = "clear ipv6 ospf6"
		}
		if cur.vrf != "" {
			cmd += " vrf " + d.st.dev(cur.vrf)
		}
		cmd += " process"
		if out, err := d.run(ctx, d.cfg.Vtysh, "-c", cmd); err != nil {
			return fmt.Errorf("%s after the router id changed: %w: %s", cmd, err, lastLines(out))
		}
		d.log.Info("routing process cleared for its new router id", "process", key, "router_id", cur.routerID)
		d.appliedRouterIDs[key] = cur
	}
	for key := range d.appliedRouterIDs {
		if _, ok := now[key]; !ok {
			delete(d.appliedRouterIDs, key)
		}
	}
	return nil
}

// missingVrfs is the set of VRFs the stored entities and the placed
// prefixes name whose kernel device the dataplane namespace does not
// hold; nil before Run has opened the namespace (the tests, and an
// agent whose stack is not watching yet), when nothing is held back.
// Called under d.mu.
func (d *Driver) missingVrfs(placed []placedPrefix) map[string]bool {
	d.st.tables = nil
	if d.kn == nil {
		return nil
	}
	present, err := d.kn.Vrfs()
	if err != nil {
		d.log.Warn("vrf devices not listed, rendering every instance", "err", err)
		return nil
	}
	d.st.tables = present
	var missing map[string]bool
	for v := range d.namedVrfs(placed) {
		if _, ok := present[v]; !ok {
			if missing == nil {
				missing = map[string]bool{}
			}
			missing[v] = true
		}
	}
	return missing
}

// dropLeftVrfs removes from FRR the `vrf` node of each VRF a reload
// dropped, once its kernel device is gone; true while one still waits
// for that. FRR makes the node when a process or a static route is
// configured in a VRF and keeps it when they leave: it refuses `no vrf`
// while the device exists, and frr-reload's own attempt in the reload
// that dropped the VRF comes before the Vrf entity's deletion removes
// the device. The node then stayed, `show vrf` reading "inactive
// (configured)", until a user plane restart (osvbng #1075). A waiting
// VRF keeps the driver dirty, so the batch that deletes the device
// commits again and the node goes then. Called under d.mu.
func (d *Driver) dropLeftVrfs(named map[string]bool) bool {
	if len(d.leaving) == 0 {
		return false
	}
	vrfs, err := d.kn.Vrfs()
	if err != nil {
		d.log.Warn("vrf devices not listed, the vrfs that left stay in FRR for now", "err", err)
		return true
	}
	present := make(map[string]bool, len(vrfs))
	for id, t := range vrfs {
		present[kernelnet.VrfDevice(id, t)] = true
	}
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	waiting := false
	for v := range d.leaving {
		if named[v] {
			// Configured again before its device went: FRR's node is
			// the new instance's.
			delete(d.leaving, v)
			continue
		}
		if present[v] {
			waiting = true
			continue
		}
		out, err := d.run(ctx, d.cfg.Vtysh, "-c", "configure terminal", "-c", "no vrf "+v)
		// FRR holding no such node is the removal done: frr-reload's
		// own `no vrf` succeeds when the Vrf entity's deletion reached
		// the device before the reload, which is the order one batch
		// deletes in. Read as a refusal, it kept the driver dirty and
		// asking every tick for good (1.3.1, seen on tests/70).
		if err == nil && strings.Contains(out, "%") && !strings.Contains(out, noChanges) {
			err = errors.New("vtysh refused the command")
		}
		if err != nil {
			d.log.Warn("a vrf that left was not removed from FRR", "vrf", v, "err", err, "detail", lastLines(out))
			waiting = true
			continue
		}
		delete(d.leaving, v)
		d.log.Info("a vrf that left is removed from FRR", "vrf", v)
	}
	return waiting
}

// noChanges is what FRR answers a configuration command that changes
// nothing (FRR 10.7.1 mgmtd: "% Configuration applied with notes: No
// changes found to be committed!").
const noChanges = "No changes found to be committed"

// frrNames is the names FRR holds the given VRFs under (state.dev),
// those whose device is absent left out: the render skipped them.
// Called under d.mu.
func (d *Driver) frrNames(vrfs map[string]bool) map[string]bool {
	names := make(map[string]bool, len(vrfs))
	for v := range vrfs {
		if !d.st.vrfMissing(v) {
			names[d.st.dev(v)] = true
		}
	}
	return names
}

// namedVrfs is the VRFs the stored entities and the placed prefixes
// name, the default instance left out. Called under d.mu.
func (d *Driver) namedVrfs(placed []placedPrefix) map[string]bool {
	named := map[string]bool{}
	for _, i := range d.st.instances {
		named[i.GetVrfId()] = true
	}
	for _, o := range d.st.ospf {
		named[o.GetVrfId()] = true
	}
	for _, o := range d.st.ospf6 {
		named[o.GetVrfId()] = true
	}
	for _, r := range d.st.statics {
		named[r.GetVrfId()] = true
	}
	for _, p := range placed {
		named[p.vrfID] = true
	}
	delete(named, "")
	return named
}

// flip enters the new network lines in one vtysh session, grouped by
// BGP process and family.
func (d *Driver) flip(ctx context.Context, flips []placedPrefix) error {
	args := []string{"-c", "configure terminal"}
	type ctxKey struct {
		asn    uint32
		vrf    string
		family upv1.AddressFamily
	}
	byCtx := map[ctxKey][]placedPrefix{}
	var order []ctxKey
	for _, p := range flips {
		k := ctxKey{p.asn, p.vrfID, p.family}
		if _, ok := byCtx[k]; !ok {
			order = append(order, k)
		}
		byCtx[k] = append(byCtx[k], p)
	}
	for _, k := range order {
		router := fmt.Sprintf("router bgp %d", k.asn)
		if k.vrf != "" {
			router += " vrf " + d.st.dev(k.vrf)
		}
		args = append(args, "-c", router, "-c", "address-family "+families[k.family])
		for _, p := range byCtx[k] {
			// An advertised-only default is originated per neighbor,
			// never a network line (render.go): its flip re-enters
			// those lines, which bgpd applies as the new policy of the
			// default it already announces.
			if p.advertiseOnly && p.prefix.Bits() == 0 {
				for _, l := range d.st.originateLines(p) {
					args = append(args, "-c", l)
				}
				continue
			}
			args = append(args, "-c", networkLine(p))
		}
		args = append(args, "-c", "exit-address-family", "-c", "exit")
	}
	out, err := d.run(ctx, d.cfg.Vtysh, args...)
	if err == nil && strings.Contains(out, "%") {
		// vtysh reports a refused command on its output with a
		// leading percent and may still exit zero.
		err = errors.New("vtysh refused a command")
	}
	if err != nil {
		return fmt.Errorf("in-place network update: %w: %s", err, lastLines(out))
	}
	return nil
}

func (d *Driver) writeConf(path, conf string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("frr configuration: %w", err)
	}
	// FRR's daemons run as the frr user and read the file at start.
	if err := os.WriteFile(path, []byte(conf), 0o644); err != nil {
		return fmt.Errorf("frr configuration: %w", err)
	}
	return nil
}

func lastLines(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) > 5 {
		lines = lines[len(lines)-5:]
	}
	return strings.Join(lines, " | ")
}

// Dirty reports whether something stored has not been committed yet,
// so the agent retries a failed commit.
func (d *Driver) Dirty() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dirty
}

func (d *Driver) GroupErrors() map[string]string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return maps.Clone(d.errs)
}

// Show answers an on-demand read with vtysh's JSON (ADR 0038 point 8):
// never polled, never a control input.
func (d *Driver) Show(ctx context.Context, q *upv1.RoutingShowQuery) (string, error) {
	vrf, err := d.vrfOf(q.GetInstanceId())
	if err != nil {
		return "", err
	}
	in := ""
	if vrf != "" {
		in = " vrf " + vrf
	}
	var cmd string
	switch q.GetKind() {
	case upv1.RoutingShowQuery_KIND_BGP_SUMMARY:
		cmd = "show bgp" + in + " summary json"
	case upv1.RoutingShowQuery_KIND_BGP_NEIGHBORS:
		cmd = "show bgp" + in + " neighbors json"
	case upv1.RoutingShowQuery_KIND_OSPF_NEIGHBORS:
		cmd = "show ip ospf" + in + " neighbor json"
	case upv1.RoutingShowQuery_KIND_OSPFV3_NEIGHBORS:
		cmd = "show ipv6 ospf6" + in + " neighbor json"
	case upv1.RoutingShowQuery_KIND_LDP_NEIGHBORS:
		// ldpd runs in the default VRF alone (LdpInstance names no
		// VRF), so a show in another one has nothing to answer.
		if vrf != "" {
			return "", fmt.Errorf("routing show: ldp runs in the default vrf only, not in %q", vrf)
		}
		cmd = "show mpls ldp neighbor json"
	default:
		return "", fmt.Errorf("routing show: unknown kind %s", q.GetKind())
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := d.run(ctx, d.cfg.Vtysh, "-c", cmd)
	if err != nil {
		return "", fmt.Errorf("%s: %w: %s", cmd, err, lastLines(out))
	}
	return out, nil
}

// vrfOf resolves a network instance name to FRR's name of the VRF its
// processes run in (state.dev); empty names the default instance.
func (d *Driver) vrfOf(instance string) (string, error) {
	if instance == "" {
		return "", nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	var vrf string
	if x, ok := d.st.instances[instance]; ok {
		vrf = x.GetVrfId()
	} else if x, ok := d.st.ospf[instance]; ok {
		vrf = x.GetVrfId()
	} else if x, ok := d.st.ospf6[instance]; ok {
		vrf = x.GetVrfId()
	} else {
		return "", fmt.Errorf("routing show: no routing process for network instance %q on this UP", instance)
	}
	if d.st.vrfMissing(vrf) {
		return "", fmt.Errorf("routing show: the vrf device of network instance %q is not present on this UP", instance)
	}
	return d.st.dev(vrf), nil
}

// instanceVrfs is every VRF this UP routes for: the instances with a
// BGP or OSPF process.
func (d *Driver) instanceVrfs() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	set := map[string]bool{}
	for _, x := range d.st.instances {
		set[x.GetVrfId()] = true
	}
	for _, x := range d.st.ospf {
		set[x.GetVrfId()] = true
	}
	for _, x := range d.st.ospf6 {
		set[x.GetVrfId()] = true
	}
	return sortedKeys(set)
}

// InstanceStatuses is the connectivity of each routed instance (TR-459
// R-36, 6.7.5.4, RT-13; ADR 0066 point 2, SWR-2): connected while its
// kernel table holds a route a dynamic protocol installed and the
// last read found each of its dynamic protocols with a converged
// neighbor (converge.go), isolated otherwise with the reason. A VRF
// whose device is not there yet is isolated, and so is an instance
// whose protocols this agent life has not read yet: an agent that just
// started does not know, and says so for the moment the first read
// takes.
func (d *Driver) InstanceStatuses() []*upv1.NetworkInstanceStatus {
	vrfs := d.instanceVrfs()
	tables := d.tables()
	d.mu.Lock()
	conv, zebraGone := d.conv, d.zebraGone
	d.mu.Unlock()
	out := make([]*upv1.NetworkInstanceStatus, 0, len(vrfs))
	for _, v := range vrfs {
		t, ok := tables[v]
		reason, read := conv[v]
		up := false
		var detail string
		switch {
		case zebraGone:
			// Before the table and the neighbors: with no zebra the
			// kernel keeps every route it had, since nothing sweeps
			// them until a zebra starts, and ospfd and bgpd keep
			// their neighbors, so both would say connected for as
			// long as watchfrr waits to restart it (osvbng #981: 375 s
			// reported UP on a zebra that died twice).
			detail = "zebra is not running"
		case !ok:
			detail = "the instance's vrf device is not present"
		case !d.tracker.Connected(t):
			detail = "no route from a dynamic protocol in the instance's table"
		case !read:
			detail = "the routing protocols' neighbors have not been read yet"
		case reason != "":
			detail = reason
		default:
			up, detail = true, "routing protocols converged, routes from a dynamic protocol present"
		}
		out = append(out, &upv1.NetworkInstanceStatus{VrfId: v, Healthy: up, Detail: detail})
	}
	return out
}

// instanceReport is one instance's status as last handed to the agent:
// the detail is a group's NOT_READY reason on the CP (ADR 0066 point
// 1), so a changed reason is a change to report.
type instanceReport struct {
	healthy bool
	detail  string
}

// tables maps VRF ids to kernel table ids, the default instance to the
// main table.
func (d *Driver) tables() map[string]uint32 {
	out := map[string]uint32{"": kernelnet.MainTable}
	d.mu.Lock()
	kn := d.kn
	d.mu.Unlock()
	if kn == nil {
		return out
	}
	vrfs, err := kn.Vrfs()
	if err != nil {
		return out
	}
	for name, t := range vrfs {
		out[name] = t
	}
	return out
}

// Run watches the kernel RIB of the dataplane namespace until ctx
// ends, and reports a change of any instance's connectivity at once
// (R-36: as soon as the status changes). The namespace is the
// entrypoint's; Run waits for it.
func (d *Driver) Run(ctx context.Context) error {
	kn, err := kernelnet.Open(d.cfg.Netns)
	if err != nil {
		return err
	}
	defer kn.Close()
	d.mu.Lock()
	d.kn = kn
	d.mu.Unlock()
	// Ends with this Run, so a Run the agent retries never leaves a
	// second watcher behind.
	wctx, stopDaemons := context.WithCancel(ctx)
	defer stopDaemons()
	go d.watchDaemons(wctx)
	go d.watchConvergence(wctx)
	go d.watchFlood(wctx, kn)
	kn.WatchRoutes(ctx, d.tracker.Reset, d.onRoute)
	return ctx.Err()
}

// onRoute is the kernel route watch's callback: the tracker's edge is
// reported at once, and the event asks for a read of the protocols
// when it may have changed their answer.
func (d *Driver) onRoute(ev kernelnet.RouteEvent) {
	if ev.Protocol == kernelnet.SubscriberRouteProtocol && !ev.Add {
		d.lostSubscriberRoute(ev)
	}
	edge := d.tracker.Apply(ev)
	if edge {
		if !d.tracker.Connected(ev.Table) {
			d.tableEmptied(ev.Table)
		}
		d.reportIfChanged()
	}
	// A dynamic route arriving is the moment a protocol may have
	// converged, and one leaving is the moment a neighbor may have
	// been lost (ADR 0067 point 6, SWR-16; TR-459 R-118: the report is
	// due as soon as the status changes): a protocol that drops its
	// last neighbor withdraws its routes, and the period alone found
	// that up to five seconds later. A full table's arrivals ask for
	// nothing once every instance has converged, and its withdrawals
	// are held to one read a second by the watcher.
	if edge || (kernelnet.IsDynamic(ev.Protocol) && (!ev.Add || d.waiting())) {
		d.kick()
	}
}

// reportIfChanged tells the agent when a routed instance's status
// differs from the last report; a table change for an instance this UP
// does not route for reports nothing.
func (d *Driver) reportIfChanged() {
	changed := false
	for _, s := range d.InstanceStatuses() {
		cur := instanceReport{s.GetHealthy(), s.GetDetail()}
		d.mu.Lock()
		prev, ok := d.reported[s.GetVrfId()]
		if !ok || prev != cur {
			d.reported[s.GetVrfId()] = cur
			changed = true
		}
		d.mu.Unlock()
	}
	if changed {
		d.changed()
	}
}
