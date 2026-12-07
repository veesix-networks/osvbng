// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package netconf

import (
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// osvbng:sensitive over NETCONF (ADR 0061, amendment of 2026-12-02;
// issue #541): a principal that may write the configuration reads a
// secret as stored in get-config and get, so the reply is a
// configuration: fed back whole by copy-config it changes nothing on
// the candidate and nothing on running. The secret is on no log line.
func TestSensitiveLeavesReadAsStoredAndRoundTrip(t *testing.T) {
	r := newRig(t)
	a := r.dial("alice", ssh.Password("alice-s3cret"), true)
	const secret = "hunter2-541"
	secretOf := func() string {
		tree, _ := r.ds.Running()
		n, err := tree.Get(config.MustParsePath("/system/config/secret"))
		if err != nil {
			t.Fatalf("running holds no secret: %v", err)
		}
		return n.Lexical()
	}
	a.ok(editRunning(`<system xmlns="` + ntNS + `"><config><secret>` + secret + `</secret></config></system>`))
	whole := a.data(`<get-config>` + running + `</get-config>`)
	if !strings.Contains(whole, "<secret>"+secret+"</secret>") {
		t.Fatalf("get-config: %s", whole)
	}
	if got := a.data(`<get><filter><system xmlns="` + ntNS + `"><config/></system></filter></get>`); !strings.Contains(got, "<secret>"+secret+"</secret>") {
		t.Fatalf("get: %s", got)
	}
	a.ok(`<copy-config><target><candidate/></target><source><config>` + whole + `</config></source></copy-config>`)
	if changes, err := r.ds.Diff("netconf/" + itoa(a.id)); err != nil || len(changes) != 0 {
		t.Fatalf("the fed-back get-config changed the candidate: %v %v", changes, err)
	}
	a.ok(`<copy-config><target><running/></target><source><config>` + whole + `</config></source></copy-config>`)
	if got := secretOf(); got != secret {
		t.Fatalf("the secret after the round trip: %q", got)
	}
	if got := a.data(`<get-config>` + running + `</get-config>`); got != whole {
		t.Fatalf("running after the round trip:\n%s\n%s", got, whole)
	}
	if r.sink.count(secret) != 0 {
		t.Fatalf("the secret reached the log: %s", r.sink.text())
	}
}
