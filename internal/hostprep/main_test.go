// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package hostprep

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// recorder is the host's commands: each call kept, and an error to
// answer with.
type recorder struct {
	calls []string
	err   error
}

func (r *recorder) Run(_ context.Context, _ time.Duration, name string, args ...string) ([]byte, error) {
	r.calls = append(r.calls, strings.TrimSpace(name+" "+strings.Join(args, " ")))
	return []byte("grub said so"), r.err
}

func host(t *testing.T, h Host, args ...string) (string, string, int, *recorder) {
	t.Helper()
	sys := &recorder{}
	var out, errw bytes.Buffer
	code := Main(context.Background(), Env{Sys: sys, Root: h.Root}, args, &out, &errw)
	return out.String(), errw.String(), code, sys
}

// HOST-11: the first run writes the drop-in, regenerates GRUB's
// configuration and asks for the reboot; the same command again
// changes nothing; on the kernel booted with it nothing is left.
func TestPrepareWritesOnceAndSaysWhenToReboot(t *testing.T) {
	h := tree(t, eightThreads(map[string]string{"/etc/default/grub": "", "/proc/cmdline": "ro quiet"}))
	args := []string{"prepare", "--cpus", "1-2", "--hugepages", "1024"}
	want := "isolcpus=managed_irq,domain,1-2,5-6 nohz_full=1-2,5-6 rcu_nocbs=1-2,5-6 irqaffinity=0,3-4,7 default_hugepagesz=2M hugepagesz=2M hugepages=1024"

	out, errw, code, sys := host(t, h, args...)
	if code != 0 || !strings.Contains(out, "Wrote "+DropIn+": "+want) || !strings.Contains(out, "Reboot this host") {
		t.Fatalf("first run %d: %s%s", code, out, errw)
	}
	if len(sys.calls) != 1 || sys.calls[0] != "update-grub" {
		t.Fatalf("commands %v", sys.calls)
	}
	if got := h.read(DropIn); !strings.Contains(got, `GRUB_CMDLINE_LINUX_DEFAULT="$GRUB_CMDLINE_LINUX_DEFAULT `+want+`"`) {
		t.Fatalf("drop-in %q", got)
	}

	out, _, code, sys = host(t, h, args...)
	if code != 0 || !strings.Contains(out, "already says") || len(sys.calls) != 0 {
		t.Fatalf("second run %d: %s %v", code, out, sys.calls)
	}

	os.WriteFile(filepath.Join(h.Root, "proc/cmdline"), []byte("ro quiet "+want+"\n"), 0o644)
	out, _, code, _ = host(t, h, args...)
	if code != 0 || strings.Contains(out, "Reboot") || !strings.Contains(out, "nothing more to do") {
		t.Fatalf("after the reboot %d: %s", code, out)
	}
}

// HOST-12: a host without GRUB is given the line and nothing is
// written; --print does the same on any host.
func TestPrepareWritesNothingWithoutGRUB(t *testing.T) {
	h := tree(t, eightThreads(nil))
	_, errw, code, sys := host(t, h, "prepare", "--cpus", "1-2")
	if code != 1 || !strings.Contains(errw, "no /etc/default/grub") || !strings.Contains(errw, "isolcpus=managed_irq,domain,1-2,5-6") || len(sys.calls) != 0 {
		t.Fatalf("%d: %s %v", code, errw, sys.calls)
	}
	out, _, code, sys := host(t, h, "prepare", "--cpus", "1-2", "--print", "--iommu")
	if code != 0 || out != "isolcpus=managed_irq,domain,1-2,5-6 nohz_full=1-2,5-6 rcu_nocbs=1-2,5-6 irqaffinity=0,3-4,7 intel_iommu=on iommu=pt\n" || len(sys.calls) != 0 {
		t.Fatalf("%d: %q %v", code, out, sys.calls)
	}
	if _, err := os.Stat(filepath.Join(h.Root, DropIn)); err == nil {
		t.Fatal("a drop-in was written")
	}
}

// A GRUB that refuses the configuration fails the command with what
// it said.
func TestPrepareFailsWithGRUBsWords(t *testing.T) {
	h := tree(t, eightThreads(map[string]string{"/etc/default/grub": ""}))
	sys := &recorder{err: errors.New("exit status 1")}
	var out, errw bytes.Buffer
	code := Main(context.Background(), Env{Sys: sys, Root: h.Root}, []string{"prepare", "--cpus", "1-2"}, &out, &errw)
	if code != 1 || !strings.Contains(errw.String(), "update-grub: exit status 1: grub said so") {
		t.Fatalf("%d: %s", code, errw.String())
	}
}

// HOST-9: for a guest's CPUs the pinning is printed: a virtual CPU a
// CPU named, the emulator on what is left to the host, the memory on
// hugepages.
func TestPrepareForAGuestPrintsItsPinning(t *testing.T) {
	h := tree(t, eightThreads(nil))
	out, errw, code, _ := host(t, h, "prepare", "--cpus", "1-3", "--hugepages", "8", "--hugepage-size", "1G", "--guest", "--print")
	if code != 0 {
		t.Fatalf("%d: %s", code, errw)
	}
	for _, want := range []string{
		"hugepagesz=1G hugepages=8",
		"<vcpu placement='static'>3</vcpu>",
		"<vcpupin vcpu='0' cpuset='1'/>", "<vcpupin vcpu='2' cpuset='3'/>",
		"<emulatorpin cpuset='0,4'/>",
		"<page size='1048576' unit='KiB'/>", "<locked/>",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	// Without hugepages the memory is not spoken of.
	out, _, _, _ = host(t, h, "prepare", "--cpus", "1-3", "--guest", "--print")
	if strings.Contains(out, "memoryBacking") {
		t.Fatalf("memory backing without hugepages:\n%s", out)
	}
}

// HOST-13: check exits 0 and says so on a prepared host, and 1 with
// each finding and the command that prepares it on any other.
func TestCheckReportsAndExits(t *testing.T) {
	bare := tree(t, eightThreads(map[string]string{"/proc/cmdline": "ro"}))
	out, _, code, _ := host(t, bare, "check", "--cpus", "1-2")
	if code != 1 || !strings.Contains(out, NotIsolated+": ") || !strings.Contains(out, Ticking+": ") ||
		!strings.Contains(out, "osvbng host prepare --cpus 1-2") {
		t.Fatalf("%d: %s", code, out)
	}
	prepared := tree(t, eightThreads(map[string]string{
		"/sys/devices/system/cpu/isolated":  "1-2,5-6",
		"/sys/devices/system/cpu/nohz_full": "1-2,5-6",
	}))
	out, _, code, _ = host(t, prepared, "check", "--cpus", "1-2")
	if code != 0 || out != "CPUs 1-2 are prepared for a user plane.\n" {
		t.Fatalf("%d: %s", code, out)
	}
}

func TestUsage(t *testing.T) {
	h := Host{Root: t.TempDir()}
	for _, args := range [][]string{
		nil, {"tune"}, {"prepare"}, {"check"}, {"check", "--cpus", "1", "extra"},
		{"prepare", "--cpus", "1", "--hugepage-size", "4K"}, {"check", "--cpus", "1", "--guest"},
	} {
		if _, errw, code, _ := host(t, h, args...); code != 2 || !strings.Contains(errw, "osvbng host") {
			t.Errorf("%v: exit %d, %q", args, code, errw)
		}
	}
	if _, errw, code, _ := host(t, h, "check", "--cpus", "x"); code != 2 || !strings.Contains(errw, "not a CPU list") {
		t.Errorf("a bad list: exit %d, %q", code, errw)
	}
	if _, errw, code, _ := host(t, h, "prepare", "--cpus", "x", "--print"); code != 1 || !strings.Contains(errw, "not a CPU list") {
		t.Errorf("a bad list: exit %d, %q", code, errw)
	}
}
