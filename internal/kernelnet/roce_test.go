// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package kernelnet

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// osvbng #939: RDMA is turned off on a device nobody else uses, once, and
// a device somebody uses is left as it is.
func TestGiveUpRoCE(t *testing.T) {
	const pci = "0000:12:00.0"
	saved := []any{roceSysfs, roceGet, roceSet, devlinkReload, netdevUse, netdevUp}
	t.Cleanup(func() {
		roceSysfs, roceGet, roceSet = saved[0].(string), saved[1].(func(string) (bool, error)), saved[2].(func(string, bool) error)
		devlinkReload, netdevUse, netdevUp = saved[3].(func(string) error), saved[4].(func(string) (string, error)), saved[5].(func(string) error)
	})
	gone := errors.New("no such device")
	for _, c := range []struct {
		name          string
		on            bool
		vfs, use      string
		get, reload   error
		did           bool
		want          error
		calls, reason string
	}{
		{name: "off already"},
		{name: "on", on: true, vfs: "0", did: true, calls: "set false,reload,up port0"},
		{name: "a virtual function, which has none of its own", on: true, did: true, calls: "set false,reload,up port0"},
		{name: "with virtual functions", on: true, vfs: "8", want: ErrRoCEInUse, reason: "8 virtual functions"},
		{name: "with an address", on: true, vfs: "0", use: "it has 192.0.2.1", want: ErrRoCEInUse, reason: "192.0.2.1"},
		{name: "a kernel that does not say", get: gone, want: gone},
		{name: "a reload refused", on: true, vfs: "0", reload: gone, want: gone, calls: "set false,reload,set true"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var calls []string
			roceSysfs = t.TempDir()
			dev := filepath.Join(roceSysfs, pci)
			if err := os.MkdirAll(filepath.Join(dev, "net", "port0"), 0o755); err != nil {
				t.Fatal(err)
			}
			if c.vfs != "" {
				if err := os.WriteFile(filepath.Join(dev, "sriov_numvfs"), []byte(c.vfs+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			roceGet = func(string) (bool, error) { return c.on, c.get }
			roceSet = func(_ string, on bool) error {
				calls = append(calls, map[bool]string{true: "set true", false: "set false"}[on])
				return nil
			}
			devlinkReload = func(string) error { calls = append(calls, "reload"); return c.reload }
			netdevUse = func(string) (string, error) { return c.use, nil }
			netdevUp = func(n string) error { calls = append(calls, "up "+n); return nil }
			did, err := GiveUpRoCE(pci)
			if did != c.did || !errors.Is(err, c.want) || c.want == nil && err != nil {
				t.Fatalf("%v, %v", did, err)
			}
			if c.reason != "" && !strings.Contains(err.Error(), c.reason) {
				t.Errorf("%v does not say %q", err, c.reason)
			}
			if got := strings.Join(calls, ","); got != c.calls {
				t.Errorf("did %q, want %q", got, c.calls)
			}
			if on, err := KeepsRoCE(pci); on != c.on || !errors.Is(err, c.get) {
				t.Errorf("KeepsRoCE %v %v", on, err)
			}
		})
	}
}
