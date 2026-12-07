// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package aaa

import (
	"crypto/md5"
	"crypto/subtle"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"sync"

	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
	"github.com/veesix-networks/osvbng/internal/cp/template"
)

// Provider is one AUTHENTICATION_PROVIDER identity's implementation
// (DH4-26): it answers for the username the policy built. LOCAL and
// ACCEPT_ALL live here; a RADIUS module registers its own identity
// with its own implementation and touches nothing else (YM-20).
type Provider interface {
	// Authenticate answers for the username the named policy built;
	// a provider with selections of its own on the policy (the radius
	// container) reads them by the policy's name.
	Authenticate(policy, username string, req pipeline.AuthRequest) (pipeline.AuthResult, error)
}

// Service is the Authenticate stage provider the pipeline is wired
// with: it reads the subscriber profile's policy, builds the username
// from the policy's format, and dispatches to the provider registered
// for the policy's identity. A profile with no policy, a policy whose
// identity has no implementation and a format that produces an empty
// username are refused with the reason (rule 8a: nothing defaults).
type Service struct {
	log       *slog.Logger
	ds        *config.Datastore
	providers map[string]Provider
	// accounting is the senders the dispatcher routes to (accounting.go),
	// in registration order.
	accounting []AccountingProvider
	// userTunnels is SetUserTunnels' function, nil when no module
	// augments a tunnel set onto a user.
	userTunnels func(username string) []pipeline.TunnelSet

	mu   sync.Mutex
	view *view
}

func New(log *slog.Logger, ds *config.Datastore) *Service {
	s := &Service{log: log, ds: ds, providers: map[string]Provider{}}
	s.Register("LOCAL", local{s})
	s.Register("ACCEPT_ALL", acceptAll{})
	return s
}

// Register binds an identity of the AUTHENTICATION_PROVIDER base to its
// implementation, by the identity's bare name as plain JSON renders an
// identityref.
func (s *Service) Register(identity string, p Provider) {
	s.providers[identity] = p
}

// SetUserTunnels binds what names a LOCAL user's tunnel sets: the
// local form of the RADIUS tunnel attributes, a leaf another module
// augments onto the user (ADR 0075 point 6), read by that module
// since this one cannot know its shape. The LOCAL identity then
// answers with them as it answers with the user's other leaves, and
// only it does: a user of the same name authenticated by another
// provider is not this user. Wiring, done before the first punt.
func (s *Service) SetUserTunnels(tunnels func(username string) []pipeline.TunnelSet) {
	s.userTunnels = tunnels
}

// The running tree's policies, profile bindings and users, rendered
// once per configuration generation.
type policyEntry struct {
	provider, format string
}

type userEntry struct {
	enabled                                            bool
	serviceProfile, ipv4Address, ipv4Pool, ipv4Netmask string
	dns                                                []string
	// The IPv6 leaves (ADR 0040 point 7): the local forms of
	// Framed-IPv6-Address, Stateful-IPv6-Address-Pool,
	// Delegated-IPv6-Prefix, Delegated-IPv6-Prefix-Pool and
	// DNS-Server-IPv6-Address.
	ipv6Address, ipv6Pool, delegatedPrefix, pdPool string
	slaacPrefix, slaacPool                         string
	dns6                                           []string
	// The PAP password and CHAP secret; empty is a user without one.
	password string
}

type view struct {
	generation    uint64
	profilePolicy map[string]string
	policies      map[string]policyEntry
	users         map[string]userEntry
}

var smPath = config.MustParsePath("/subscriber-management")

func (s *Service) current() *view {
	// The tree is copied only when the generation moved.
	gen := s.ds.RunningGeneration()
	s.mu.Lock()
	if s.view != nil && s.view.generation == gen {
		v := s.view
		s.mu.Unlock()
		return v
	}
	s.mu.Unlock()
	// A caller racing this one renders the same generation again, which
	// is harmless.
	tree, gen := s.ds.Running()
	s.mu.Lock()
	defer s.mu.Unlock()
	var sm struct {
		SubscriberProfiles struct {
			SubscriberProfile []struct {
				Config struct {
					Name      string `json:"name"`
					AAAPolicy string `json:"aaa-policy"`
				} `json:"config"`
			} `json:"subscriber-profile"`
		} `json:"subscriber-profiles"`
		AAA struct {
			Policies policiesConfig `json:"policies"`
			Users    struct {
				User []struct {
					Config struct {
						Username        string   `json:"username"`
						Enabled         bool     `json:"enabled"`
						ServiceProfile  string   `json:"service-profile"`
						Ipv4Address     string   `json:"ipv4-address"`
						Ipv4Pool        string   `json:"ipv4-pool"`
						Ipv4Netmask     string   `json:"ipv4-netmask"`
						DNSServer       []string `json:"dns-server"`
						Ipv6Address     string   `json:"ipv6-address"`
						Ipv6Pool        string   `json:"ipv6-pool"`
						DelegatedPrefix string   `json:"delegated-prefix"`
						PdPool          string   `json:"pd-pool"`
						SlaacPrefix     string   `json:"slaac-prefix"`
						SlaacPool       string   `json:"slaac-pool"`
						Ipv6DNSServer   []string `json:"ipv6-dns-server"`
						Password        string   `json:"password"`
					} `json:"config"`
				} `json:"user"`
			} `json:"users"`
		} `json:"aaa"`
	}
	// The module is compiled in and the path is its own; a decode
	// failure would be a schema the loader refused.
	_ = tree.Decode(smPath, &sm)
	v := &view{generation: gen, profilePolicy: map[string]string{}, policies: map[string]policyEntry{}, users: map[string]userEntry{}}
	for _, sp := range sm.SubscriberProfiles.SubscriberProfile {
		v.profilePolicy[sp.Config.Name] = sp.Config.AAAPolicy
	}
	for _, p := range sm.AAA.Policies.Policy {
		v.policies[p.Config.Name] = policyEntry{provider: p.Config.AuthenticationProvider, format: p.Config.UsernameFormat}
	}
	for _, u := range sm.AAA.Users.User {
		c := u.Config
		v.users[c.Username] = userEntry{enabled: c.Enabled, serviceProfile: c.ServiceProfile, ipv4Address: c.Ipv4Address, ipv4Pool: c.Ipv4Pool, ipv4Netmask: c.Ipv4Netmask, dns: c.DNSServer,
			ipv6Address: c.Ipv6Address, ipv6Pool: c.Ipv6Pool, delegatedPrefix: c.DelegatedPrefix, pdPool: c.PdPool, dns6: c.Ipv6DNSServer, password: c.Password,
			slaacPrefix: c.SlaacPrefix, slaacPool: c.SlaacPool}
	}
	s.view = v
	return v
}

// Authenticate is the stage: the policy is the subscriber profile's
// and nothing overrides it (design/subscriber-management.md,
// precedence), the username is the format expanded over the request,
// and the provider the policy names decides.
func (s *Service) Authenticate(req pipeline.AuthRequest) (pipeline.AuthResult, error) {
	v := s.current()
	name := v.profilePolicy[req.SubscriberProfile]
	if name == "" {
		return pipeline.AuthResult{}, fmt.Errorf("subscriber profile %s has no aaa-policy", req.SubscriberProfile)
	}
	pol, ok := v.policies[name]
	if !ok {
		return pipeline.AuthResult{}, fmt.Errorf("aaa policy %s is not configured", name)
	}
	p, ok := s.providers[pol.provider]
	if !ok {
		return pipeline.AuthResult{}, fmt.Errorf("aaa policy %s: no implementation registered for provider %s", name, pol.provider)
	}
	username := Expand(pol.format, req)
	if username == "" {
		// v0 fell back to the MAC when the format collapsed; a username
		// the operator did not ask for is a guess (rule 8a), so the
		// admission is refused and counted instead (v0 suite 36).
		return pipeline.AuthResult{}, fmt.Errorf("aaa policy %s: username-format %q produced an empty username", name, pol.format)
	}
	res, err := p.Authenticate(name, username, req)
	if err != nil {
		return pipeline.AuthResult{}, fmt.Errorf("aaa policy %s: %w", name, err)
	}
	res.Username = username
	res.Policy = name
	return res, nil
}

// Expand fills the format's variables (the set verifyFormats accepts,
// v0's docs/configuration/aaa.md) from the arrival and the protocol's
// evidence: an absent value expands to nothing, as the module's
// description says of a circuit with no tags, and `mac-address` of a
// session that has no MAC (ADR 0087 point 5). It is the expansion of
// every template CheckFormat admitted with no extra variable: the
// username-format here and the l2tp module's number formats (ADR 0075
// point 5), so one variable means one thing in both.
func Expand(format string, req pipeline.AuthRequest) string {
	return template.Expand(format, func(name string) string {
		switch name {
		case "circuit":
			return req.Circuit
		case "mac-address":
			return req.ClientMAC
		case "svlan":
			return tag(req.OuterVlan)
		case "cvlan":
			return tag(req.InnerVlan)
		case "circuit-id":
			return req.Evidence.CircuitID
		case "remote-id":
			return req.Evidence.RemoteID
		case "hostname":
			return req.Evidence.Hostname
		case "peer-id":
			return req.Evidence.PeerID
		}
		return "" // covskip: the username-format verifier admits known variables only
	})
}

func tag(vid uint32) string {
	if vid == 0 {
		return ""
	}
	return strconv.FormatUint(uint64(vid), 10)
}

// local is the LOCAL identity: the username must name an enabled user,
// whose service profile, static address and pool ride the admission
// ahead of the subscriber profile's choices, and whose optional
// password is checked against the credential the protocol carried.
type local struct{ s *Service }

func (l local) Authenticate(_, username string, req pipeline.AuthRequest) (pipeline.AuthResult, error) {
	u, ok := l.s.current().users[username]
	if !ok {
		return pipeline.AuthResult{}, fmt.Errorf("no local user %q", username)
	}
	if !u.enabled {
		return pipeline.AuthResult{}, fmt.Errorf("local user %q is disabled", username)
	}
	if err := checkCredentials(u.password, req.Credentials); err != nil {
		return pipeline.AuthResult{}, fmt.Errorf("local user %q: %w", username, err)
	}
	res := pipeline.AuthResult{ServiceProfile: u.serviceProfile, IPv4Pool: u.ipv4Pool, IPv6Pool: u.ipv6Pool, PDPool: u.pdPool, SLAACPool: u.slaacPool}
	if l.s.userTunnels != nil {
		res.Tunnels = l.s.userTunnels(username)
	}
	if u.ipv4Address != "" {
		res.IPv4Address = parseIPv4(u.ipv4Address)
	}
	if u.ipv4Netmask != "" {
		res.IPv4Netmask = net.IPMask(parseIPv4(u.ipv4Netmask))
	}
	for _, d := range u.dns {
		res.DNS = append(res.DNS, parseIPv4(d))
	}
	// The IPv6 leaves: vt:ipv6-address and vt:ipv6-prefix admit only
	// what the parsers parse.
	if u.ipv6Address != "" {
		res.IPv6Address = net.ParseIP(u.ipv6Address)
	}
	if u.delegatedPrefix != "" {
		_, res.DelegatedPrefix, _ = net.ParseCIDR(u.delegatedPrefix)
	}
	if u.slaacPrefix != "" {
		// The local Framed-IPv6-Prefix (rfc6911 2.1; research/pppoe.md
		// PP-108): the /64 a PPP session advertises with A=1.
		_, res.SLAACPrefix, _ = net.ParseCIDR(u.slaacPrefix)
	}
	for _, d := range u.dns6 {
		res.DNS6 = append(res.DNS6, net.ParseIP(d))
	}
	return res, nil
}

// checkCredentials is the local store's verdict on a protocol's
// credential against the user's password (design/pppoe-and-radius.md,
// the local user's credential; Brandon, 2026-10-18). A protocol
// without a credential (DHCP) is admitted on the identity alone. A
// user without a password is one the line identifies (a $remote-id$
// match): PAP is accepted whatever password the peer sent, and CHAP is
// refused with that reason, since nothing can verify a Response
// (rfc1994 4.1: the expected value needs the secret). PAP compares the
// Password field whole (rfc1334 2.2.2); CHAP recomputes MD5 over the
// Identifier, the secret and the Challenge Value in that order
// (rfc1994 4.1 Value, algorithm 5 of sec 3) and compares (4.2).
func checkCredentials(password string, c pipeline.Credentials) error {
	switch c.Protocol {
	case "":
		return nil
	case "PAP":
		if password == "" || subtle.ConstantTimeCompare([]byte(c.Password), []byte(password)) == 1 {
			return nil
		}
		return fmt.Errorf("pap password does not match")
	case "CHAP":
		if password == "" {
			return fmt.Errorf("chap response cannot be verified, the user has no password")
		}
		h := md5.New()
		h.Write([]byte{c.ChapID})
		h.Write([]byte(password))
		h.Write(c.ChapChallenge)
		if subtle.ConstantTimeCompare(h.Sum(nil), c.ChapResponse) == 1 {
			return nil
		}
		return fmt.Errorf("chap response does not match")
	}
	return fmt.Errorf("unsupported credential protocol %q", c.Protocol)
}

// parseIPv4 reads a vt:ipv4-address leaf, whose pattern admits only
// what net.ParseIP parses.
func parseIPv4(s string) net.IP { return net.ParseIP(s).To4() }

// acceptAll is the ACCEPT_ALL identity: every username is admitted with
// no attributes, so the subscriber profile's choices apply. An operator
// names it in a policy; it is never a default (rule 8a).
type acceptAll struct{}

func (acceptAll) Authenticate(_, _ string, _ pipeline.AuthRequest) (pipeline.AuthResult, error) {
	return pipeline.AuthResult{}, nil
}
