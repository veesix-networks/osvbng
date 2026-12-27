// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package vpp

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// ADR 0120: what the mirror keeps of a device is asked of the kernel,
// and a namespace that cannot be opened leaves each of those steps
// undone without a word of its own, since the entity that needs the
// namespace reports it: no MAC is carried over, no queue is held and
// no device is removed. A name no kernel device can have has no MAC
// either.
func TestTheMirrorsDevicesWithNoNamespaceToAsk(t *testing.T) {
	d, _ := newEntityDriver(t)
	d.cfg.Netns = "dataplane"
	prev := openKernel
	opens := 0
	openKernel = func(string) (kernel, error) { opens++; return nil, fmt.Errorf("no such namespace") }
	t.Cleanup(func() { openKernel = prev })
	if mac := d.deviceMAC("ci-lo0", true); mac != nil {
		t.Fatalf("a MAC from no namespace: %v", mac)
	}
	d.holdTap("ci-lo0")
	d.dropDevice("ci-lo0")
	if opens != 3 || len(d.taps) != 0 {
		t.Fatalf("opened %d times, holding %v", opens, d.taps)
	}
	if mac := d.deviceMAC("a-name-no-device-can-have", true); mac != nil || opens != 3 {
		t.Fatalf("a MAC for a name no device can have: %v, opened %d times", mac, opens)
	}
}

// vbng #473: the addresses a mirror device holds are read before any
// is written, and a kernel that will not list them refuses the
// interface by name.
func TestAMirrorWhoseAddressesCannotBeListedIsRefused(t *testing.T) {
	d, _, k := mirrorDriver(t)
	k.failHeld = true
	lo := loopbackCI("", "10.255.0.1/32")
	lo.GetCoreInterface().GetLoopback().KernelMirror = true
	if err := d.ApplyEntity("core_interface", "ci-lo0", lo); err == nil || !strings.Contains(err.Error(), "core_interface ci-lo0: injected failure at addresses") {
		t.Fatalf("a device whose addresses cannot be listed: %v", err)
	}
}

// osvbng-vpp patch 0011: the kernel's routes are read again through
// the API of the attachment, and with none there is nothing to ask.
func TestTheKernelsRoutesAreResyncedThroughTheAttachment(t *testing.T) {
	d, api := newEntityDriver(t)
	if err := d.ResyncKernelRoutes(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !contains(api.calls, "lcp_kernel_resync") {
		t.Fatalf("the resync was not asked: %q", api.calls)
	}
	d.mu.Lock()
	d.client = nil
	d.mu.Unlock()
	if err := d.ResyncKernelRoutes(context.Background()); err == nil || !strings.Contains(err.Error(), "not connected to the vpp api") {
		t.Fatalf("a resync with no attachment: %v", err)
	}
}
