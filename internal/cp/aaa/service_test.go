// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package aaa

import (
	"errors"
	"log/slog"
	"net"
	"strings"
	"testing"

	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// Three policies (ACCEPT_ALL by MAC, LOCAL by circuit id and hostname,
// LOCAL by remote id alone), a profile per policy and one with no
// policy, and two local users, one disabled.
const labDocument = `{
  "network-instances": {"network-instance": [{"config": {"name": "default", "type": "DEFAULT_INSTANCE"}}]},
  "subscriber-management": {
    "service-profiles": {"service-profile": [{"config": {"name": "basic"}}, {"config": {"name": "gold"}}]},
    "ipv4-pools": {"ipv4-pool": [{"config": {"name": "homes", "prefix": "10.0.0.0/24"}}, {"config": {"name": "vip", "prefix": "10.9.0.0/24"}}]},
    "aaa": {
      "policies": {"policy": [
        {"config": {"name": "mac", "authentication-provider": "ACCEPT_ALL", "username-format": "$mac-address$"}},
        {"config": {"name": "line", "authentication-provider": "LOCAL", "username-format": "$circuit-id$:$hostname$@$svlan$.$cvlan$"}},
        {"config": {"name": "remote", "authentication-provider": "LOCAL", "username-format": "$remote-id$"}}
      ]},
      "users": {"user": [
        {"config": {"username": "dslam1/7:cpe-a@100.7", "service-profile": "gold", "ipv4-address": "10.9.0.9", "ipv4-pool": "vip", "ipv4-netmask": "255.255.255.128", "dns-server": ["8.8.8.8", "8.8.4.4"]}},
        {"config": {"username": "dslam1/8@100", "enabled": false}}
      ]}
    },
    "subscriber-profiles": {"subscriber-profile": [
      {"config": {"name": "open", "aaa-policy": "mac", "service-profile": "basic", "ipv4-pool": ["homes"]}},
      {"config": {"name": "lines", "aaa-policy": "line", "service-profile": "basic", "ipv4-pool": ["homes"]}},
      {"config": {"name": "remotes", "aaa-policy": "remote", "service-profile": "basic", "ipv4-pool": ["homes"]}},
      {"config": {"name": "unpoliced", "service-profile": "basic", "ipv4-pool": ["homes"]}}
    ]}
  }
}`

func service(t *testing.T) (*Service, *config.Datastore) {
	t.Helper()
	ds := start(t)
	if err := commit(t, ds, labDocument); err != nil {
		t.Fatal(err)
	}
	return New(slog.Default(), ds), ds
}

func request(profile string) pipeline.AuthRequest {
	return pipeline.AuthRequest{SubscriberKey: "ac-1/02:00:00:00:00:07", Circuit: "ac-1", SubscriberProfile: profile,
		ClientMAC: "02:00:00:00:00:07", OuterVlan: 100, InnerVlan: 7,
		Evidence: pipeline.Evidence{CircuitID: "dslam1/7", RemoteID: "r-7", Hostname: "cpe-a"}}
}

// DH4-26: the subscriber profile's policy selects the provider by its
// identity; ACCEPT_ALL admits with the username alone and the profile's
// choices apply, LOCAL admits an enabled user with its service profile,
// static address and pool riding the admission.
func TestPolicySelectsTheProviderByIdentity(t *testing.T) {
	s, _ := service(t)
	res, err := s.Authenticate(request("open"))
	if err != nil || res.Username != "02:00:00:00:00:07" || res.ServiceProfile != "" || res.IPv4Pool != "" || res.IPv4Address != nil {
		t.Fatalf("accept all: %+v %v", res, err)
	}
	res, err = s.Authenticate(request("lines"))
	if err != nil || res.Username != "dslam1/7:cpe-a@100.7" || res.ServiceProfile != "gold" || res.IPv4Pool != "vip" || !res.IPv4Address.Equal(net.IPv4(10, 9, 0, 9)) ||
		res.IPv4Netmask.String() != "ffffff80" || len(res.DNS) != 2 || !res.DNS[1].Equal(net.IPv4(8, 8, 4, 4)) {
		t.Fatalf("local: %+v %v", res, err)
	}
}

// ADR 0075 points 6 and 11: a LOCAL user's tunnel sets ride the
// admission like the user's other leaves, named by the module that
// augments the leaf onto the user, and no other identity's answer
// takes them: ACCEPT_ALL's user of any name is not the LOCAL user.
func TestLocalUsersTunnelSetsRideTheAdmission(t *testing.T) {
	s, _ := service(t)
	sets := []pipeline.TunnelSet{{Type: 3, ServerEndpoint: "198.51.100.1"}}
	var asked []string
	s.SetUserTunnels(func(username string) []pipeline.TunnelSet {
		asked = append(asked, username)
		return sets
	})
	res, err := s.Authenticate(request("lines"))
	if err != nil || len(res.Tunnels) != 1 || res.Tunnels[0] != sets[0] {
		t.Fatalf("local: %+v %v", res, err)
	}
	res, err = s.Authenticate(request("open"))
	if err != nil || len(res.Tunnels) != 0 {
		t.Fatalf("accept all: %+v %v", res, err)
	}
	if len(asked) != 1 || asked[0] != "dslam1/7:cpe-a@100.7" {
		t.Fatalf("asked for %v", asked)
	}
}

// The username is the format over the arrival and the evidence: a
// variable with no value expands to nothing (a circuit with no inner
// tag, a client with no hostname) and takes the separator before it
// along (Expand's separator rule, #295), leading and trailing literal
// text is kept.
func TestUsernameFormatExpandsTheEvidence(t *testing.T) {
	req := request("lines")
	req.InnerVlan, req.Evidence.Hostname = 0, ""
	if got := Expand("$circuit-id$:$hostname$@$svlan$.$cvlan$", req); got != "dslam1/7@100" {
		t.Fatalf("expanded %q", got)
	}
	if got := Expand("user-$mac-address$-$remote-id$", req); got != "user-02:00:00:00:00:07-r-7" {
		t.Fatalf("expanded %q", got)
	}
}

// ADR 0091 point 5 (L2GW-3): $circuit$ is the access circuit's id, so
// a wholesale line is named by its circuit and tags, v0's
// $subscriber-group$.$svlan$.$cvlan$, never its MAC.
func TestCircuitVariableNamesTheAccessCircuit(t *testing.T) {
	if got := Expand("$circuit$.$svlan$.$cvlan$", request("lines")); got != "ac-1.100.7" {
		t.Fatalf("expanded %q, want ac-1.100.7", got)
	}
}

// ADR 0087 point 5: a session with no MAC (an LNS session, ADR 0071
// point 2) expands `mac-address` to nothing, with the separator before
// it, and the other variables as for any session.
func TestMacAddressVariableExpandsToNothingForASessionWithNoMac(t *testing.T) {
	req := request("lines")
	req.ClientMAC, req.Evidence.PeerID = "", "user1"
	if got := Expand("$peer-id$@$mac-address$", req); got != "user1" {
		t.Fatalf("expanded %q, want the peer id alone", got)
	}
	if got := Expand("$mac-address$", req); got != "" {
		t.Fatalf("expanded %q, want nothing", got)
	}
}

// Rule 8a, every refusal named: a profile with no policy, a policy
// whose identity has no implementation (a module loaded without its
// provider), a format that collapses to nothing (v0 fell back to the
// MAC; here it is refused, v0 suite 36), an unknown user, a disabled
// user.
func TestRefusalsAreNamed(t *testing.T) {
	s, ds := service(t)
	s.Register("THIRD_PARTY", nil)
	delete(s.providers, "THIRD_PARTY")
	if err := commit(t, ds, `{"subscriber-management": {"aaa": {"policies": {"policy": [{"config": {"name": "mac", "authentication-provider": "LOCAL"}}]}}}}`); err != nil {
		t.Fatal(err)
	}
	unknown := request("remotes")
	unknown.Evidence.RemoteID = "nobody"
	empty := request("remotes")
	empty.Evidence.RemoteID = ""
	disabled := request("lines")
	disabled.InnerVlan, disabled.Evidence.Hostname, disabled.Evidence.CircuitID = 0, "", "dslam1/8"
	cases := []struct {
		name string
		req  pipeline.AuthRequest
		want string
	}{
		{"no policy", request("unpoliced"), "subscriber profile unpoliced has no aaa-policy"},
		{"unknown profile", request("ghost"), "subscriber profile ghost has no aaa-policy"},
		{"no such user", unknown, `aaa policy remote: no local user "nobody"`},
		{"empty username", empty, `username-format "$remote-id$" produced an empty username`},
		{"disabled", disabled, `local user "dslam1/8@100" is disabled`},
		{"local by mac", request("open"), `no local user "02:00:00:00:00:07"`},
	}
	for _, tc := range cases {
		if _, err := s.Authenticate(tc.req); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
	// A provider identity nothing implements, and a policy the view
	// lost between the trigger and the stage.
	s.view.policies["mac"] = policyEntry{provider: "RADIUS", format: "x"}
	if _, err := s.Authenticate(request("open")); err == nil || !strings.Contains(err.Error(), "no implementation registered for provider RADIUS") {
		t.Fatalf("unregistered identity: %v", err)
	}
	delete(s.view.policies, "mac")
	if _, err := s.Authenticate(request("open")); err == nil || !strings.Contains(err.Error(), "aaa policy mac is not configured") {
		t.Fatalf("missing policy: %v", err)
	}
}

// A third identity is one Register call: the provider is asked with
// the username the policy built and its own verdict is the stage's.
type third struct{ err error }

func (p third) Authenticate(policy, username string, _ pipeline.AuthRequest) (pipeline.AuthResult, error) {
	return pipeline.AuthResult{ServiceProfile: "from-" + username + "-" + policy}, p.err
}

func TestAThirdProviderIsOneRegistration(t *testing.T) {
	s, ds := service(t)
	s.Register("RADIUS", third{})
	if err := commit(t, ds, `{"subscriber-management": {"aaa": {"policies": {"policy": [{"config": {"name": "mac", "authentication-provider": "LOCAL"}}]}}}}`); err != nil {
		t.Fatal(err)
	}
	s.view = nil
	s.current().policies["mac"] = policyEntry{provider: "RADIUS", format: "$mac-address$"}
	res, err := s.Authenticate(request("open"))
	if err != nil || res.Username != "02:00:00:00:00:07" || res.ServiceProfile != "from-02:00:00:00:00:07-mac" {
		t.Fatalf("third provider: %+v %v", res, err)
	}
	s.Register("RADIUS", third{err: errors.New("access-reject")})
	if _, err := s.Authenticate(request("open")); err == nil || !strings.Contains(err.Error(), "aaa policy mac: access-reject") {
		t.Fatalf("third provider refusal: %v", err)
	}
}

// The view is rendered once per configuration generation: a user
// added after the first admission is seen by the next one.
func TestUsersFollowTheGeneration(t *testing.T) {
	s, ds := service(t)
	req := request("remotes")
	if _, err := s.Authenticate(req); err == nil {
		t.Fatal("unknown remote id admitted")
	}
	gen := s.view.generation
	if err := commit(t, ds, `{"subscriber-management": {"aaa": {"users": {"user": [{"config": {"username": "r-7"}}]}}}}`); err != nil {
		t.Fatal(err)
	}
	res, err := s.Authenticate(req)
	if err != nil || res.Username != "r-7" || res.ServiceProfile != "" || res.IPv4Address != nil || s.view.generation == gen {
		t.Fatalf("new user: %+v %v", res, err)
	}
}
