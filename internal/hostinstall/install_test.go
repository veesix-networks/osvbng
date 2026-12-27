// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package hostinstall

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/veesix-networks/osvbng/internal/bundle"
	"github.com/veesix-networks/osvbng/internal/hostupdate"
)

// box is a scripted host: every command the installer runs is
// recorded and answered, and fail makes a command fail by prefix.
type box struct {
	t     *testing.T
	calls []string
	fail  map[string]bool
	uid   string
	route string
	// held are the packages dpkg-query answers as installed.
	held map[string]bool
}

func (b *box) Run(_ context.Context, _ time.Duration, name string, args ...string) ([]byte, error) {
	// apt as the updater runs it, with no archive, reads as apt-get and
	// its own arguments; one that would reach an archive fails the test.
	if name == "env" && len(args) > 8 && args[1] == "apt-get" {
		if args[3] != "Dir::Etc::SourceList=/dev/null" || args[5] != "Dir::Etc::SourceParts=/dev/null" {
			b.t.Fatalf("apt reaches an archive: %v", args)
		}
		name, args = "apt-get", args[8:]
	}
	call := name + " " + strings.Join(args, " ")
	b.calls = append(b.calls, call)
	for prefix := range b.fail {
		if strings.HasPrefix(call, prefix) {
			return []byte("line 1\nline 2\nline 3\nline 4\nline 5\nline 6\nline 7\nline 8\nline 9\nscripted failure"), errors.New("exit status 1")
		}
	}
	switch name {
	case "id":
		return []byte(b.uid + "\n"), nil
	case "ip":
		return []byte(b.route), nil
	case "dpkg-query":
		var out strings.Builder
		for _, n := range args[3:] {
			if b.held[n] {
				out.WriteString(n + " 1.2.0 installed\n")
			}
		}
		return []byte(out.String() + "dpkg-query: no packages found matching x\n"), errors.New("exit status 1")
	case "systemctl":
		if args[0] == "is-active" {
			return []byte("active\n"), nil
		}
	}
	return nil, nil
}

func (b *box) called(prefix string) bool {
	for _, c := range b.calls {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

// world is a box, a root tree with a fake sysfs, a signed bundle and
// the Env that points Main at them.
type world struct {
	t      *testing.T
	b      *box
	env    Env
	root   string
	bundle string
}

func newWorld(t *testing.T) *world {
	t.Helper()
	dir := t.TempDir()
	root := filepath.Join(dir, "root")
	// Three interfaces: the management one, a virtio one and a
	// ConnectX port, and an Intel port on its kernel driver.
	nic := func(name, driver, device string) {
		net := filepath.Join(root, "sys/class/net", name)
		os.MkdirAll(net, 0o755)
		os.WriteFile(filepath.Join(net, "operstate"), []byte("up\n"), 0o644)
		dev := filepath.Join(root, "sys/devices", device)
		os.MkdirAll(dev, 0o755)
		os.Symlink(filepath.Join(root, "sys/bus/drivers", driver), filepath.Join(dev, "driver"))
		os.Symlink(dev, filepath.Join(net, "device"))
		if pciRE.MatchString(device) {
			os.MkdirAll(filepath.Join(root, "sys/bus/pci/devices"), 0o755)
			os.Symlink(dev, filepath.Join(root, "sys/bus/pci/devices", device))
		}
	}
	nic("eno1", "igb", "0000:02:00.0")
	nic("ens4", "virtio_net", "virtio1")
	nic("enp1s0", "mlx5_core", "0000:01:00.0")
	nic("enp3s0", "ixgbe", "0000:03:00.0")
	for _, cpu := range []string{"cpu0", "cpu1", "cpu2", "cpu3", "cpufreq"} {
		os.MkdirAll(filepath.Join(root, "sys/devices/system/cpu", cpu), 0o755)
	}
	os.MkdirAll(filepath.Join(root, "proc"), 0o755)
	os.WriteFile(filepath.Join(root, "proc/cmdline"), []byte("BOOT_IMAGE=/vmlinuz ro quiet\n"), 0o644)

	priv, pub, _ := bundle.GenerateKey()
	keys := filepath.Join(dir, "keys")
	os.Mkdir(keys, 0o755)
	os.WriteFile(filepath.Join(keys, "test.pub"), []byte(pub+"\n"), 0o644)
	rel := filepath.Join(dir, "os-release")
	os.WriteFile(rel, []byte("ID=debian\nVERSION_ID=\"13\"\n"), 0o644)

	src := filepath.Join(dir, "src")
	os.Mkdir(src, 0o755)
	in := bundle.Input{Version: "1.2.0", Base: "debian13", Arch: "amd64", DataFormat: 1}
	for _, p := range [][2]string{{"osvbng", bundle.RoleAll}, {"osvbng-cp", bundle.RoleCP}, {"redis-server", bundle.RoleCP},
		{"osvbng-up", bundle.RoleUP}, {"vpp", bundle.RoleUP}} {
		path := filepath.Join(src, p[0]+"_1.2.0_amd64.deb")
		os.WriteFile(path, []byte(p[0]), 0o644)
		in.Debs = append(in.Debs, bundle.Deb{Name: p[0], Version: "1.2.0", Path: path, Role: p[1], License: "AGPL-3.0-or-later"})
	}
	path := filepath.Join(dir, "osvbng.bundle")
	f, _ := os.Create(path)
	if _, err := bundle.Create(f, in); err != nil {
		t.Fatal(err)
	}
	f.Close()
	sig, _ := bundle.Sign(path, priv)
	os.WriteFile(path+bundle.SigSuffix, []byte(sig), 0o644)

	b := &box{t: t, fail: map[string]bool{}, uid: "0", route: "default via 192.0.2.1 dev eno1 proto dhcp\n"}
	now := time.Unix(1_800_000_000, 0)
	return &world{t: t, b: b, root: root, bundle: path, env: Env{
		Update: hostupdate.Env{Sys: b, StateDir: filepath.Join(dir, "update"), KeysDir: keys,
			DataFormatFile: filepath.Join(dir, "FORMAT"), OSRelease: rel,
			Now: func() time.Time { return now }, Sleep: func(d time.Duration) { now = now.Add(d) }},
		Root: root, StatePath: filepath.Join(dir, "state", "install.json"), LogPath: filepath.Join(dir, "log", "install.log")}}
}

func (w *world) install(stdin string, args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := Main(context.Background(), w.env, append([]string{"--bundle", w.bundle}, args...), strings.NewReader(stdin), &out, &errb)
	return code, out.String(), errb.String()
}

func (w *world) answers(a Answers) string {
	w.t.Helper()
	data, _ := json.Marshal(a)
	p := filepath.Join(w.t.TempDir(), "answers.json")
	os.WriteFile(p, data, 0o600)
	return p
}

func (w *world) read(path string) string {
	data, _ := os.ReadFile(filepath.Join(w.root, path))
	return string(data)
}

var boxAnswers = Answers{Role: RoleBox, NodeID: "box-1", LogicalUP: "up-1", CPUs: "1-3",
	Ports:        []Port{{Role: "access0", Device: "0000:01:00.0", Kind: KindDPDK}, {Role: "core0", Device: "ens4", Kind: KindKernel}},
	HugepageSize: "2M", Hugepages: 1024}

// INS-6: with every answer supplied nothing is asked, and the host
// ends with its packages, settings, preparation and services.
func TestAnUnattendedInstallOfABox(t *testing.T) {
	w := newWorld(t)
	code, out, stderr := w.install("", "--answers", w.answers(boxAnswers))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	for _, want := range []string{"[5/5] start the services ok", "osvbng is installed.", "Commit a configuration", "Reboot this host"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output lacks %q: %s", want, out)
		}
	}
	if strings.Contains(out, "[box]") {
		t.Fatalf("a question was asked: %s", out)
	}
	if !w.b.called("systemctl mask vpp.service frr.service") || w.b.called("apt-get update") ||
		!w.b.called("apt-mark hold osvbng osvbng-cp redis-server osvbng-up vpp") ||
		!w.b.called("systemctl daemon-reload") || !w.b.called("update-grub") ||
		!w.b.called("modprobe -a mlx5_ib ib_uverbs") ||
		!w.b.called("systemctl enable --now redis-server.service osvbng-cp.service") ||
		!w.b.called("systemctl enable osvbng-up.service") {
		t.Fatalf("calls %v", w.b.calls)
	}
	var apt string
	for _, c := range w.b.calls {
		if strings.HasPrefix(c, "apt-get install") {
			apt = c
		}
	}
	for _, deb := range []string{"osvbng_1.2.0", "osvbng-cp_1.2.0", "osvbng-up_1.2.0", "vpp_1.2.0"} {
		if !strings.Contains(apt, deb) {
			t.Fatalf("apt was not given %s: %s", deb, apt)
		}
	}
	env := w.read("/etc/osvbng/up.env")
	for _, want := range []string{"OSVBNG_CP=127.0.0.1:9500", "OSVBNG_NODE_ID=box-1", "OSVBNG_DPDK_PORTS=access0:0000:01:00.0",
		"OSVBNG_HOST_PORTS=ens4:core0", "OSVBNG_AUTO_WORKERS=true", "OSVBNG_HUGEPAGE_SIZE=2M", "OSVBNG_HUGEPAGES=2147483648"} {
		if !strings.Contains(env, want) {
			t.Fatalf("up.env lacks %q: %s", want, env)
		}
	}
	if got := w.read("/etc/systemd/system/osvbng-up.service.d/cpus.conf"); !strings.Contains(got, "CPUAffinity=1-3") {
		t.Fatalf("cpus.conf %q", got)
	}
	if got := w.read("/etc/default/grub.d/osvbng.cfg"); !strings.Contains(got, "isolcpus=managed_irq,domain,1-3 nohz_full=1-3 rcu_nocbs=1-3 default_hugepagesz=2M hugepagesz=2M hugepages=1024") {
		t.Fatalf("grub drop-in %q", got)
	}
	// The host has a ConnectX device: its verbs modules, and vfio-pci
	// for any other DPDK port the configuration binds later (ADR 0127).
	if got := w.read("/etc/modules-load.d/osvbng.conf"); got != "mlx5_ib\nib_uverbs\nvfio-pci\n" {
		t.Fatalf("modules %q", got)
	}
	if w.read("/etc/osvbng/cp.env") != "" {
		t.Fatal("a box's cp.env was rewritten: the package's listens on loopback already")
	}
	// The bundle is kept, so the first update can roll back to it.
	if _, err := os.Stat(filepath.Join(w.env.Update.StateDir, "current.bundle")); err != nil {
		t.Fatal(err)
	}
	// INS-3: the log holds the commands.
	log, _ := os.ReadFile(w.env.LogPath)
	if !strings.Contains(string(log), "+ env [DEBIAN_FRONTEND=noninteractive apt-get") || !strings.Contains(string(log), `step "install the packages" done`) {
		t.Fatalf("log %s", log)
	}

	// INS-4: the same command again does nothing and asks nothing.
	w.b.calls = nil
	code, out, _ = w.install("")
	if code != 0 || !strings.Contains(out, "[2/5] install the packages: done earlier") || w.b.called("apt-get") {
		t.Fatalf("rerun %d: %s %v", code, out, w.b.calls)
	}
	// Booted with the command line the install wrote: no reboot asked.
	os.WriteFile(filepath.Join(w.root, "proc/cmdline"), []byte("ro isolcpus=managed_irq,domain,1-3 nohz_full=1-3 rcu_nocbs=1-3 default_hugepagesz=2M hugepagesz=2M hugepages=1024 intel_iommu=on iommu=pt\n"), 0o644)
	os.Remove(w.env.StatePath)
	code, out, _ = w.install("", "--answers", w.answers(boxAnswers))
	if code != 0 || strings.Contains(out, "Reboot") || !strings.Contains(out, "systemctl start osvbng-up") {
		t.Fatalf("after the reboot %d: %s", code, out)
	}
}

// A step that fails names itself and the log, and the rerun starts
// there.
func TestAFailedStepIsContinuedByTheSameCommand(t *testing.T) {
	w := newWorld(t)
	w.b.fail["apt-get install"] = true
	code, out, stderr := w.install("", "--answers", w.answers(boxAnswers))
	if code != 1 || !strings.Contains(out, "[2/5] install the packages FAILED") ||
		!strings.Contains(stderr, `step "install the packages" failed`) || !strings.Contains(stderr, "scripted failure") ||
		strings.Contains(stderr, "line 1\n") || !strings.Contains(stderr, w.env.LogPath) {
		t.Fatalf("exit %d: %s / %s", code, out, stderr)
	}
	w.b.fail = map[string]bool{}
	w.b.calls = nil
	code, out, _ = w.install("")
	if code != 0 || !strings.Contains(out, "[1/5] check the host and the bundle: done earlier") || !w.b.called("apt-get install") {
		t.Fatalf("rerun %d: %s", code, out)
	}
	// Another bundle than the one the steps were done from: the
	// answers stand and the steps run again.
	other := w.bundle + ".copy"
	data, _ := os.ReadFile(w.bundle)
	os.WriteFile(other, data, 0o644)
	sig, _ := os.ReadFile(w.bundle + bundle.SigSuffix)
	os.WriteFile(other+bundle.SigSuffix, sig, 0o644)
	w.bundle = other
	code, out, _ = w.install("")
	if code != 0 || !strings.Contains(out, "[2/5] install the packages ok") {
		t.Fatalf("another bundle %d: %s", code, out)
	}
}

// A bundle damaged between two runs: the check is recorded done, so
// the package step is where the rerun finds out.
func TestABundleDamagedBetweenRunsFailsThePackageStep(t *testing.T) {
	w := newWorld(t)
	w.b.fail["apt-get install"] = true
	w.install("", "--answers", w.answers(boxAnswers))
	w.b.fail = map[string]bool{}
	os.WriteFile(w.bundle, []byte("damaged"), 0o644)
	if code, out, _ := w.install(""); code != 1 || !strings.Contains(out, "[2/5] install the packages FAILED") {
		t.Fatalf("exit %d: %s", code, out)
	}
}

func TestEachCommandThatFailsStopsTheInstall(t *testing.T) {
	for _, fail := range []string{"systemctl mask", "apt-get install", "apt-mark hold", "systemctl daemon-reload", "update-grub", "modprobe",
		"systemctl enable --now", "systemctl is-active", "systemctl enable osvbng-up"} {
		w := newWorld(t)
		w.b.fail[fail] = true
		if code, _, stderr := w.install("", "--answers", w.answers(boxAnswers)); code != 1 || !strings.Contains(stderr, "failed") {
			t.Errorf("%s: exit %d: %s", fail, code, stderr)
		}
	}
}

func TestTheCheckRefusesBeforeAnythingChanges(t *testing.T) {
	// eno1's device, on igb: not a driver osvbng runs under DPDK.
	other := boxAnswers
	other.Ports = []Port{{Role: "access0", Device: "0000:02:00.0", Kind: KindDPDK}}
	absentPCI := boxAnswers
	absentPCI.Ports = []Port{{Role: "access0", Device: "0000:09:00.0", Kind: KindDPDK}}
	absentIf := boxAnswers
	absentIf.Ports = []Port{{Role: "core0", Device: "eth9", Kind: KindKernel}}
	for name, c := range map[string]struct {
		a      Answers
		change func(*world)
		want   string
	}{
		"not root":           {boxAnswers, func(w *world) { w.b.uid = "1000" }, "as root"},
		"an unsigned bundle": {boxAnswers, func(w *world) { os.Remove(w.bundle + bundle.SigSuffix) }, "signature"},
		"another base": {boxAnswers, func(w *world) {
			os.WriteFile(w.env.Update.OSRelease, []byte("ID=ubuntu\nVERSION_ID=\"24.04\"\n"), 0o644)
		}, "this host is ubuntu24.04"},
		"an unsupported port": {other, func(*world) {}, "is on the igb driver, which osvbng does not run under DPDK"},
		"a PCI device absent": {absentPCI, func(*world) {}, "no PCI device 0000:09:00.0"},
		"an interface absent": {absentIf, func(*world) {}, "no interface eth9"},
		"a signed non-bundle": {boxAnswers, func(w *world) {
			priv, pub, _ := bundle.GenerateKey()
			os.WriteFile(w.bundle, []byte("not a bundle"), 0o644)
			sig, _ := bundle.Sign(w.bundle, priv)
			os.WriteFile(w.bundle+bundle.SigSuffix, []byte(sig), 0o644)
			os.WriteFile(filepath.Join(w.env.Update.KeysDir, "other.pub"), []byte(pub+"\n"), 0o644)
		}, "check the host and the bundle"},
	} {
		w := newWorld(t)
		c.change(w)
		code, _, stderr := w.install("", "--answers", w.answers(c.a))
		if code != 1 || !strings.Contains(stderr, c.want) {
			t.Errorf("%s: exit %d: %s", name, code, stderr)
		}
		if w.b.called("apt-get") || w.b.called("systemctl") {
			t.Errorf("%s: the host was changed: %v", name, w.b.calls)
		}
	}
}

// Each file the steps write, made unwritable in turn by a file where
// its directory goes: the step fails and says which.
func TestAFileThatCannotBeWrittenFailsItsStep(t *testing.T) {
	for name, c := range map[string]struct {
		a     Answers
		block string
		want  string
	}{
		"up.env":              {boxAnswers, "etc/osvbng", "write the node's settings"},
		"cp.env":              {Answers{Role: RoleCP, CP: "192.0.2.1"}, "etc/osvbng", "write the node's settings"},
		"the grub drop-in":    {boxAnswers, "etc/default", "prepare the host"},
		"the modules file":    {boxAnswers, "etc/modules-load.d", "prepare the host"},
		"the affinity dropin": {boxAnswers, "etc/systemd", "write the node's settings"},
	} {
		w := newWorld(t)
		os.MkdirAll(filepath.Join(w.root, filepath.Dir(c.block)), 0o755)
		os.WriteFile(filepath.Join(w.root, c.block), nil, 0o644)
		if code, _, stderr := w.install("", "--answers", w.answers(c.a)); code != 1 || !strings.Contains(stderr, c.want) {
			t.Errorf("%s: exit %d: %s", name, code, stderr)
		}
	}
}

// A port already bound to vfio-pci is accepted as it is.
func TestAPortOnVfioIsTakenAsBound(t *testing.T) {
	w := newWorld(t)
	dev := filepath.Join(w.root, "sys/devices/0000:04:00.0")
	os.MkdirAll(dev, 0o755)
	os.Symlink(filepath.Join(w.root, "sys/bus/drivers/vfio-pci"), filepath.Join(dev, "driver"))
	os.Symlink(dev, filepath.Join(w.root, "sys/bus/pci/devices/0000:04:00.0"))
	a := boxAnswers
	a.Ports = []Port{{Role: "access0", Device: "0000:04:00.0", Kind: KindDPDK}}
	if code, _, stderr := w.install("", "--answers", w.answers(a)); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if !w.b.called("modprobe -a mlx5_ib ib_uverbs vfio-pci") ||
		!strings.Contains(w.read("/etc/osvbng/up.env"), "OSVBNG_DPDK_PORTS=access0:0000:04:00.0") {
		t.Fatalf("up.env %q, calls %v", w.read("/etc/osvbng/up.env"), w.b.calls)
	}
}

// An answers file that names an Intel port on its kernel driver binds
// it on the node as a DPDK port: the host is prepared for vfio-pci
// (the module at boot, the IOMMU on the kernel command line, so a
// reboot is asked), and the binding is left to the user plane. Beside
// a ConnectX port both sets of modules are loaded.
func TestAnIntelPortIsPreparedForVfio(t *testing.T) {
	w := newWorld(t)
	a := boxAnswers
	a.Ports = []Port{{Role: "access0", Device: "0000:03:00.0", Kind: KindDPDK}, {Role: "core0", Device: "0000:01:00.0", Kind: KindDPDK}}
	code, out, stderr := w.install("", "--answers", w.answers(a))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if got := w.read("/etc/default/grub.d/osvbng.cfg"); !strings.Contains(got, "hugepages=1024 intel_iommu=on iommu=pt\"") {
		t.Fatalf("grub drop-in %q", got)
	}
	if got := w.read("/etc/modules-load.d/osvbng.conf"); got != "mlx5_ib\nib_uverbs\nvfio-pci\n" || !w.b.called("modprobe -a mlx5_ib ib_uverbs vfio-pci") {
		t.Fatalf("modules %q, calls %v", got, w.b.calls)
	}
	if !strings.Contains(w.read("/etc/osvbng/up.env"), "OSVBNG_DPDK_PORTS=access0:0000:03:00.0;core0:0000:01:00.0") ||
		!strings.Contains(out, "Reboot this host") {
		t.Fatalf("up.env %q, output %s", w.read("/etc/osvbng/up.env"), out)
	}
	// An install from an answers file says where the ports are bound,
	// as the questions' does (#853).
	if !strings.Contains(out, "ports/port/config/device") {
		t.Fatalf("output %s", out)
	}

	// The questions ask for no port (ADR 0127 point 6).
	h := Host{Hostname: "h", CPUs: 4, NICs: []NIC{{Name: "enp3s0", Driver: "ixgbe", PCI: "0000:03:00.0", State: "down"}}}
	asked := &Answers{}
	var qs bytes.Buffer
	if err := Ask(&Prompter{In: bufio.NewReader(strings.NewReader("\n\n\n\n\n\n")), Out: &qs}, asked, h); err != nil {
		t.Fatal(err)
	}
	if len(asked.Ports) != 0 || strings.Contains(qs.String(), "enp3s0") {
		t.Fatalf("answers %+v\n%s", asked, qs.String())
	}
}

func TestAControlPlaneAloneAndAUserPlaneAlone(t *testing.T) {
	w := newWorld(t)
	code, out, stderr := w.install("", "--answers", w.answers(Answers{Role: RoleCP, CP: "192.0.2.10"}))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if got := w.read("/etc/osvbng/cp.env"); !strings.Contains(got, "-listen=192.0.2.10:9500 -cpri-listen=192.0.2.10:9501") ||
		!strings.Contains(got, "-gnmi-listen=127.0.0.1:9339") {
		t.Fatalf("cp.env %q", got)
	}
	if w.b.called("systemctl mask") || w.b.called("update-grub") || w.b.called("systemctl enable osvbng-up") ||
		strings.Contains(out, "user plane") || w.read("/etc/osvbng/up.env") != "" {
		t.Fatalf("a control plane alone touched the user plane: %v / %s", w.b.calls, out)
	}
	for _, c := range w.b.calls {
		if strings.HasPrefix(c, "apt-get install") && (strings.Contains(c, "vpp_") || strings.Contains(c, "osvbng-up_")) {
			t.Fatalf("a control plane alone was given the user plane's debs: %s", c)
		}
	}

	w = newWorld(t)
	up := Answers{Role: RoleUP, CP: "192.0.2.10", NodeID: "site-1", LogicalUP: "up-2", CPUs: "2,3",
		Ports: []Port{{Role: "access0", Device: "ens4", Kind: KindKernel}}}
	code, out, stderr = w.install("", "--answers", w.answers(up))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if got := w.read("/etc/osvbng/up.env"); !strings.Contains(got, "OSVBNG_CP=192.0.2.10:9500") || !strings.Contains(got, "OSVBNG_HUGEPAGES=\n") {
		t.Fatalf("up.env %q", got)
	}
	if w.b.called("systemctl enable --now") || strings.Contains(out, "Commit a configuration") {
		t.Fatalf("a user plane alone started a control plane: %v", w.b.calls)
	}
	if got := w.read("/etc/default/grub.d/osvbng.cfg"); !strings.Contains(got, `isolcpus=managed_irq,domain,2-3 nohz_full=2-3 rcu_nocbs=2-3 intel_iommu=on iommu=pt"`) {
		t.Fatalf("grub drop-in %q", got)
	}
}

// IMG-1: a machine image is the package step of the same install,
// with both roles' packages, no settings and nothing started; the
// host started from it names no bundle, is asked its settings, and
// finishes from the bundle the image kept without apt.
func TestAMachineImageIsThePackagesAndTheNodeFinishesTheInstall(t *testing.T) {
	w := newWorld(t)
	code, out, stderr := w.install("", "--packages-only")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if !strings.Contains(out, "[2/2] install the packages ok") || !strings.Contains(out, "give it its settings: osvbng install") ||
		strings.Contains(out, "[box]") {
		t.Fatalf("output %s", out)
	}
	if !w.b.called("systemctl mask vpp.service frr.service") || w.b.called("update-grub") || w.b.called("systemctl enable") {
		t.Fatalf("calls %v", w.b.calls)
	}
	for _, c := range w.b.calls {
		if !strings.HasPrefix(c, "apt-get install") {
			continue
		}
		for _, deb := range []string{"osvbng_1.2.0", "osvbng-cp_1.2.0", "osvbng-up_1.2.0", "vpp_1.2.0"} {
			if !strings.Contains(c, deb) {
				t.Fatalf("apt was not given %s: %s", deb, c)
			}
		}
	}
	if w.read("/etc/osvbng/up.env") != "" {
		t.Fatal("an image was given a node's settings")
	}
	kept := filepath.Join(w.env.Update.StateDir, "current.bundle")
	state, _ := LoadState(w.env.StatePath)
	if state.Bundle != kept || len(state.Done) != 1 || state.Done[0] != stepPackages {
		t.Fatalf("state %+v", state)
	}

	// The host started from the image: the file the image was made
	// from is gone, and it holds every package.
	os.Remove(w.bundle)
	w.b.calls = nil
	w.b.held = map[string]bool{"osvbng": true, "osvbng-cp": true, "redis-server": true, "osvbng-up": true, "vpp": true}
	node := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := Main(context.Background(), w.env, args, strings.NewReader(""), &out, &errb)
		return code, out.String(), errb.String()
	}
	code, out, stderr = node("--answers", w.answers(boxAnswers))
	if code != 0 {
		t.Fatalf("the node step: exit %d: %s", code, stderr)
	}
	if !strings.Contains(out, "[1/5] check the host and the bundle ok") || !strings.Contains(out, "[2/5] install the packages: done earlier") ||
		!strings.Contains(out, "[5/5] start the services ok") {
		t.Fatalf("the node step: %s", out)
	}
	if w.b.called("apt-get") {
		t.Fatalf("a box from the image ran apt: %v", w.b.calls)
	}
	if !strings.Contains(w.read("/etc/osvbng/up.env"), "OSVBNG_NODE_ID=box-1") {
		t.Fatal("no settings written")
	}

	// A control plane alone sheds the user plane's packages, a user
	// plane alone the control plane's, what each needed with them, so
	// `osvbng update` reads the role the host has.
	for role, want := range map[string]string{
		RoleCP: "dpkg --remove osvbng-up vpp",
		RoleUP: "dpkg --remove osvbng-cp redis-server",
	} {
		os.Remove(w.env.StatePath)
		state := &State{Bundle: kept, Done: []string{stepPackages}}
		state.Save(w.env.StatePath)
		w.b.calls = nil
		a := Answers{Role: role, CP: "192.0.2.10"}
		if role == RoleUP {
			a = Answers{Role: role, CP: "192.0.2.10", NodeID: "site-1", LogicalUP: "up-2", CPUs: "2,3",
				Ports: []Port{{Role: "access0", Device: "ens4", Kind: KindKernel}}}
		}
		if code, _, stderr := node("--answers", w.answers(a)); code != 0 || !w.b.called(want) {
			t.Fatalf("%s from the image: exit %d: %s %v", role, code, stderr, w.b.calls)
		}
	}
	// A removal that fails stops the install at that step.
	os.Remove(w.env.StatePath)
	(&State{Bundle: kept, Done: []string{stepPackages}}).Save(w.env.StatePath)
	w.b.fail["dpkg --remove"] = true
	if code, _, stderr := node("--answers", w.answers(Answers{Role: RoleCP, CP: "192.0.2.10"})); code != 1 ||
		!strings.Contains(stderr, `step "write the node's settings" failed`) {
		t.Fatalf("a failed removal: exit %d: %s", code, stderr)
	}

	// A packages-only run that fails says so and keeps nothing done.
	w = newWorld(t)
	w.b.fail["apt-get install"] = true
	if code, _, stderr := w.install("", "--packages-only"); code != 1 || !strings.Contains(stderr, `step "install the packages" failed`) {
		t.Fatalf("a failed packages-only run: exit %d: %s", code, stderr)
	}
}

// The questions, answered on standard input: the role, the node, the
// user plane's name, its CPUs and its hugepages. No port is asked (ADR
// 0127 point 6); the install says where the ports are bound.
func TestTheQuestionsFillTheAnswers(t *testing.T) {
	w := newWorld(t)
	input := "\nbox-9\n\n\n1G\n8\n"
	code, out, stderr := w.install(input)
	if code != 0 {
		t.Fatalf("exit %d: %s\n%s", code, stderr, out)
	}
	if !strings.Contains(out, "ports/port/config/device") || strings.Contains(out, "enp1s0") || !strings.Contains(out, "of this host's 4") {
		t.Fatalf("questions: %s", out)
	}
	st, _ := LoadState(w.env.StatePath)
	a := st.Answers
	if a.Role != RoleBox || a.NodeID != "box-9" || a.LogicalUP != "up-1" || a.CPUs != "1-3" ||
		a.HugepageSize != "1G" || a.Hugepages != 8 || len(a.Ports) != 0 {
		t.Fatalf("answers %+v", a)
	}
	if env := w.read("/etc/osvbng/up.env"); !strings.Contains(env, "OSVBNG_DPDK_PORTS=\n") || !strings.Contains(env, "OSVBNG_HOST_PORTS=\n") {
		t.Fatalf("up.env binds ports nobody named: %s", env)
	}
}

func TestTheQuestionsForEachRoleAndWrongAnswers(t *testing.T) {
	h := Host{Hostname: "h", CPUs: 2, NICs: []NIC{{Name: "enp1s0", Driver: "mlx5_core", PCI: "0000:01:00.0", State: "up"}}}
	ask := func(input string, a *Answers) (string, error) {
		var out bytes.Buffer
		err := Ask(&Prompter{In: bufio.NewReader(strings.NewReader(input)), Out: &out}, a, h)
		return out.String(), err
	}
	// A control plane alone: one more question, an empty answer refused.
	a := &Answers{}
	if out, err := ask("cp\n\n192.0.2.1\n", a); err != nil || a.CP != "192.0.2.1" || !strings.Contains(out, "an address is needed") {
		t.Fatalf("cp: %+v, %v", a, err)
	}
	// A user plane alone, a wrong answer on the way: no default for two
	// CPUs, so it is typed; the hugepages are the defaults.
	a = &Answers{}
	out, err := ask("up\n192.0.2.1\n\n\n1\n0-1\n\n\n", a)
	if err != nil || len(a.Ports) != 0 || a.CPUs != "0-1" || a.HugepageSize != "2M" || a.Hugepages != 1024 {
		t.Fatalf("up: %+v, %v\n%s", a, err, out)
	}
	if !strings.Contains(out, "is one CPU") {
		t.Fatalf("no refusal in %s", out)
	}
	// Wrong hugepage answers.
	a = &Answers{}
	out, err = ask("\n\n\n0-1\n4K\n\nmany\n\n", a)
	if err != nil || a.HugepageSize != "2M" || a.Hugepages != 1024 || !strings.Contains(out, "is not 2M or 1G") || !strings.Contains(out, "is not a count") {
		t.Fatalf("hugepages: %+v, %v\n%s", a, err, out)
	}
	// Input that ends at each question is an error at that question.
	full := "\n\n\n0-1\n\n\n"
	for cut := 0; cut < strings.Count(full, "\n"); cut++ {
		lines := strings.SplitAfter(full, "\n")
		if _, err := ask(strings.Join(lines[:cut], ""), &Answers{}); err == nil {
			t.Errorf("input ending after %d answers was accepted", cut)
		}
	}
	for _, in := range []string{"cp\n", "up\n"} {
		if _, err := ask(in, &Answers{}); err == nil {
			t.Errorf("input ending after %q was accepted", in)
		}
	}
}

func TestAnswersAreRefusedByField(t *testing.T) {
	ok := boxAnswers
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for want, change := range map[string]func(*Answers){
		"role:":           func(a *Answers) { a.Role = "router" },
		"cp:":             func(a *Answers) { a.Role = RoleUP },
		"node_id:":        func(a *Answers) { a.NodeID = "" },
		"logical_up:":     func(a *Answers) { a.LogicalUP = "a b" },
		"cpus: \"x\"":     func(a *Answers) { a.CPUs = "x" },
		"runs backwards":  func(a *Answers) { a.CPUs = "5-2" },
		"is one CPU":      func(a *Answers) { a.CPUs = "3" },
		"ports: role":     func(a *Answers) { a.Ports = []Port{{Role: "", Device: "ens4", Kind: KindKernel}} },
		"twice":           func(a *Answers) { a.Ports = append(a.Ports, a.Ports[1]) },
		"PCI address":     func(a *Answers) { a.Ports = []Port{{Role: "a", Device: "ens4", Kind: KindDPDK}} },
		"ports: a: \"":    func(a *Answers) { a.Ports = []Port{{Role: "a", Device: "", Kind: KindKernel}} },
		"not dpdk or":     func(a *Answers) { a.Ports = []Port{{Role: "a", Device: "ens4", Kind: "sriov"}} },
		"needs hugepages": func(a *Answers) { a.HugepageSize, a.Hugepages = "", 0 },
		"hugepage_size":   func(a *Answers) { a.HugepageSize = "4K" },
		"a count":         func(a *Answers) { a.Hugepages = 0 },
	} {
		a := boxAnswers
		a.Ports = append([]Port(nil), boxAnswers.Ports...)
		change(&a)
		if err := a.Validate(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
	if err := (&Answers{Role: RoleCP}).Validate(); err == nil {
		t.Error("a control plane alone without its address was accepted")
	}
}

// Ctrl-C at a question ends the install: the terminal's read never
// returns by itself, and the command must not wait on it.
func TestAnInterruptAtAQuestionEndsTheInstall(t *testing.T) {
	w := newWorld(t)
	terminal, typing := io.Pipe()
	defer typing.Close()
	ctx, cancel := context.WithCancel(context.Background())
	var out, errb bytes.Buffer
	code := make(chan int, 1)
	go func() {
		code <- Main(ctx, w.env, []string{"--bundle", w.bundle}, terminal, &out, &errb)
	}()
	// An empty write returns once the question's read has it: the
	// install is then waiting at its first question.
	typing.Write(nil)
	cancel()
	select {
	case got := <-code:
		if got != 1 || !strings.Contains(errb.String(), "interrupted at a question") {
			t.Fatalf("exit %d: %s", got, errb.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the install still waits at its question after the interrupt")
	}
	if w.b.called("apt-get") {
		t.Fatalf("an interrupted install went on: %v", w.b.calls)
	}
}

func TestTheCommandRefusesBadInvocationsAndFiles(t *testing.T) {
	w := newWorld(t)
	run := func(args ...string) (int, string) {
		var out, errb bytes.Buffer
		return Main(context.Background(), w.env, args, strings.NewReader(""), &out, &errb), errb.String()
	}
	for _, args := range [][]string{{"--nope"}, {"--bundle", w.bundle, "extra"}, {"--packages-only"},
		{"--bundle", w.bundle, "--packages-only", "--answers", "a.json"}} {
		if code, stderr := run(args...); code != 2 || !strings.Contains(stderr, "usage: osvbng install") {
			t.Errorf("%v: exit %d: %s", args, code, stderr)
		}
	}
	if code, stderr := run(); code != 1 || !strings.Contains(stderr, "no bundle was named") {
		t.Errorf("no bundle on a host that keeps none: exit %d: %s", code, stderr)
	}
	bad := filepath.Join(t.TempDir(), "bad.json")
	os.WriteFile(bad, []byte("{"), 0o600)
	invalid := w.answers(Answers{Role: "router"})
	for name, args := range map[string][]string{
		"an answers file absent":   {"--answers", bad + ".absent"},
		"an answers file damaged":  {"--answers", bad},
		"answers that do not hold": {"--answers", invalid},
		"no answers and no input":  nil,
	} {
		if code, _, stderr := w.install("", args...); code != 1 || stderr == "" {
			t.Errorf("%s: exit %d: %s", name, code, stderr)
		}
	}
	// Files the install cannot use, each in turn.
	good := w.answers(boxAnswers)
	for name, damage := range map[string]func(*world){
		"a damaged state": func(w *world) {
			os.MkdirAll(filepath.Dir(w.env.StatePath), 0o700)
			os.WriteFile(w.env.StatePath, []byte("{"), 0o600)
		},
		"a state that is a dir":  func(w *world) { os.MkdirAll(w.env.StatePath+".tmp/x", 0o700) },
		"a log directory":        func(w *world) { os.WriteFile(filepath.Dir(w.env.LogPath), nil, 0o600) },
		"a log that is a dir":    func(w *world) { os.MkdirAll(w.env.LogPath, 0o700) },
		"a key that is not one":  func(w *world) { os.WriteFile(filepath.Join(w.env.Update.KeysDir, "bad.pub"), []byte("x"), 0o644) },
		"no room for the bundle": func(w *world) { os.WriteFile(w.env.Update.StateDir, nil, 0o600) },
	} {
		w := newWorld(t)
		damage(w)
		if code, _, stderr := w.install("", "--answers", good); code != 1 || stderr == "" {
			t.Errorf("%s: exit %d: %s", name, code, stderr)
		}
	}
	if e := HostEnv(); e.StatePath == "" || e.LogPath == "" || e.Update.StateDir == "" {
		t.Fatalf("host env %+v", e)
	}
	_ = base64.StdEncoding
}

// ADR 0111 point 1: a role given to several devices of one kind is
// one port, written as one binding with its devices joined in the
// order the answers give them; the devices of one port are of one
// kind.
func TestARoleOnSeveralDevicesIsOneBinding(t *testing.T) {
	w := newWorld(t)
	a := boxAnswers
	a.Ports = []Port{
		{Role: "access0", Device: "0000:03:00.0", Kind: KindDPDK},
		{Role: "core0", Device: "ens4", Kind: KindKernel},
		{Role: "access0", Device: "0000:01:00.0", Kind: KindDPDK},
		{Role: "core0", Device: "ens5", Kind: KindKernel},
	}
	ens5 := filepath.Join(w.root, "sys/class/net/ens5")
	os.MkdirAll(ens5, 0o755)
	os.WriteFile(filepath.Join(ens5, "operstate"), []byte("up\n"), 0o644)
	if code, _, stderr := w.install("", "--answers", w.answers(a)); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	env := w.read("/etc/osvbng/up.env")
	for _, want := range []string{"OSVBNG_DPDK_PORTS=access0:0000:03:00.0+0000:01:00.0\n", "OSVBNG_HOST_PORTS=ens4+ens5:core0\n"} {
		if !strings.Contains(env, want) {
			t.Fatalf("up.env lacks %q:\n%s", want, env)
		}
	}
	mixed := boxAnswers
	mixed.Ports = []Port{{Role: "access0", Device: "0000:03:00.0", Kind: KindDPDK}, {Role: "access0", Device: "ens4", Kind: KindKernel}}
	if err := mixed.Validate(); err == nil || !strings.Contains(err.Error(), "of one kind") {
		t.Fatalf("a port of both kinds: %v", err)
	}
}

// CPU 0 alone is no user plane: the kernel keeps its own time there
// (hostprep). The answers' own check counts a list's entries, so CPU 0
// named twice is two CPUs to it, and the refusal is the preparation
// step's, before anything of the host is written.
func TestAUserPlaneOnCPUZeroAloneFailsThePreparation(t *testing.T) {
	w := newWorld(t)
	a := boxAnswers
	a.CPUs = "0,0"
	code, _, stderr := w.install("", "--answers", w.answers(a))
	if code != 1 || !strings.Contains(stderr, "prepare the host") || !strings.Contains(stderr, "CPU 0 alone cannot be isolated") {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if _, err := os.Stat(filepath.Join(w.root, "etc/default/grub.d/osvbng.cfg")); err == nil {
		t.Fatal("a kernel command line was written")
	}
}
