// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// ADR 0061 point 9: the NETCONF listener is wired when a host key is
// given and refused at start when nothing could authenticate; a CP
// without the flag serves no NETCONF.
func TestNetconfListenerWiring(t *testing.T) {
	dir := t.TempDir()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	hostKey := filepath.Join(dir, "host_key")
	if err := os.WriteFile(hostKey, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	users := filepath.Join(dir, "users")
	if err := os.WriteFile(users, []byte("ems:ems-s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	base := func(netconfAddr string) []string {
		return []string{"-data", t.TempDir(), "-listen", freePort(t), "-cpri-listen", freePort(t), "-gnmi-listen", freePort(t), "-gnmi-insecure-loopback",
			"-metrics-listen", "", "-redis", "127.0.0.1:1", "-netconf-listen", netconfAddr}
	}
	// A host key with no credentials file and no keys directory.
	l := run(t, append(base(freePort(t)), "-netconf-host-key", hostKey)...)
	if code := l.wait(t); code != 1 || !strings.Contains(l.log(), `"msg":"netconf"`) {
		t.Fatalf("host key alone: exit %d, log:\n%s", code, l.log())
	}
	// The listener serves with the password users, and ends with the CP;
	// the users go to -netconf-users so the loopback gNMI listener the
	// in-pod CLI reaches stays unauthenticated (deploy/helm/README.md).
	addr := freePort(t)
	l = run(t, append(base(addr), "-netconf-host-key", hostKey, "-netconf-users", users)...)
	l.await(t, `"msg":"netconf serving"`, `"listen":"`+addr+`"`)
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("the NETCONF port is not listening: %v", err)
	}
	conn.Close()
	sigterm(t)
	if code := l.wait(t); code != 0 {
		t.Fatalf("stop: exit %d, log:\n%s", code, l.log())
	}
}
