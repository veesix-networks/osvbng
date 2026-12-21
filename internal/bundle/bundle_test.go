// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package bundle

import (
	"archive/tar"
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fixture writes two debs and both hooks under a temp dir and returns
// the Input that packs them.
func fixture(t *testing.T) (string, Input) {
	t.Helper()
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	return dir, Input{
		Version: "1.2.0", Base: "debian13", Arch: "amd64", DataFormat: 1,
		Debs: []Deb{
			{Name: "osvbng-cp", Version: "1.2.0", Path: write("osvbng-cp_1.2.0_amd64.deb", "cp"), Role: RoleCP, License: "AGPL-3.0-or-later"},
			{Name: "osvbng-up", Version: "1.2.0", Path: write("osvbng-up_1.2.0_amd64.deb", "up"), Role: RoleUP, License: "AGPL-3.0-or-later"},
		},
		Pre:  write("pre.sh", "#!/bin/sh\n"),
		Post: write("post.sh", "#!/bin/sh\nexit 0\n"),
	}
}

func pack(t *testing.T, dir string, in Input) string {
	t.Helper()
	var buf bytes.Buffer
	if _, err := Create(&buf, in); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "release.bundle")
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCreateThenExtractGivesTheSameContents(t *testing.T) {
	dir, in := fixture(t)
	path := pack(t, dir, in)
	out := t.TempDir()
	c, err := Extract(path, out)
	if err != nil {
		t.Fatal(err)
	}
	if c.Manifest.Version != "1.2.0" || len(c.Manifest.Packages) != 2 {
		t.Fatalf("manifest %+v", c.Manifest)
	}
	got, err := os.ReadFile(c.Deb(c.Manifest.Packages[1]))
	if err != nil || string(got) != "up" {
		t.Fatalf("deb content %q, %v", got, err)
	}
	for _, hook := range []string{c.Pre, c.Post} {
		st, err := os.Stat(hook)
		if err != nil || st.Mode().Perm()&0o100 == 0 {
			t.Fatalf("hook %s not executable: %v", hook, err)
		}
	}
}

func TestABundleWithoutHooksExtractsWithNone(t *testing.T) {
	dir, in := fixture(t)
	in.Pre, in.Post = "", ""
	c, err := Extract(pack(t, dir, in), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if c.Pre != "" || c.Post != "" {
		t.Fatalf("hooks %q %q", c.Pre, c.Post)
	}
}

func TestCreateRefusesWhatItCannotRead(t *testing.T) {
	_, in := fixture(t)
	for name, change := range map[string]func(*Input){
		"a missing deb":       func(i *Input) { i.Debs[0].Path = "/nonexistent.deb" },
		"a missing pre hook":  func(i *Input) { i.Pre = "/nonexistent" },
		"a missing post hook": func(i *Input) { i.Post = "/nonexistent" },
		"no version":          func(i *Input) { i.Version = "" },
	} {
		bad := in
		bad.Debs = append([]Deb(nil), in.Debs...)
		change(&bad)
		if _, err := Create(&bytes.Buffer{}, bad); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// failAfter fails the nth write, to reach each write of Create.
type failAfter struct{ n int }

func (f *failAfter) Write(p []byte) (int, error) {
	f.n--
	if f.n < 0 {
		return 0, errors.New("disk full")
	}
	return len(p), nil
}

func TestCreateReportsAWriteFailureWhereverItFalls(t *testing.T) {
	_, in := fixture(t)
	var ok bytes.Buffer
	if _, err := Create(&ok, in); err != nil {
		t.Fatal(err)
	}
	// Every write Create makes fails in turn: the manifest, each deb,
	// each hook and the trailer. The first n that succeeds is one past
	// the last write.
	n := 0
	for ; n < 100; n++ {
		if _, err := Create(&failAfter{n: n}, in); err == nil {
			break
		}
	}
	if n < 8 || n == 100 {
		t.Fatalf("Create made %d writes", n)
	}
}

func TestValidateRefusesEachBrokenManifest(t *testing.T) {
	good := func() *Manifest {
		return &Manifest{Schema: Schema, Version: "1.0.0", Base: "debian13", Arch: "amd64", DataFormat: 1,
			Packages: []Package{{Name: "a", Version: "1", File: "a.deb", SHA256: strings.Repeat("0", 64),
				Role: RoleUP, License: "MIT"}}}
	}
	if err := good().Validate(); err != nil {
		t.Fatal(err)
	}
	// A layout 1 manifest has no roles or licences: the role follows
	// the name as it did then.
	old := good()
	old.Schema, old.Packages[0].Role, old.Packages[0].License = 1, "", ""
	old.Packages = append(old.Packages, Package{Name: "osvbng-cp", Version: "1", File: "cp.deb", SHA256: strings.Repeat("0", 64)},
		Package{Name: "osvbng", Version: "1", File: "o.deb", SHA256: strings.Repeat("0", 64)})
	if err := old.Validate(); err != nil {
		t.Fatal(err)
	}
	if old.Packages[0].Role != RoleUP || old.Packages[1].Role != RoleCP || old.Packages[2].Role != RoleAll {
		t.Fatalf("layout 1 roles %+v", old.Packages)
	}
	for name, change := range map[string]func(*Manifest){
		"a later schema":        func(m *Manifest) { m.Schema = Schema + 1 },
		"no schema":             func(m *Manifest) { m.Schema = 0 },
		"no role":               func(m *Manifest) { m.Packages[0].Role = "" },
		"an unknown role":       func(m *Manifest) { m.Packages[0].Role = "edge" },
		"no licence":            func(m *Manifest) { m.Packages[0].License = "" },
		"no version":            func(m *Manifest) { m.Version = "" },
		"no base":               func(m *Manifest) { m.Base = "" },
		"no architecture":       func(m *Manifest) { m.Arch = "" },
		"no data format":        func(m *Manifest) { m.DataFormat = 0 },
		"no packages":           func(m *Manifest) { m.Packages = nil },
		"a nameless package":    func(m *Manifest) { m.Packages[0].Name = "" },
		"a file with a path":    func(m *Manifest) { m.Packages[0].File = "../a.deb" },
		"no file":               func(m *Manifest) { m.Packages[0].File = "" },
		"a short digest":        func(m *Manifest) { m.Packages[0].SHA256 = "abc" },
		"a package twice":       func(m *Manifest) { m.Packages = append(m.Packages, m.Packages[0]) },
		"a versionless package": func(m *Manifest) { m.Packages[0].Version = "" },
	} {
		m := good()
		change(m)
		if err := m.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// entry is one tar member of a hand-made bundle.
type entry struct {
	name string
	body string
	typ  byte
}

func rawBundle(t *testing.T, entries ...entry) string {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		size := int64(len(e.body))
		if typ != tar.TypeReg {
			size = 0
		}
		if err := tw.WriteHeader(&tar.Header{Name: e.name, Mode: 0o644, Size: size, Typeflag: typ}); err != nil {
			t.Fatal(err)
		}
		if typ == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "raw.bundle")
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func manifestJSON(t *testing.T, change func(*Manifest)) string {
	t.Helper()
	sum, err := fileSHA256(writeTemp(t, "cp"))
	if err != nil {
		t.Fatal(err)
	}
	m := &Manifest{Schema: Schema, Version: "1.0.0", Base: "debian13", Arch: "amd64", DataFormat: 1,
		Packages: []Package{{Name: "osvbng-cp", Version: "1.0.0", File: "cp.deb", SHA256: sum, Role: RoleCP, License: "AGPL-3.0-or-later"}}}
	if change != nil {
		change(m)
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func writeTemp(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestExtractRefusesEachBrokenBundle(t *testing.T) {
	m := manifestJSON(t, nil)
	withPre := manifestJSON(t, func(m *Manifest) { m.Hooks.Pre = strings.Repeat("0", 64) })
	withPost := manifestJSON(t, func(m *Manifest) { m.Hooks.Post = strings.Repeat("0", 64) })
	cases := map[string][]entry{
		"no manifest":                    {{name: "debs/cp.deb", body: "cp"}},
		"two manifests":                  {{name: manifestName, body: m}, {name: manifestName, body: m}},
		"a manifest that is not JSON":    {{name: manifestName, body: "{"}},
		"a manifest that does not hold":  {{name: manifestName, body: `{"schema":99}`}},
		"a deb the manifest lacks":       {{name: manifestName, body: m}, {name: "debs/cp.deb", body: "cp"}, {name: "debs/x.deb", body: "x"}},
		"a deb the bundle lacks":         {{name: manifestName, body: m}},
		"a deb that was altered":         {{name: manifestName, body: m}, {name: "debs/cp.deb", body: "CP"}},
		"an entry outside the layout":    {{name: manifestName, body: m}, {name: "etc/passwd", body: "x"}},
		"a deb in a subdirectory":        {{name: manifestName, body: m}, {name: "debs/a/cp.deb", body: "cp"}},
		"a symlink":                      {{name: manifestName, body: m}, {name: "debs/cp.deb", typ: tar.TypeSymlink}},
		"the same deb twice":             {{name: manifestName, body: m}, {name: "debs/cp.deb", body: "cp"}, {name: "debs/cp.deb", body: "cp"}},
		"a pre hook the bundle lacks":    {{name: manifestName, body: withPre}, {name: "debs/cp.deb", body: "cp"}},
		"a post hook that was altered":   {{name: manifestName, body: withPost}, {name: "debs/cp.deb", body: "cp"}, {name: hookPost, body: "x"}},
		"a pre hook the manifest lacks":  {{name: manifestName, body: m}, {name: "debs/cp.deb", body: "cp"}, {name: hookPre, body: "x"}},
		"a post hook the manifest lacks": {{name: manifestName, body: m}, {name: "debs/cp.deb", body: "cp"}, {name: hookPost, body: "x"}},
	}
	for name, entries := range cases {
		if _, err := Extract(rawBundle(t, entries...), t.TempDir()); err == nil {
			t.Errorf("%s: extracted", name)
		}
	}
}

func TestExtractRefusesAFileItCannotUse(t *testing.T) {
	dir, in := fixture(t)
	path := pack(t, dir, in)
	if _, err := Extract(filepath.Join(dir, "absent.bundle"), t.TempDir()); err == nil {
		t.Error("a missing bundle extracted")
	}
	used := t.TempDir()
	if err := os.Mkdir(filepath.Join(used, "debs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Extract(path, used); err == nil {
		t.Error("extracted into a directory already used")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Cut inside the first deb's content, and inside the manifest.
	for _, n := range []int{700, 1600} {
		cut := filepath.Join(t.TempDir(), "cut.bundle")
		if err := os.WriteFile(cut, data[:n], 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := Extract(cut, t.TempDir()); err == nil {
			t.Errorf("a bundle truncated at %d extracted", n)
		}
	}
	if _, err := Extract(writeTemp(t, "not a tar archive at all, only text that is long enough"), t.TempDir()); err == nil {
		t.Error("a file that is no tar extracted")
	}
}

func TestSignThenVerify(t *testing.T) {
	dir, in := fixture(t)
	path := pack(t, dir, in)
	priv, pub, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	_, otherPub, _ := GenerateKey()
	sig, err := Sign(path, priv)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+SigSuffix, []byte(sig), 0o644); err != nil {
		t.Fatal(err)
	}
	keys := filepath.Join(dir, "keys")
	if err := os.Mkdir(keys, 0o755); err != nil {
		t.Fatal(err)
	}
	// The other key sorts first: the signer's is the second tried.
	os.WriteFile(filepath.Join(keys, "a-old.pub"), []byte(otherPub+"\n"), 0o644)
	os.WriteFile(filepath.Join(keys, "b-new.pub"), []byte(pub+"\n"), 0o644)
	trusted, err := KeysIn(keys)
	if err != nil || len(trusted) != 2 {
		t.Fatalf("keys %d, %v", len(trusted), err)
	}
	if err := Verify(path, trusted); err != nil {
		t.Fatal(err)
	}
	if err := Verify(path, trusted[:1]); err == nil {
		t.Error("verified against a key that did not sign")
	}
	if err := Verify(path, nil); err == nil {
		t.Error("verified with no trusted key")
	}
	// One byte of the bundle changed after signing.
	data, _ := os.ReadFile(path)
	data[len(data)/2] ^= 1
	os.WriteFile(path, data, 0o644)
	if err := Verify(path, trusted); err == nil {
		t.Error("an altered bundle verified")
	}
}

func TestVerifyAndSignRefuseBadInputs(t *testing.T) {
	dir, in := fixture(t)
	path := pack(t, dir, in)
	priv, pub, _ := GenerateKey()
	key, err := ParsePublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	keys := []ed25519.PublicKey{key}
	if err := Verify(path, keys); err == nil {
		t.Error("verified with no signature file")
	}
	os.WriteFile(path+SigSuffix, []byte("not base64!\n"), 0o644)
	if err := Verify(path, keys); err == nil {
		t.Error("verified a signature that is not base64")
	}
	if _, err := Sign(path, "short"); err == nil {
		t.Error("signed with a key that is not one")
	}
	if _, err := Sign(filepath.Join(dir, "absent"), priv); err == nil {
		t.Error("signed a missing bundle")
	}
	// A valid signature file beside a bundle that is gone.
	sig, _ := Sign(path, priv)
	gone := filepath.Join(dir, "gone.bundle")
	os.WriteFile(gone+SigSuffix, []byte(sig), 0o644)
	if err := Verify(gone, keys); err == nil {
		t.Error("verified a missing bundle")
	}
	if _, err := ParsePublicKey("AAAA"); err == nil {
		t.Error("parsed a short public key")
	}
}

// A directory opens and then fails every read, which is how a read
// error is reached without a failing disk.
func TestAPathThatCannotBeReadIsAnError(t *testing.T) {
	dir, in := fixture(t)
	in.Debs[0].Path = dir
	if _, err := Create(&bytes.Buffer{}, in); err == nil {
		t.Error("packed a directory as a deb")
	}
	priv, pub, _ := GenerateKey()
	if _, err := Sign(dir, priv); err == nil {
		t.Error("signed a directory")
	}
	key, _ := ParsePublicKey(pub)
	sig, _ := Sign(in.Pre, priv)
	os.WriteFile(dir+SigSuffix, []byte(sig), 0o644)
	if err := Verify(dir, []ed25519.PublicKey{key}); err == nil {
		t.Error("verified a directory")
	}
}

// A bundle cut inside a deb's content: the header promises more than
// the file holds.
func TestExtractRefusesABundleCutInsideADeb(t *testing.T) {
	dir, in := fixture(t)
	big := filepath.Join(dir, "big_1_amd64.deb")
	if err := os.WriteFile(big, bytes.Repeat([]byte("x"), 64<<10), 0o644); err != nil {
		t.Fatal(err)
	}
	in.Debs = []Deb{{Name: "big", Version: "1", Path: big, Role: RoleUP, License: "MIT"}}
	path := pack(t, dir, in)
	data, _ := os.ReadFile(path)
	cut := filepath.Join(dir, "cut.bundle")
	if err := os.WriteFile(cut, data[:len(data)/2], 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Extract(cut, t.TempDir()); err == nil {
		t.Error("a bundle cut inside a deb extracted")
	}
}

func TestKeysInADirectory(t *testing.T) {
	if keys, err := KeysIn(filepath.Join(t.TempDir(), "absent")); err != nil || len(keys) != 0 {
		t.Fatalf("an absent directory: %d keys, %v", len(keys), err)
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "bad.pub"), []byte("garbage\n"), 0o644)
	if _, err := KeysIn(dir); err == nil {
		t.Error("a file that is no key was accepted")
	}
	dir = t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "dir.pub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := KeysIn(dir); err == nil {
		t.Error("a directory named like a key was accepted")
	}
}
