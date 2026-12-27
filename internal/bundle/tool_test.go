// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package bundle

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeDebField answers dpkg-deb's fields from the file name
// (name_version_arch.deb), so the tool's tests need no dpkg.
func fakeDebField(t *testing.T) {
	t.Helper()
	old := debField
	debField = func(path, field string) (string, error) {
		parts := strings.Split(strings.TrimSuffix(filepath.Base(path), ".deb"), "_")
		if len(parts) != 3 {
			return "", errors.New("not a deb")
		}
		if field == "Package" {
			return parts[0], nil
		}
		if parts[1] == "noversion" {
			return "", errors.New("no version field")
		}
		return parts[1], nil
	}
	t.Cleanup(func() { debField = old })
}

// list writes a package list naming the fixture's two debs and
// returns its path.
func list(t *testing.T, dir, body string) string {
	t.Helper()
	if body == "" {
		body = "# name role licence needed-by\nosvbng-cp  cp  AGPL-3.0-or-later  -\nosvbng-up  up  AGPL-3.0-or-later  -  # a comment\n"
	}
	p := filepath.Join(dir, "packages")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func run(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := Main(args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestKeygenPrintsAPairThatSignsAndVerifies(t *testing.T) {
	code, out, _ := run("keygen")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "private: ") || !strings.HasPrefix(lines[1], "public: ") {
		t.Fatalf("output %q", out)
	}
	if _, err := ParsePublicKey(strings.TrimPrefix(lines[1], "public: ")); err != nil {
		t.Fatal(err)
	}
}

func TestCreateWritesASignedBundle(t *testing.T) {
	fakeDebField(t)
	dir, in := fixture(t)
	priv, pub, _ := GenerateKey()
	t.Setenv(SigningKeyEnv, priv)
	out := filepath.Join(dir, "osvbng.bundle")
	code, stdout, stderr := run("create", "-version", "1.2.0", "-base", "debian13", "-arch", "amd64",
		"-data-format", "1", "-pre", in.Pre, "-post", in.Post, "-packages", list(t, dir, ""), "-out", out,
		in.Debs[0].Path, in.Debs[1].Path)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if !strings.Contains(stdout, "osvbng 1.2.0 for debian13 amd64, 2 packages") {
		t.Fatalf("output %q", stdout)
	}
	key, _ := ParsePublicKey(pub)
	if err := Verify(out, []ed25519.PublicKey{key}); err != nil {
		t.Fatal(err)
	}
	c, err := Extract(out, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if p := c.Manifest.Packages[0]; p.Name != "osvbng-cp" || p.Version != "1.2.0" || p.Role != RoleCP || p.License != "AGPL-3.0-or-later" {
		t.Fatalf("packages %+v", c.Manifest.Packages)
	}
	cmd := filepath.Join(t.TempDir(), "cli.deb")
	if err := CommandDeb(out, cmd); err == nil {
		t.Fatal("found an osvbng deb in a bundle that has none")
	}
}

func TestTheCommandDebIsFoundWithoutTheManifest(t *testing.T) {
	dir, in := fixture(t)
	cli := filepath.Join(dir, "osvbng_1.2.0_amd64.deb")
	os.WriteFile(cli, []byte("the command"), 0o644)
	in.Debs = append(in.Debs, Deb{Name: "osvbng", Version: "1.2.0", Path: cli, Role: RoleAll, License: "AGPL-3.0-or-later"})
	path := pack(t, dir, in)
	dst := filepath.Join(t.TempDir(), "osvbng.deb")
	if err := CommandDeb(path, dst); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(dst); string(got) != "the command" {
		t.Fatalf("got %q", got)
	}
	if err := CommandDeb(filepath.Join(dir, "absent"), dst+"2"); err == nil {
		t.Fatal("read an absent bundle")
	}
	if err := CommandDeb(in.Pre, dst+"3"); err == nil {
		t.Fatal("read a file that is no bundle")
	}
}

func TestTheListDecidesWhatABundleHolds(t *testing.T) {
	fakeDebField(t)
	dir, in := fixture(t)
	priv, _, _ := GenerateKey()
	t.Setenv(SigningKeyEnv, priv)
	out := filepath.Join(dir, "osvbng.bundle")
	for name, c := range map[string]struct {
		list string
		debs []string
		want string
	}{
		"a deb the list lacks":    {"osvbng-cp cp MIT -\n", []string{in.Debs[0].Path, in.Debs[1].Path}, "osvbng-up is not in"},
		"a listed deb not given":  {"", []string{in.Debs[0].Path}, "names osvbng-up, which no deb given is"},
		"a line short of a field": {"osvbng-cp cp MIT\n", []string{in.Debs[0].Path}, "want a name, a role"},
		"an unknown role":         {"osvbng-cp edge MIT -\n", []string{in.Debs[0].Path}, `role "edge"`},
		"a package twice":         {"osvbng-cp cp MIT -\nosvbng-cp cp MIT -\n", []string{in.Debs[0].Path}, "listed twice"},
	} {
		args := append([]string{"create", "-version", "1.2.0", "-base", "debian13", "-arch", "amd64", "-data-format", "1",
			"-packages", list(t, dir, c.list), "-out", out}, c.debs...)
		code, _, stderr := run(args...)
		if code != 1 || !strings.Contains(stderr, c.want) {
			t.Errorf("%s: exit %d: %s", name, code, stderr)
		}
		if _, err := os.Stat(out); err == nil {
			t.Errorf("%s: a bundle was left behind", name)
			os.Remove(out)
		}
	}
	args := []string{"create", "-version", "1.2.0", "-base", "debian13", "-arch", "amd64", "-data-format", "1",
		"-packages", filepath.Join(dir, "absent"), "-out", out, in.Debs[0].Path}
	if code, _, _ := run(args...); code != 1 {
		t.Errorf("an absent list: exit %d", code)
	}
}

func TestTheToolRefusesAndLeavesNoBundle(t *testing.T) {
	fakeDebField(t)
	dir, in := fixture(t)
	priv, _, _ := GenerateKey()
	out := filepath.Join(dir, "osvbng.bundle")
	base := []string{"create", "-version", "1.2.0", "-base", "debian13", "-arch", "amd64", "-data-format", "1",
		"-packages", list(t, dir, "osvbng-cp cp AGPL-3.0-or-later -\n"), "-out", out}
	noVersion := filepath.Join(dir, "x_noversion_amd64.deb")
	os.WriteFile(noVersion, []byte("x"), 0o644)
	cases := []struct {
		name string
		key  string
		args []string
		code int
	}{
		{"no arguments", priv, nil, 2},
		{"an unknown verb", priv, []string{"sign"}, 2},
		{"an unknown flag", priv, []string{"create", "-nope"}, 1},
		{"no deb", priv, base, 1},
		{"no out", priv, []string{"create", in.Debs[0].Path}, 1},
		{"no signing key", "", append(base, in.Debs[0].Path), 1},
		{"a signing key that is not one", "garbage", append(base, in.Debs[0].Path), 1},
		{"a file that is no deb", priv, append(base, in.Pre), 1},
		{"a deb without a version", priv, append(base, noVersion), 1},
		{"a manifest that does not hold", priv, append([]string{"create", "-packages", base[10], "-out", out}, in.Debs[0].Path), 1},
		{"an out that cannot be created", priv, append([]string{"create", "-version", "1.2.0", "-base", "debian13", "-arch", "amd64",
			"-data-format", "1", "-packages", base[10], "-out", filepath.Join(dir, "absent", "b")}, in.Debs[0].Path), 1},
	}
	for _, c := range cases {
		t.Setenv(SigningKeyEnv, c.key)
		if code, _, _ := run(c.args...); code != c.code {
			t.Errorf("%s: exit %d, want %d", c.name, code, c.code)
		}
		if _, err := os.Stat(out); err == nil {
			t.Errorf("%s: a bundle was left behind", c.name)
			os.Remove(out)
		}
	}
	// The signature's file cannot be written: its name is a directory.
	t.Setenv(SigningKeyEnv, priv)
	if err := os.Mkdir(out+SigSuffix, 0o755); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := run(append(base, in.Debs[0].Path)...); code != 1 {
		t.Errorf("an unwritable signature: exit %d", code)
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("an unsigned bundle was left behind")
	}
}

func TestTheBuiltInKeysParse(t *testing.T) {
	if len(releaseKeys) == 0 {
		t.Fatal("no release key is built in")
	}
	for _, line := range releaseKeys {
		if _, err := ParsePublicKey(line); err != nil {
			t.Errorf("%q: %v", line, err)
		}
	}
	if len(ReleaseKeys()) != len(releaseKeys) {
		t.Error("a built-in key was dropped")
	}
}

func TestDebFieldReadsARealDebOrSaysWhy(t *testing.T) {
	if _, err := debField(filepath.Join(t.TempDir(), "absent.deb"), "Package"); err == nil {
		t.Error("a missing deb had a Package field")
	}
	if _, err := exec.LookPath("dpkg-deb"); err != nil {
		t.Skip("no dpkg-deb on this host")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "pkg", "DEBIAN"), 0o755); err != nil {
		t.Fatal(err)
	}
	control := "Package: osvbng-test\nVersion: 1.2.3\nArchitecture: all\nMaintainer: test <test@example.org>\nDescription: test\n"
	if err := os.WriteFile(filepath.Join(dir, "pkg", "DEBIAN", "control"), []byte(control), 0o644); err != nil {
		t.Fatal(err)
	}
	deb := filepath.Join(dir, "t.deb")
	if out, err := exec.Command("dpkg-deb", "--root-owner-group", "-b", filepath.Join(dir, "pkg"), deb).CombinedOutput(); err != nil {
		t.Fatalf("dpkg-deb: %v: %s", err, out)
	}
	if v, err := debField(deb, "Version"); err != nil || v != "1.2.3" {
		t.Fatalf("Version %q, %v", v, err)
	}
}
