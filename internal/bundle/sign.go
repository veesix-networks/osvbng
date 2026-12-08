// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package bundle

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// The signature (ADR 0098 point 8) is Ed25519 over a fixed context
// line and the SHA-256 of the bundle's bytes, base64 in a file beside
// the bundle. The context keeps a signature made for anything else
// with the same key from passing as a bundle's; signing the digest
// keeps a bundle of hundreds of megabytes out of memory.
const sigContext = "osvbng release bundle v1\n"

// SigSuffix is what the signature's file name adds to the bundle's.
const SigSuffix = ".sig"

func signedMessage(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil, err
	}
	return h.Sum([]byte(sigContext)), nil
}

// GenerateKey makes a release key pair: the private key and the
// public key, each as one base64 line, the forms Sign and ParsePublicKey
// read.
func GenerateKey() (private, public string, err error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil { // covskip: the system's random source does not fail
		return "", "", err
	}
	return base64.StdEncoding.EncodeToString(priv), base64.StdEncoding.EncodeToString(pub), nil
}

// Sign signs the bundle at path with a private key from GenerateKey
// and returns the signature file's content.
func Sign(path, private string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(private))
	if err != nil || len(raw) != ed25519.PrivateKeySize {
		return "", errors.New("the signing key is not a base64 Ed25519 private key")
	}
	msg, err := signedMessage(path)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(ed25519.Sign(ed25519.PrivateKey(raw), msg)) + "\n", nil
}

// ParsePublicKey reads a public key line.
func ParsePublicKey(line string) (ed25519.PublicKey, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(line))
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return nil, errors.New("not a base64 Ed25519 public key")
	}
	return ed25519.PublicKey(raw), nil
}

// KeysIn reads every *.pub file of dir, each one public key line. A
// directory that does not exist holds no keys; a file that is not a
// key is an error, so a damaged trust directory is seen and not
// silently ignored.
func KeysIn(dir string) ([]ed25519.PublicKey, error) {
	names, err := filepath.Glob(filepath.Join(dir, "*.pub"))
	if err != nil { // covskip: the pattern is constant and well formed
		return nil, err
	}
	sort.Strings(names)
	var keys []ed25519.PublicKey
	for _, name := range names {
		data, err := os.ReadFile(name)
		if err != nil {
			return nil, err
		}
		key, err := ParsePublicKey(string(data))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		keys = append(keys, key)
	}
	return keys, nil
}

// Verify checks the bundle at path against the signature file beside
// it (path plus SigSuffix): it passes when any of keys made the
// signature. More than one key is how a release key is rotated, the
// old and the new both trusted while boxes move across.
func Verify(path string, keys []ed25519.PublicKey) error {
	if len(keys) == 0 {
		return errors.New("no release key is trusted on this host")
	}
	data, err := os.ReadFile(path + SigSuffix)
	if err != nil {
		return fmt.Errorf("the bundle's signature: %w", err)
	}
	sig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(data)))
	if err != nil || len(sig) != ed25519.SignatureSize {
		return fmt.Errorf("%s is not a base64 Ed25519 signature", path+SigSuffix)
	}
	msg, err := signedMessage(path)
	if err != nil {
		return err
	}
	for _, key := range keys {
		if ed25519.Verify(key, msg, sig) {
			return nil
		}
	}
	return fmt.Errorf("%s is not signed by a release key this host trusts", path)
}
