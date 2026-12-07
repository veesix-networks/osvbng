// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"context"
	"strings"
	"testing"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"

	miv1 "github.com/veesix-networks/osvbng/gen/mi/v1"
)

// RFC 6241 7.5 (ADR 0061 point 3; NC-20): while another frontend's
// session holds the running lock, a gNMI Set and an mi Commit are
// refused FailedPrecondition naming the holder, and accepted once it
// unlocks.
func TestSetRefusedUnderNetconfLock(t *testing.T) {
	r := newRig(t, &StaticAuth{Passwords: map[string]string{"op": "pw"}})
	op := metadata.AppendToOutgoingContext(context.Background(), "username", "op", "password", "pw")
	set := func() error {
		_, err := r.client.Set(op, &gpb.SetRequest{Update: []*gpb.Update{{
			Path: gp("/system/hostname"),
			Val:  &gpb.TypedValue{Value: &gpb.TypedValue_StringVal{StringVal: "bng1"}},
		}}})
		return err
	}
	if err := set(); err != nil {
		t.Fatal(err)
	}
	if err := r.ds.Lock("netconf/7"); err != nil {
		t.Fatal(err)
	}
	err := set()
	if code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "netconf/7") {
		t.Fatalf("Set under the lock: %v", err)
	}
	if _, err := r.mi.Enter(op, &miv1.EnterRequest{}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.mi.Edit(op, &miv1.EditRequest{Path: "/system/mtu", Value: "9000"}); err != nil {
		t.Fatal(err)
	}
	_, err = r.mi.Commit(op, &miv1.CommitRequest{})
	if code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "netconf/7") {
		t.Fatalf("Commit under the lock: %v", err)
	}
	if err := r.ds.Unlock("netconf/7"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.mi.Commit(op, &miv1.CommitRequest{}); err != nil {
		t.Fatalf("Commit after unlock: %v", err)
	}
	if err := set(); err != nil {
		t.Fatalf("Set after unlock: %v", err)
	}
}
