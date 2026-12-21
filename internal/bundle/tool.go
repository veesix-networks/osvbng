// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package bundle

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
)

// SigningKeyEnv names the environment variable `bundle create` reads
// the private key from: release.yml's secret, never a file in the
// tree and never an argument a process listing would show.
const SigningKeyEnv = "OSVBNG_RELEASE_KEY"

const toolUsage = `usage:
  bundle keygen
      print a new release key pair: the private key for the release
      workflow's secret, the public key for release-keys/
  bundle create -version V -base B -arch A -data-format N -packages LIST
                -out FILE [-pre HOOK] [-post HOOK] DEB...
      write FILE and FILE.sig, signed with the key in $` + SigningKeyEnv + `;
      the debs must be exactly the packages LIST names
      (deploy/deb/packages)
`

// listed is one line of a package list: its role and licence.
type listed struct{ role, license string }

// readList reads a package list (deploy/deb/packages): a package a
// line, its name, role, licence and what needs it, separated by
// spaces, with # comments.
func readList(path string) (map[string]listed, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	out := map[string]listed{}
	for i, line := range strings.Split(string(data), "\n") {
		if j := strings.IndexByte(line, '#'); j >= 0 {
			line = line[:j]
		}
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if len(f) != 4 {
			return nil, fmt.Errorf("%s:%d: want a name, a role, a licence and what needs it", path, i+1)
		}
		if f[1] != RoleAll && f[1] != RoleCP && f[1] != RoleUP {
			return nil, fmt.Errorf("%s:%d: role %q is not all, cp or up", path, i+1, f[1])
		}
		if _, dup := out[f[0]]; dup {
			return nil, fmt.Errorf("%s:%d: %s is listed twice", path, i+1, f[0])
		}
		out[f[0]] = listed{role: f[1], license: f[2]}
	}
	return out, nil
}

// debField reads one control field of a deb. A variable so a test
// does not need dpkg-deb.
var debField = func(path, field string) (string, error) {
	out, err := exec.Command("dpkg-deb", "-f", path, field).Output()
	if err != nil {
		return "", fmt.Errorf("dpkg-deb -f %s %s: %w", path, field, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// Main is cmd/bundle, the release workflow's side of the format.
func Main(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, toolUsage)
		return 2
	}
	switch args[0] {
	case "keygen":
		priv, pub, err := GenerateKey()
		if err != nil { // covskip: GenerateKey fails only with the random source
			fmt.Fprintln(stderr, "bundle:", err)
			return 1
		}
		fmt.Fprintf(stdout, "private: %s\npublic: %s\n", priv, pub)
		return 0
	case "create":
		if err := create(args[1:], stdout, stderr); err != nil {
			fmt.Fprintln(stderr, "bundle:", err)
			return 1
		}
		return 0
	}
	fmt.Fprint(stderr, toolUsage)
	return 2
}

func create(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("bundle create", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var in Input
	fs.StringVar(&in.Version, "version", "", "the osvbng release, without a leading v")
	fs.StringVar(&in.Base, "base", "", "the distribution the debs were built for")
	fs.StringVar(&in.Arch, "arch", "", "the architecture the debs were built for")
	fs.IntVar(&in.DataFormat, "data-format", 0, "the CP data format this release writes")
	fs.StringVar(&in.Pre, "pre", "", "pre hook file")
	fs.StringVar(&in.Post, "post", "", "post hook file")
	out := fs.String("out", "", "the bundle file to write")
	listPath := fs.String("packages", "", "the packages the bundle must hold (deploy/deb/packages)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" || *listPath == "" || fs.NArg() == 0 {
		return fmt.Errorf("create needs -out, -packages and at least one deb")
	}
	list, err := readList(*listPath)
	if err != nil {
		return err
	}
	key := os.Getenv(SigningKeyEnv)
	if key == "" {
		return fmt.Errorf("$%s is not set: a bundle is never written unsigned", SigningKeyEnv)
	}
	for _, path := range fs.Args() {
		name, err := debField(path, "Package")
		if err != nil {
			return err
		}
		version, err := debField(path, "Version")
		if err != nil {
			return err
		}
		l, ok := list[name]
		if !ok {
			return fmt.Errorf("%s is not in %s: a package a bundle carries is added there, in review", name, *listPath)
		}
		in.Debs = append(in.Debs, Deb{Name: name, Version: version, Path: path, Role: l.role, License: l.license})
	}
	given := map[string]bool{}
	for _, d := range in.Debs {
		given[d.Name] = true
	}
	var missing []string
	for name := range list {
		if !given[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("%s names %s, which no deb given is: a package no longer needed is removed there, in review",
			*listPath, strings.Join(missing, ", "))
	}
	f, err := os.Create(*out)
	if err != nil {
		return err
	}
	m, err := Create(f, in)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(*out)
		return err
	}
	sig, err := Sign(*out, key)
	if err != nil {
		os.Remove(*out)
		return err
	}
	if err := os.WriteFile(*out+SigSuffix, []byte(sig), 0o644); err != nil {
		os.Remove(*out)
		return err
	}
	fmt.Fprintf(stdout, "%s: osvbng %s for %s %s, %d packages\n", *out, m.Version, m.Base, m.Arch, len(m.Packages))
	return nil
}
