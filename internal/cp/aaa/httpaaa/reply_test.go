// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package httpaaa

import (
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/veesix-networks/osvbng/internal/logging"
)

// reader is a provider with the names the lab configures, for the
// reader's own tests.
func reader() (*Provider, names) {
	return &Provider{log: slog.Default(), sample: logging.NewSampler(slog.Default()), counts: map[string]uint64{}, drops: map[string]uint64{}},
		names{pools: map[string]bool{"homes": true}, pools6: map[string]bool{"homes6": true}, pdPools: map[string]bool{"pd": true, "slaac": true}, profiles: map[string]bool{"gold": true}}
}

// HTA-17 (ADR 0054 point 1; design/http-aaa.md): every field of the
// reply lands on the AuthResult by name with the RADIUS reader's rules:
// the static address with its mask, the pools by name, the DNS lists in
// order, the timers, the interim behind the floor, the Class as bytes,
// the accounting username, the routes as prefixes, the IPv6 set and
// the interface id; an empty accept is a plain accept.
func TestAnAcceptFillsEveryAuthResultField(t *testing.T) {
	pr, n := reader()
	res, err := pr.readReply([]byte(`{"version": 1, "accept": true, "reason": "ok", "service_profile": "gold",
	  "ipv4_address": "10.1.1.50", "ipv4_netmask": "255.255.255.0", "ipv4_pool": "homes", "dns_servers": ["9.9.9.9", "149.112.112.112"],
	  "session_timeout": 86400, "idle_timeout": 300, "acct_interim_interval": 600, "class": ["YzE=", "YzI="], "accounting_username": "alice@isp",
	  "framed_routes": ["192.0.2.0/24", "198.51.100.8/29"], "ipv6_address": "2001:db8:2::100", "ipv6_pool": "homes6",
	  "delegated_prefix": "2001:db8:100:aa00::/56", "pd_pool": "pd", "ipv6_dns_servers": ["2001:db8::53"], "slaac_prefix": "2001:db8:3::/64",
	  "slaac_pool": "slaac", "interface_id": "0011223344556677"}`), n)
	if err != nil {
		t.Fatal(err)
	}
	if res.ServiceProfile != "gold" || !res.IPv4Address.Equal(net.IPv4(10, 1, 1, 50)) || res.IPv4Netmask.String() != "ffffff00" || res.IPv4Pool != "homes" ||
		len(res.DNS) != 2 || !res.DNS[1].Equal(net.IPv4(149, 112, 112, 112)) || res.SessionTimeout != 86400 || res.IdleTimeout != 300 || res.AcctInterimInterval != 600 ||
		len(res.Class) != 2 || string(res.Class[1]) != "c2" || res.AccountingUsername != "alice@isp" || strings.Join(res.FramedRoutes, " ") != "192.0.2.0/24 198.51.100.8/29" ||
		!res.IPv6Address.Equal(net.ParseIP("2001:db8:2::100")) || res.IPv6Pool != "homes6" || res.DelegatedPrefix.String() != "2001:db8:100:aa00::/56" || res.PDPool != "pd" ||
		len(res.DNS6) != 1 || !res.DNS6[0].Equal(net.ParseIP("2001:db8::53")) || res.SLAACPrefix.String() != "2001:db8:3::/64" || res.SLAACPool != "slaac" ||
		string(res.InterfaceID) != "\x00\x11\x22\x33\x44\x55\x66\x77" {
		t.Fatalf("result %+v", res)
	}
	plain, err := pr.readReply([]byte(`{"version": 1, "accept": true}`), n)
	if err != nil || plain.ServiceProfile != "" || plain.IPv4Address != nil || plain.DNS != nil || plain.FramedRoutes != nil {
		t.Fatalf("plain accept %+v %v", plain, err)
	}
	// The interim floor (rfc2869 5.16) and the netmask rule.
	res, err = pr.readReply([]byte(`{"version": 1, "accept": true, "acct_interim_interval": 30, "ipv4_netmask": "255.255.255.0"}`), n)
	if err != nil || res.AcctInterimInterval != 60 || res.IPv4Netmask != nil || pr.counted()["acct_interim_interval floored at 60"] != 1 || pr.counted()["ipv4_netmask without an address ignored"] != 1 {
		t.Fatalf("floor and netmask: %+v %v %v", res, err, pr.counted())
	}
	// A reject carries the server's reason.
	if _, err := pr.readReply([]byte(`{"version": 1, "accept": false, "reason": "unknown line"}`), n); !errors.Is(err, errRejected) || !strings.Contains(err.Error(), "unknown line") {
		t.Fatalf("reject: %v", err)
	}
}

// HTA-28 (rule 8a): a pool or a profile the configuration lacks
// refuses the admission by name, every kind.
func TestAReplyNamingAnUnknownPoolOrProfileIsRefused(t *testing.T) {
	pr, n := reader()
	for field, want := range map[string]string{
		`"service_profile": "silver"`: "service_profile \"silver\" names no configured service profile",
		`"ipv4_pool": "nope"`:         "ipv4_pool \"nope\" names no configured pool",
		`"ipv6_pool": "nope"`:         "ipv6_pool \"nope\" names no configured ipv6-pool",
		`"pd_pool": "nope"`:           "pd_pool \"nope\" names no configured pd-pool",
		`"slaac_pool": "nope"`:        "slaac_pool \"nope\" names no configured pd-pool",
	} {
		if _, err := pr.readReply([]byte(`{"version": 1, "accept": true, `+field+`}`), n); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err %v, want %q", field, err, want)
		}
	}
}

// HTA-7, HTA-14, HTA-16, HTA-18, HTA-28: a reply off the contract
// refuses the admission by name: not an object, another version, no
// accept, a field of the wrong type, an address, mask, prefix or id
// that does not parse; a BOM is stripped (rfc8259 8.1), a duplicate
// name reads as the last (rfc8259 4), an unknown field is counted and
// skipped; a wrong Content-Type and a body past the bound are refused
// before the reader runs.
func TestAReplyOffContractIsRefusedByName(t *testing.T) {
	pr, n := reader()
	for body, want := range map[string]string{
		`[1]`:                             "reply is not a JSON object",
		`{"version": 2, "accept": true}`:  "reply version is not 1",
		`{"accept": true}`:                "reply version is not 1",
		`{"version": 1}`:                  "reply has no accept field",
		`{"version": 1, "accept": "yes"}`: "reply field accept is not a bool",
		`{"version": 1, "accept": true, "session_timeout": "soon"}`:                       "reply field session_timeout is not a uint32",
		`{"version": 1, "accept": true, "ipv4_address": "2001:db8::1"}`:                   "ipv4_address \"2001:db8::1\" is not an IPv4 address",
		`{"version": 1, "accept": true, "ipv4_address": "10.0.0.1", "ipv4_netmask": "x"}`: "ipv4_netmask \"x\" is not an IPv4 mask",
		`{"version": 1, "accept": true, "dns_servers": ["x"]}`:                            "dns_servers \"x\" is not an IPv4 address",
		`{"version": 1, "accept": true, "framed_routes": ["192.0.2.0"]}`:                  "framed_routes \"192.0.2.0\" is not a prefix",
		`{"version": 1, "accept": true, "ipv6_address": "10.0.0.1"}`:                      "ipv6_address \"10.0.0.1\" is not an IPv6 address",
		`{"version": 1, "accept": true, "delegated_prefix": "10.0.0.0/8"}`:                "delegated_prefix \"10.0.0.0/8\" is not an IPv6 prefix",
		`{"version": 1, "accept": true, "ipv6_dns_servers": ["9.9.9.9"]}`:                 "ipv6_dns_servers \"9.9.9.9\" is not an IPv6 address",
		`{"version": 1, "accept": true, "slaac_prefix": "x"}`:                             "slaac_prefix \"x\" is not an IPv6 prefix",
		`{"version": 1, "accept": true, "interface_id": "0011"}`:                          "interface_id \"0011\" is not 16 hex digits",
		`{"version": 1, "accept": true, "class": ["not base64!"]}`:                        "reply: ",
	} {
		if _, err := pr.readReply([]byte(body), n); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err %v, want %q", body, err, want)
		}
	}
	res, err := pr.readReply([]byte("\xef\xbb\xbf"+`{"version": 1, "accept": true, "ipv4_pool": "nope", "ipv4_pool": "homes", "later_field": 1}`), n)
	if err != nil || res.IPv4Pool != "homes" || pr.counted()["unknown reply field ignored"] != 1 {
		t.Fatalf("bom, duplicate, unknown: %+v %v %v", res, err, pr.counted())
	}
}

func TestABomIsStripped(t *testing.T) {
	srv := newFakeServer(t, func(w http.ResponseWriter, _ received) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Write([]byte("\xef\xbb\xbf" + `{"version": 1, "accept": true, "service_profile": "gold"}`))
	})
	pr, _, _ := newProvider(t, authJSON(srv, ""))
	res, err := pr.Authenticate("p", "r-7", ipoeRequest())
	if err != nil || res.ServiceProfile != "gold" {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestAnOversizedReplyIsRefused(t *testing.T) {
	srv := newFakeServer(t, func(w http.ResponseWriter, _ received) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"version": 1, "accept": true, "reason": "` + strings.Repeat("x", maxReplyBytes) + `"}`))
	})
	pr, _, _ := newProvider(t, authJSON(srv, ""))
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err == nil || !strings.Contains(err.Error(), "more than 65536 bytes") {
		t.Fatalf("oversized: %v", err)
	}
	srv.setHandler(func(w http.ResponseWriter, _ received) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte(`<html>`))
	})
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err == nil || !strings.Contains(err.Error(), `answered "text/html" where application/json is expected`) {
		t.Fatalf("wrong content type: %v", err)
	}
	srv.setHandler(func(w http.ResponseWriter, _ received) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"version": 1, "accept": true, "ipv4_pool": "nope"}`))
	})
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err == nil || !strings.Contains(err.Error(), "names no configured pool") {
		t.Fatalf("unknown pool through the provider: %v", err)
	}
	srv.setHandler(answer(http.StatusOK, `{"version": 1, "accept": false, "reason": "no"}`))
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); !errors.Is(err, errRejected) {
		t.Fatalf("reject through the provider: %v", err)
	}
	if c := pr.counted(); c["e1/failures"] != 3 || c["e1/rejects"] != 1 || c["policy/p/refused"] != 3 || c["e1/dead-since"] != 0 {
		t.Fatalf("counters %v", c)
	}
}

// HTA-4 (rfc9110 15.4): a redirect is not followed; the Location is
// never requested.
func TestARedirectIsNotFollowed(t *testing.T) {
	srv := newFakeServer(t, nil)
	srv.setHandler(func(w http.ResponseWriter, r received) {
		if r.path == "/elsewhere" {
			acceptAll()(w, r)
			return
		}
		w.Header().Set("Location", srv.url()+"/elsewhere")
		w.WriteHeader(http.StatusTemporaryRedirect)
	})
	pr, _, _ := newProvider(t, authJSON(srv, ""))
	if _, err := pr.Authenticate("p", "r-7", ipoeRequest()); err == nil || !strings.Contains(err.Error(), "answered 307") {
		t.Fatalf("redirect: %v", err)
	}
	if reqs := srv.requests(); len(reqs) != 1 || reqs[0].path != "/authenticate" {
		t.Fatalf("requests %v", reqs)
	}
}

// ADR 0109 point 5: the reply's bfd field is RADIUS's Veesix-BFD, a
// tri-state on the AuthResult: absent leaves the service profile's
// leaf to decide, false turns the session's BFD off and true on, and
// anything but a boolean refuses the admission by name.
func TestTheBfdFieldIsATriState(t *testing.T) {
	pr, n := reader()
	on, off := true, false
	for body, want := range map[string]*bool{
		`{"version": 1, "accept": true}`:               nil,
		`{"version": 1, "accept": true, "bfd": true}`:  &on,
		`{"version": 1, "accept": true, "bfd": false}`: &off,
	} {
		res, err := pr.readReply([]byte(body), n)
		if err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		if (res.Bfd == nil) != (want == nil) || (want != nil && *res.Bfd != *want) {
			t.Errorf("%s: bfd %v", body, res.Bfd)
		}
	}
	if pr.counted()["unknown reply field ignored"] != 0 {
		t.Fatalf("bfd counted as unknown: %v", pr.counted())
	}
	if _, err := pr.readReply([]byte(`{"version": 1, "accept": true, "bfd": 1}`), n); err == nil || !strings.Contains(err.Error(), "reply field bfd is not a bool") {
		t.Fatalf("an integer bfd: %v", err)
	}
}
