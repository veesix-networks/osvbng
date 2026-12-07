// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package pipeline_test

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"testing"

	"github.com/veesix-networks/osvbng/internal/cp/access"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
)

// ADR 0043 point 5, PP-115: the tcp-mss-clamp leaves take the ranges
// rfc9293 3.7.1's defaults floor (536 and 1220) and a 9000 octet link
// caps, enabled defaults to true, and an explicit value under enabled
// false is refused at commit (the verifier), never silently ignored.
func TestTcpMssClampLeavesAreVerified(t *testing.T) {
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)},
		userplanes.Registration(nil), netinst.Registration(noPlacer{}), access.Registration(noPlacer{}), pipeline.Registration())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := comp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { comp.Stop(context.Background()) })
	// Each attempt is its own profile: a merge into one profile would
	// keep an earlier attempt's leaves.
	n := 0
	try := func(profile string) error {
		n++
		v, err := config.DecodeJSON([]byte(`{"subscriber-management": {"service-profiles": {"service-profile": [{"config": {"name": "p` + strconv.Itoa(n) + `"}, "tcp-mss-clamp": {"config": ` + profile + `}}]}}}`))
		if err != nil {
			t.Fatal(err)
		}
		_, err = comp.Datastore().Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
			return tree.MergeJSON(config.Path{}, v, false)
		})
		return err
	}
	for name, c := range map[string]struct {
		profile string
		want    string
	}{
		"explicit values":           {`{"ipv4-mss": 1400, "ipv6-mss": 1380}`, ""},
		"disabled":                  {`{"enabled": false}`, ""},
		"disabled with a value":     {`{"enabled": false, "ipv4-mss": 1400}`, "disabled with an explicit"},
		"ipv4 below the default":    {`{"ipv4-mss": 535}`, "536..8960"},
		"ipv6 below the v6 default": {`{"ipv6-mss": 1219}`, "1220..8940"},
		"above a jumbo link":        {`{"ipv4-mss": 8961}`, "536..8960"},
	} {
		err := try(c.profile)
		if c.want == "" && err != nil {
			t.Errorf("%s: refused: %v", name, err)
		}
		if c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
	// The default: a profile that says nothing has the clamp enabled.
	if err := try(`{}`); err != nil {
		t.Fatal(err)
	}
	last := "p" + strconv.Itoa(n)
	tree, _ := comp.Datastore().Running()
	var sm struct {
		ServiceProfiles struct {
			ServiceProfile []struct {
				Config struct {
					Name string `json:"name"`
				} `json:"config"`
				TcpMssClamp struct {
					Config struct {
						Enabled *bool `json:"enabled"`
					} `json:"config"`
				} `json:"tcp-mss-clamp"`
			} `json:"service-profile"`
		} `json:"service-profiles"`
	}
	if err := tree.Decode(config.MustParsePath("/subscriber-management"), &sm); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range sm.ServiceProfiles.ServiceProfile {
		if s.Config.Name == last {
			found = true
			if s.TcpMssClamp.Config.Enabled == nil || !*s.TcpMssClamp.Config.Enabled {
				t.Fatalf("the default is not enabled: %+v", s)
			}
		}
	}
	if !found {
		t.Fatalf("profile %s not in the running tree", last)
	}
}
