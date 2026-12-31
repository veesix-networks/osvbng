// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package hostupdate

import (
	"context"
	"fmt"
	"os"
	"strings"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/veesix-networks/osvbng/internal/cli"
	"github.com/veesix-networks/osvbng/internal/cp/builtin"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// The plan holds the running configuration to the release it plans
// (#1072, ADR 0149). A release may refuse what the one before it took:
// 1.3.0 refuses a circuit whose port is in no resilience group, and a
// control plane updated over such a configuration starts on it and
// serves those circuits nothing. The operator hears that from the
// plan, with the circuit named, while the old release still serves.
//
// The command that plans is the bundle's own when the bundle is later
// than this host (Handoff), so the rules it was built with are the
// release's. It reads the configuration from the control plane that
// is running, which stops nothing; `apply` makes the same check from
// the store with the control plane stopped (configFits), which is the
// one that cannot be passed by.

// holdConfig fills the plan's Refused or Unchecked for an update that
// puts a new control plane over an installed one.
func (u *Updater) holdConfig(ctx context.Context, plan *Plan) {
	if u.Running == nil || u.Check == nil {
		return
	}
	over := false
	for _, ch := range plan.Changes {
		over = over || ch.Name == pkgCP && ch.From != ""
	}
	if !over {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	doc, err := u.Running(ctx)
	if err != nil {
		plan.Unchecked = err.Error()
		return
	}
	if err := u.Check(doc); err != nil {
		plan.Refused = err.Error()
	}
}

// CheckConfig holds a running configuration, RFC 7951 JSON of the
// whole tree, to the schema and the verifiers built into this command.
func CheckConfig(doc []byte) error {
	s, err := builtin.Schema()
	if err != nil { // covskip: the modules are compiled in, and a build whose modules do not load fails internal/cp/builtin's tests
		return err
	}
	return config.CheckDocument(s, builtin.Verifiers(), doc)
}

// RunningConfig reads the running configuration from this host's
// control plane, at the gNMI listener its settings file names. The
// packages' listener is plaintext on loopback and takes no
// credentials (deploy/deb/cp.env); one an operator moved off loopback
// wants credentials this command does not have, and the read's error
// is what the plan then says.
func RunningConfig(envFile string) func(context.Context) ([]byte, error) {
	return func(ctx context.Context) ([]byte, error) {
		env, _ := os.ReadFile(envFile)
		conn, err := cli.Conn{Addr: GNMIListen(string(env))}.Dial()
		if err != nil {
			return nil, err
		}
		defer conn.Close()
		resp, err := gpb.NewGNMIClient(conn).Get(ctx, &gpb.GetRequest{Path: []*gpb.Path{{}},
			Type: gpb.GetRequest_CONFIG, Encoding: gpb.Encoding_JSON_IETF})
		// A control plane nothing was committed to has no tree to
		// return.
		if status.Code(err) == codes.NotFound {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		for _, n := range resp.GetNotification() {
			for _, up := range n.GetUpdate() {
				return up.GetVal().GetJsonIetfVal(), nil
			}
		}
		return nil, nil
	}
}

// GNMIListen is the control plane's gNMI listener as its settings
// file has it, and osvbng-cp's own default when the file names none.
func GNMIListen(env string) string {
	for _, f := range strings.Fields(strings.NewReplacer(`"`, " ", `'`, " ").Replace(env)) {
		if v, ok := strings.CutPrefix(strings.TrimLeft(f, "-"), "gnmi-listen="); ok && strings.HasPrefix(f, "-") {
			return v
		}
	}
	return "127.0.0.1:9339"
}

// configError is the plan's refusal as Main returns it.
func configError(p *Plan) error {
	return fmt.Errorf("osvbng %s refuses the running configuration, so an update to it is refused: "+
		"change what is named above, commit, and plan again", p.To)
}
