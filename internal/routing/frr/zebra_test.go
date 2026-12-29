// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package frr

import (
	"sync/atomic"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/veesix-networks/osvbng/internal/kernelnet"
)

// ADR 0066 point 2 as amended (osvbng #981): a member whose zebra is
// not running is connected nowhere, whatever its table and its
// protocols say. The kernel keeps every route while no zebra sweeps
// them and ospfd and bgpd keep their neighbors, so the table and the
// neighbor read both say connected for as long as watchfrr waits to
// restart it: 375 s on a zebra that died twice. The read of the
// daemons that finds zebra gone reports every instance with that
// reason, and the one that finds it back reports them as they are.
func TestAMemberWithNoZebraIsConnectedNowhere(t *testing.T) {
	d, f, _ := testDriver(t)
	var changes atomic.Int32
	d.onChange = func() { changes.Add(1) }
	d.st = labState(t)
	d.kn = vrfList{vrfs: map[string]uint32{"internet": 3}}
	for _, table := range []uint32{kernelnet.MainTable, 3} {
		d.tracker.Apply(kernelnet.RouteEvent{Table: table, Dst: "0.0.0.0/0", Protocol: unix.RTPROT_BGP, Add: true})
	}
	converge(t, f)
	f.answers["vtysh show daemons"] = " zebra bgpd ospfd staticd watchfrr\n"
	d.checkDaemons()
	d.readConvergence()
	d.reportIfChanged()
	healthy := func() (n int, detail string) {
		for _, s := range d.InstanceStatuses() {
			if s.GetHealthy() {
				n++
			}
			detail = s.GetDetail()
		}
		return n, detail
	}
	if n, detail := healthy(); n != 2 {
		t.Fatalf("%d instances connected with zebra running, want 2: %s", n, detail)
	}

	// zebra dies; the routes stay in the kernel and the neighbors
	// stay converged.
	before := changes.Load()
	f.answers["vtysh show daemons"] = " bgpd ospfd staticd watchfrr\n"
	d.checkDaemons()
	if n, detail := healthy(); n != 0 || detail != "zebra is not running" {
		t.Fatalf("%d instances connected with no zebra, the last saying %q", n, detail)
	}
	if changes.Load() == before {
		t.Fatal("zebra's going was not reported")
	}

	// A read that fails says nothing of zebra: the last answer stands.
	f.fail["vtysh show daemons"] = true
	d.checkDaemons()
	if n, _ := healthy(); n != 0 {
		t.Fatal("a failed read of the daemons brought zebra back")
	}
	delete(f.fail, "vtysh show daemons")

	before = changes.Load()
	f.answers["vtysh show daemons"] = " zebra bgpd ospfd staticd watchfrr\n"
	d.checkDaemons()
	if n, detail := healthy(); n != 2 {
		t.Fatalf("%d instances connected with zebra back, want 2: %s", n, detail)
	}
	if changes.Load() == before {
		t.Fatal("zebra's return was not reported")
	}
}
