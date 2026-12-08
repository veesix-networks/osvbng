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
  bundle create -version V -base B -arch A -data-format N -out FILE
                [-pre HOOK] [-post HOOK] DEB...
      write FILE and FILE.sig, signed with the key in $` + SigningKeyEnv + `
`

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
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *out == "" || fs.NArg() == 0 {
		return fmt.Errorf("create needs -out and at least one deb")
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
		in.Debs = append(in.Debs, Deb{Name: name, Version: version, Path: path})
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
