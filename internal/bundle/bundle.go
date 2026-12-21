// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package bundle is the release bundle of ADR 0098 point 4: one tar
// per release holding every deb a host installs, a manifest and
// optional pre and post hooks, with a detached Ed25519 signature
// beside it. release.yml writes one with Create and Sign; `osvbng
// install` and `osvbng update` read one with Verify and Extract and
// never act on a bundle that failed either.
//
// The format is deliberately small. v0's upgrade tarball listed loose
// files with a restart class each and could never carry VPP or FRR;
// here the unit is a deb, and what restarts follows from which
// packages change, so the manifest only has to say what is inside.
package bundle

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Schema is the manifest layout this build writes. It reads every
// layout up to its own, since a rollback hands it an older bundle; a
// later one is refused by name instead of half understood, and is
// applied by the updater in that bundle (ADR 0126 point 8). Layout 2
// added each package's role and licence (ADR 0126 point 2).
const Schema = 2

// The roles a package is installed for.
const (
	RoleAll = "all"
	RoleCP  = "cp"
	RoleUP  = "up"
)

// The entries of the tar, in the order Create writes them. Anything
// else in a bundle is refused.
const (
	manifestName = "manifest.json"
	debsDir      = "debs/"
	hookPre      = "hooks/pre"
	hookPost     = "hooks/post"
)

// Manifest says what a bundle holds.
type Manifest struct {
	Schema int `json:"schema"`
	// Version is the osvbng release, without a leading v.
	Version string `json:"version"`
	// Base and Arch name the distribution and architecture the debs
	// were built for ("debian13", "amd64"); a host of another refuses
	// the bundle before dpkg would.
	Base string `json:"base"`
	Arch string `json:"arch"`
	// DataFormat is the format of the CP's data directory this
	// release's CP writes (ADR 0098 point 7): a rollback to a bundle
	// with a lower one is refused.
	DataFormat int       `json:"data_format"`
	Packages   []Package `json:"packages"`
	// Hooks are the SHA-256 of hooks/pre and hooks/post, empty for a
	// bundle without that hook.
	Hooks Hooks `json:"hooks"`
}

// Package is one deb of the bundle, as dpkg names it.
type Package struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	File    string `json:"file"`
	SHA256  string `json:"sha256"`
	// Role is the hosts that install it: RoleAll, RoleCP or RoleUP.
	Role string `json:"role"`
	// License is as the package's copyright file states it. Empty in a
	// layout 1 bundle.
	License string `json:"license,omitempty"`
}

// layout1Role is the role a layout 1 bundle left to the package's
// name: it carried osvbng's, VPP's and FRR's debs only.
func layout1Role(name string) string {
	switch name {
	case "osvbng":
		return RoleAll
	case "osvbng-cp":
		return RoleCP
	}
	return RoleUP
}

// Hooks holds the hooks' digests.
type Hooks struct {
	Pre  string `json:"pre,omitempty"`
	Post string `json:"post,omitempty"`
}

// Validate refuses a manifest this build cannot act on.
func (m *Manifest) Validate() error {
	switch {
	case m.Schema < 1 || m.Schema > Schema:
		return fmt.Errorf("bundle manifest: schema %d, this build reads schemas 1 to %d", m.Schema, Schema)
	case m.Version == "":
		return errors.New("bundle manifest: no version")
	case m.Base == "" || m.Arch == "":
		return errors.New("bundle manifest: no base or architecture")
	case m.DataFormat < 1:
		return fmt.Errorf("bundle manifest: data format %d", m.DataFormat)
	case len(m.Packages) == 0:
		return errors.New("bundle manifest: no packages")
	}
	seen := map[string]bool{}
	for i, p := range m.Packages {
		if m.Schema == 1 {
			m.Packages[i].Role = layout1Role(p.Name)
			p.Role = m.Packages[i].Role
		}
		switch {
		case p.Role != RoleAll && p.Role != RoleCP && p.Role != RoleUP:
			return fmt.Errorf("bundle manifest: package %s has role %q", p.Name, p.Role)
		case m.Schema > 1 && p.License == "":
			return fmt.Errorf("bundle manifest: package %s has no licence", p.Name)
		case p.Name == "" || p.Version == "":
			return fmt.Errorf("bundle manifest: package %q has no name or version", p.File)
		case p.File == "" || p.File != filepath.Base(p.File):
			return fmt.Errorf("bundle manifest: package %s names file %q", p.Name, p.File)
		case len(p.SHA256) != sha256.Size*2:
			return fmt.Errorf("bundle manifest: package %s has no SHA-256", p.Name)
		case seen[p.Name] || seen[debsDir+p.File]:
			return fmt.Errorf("bundle manifest: package %s is listed twice", p.Name)
		}
		seen[p.Name], seen[debsDir+p.File] = true, true
	}
	return nil
}

// Deb is one package handed to Create: what dpkg calls it and the
// file that holds it.
type Deb struct {
	Name    string
	Version string
	Path    string
	Role    string
	License string
}

// Input is what Create packs. Pre and Post are hook files, empty for
// none.
type Input struct {
	Version    string
	Base       string
	Arch       string
	DataFormat int
	Debs       []Deb
	Pre        string
	Post       string
}

// Create writes a bundle to w and returns its manifest.
func Create(w io.Writer, in Input) (*Manifest, error) {
	m := &Manifest{Schema: Schema, Version: in.Version, Base: in.Base, Arch: in.Arch, DataFormat: in.DataFormat}
	for _, d := range in.Debs {
		sum, err := fileSHA256(d.Path)
		if err != nil {
			return nil, err
		}
		m.Packages = append(m.Packages, Package{Name: d.Name, Version: d.Version, File: filepath.Base(d.Path), SHA256: sum,
			Role: d.Role, License: d.License})
	}
	for _, h := range []struct {
		path string
		sum  *string
	}{{in.Pre, &m.Hooks.Pre}, {in.Post, &m.Hooks.Post}} {
		if h.path == "" {
			continue
		}
		sum, err := fileSHA256(h.path)
		if err != nil {
			return nil, err
		}
		*h.sum = sum
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil { // covskip: a Manifest holds strings and ints only
		return nil, err
	}
	tw := tar.NewWriter(w)
	if err := writeBytes(tw, manifestName, 0o644, data); err != nil {
		return nil, err
	}
	for _, d := range in.Debs {
		if err := writeFile(tw, debsDir+filepath.Base(d.Path), 0o644, d.Path); err != nil {
			return nil, err
		}
	}
	if in.Pre != "" {
		if err := writeFile(tw, hookPre, 0o755, in.Pre); err != nil {
			return nil, err
		}
	}
	if in.Post != "" {
		if err := writeFile(tw, hookPost, 0o755, in.Post); err != nil {
			return nil, err
		}
	}
	return m, tw.Close()
}

func writeBytes(tw *tar.Writer, name string, mode int64, data []byte) error {
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	_, err := tw.Write(data)
	return err
}

func writeFile(tw *tar.Writer, name string, mode int64, path string) error {
	f, err := os.Open(path)
	if err != nil { // covskip: Create hashed this path a moment ago
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil { // covskip: Stat of a file just opened
		return err
	}
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: st.Size(), Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	_, err = io.Copy(tw, f)
	return err
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Contents is an extracted bundle: its manifest and where each part
// was written.
type Contents struct {
	Manifest *Manifest
	// Dir holds the debs, by Package.File.
	Dir string
	// Pre and Post are the hooks' paths, empty for none.
	Pre  string
	Post string
}

// Deb is the path of a package's file.
func (c *Contents) Deb(p Package) string { return filepath.Join(c.Dir, p.File) }

// Extract unpacks the bundle at path into dir, which must exist and
// be empty, and checks everything against the manifest: every deb and
// hook the manifest names is present with its digest, and nothing
// else is. The caller has verified the signature; this is what makes
// a truncated or repacked bundle fail here and not inside dpkg.
func Extract(path, dir string) (*Contents, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	c := &Contents{Dir: filepath.Join(dir, "debs")}
	if err := os.Mkdir(c.Dir, 0o755); err != nil {
		return nil, err
	}
	sums := map[string]string{}
	tr := tar.NewReader(f)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("bundle %s: %w", path, err)
		}
		if hdr.Typeflag != tar.TypeReg {
			return nil, fmt.Errorf("bundle %s: %s is not a regular file", path, hdr.Name)
		}
		var dst string
		mode := os.FileMode(0o644)
		switch {
		case hdr.Name == manifestName:
			if c.Manifest != nil {
				return nil, fmt.Errorf("bundle %s: two manifests", path)
			}
			data, err := io.ReadAll(io.LimitReader(tr, 1<<20))
			if err != nil {
				return nil, fmt.Errorf("bundle %s: %w", path, err)
			}
			m := &Manifest{}
			if err := json.Unmarshal(data, m); err != nil {
				return nil, fmt.Errorf("bundle %s: manifest: %w", path, err)
			}
			if err := m.Validate(); err != nil {
				return nil, err
			}
			c.Manifest = m
			continue
		case hdr.Name == hookPre:
			c.Pre, dst, mode = filepath.Join(dir, "pre"), filepath.Join(dir, "pre"), 0o755
		case hdr.Name == hookPost:
			c.Post, dst, mode = filepath.Join(dir, "post"), filepath.Join(dir, "post"), 0o755
		case strings.HasPrefix(hdr.Name, debsDir) && filepath.Base(hdr.Name) == strings.TrimPrefix(hdr.Name, debsDir):
			dst = filepath.Join(c.Dir, filepath.Base(hdr.Name))
		default:
			return nil, fmt.Errorf("bundle %s: unexpected entry %s", path, hdr.Name)
		}
		sum, err := writeOut(dst, mode, tr)
		if err != nil {
			return nil, fmt.Errorf("bundle %s: %s: %w", path, hdr.Name, err)
		}
		sums[hdr.Name] = sum
	}
	if c.Manifest == nil {
		return nil, fmt.Errorf("bundle %s: no manifest", path)
	}
	want := map[string]string{}
	for _, p := range c.Manifest.Packages {
		want[debsDir+p.File] = p.SHA256
	}
	if c.Manifest.Hooks.Pre != "" {
		want[hookPre] = c.Manifest.Hooks.Pre
	}
	if c.Manifest.Hooks.Post != "" {
		want[hookPost] = c.Manifest.Hooks.Post
	}
	for name, sum := range want {
		got, ok := sums[name]
		if !ok {
			return nil, fmt.Errorf("bundle %s: %s is in the manifest and not in the bundle", path, name)
		}
		if got != sum {
			return nil, fmt.Errorf("bundle %s: %s does not match the manifest's SHA-256", path, name)
		}
	}
	for name := range sums {
		if _, ok := want[name]; !ok {
			return nil, fmt.Errorf("bundle %s: %s is in the bundle and not in the manifest", path, name)
		}
	}
	return c, nil
}

// CommandDeb copies the bundle's own `osvbng` deb to dst without
// reading the manifest, whose layout may be later than this build's
// (ADR 0126 point 8). The caller has verified the signature, so the
// file is the release's. A bundle without one is refused.
func CommandDeb(path, dst string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	tr := tar.NewReader(f)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return fmt.Errorf("bundle %s: no osvbng package", path)
		}
		if err != nil {
			return fmt.Errorf("bundle %s: %w", path, err)
		}
		name := strings.TrimPrefix(hdr.Name, debsDir)
		if hdr.Typeflag == tar.TypeReg && name != hdr.Name && strings.HasPrefix(name, "osvbng_") && strings.HasSuffix(name, ".deb") {
			_, err := writeOut(dst, 0o644, tr)
			return err
		}
	}
}

// writeOut copies one entry to a new file and returns its SHA-256. An
// existing file is refused: a second entry of one name must not
// replace the first after it was hashed.
func writeOut(dst string, mode os.FileMode, r io.Reader) (string, error) {
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(out, h), r); err != nil {
		out.Close()
		return "", err
	}
	if err := out.Close(); err != nil { // covskip: close of a file just written
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
