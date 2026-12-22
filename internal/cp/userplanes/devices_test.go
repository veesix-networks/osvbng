// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package userplanes

import (
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
)

// A device the kernel sees reports its link; one on vfio-pci has none
// to report, and says nothing rather than a link down that the
// dataplane has up (#853).
func TestADeviceTheKernelCannotSeeHasNoLink(t *testing.T) {
	got := hostDevices([]*upv1.HostDevice{
		{PciAddress: "0000:04:00.0", KernelName: "enp4s0", Driver: "mlx5_core", LinkUp: true, Port: "core0"},
		{PciAddress: "0000:03:00.0", Driver: "vfio-pci", Port: "access0"},
	})
	seen := got[0]["state"].(map[string]any)
	if up, ok := seen["link-up"]; !ok || up != true || seen["kernel-name"] != "enp4s0" {
		t.Fatalf("the kernel's device: %v", seen)
	}
	vfio := got[1]["state"].(map[string]any)
	if _, ok := vfio["link-up"]; ok || vfio["driver"] != "vfio-pci" || vfio["port"] != "access0" || got[1]["name"] != "0000:03:00.0" {
		t.Fatalf("the device on vfio-pci: %v", vfio)
	}
}
