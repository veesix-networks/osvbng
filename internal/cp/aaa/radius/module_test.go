// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package radius

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	upv1 "github.com/veesix-networks/osvbng/gen/up/v1"
	"github.com/veesix-networks/osvbng/internal/cp/aaa"
	"github.com/veesix-networks/osvbng/internal/cp/access"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/ipam"
	"github.com/veesix-networks/osvbng/internal/cp/nat"
	"github.com/veesix-networks/osvbng/internal/cp/netinst"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/qos"
	"github.com/veesix-networks/osvbng/internal/cp/routing"
	"github.com/veesix-networks/osvbng/internal/cp/userplanes"
	"github.com/veesix-networks/osvbng/internal/journal"
)

type noPlacer struct{}

func (noPlacer) PlacedEntities(string) []*upv1.Entity { return nil }
func (noPlacer) PlacedUPs() []string                  { return nil }
func (noPlacer) ApplyTo(string, []*upv1.Entity, []*upv1.Deletion) (uint64, error) {
	return 0, nil
}
func (noPlacer) Capabilities(string) (*upv1.Capabilities, bool) { return nil, false }
func (noPlacer) SrgOperational(string, string) (upv1.SrgStatus_OperationalState, bool) {
	return upv1.SrgStatus_OPERATIONAL_STATE_UNSPECIFIED, false
}

func start(t *testing.T) *config.Datastore { return startComponent(t).Datastore() }

func startComponent(t *testing.T) *config.Component {
	t.Helper()
	// The nat module is in the schema so the view's nat pool names
	// (ADR 0062 point 10) decode as they do in the CP.
	kj, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { kj.Close() })
	comp, err := config.New(slog.Default(), nil, config.ComponentOptions{Persistence: config.NewMemory(5)},
		userplanes.Registration(nil), netinst.Registration(noPlacer{}), access.Registration(noPlacer{}),
		routing.Registration(noPlacer{}), pipeline.Registration(), ipam.Registration(), aaa.Registration(), Registration(),
		nat.Registration(noPlacer{}, nat.NewKeys(kj), nat.NewRecorder(slog.Default()), nil, nil),
		// And the qos module, for the policers and scheduler profiles
		// an Accept's names are checked against (ADR 0060).
		qos.Registration(noPlacer{}))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := comp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { comp.Stop(context.Background()) })
	return comp
}

func commit(t *testing.T, ds *config.Datastore, js string) error {
	t.Helper()
	v, err := config.DecodeJSON([]byte(js))
	if err != nil {
		t.Fatal(err)
	}
	_, err = ds.Transaction(config.CommitRequest{Principal: "test", Frontend: "test"}, func(tree *config.Tree) error {
		return tree.MergeJSON(config.Path{}, v, false)
	})
	return err
}

// group is one server group g1 with the lab's server; serverExtra is
// appended inside the server's config.
func groupJSON(serverExtra string) string {
	return `"radius": {"server-groups": {"server-group": [{"config": {"name": "g1", "nas-identifier": "cp1"}, "servers": {"server": [{"config": {"address": "10.0.0.10", "secret-key": "testing123"` + serverExtra + `}}]}}]}}`
}

// policy is one policy p under the provider, with its radius container
// from radiusCfg (JSON members, may be empty), beside group g1.
func policy(provider, radiusCfg string) string {
	return `{"subscriber-management": {"aaa": {` + groupJSON("") + `, "policies": {"policy": [{"config": {"name": "p", "authentication-provider": "` + provider + `", "username-format": "$mac-address$"}, "radius": {"config": {` + radiusCfg + `}}}]}}}}`
}

// A RADIUS policy names the group that answers it, by leafref to a
// group that exists; another provider names none, since nothing would
// read it (rule 8a: a selection nothing reads is told at commit).
func TestARadiusPolicyNamesItsGroup(t *testing.T) {
	cases := []struct{ provider, radius, want string }{
		{"RADIUS", `"authentication-group": "g1"`, ""},
		{"RADIUS", ``, "needs radius/authentication-group"},
		{"RADIUS", `"authentication-group": "g2"`, `"g2" refers to no existing`},
		{"LOCAL", `"authentication-group": "g1"`, "read only under authentication-provider RADIUS"},
		{"LOCAL", ``, ""},
	}
	for _, c := range cases {
		err := commit(t, start(t), policy(c.provider, c.radius))
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s %s: refused: %v", c.provider, c.radius, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s %s: want %q, got %v", c.provider, c.radius, c.want, err)
		}
	}
}

// Accounting is independent of who authenticated (research/radius.md,
// Decisions 7): a LOCAL policy with an accounting group reports with
// Acct-Authentic Local, and ACCEPT_ALL never accounts, since a user
// delivered service without authentication SHOULD NOT generate
// accounting records (rfc2866 5.6).
func TestAccountingIsIndependentOfTheProviderExceptAcceptAll(t *testing.T) {
	if err := commit(t, start(t), policy("LOCAL", `"accounting-group": "g1"`)); err != nil {
		t.Fatalf("LOCAL with accounting refused: %v", err)
	}
	if err := commit(t, start(t), policy("RADIUS", `"authentication-group": "g1", "accounting-group": "g1"`)); err != nil {
		t.Fatalf("RADIUS with accounting refused: %v", err)
	}
	err := commit(t, start(t), policy("ACCEPT_ALL", `"accounting-group": "g1"`))
	if err == nil || !strings.Contains(err.Error(), "rfc2866 5.6") {
		t.Fatalf("ACCEPT_ALL with accounting accepted: %v", err)
	}
}

// The password and NAS-Port-Id templates follow the username-format
// rule: known variables only, a lone dollar is unterminated, and
// $circuit$ is the operator's circuit id (rule 5; never a port or an
// interface name), in the username-format's set since an L2GW line is
// named by it (ADR 0091 point 5), so the password takes it too.
func TestTemplatesExpandKnownVariablesOnly(t *testing.T) {
	cases := []struct{ radius, want string }{
		{`"authentication-group": "g1", "password": "secret"`, ""},
		{`"authentication-group": "g1", "password": "$remote-id$"`, ""},
		{`"authentication-group": "g1", "password": "$mac$"`, "radius/password names unknown variable $mac$"},
		{`"authentication-group": "g1", "password": "a$"`, "radius/password \"a$\" has an unterminated variable"},
		{`"authentication-group": "g1", "password": "$circuit$"`, ""},
		{`"authentication-group": "g1", "nas-port-id-format": "$circuit$"`, ""},
		{`"authentication-group": "g1", "nas-port-id-format": "$circuit$:$svlan$.$cvlan$ $mac-address$"`, ""},
		{`"authentication-group": "g1", "nas-port-id-format": "$circuit$/$port$"`, "radius/nas-port-id-format names unknown variable $port$"},
		{`"authentication-group": "g1", "nas-port-id-format": "$"`, "radius/nas-port-id-format \"$\" has an unterminated variable"},
	}
	for _, c := range cases {
		err := commit(t, start(t), policy("RADIUS", c.radius))
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: refused: %v", c.radius, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: want %q, got %v", c.radius, c.want, err)
		}
	}
}

// A group has at least one server, every server a secret of at least
// one octet (rfc2865 sec 3 Administrative Note) and every group its
// NAS-Identifier (rfc2865 4.1 with no NAS-IP-Address to fall back on);
// the schema says each, so no verifier does.
func TestAGroupNeedsAServerASecretAndAnIdentity(t *testing.T) {
	cases := []struct{ js, want string }{
		{`{"subscriber-management": {"aaa": {"radius": {"server-groups": {"server-group": [{"config": {"name": "g1", "nas-identifier": "cp1"}}]}}}}}`, "servers"},
		{`{"subscriber-management": {"aaa": {"radius": {"server-groups": {"server-group": [{"config": {"name": "g1", "nas-identifier": "cp1"}, "servers": {"server": [{"config": {"address": "10.0.0.10"}}]}}]}}}}}`, "secret-key"},
		{`{"subscriber-management": {"aaa": {"radius": {"server-groups": {"server-group": [{"config": {"name": "g1", "nas-identifier": "cp1"}, "servers": {"server": [{"config": {"address": "10.0.0.10", "secret-key": ""}}]}}]}}}}}`, "secret-key"},
		{`{"subscriber-management": {"aaa": {"radius": {"server-groups": {"server-group": [{"config": {"name": "g1"}, "servers": {"server": [{"config": {"address": "10.0.0.10", "secret-key": "testing123"}}]}}]}}}}}`, "nas-identifier"},
		{`{"subscriber-management": {"aaa": {` + groupJSON("") + `}}}`, ""},
	}
	for _, c := range cases {
		err := commit(t, start(t), c.js)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: refused: %v", c.js, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: want %q, got %v", c.js, c.want, err)
		}
	}
}

// RVRF-3 (socket(7): a device name of at most IFNAMSIZ): the shape of
// bind-interface is checked at commit on the server and on the
// dynamic authorization server, one to fifteen characters with no
// slash or whitespace; the device's existence is the open's business
// (research/radius-vrf.md Decisions 3), so a name that is not a device
// of this host commits.
func TestBindInterfaceShapeIsVerified(t *testing.T) {
	das := func(extra string) string {
		return `{"subscriber-management": {"aaa": {"radius": {"server-groups": {"server-group": [{"config": {"name": "g1", "nas-identifier": "cp1"}, "servers": {"server": [{"config": {"address": "10.0.0.10", "secret-key": "testing123"}}]}}]},
		  "dynamic-authorization": {"config": {"enabled": true, "listen-address": "10.0.0.1"` + extra + `}}}}}}`
	}
	for _, c := range []struct {
		js string
		ok bool
	}{
		{`{"subscriber-management": {"aaa": {` + groupJSON(`, "bind-interface": "mgmt"`) + `}}}`, true},
		{`{"subscriber-management": {"aaa": {` + groupJSON(`, "bind-interface": "a23456789012345"`) + `}}}`, true},
		{`{"subscriber-management": {"aaa": {` + groupJSON(`, "bind-interface": "a234567890123456"`) + `}}}`, false},
		{`{"subscriber-management": {"aaa": {` + groupJSON(`, "bind-interface": ""`) + `}}}`, false},
		{`{"subscriber-management": {"aaa": {` + groupJSON(`, "bind-interface": "mgmt/0"`) + `}}}`, false},
		{`{"subscriber-management": {"aaa": {` + groupJSON(`, "bind-interface": "mgmt vrf"`) + `}}}`, false},
		{das(`, "bind-interface": "mgmt"`), true},
		{das(`, "bind-interface": "mgmt/0"`), false},
	} {
		if err := commit(t, start(t), c.js); (err == nil) != c.ok {
			t.Errorf("%s: err %v, want ok %v", c.js, err, c.ok)
		}
	}
}

// Every default is the spec's or the note's value: the rfc2865 and
// rfc2866 ports, v0's and accel-ppp's 3 s and 3 sends, rfc5997 4.1's
// disabled Status-Server, v0's 30 s dead time, Message-Authenticator
// required (Brandon, 2026-10-18), Ethernet for NAS-Port-Type and the
// circuit with its tags for NAS-Port-Id. A server is IPv4 until step
// 6 (rfc3162), the interim interval never below 60 (rfc2869 5.16),
// and a secret change is hitless.
func TestDefaultsRangesAndImpactAreTheSpecs(t *testing.T) {
	ds := start(t)
	if err := commit(t, ds, policy("RADIUS", `"authentication-group": "g1"`)); err != nil {
		t.Fatal(err)
	}
	var groups struct {
		ServerGroup []struct {
			Config struct {
				DeadTime                    uint32 `json:"dead-time"`
				RequireMessageAuthenticator bool   `json:"require-message-authenticator"`
			} `json:"config"`
			Servers struct {
				Server []struct {
					Config struct {
						AuthPort           uint16 `json:"auth-port"`
						AcctPort           uint16 `json:"acct-port"`
						Timeout            uint32 `json:"timeout"`
						RetransmitAttempts uint32 `json:"retransmit-attempts"`
						StatusServer       bool   `json:"status-server"`
					} `json:"config"`
				} `json:"server"`
			} `json:"servers"`
		} `json:"server-group"`
	}
	var policies struct {
		Policy []struct {
			Radius struct {
				Config struct {
					NasPortType     uint32 `json:"nas-port-type"`
					NasPortIDFormat string `json:"nas-port-id-format"`
				} `json:"config"`
			} `json:"radius"`
		} `json:"policy"`
	}
	tree, _ := ds.Running()
	if err := tree.Decode(config.MustParsePath("/subscriber-management/aaa/radius/server-groups"), &groups); err != nil {
		t.Fatal(err)
	}
	if err := tree.Decode(policiesPath, &policies); err != nil {
		t.Fatal(err)
	}
	g, s, p := groups.ServerGroup[0].Config, groups.ServerGroup[0].Servers.Server[0].Config, policies.Policy[0].Radius.Config
	if g.DeadTime != 30 || !g.RequireMessageAuthenticator ||
		s.AuthPort != 1812 || s.AcctPort != 1813 || s.Timeout != 3 || s.RetransmitAttempts != 3 || s.StatusServer ||
		p.NasPortType != 15 || p.NasPortIDFormat != "$circuit$:$svlan$.$cvlan$" {
		t.Fatalf("defaults: group %+v server %+v policy %+v", g, s, p)
	}
	for _, extra := range []string{`, "timeout": 0`, `, "retransmit-attempts": 0`} {
		if err := commit(t, start(t), `{"subscriber-management": {"aaa": {`+groupJSON(extra)+`}}}`); err == nil {
			t.Errorf("%s: accepted", extra)
		}
	}
	v6 := `{"subscriber-management": {"aaa": {"radius": {"server-groups": {"server-group": [{"config": {"name": "g1", "nas-identifier": "cp1"}, "servers": {"server": [{"config": {"address": "2001:db8::1", "secret-key": "testing123"}}]}}]}}}}}`
	if err := commit(t, start(t), v6); err == nil {
		t.Error("an IPv6 server accepted before NAS-IPv6-Address exists")
	}
	profile := func(interval string) string {
		return `{"subscriber-management": {"service-profiles": {"service-profile": [{"config": {"name": "basic", "acct-interim-interval": ` + interval + `}}]}}}`
	}
	if err := commit(t, start(t), profile("59")); err == nil {
		t.Error("acct-interim-interval 59 accepted (rfc2869 5.16)")
	}
	if err := commit(t, start(t), profile("60")); err != nil {
		t.Errorf("acct-interim-interval 60 refused: %v", err)
	}
	if err := commit(t, ds, `{"subscriber-management": {"aaa": {`+groupJSON(`, "secret-key": "rotated", "source-address": "10.0.0.1", "status-server": true`)+`}}}`); err != nil {
		t.Fatalf("server change not hitless: %v", err)
	}
}
