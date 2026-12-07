// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	miv1 "github.com/veesix-networks/osvbng/gen/mi/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// verb is one operator action as a command: the words, the action's
// keyless schema path and either the key its one argument fills (an
// action on a list entry) or the input leaves its arguments fill in
// order (an action on a container, such as nat/reverse). The schema is
// the description of the action (rfc7950 7.15); the verb only names
// it, and TestVerbsAgainstTheSchema fails one the schema lacks.
type verb struct {
	words  [2]string
	action string
	key    string
	inputs []string
}

var verbs = []verb{
	{words: [2]string{"clear", "subscriber"}, action: "/subscriber-management/subscribers/subscriber/clear", key: "id"},
	{words: [2]string{"clear", "circuit"}, action: "/access/circuits/circuit/clear-sessions", key: "id"},
	{words: [2]string{"announce", ""}, action: "/access/resilience-groups/resilience-group/announce", key: "name"},
	// rfc7422 2's reverse function (ADR 0062 point 2): who is behind an
	// outside address and port.
	{words: [2]string{"nat", "reverse"}, action: "/nat/reverse", inputs: []string{"outside-address", "port"}},
}

// nargs is how many arguments the verb takes after its words.
func (v verb) nargs() int {
	if v.key != "" {
		return 1
	}
	return len(v.inputs)
}

// path is the action's path for the arguments: with the first as the
// entry's key when the action is a list entry's (the action's parent
// element is the list it acts on), as it is for a container's.
func (v verb) path(args []string) config.Path {
	p, _ := config.ParsePath(v.action) // TestVerbsAgainstTheSchema parses every verb
	if v.key != "" {
		p[len(p)-2].Keys = map[string]string{v.key: args[0]}
	}
	return p
}

// invoke runs one action over the mi service's Action RPC (one action
// per call, rfc7950 7.15.2) and prints its output as a tree. The
// message is the input's, recorded in the CP's audit line (OS-33); a
// container action's arguments are its input leaves.
func invoke(ctx context.Context, c miv1.ManagementServiceClient, s *config.Schema, v verb, args []string, message string, w io.Writer) error {
	in := map[string]any{}
	if message != "" {
		in["message"] = message
	}
	for i, name := range v.inputs {
		in[name] = args[i]
	}
	input, _ := json.Marshal(in) // a map of strings marshals
	path := v.path(args)
	resp, err := c.Action(ctx, &miv1.ActionRequest{Path: path.String(), Input: string(input)})
	if err != nil {
		return err
	}
	out, err := decodeJSON([]byte(resp.GetOutput()))
	if err != nil {
		return fmt.Errorf("the CP's output: %w", err)
	}
	_, action, err := s.Action(path, true)
	if err != nil { // covskip: TestVerbsAgainstTheSchema resolves every verb
		return err
	}
	writeTree(w, s, action.RPC.Output, out, "")
	return nil
}
