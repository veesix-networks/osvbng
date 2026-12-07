// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package aaa

import (
	"crypto/md5"
	"strings"
	"testing"

	"github.com/veesix-networks/osvbng/internal/cp/pipeline"
)

// rfc1334 2.2.2, rfc1994 4.1, 4.2, PP-72, PP-73, PP-76; design/
// pppoe-and-radius.md, the local user's credential (Brandon,
// 2026-10-18): the credentials arm reaches the local provider, which
// compares a PAP password whole and recomputes the CHAP Response as
// MD5 over the Identifier, the secret and the Challenge Value; a user
// without a password is admitted under PAP whatever was sent and
// refused under CHAP, since nothing can verify a Response; a protocol
// without a credential is admitted on the identity alone; an unknown
// credential protocol is refused; the password rides the user record
// and $peer-id$ builds the username from the PPP peer's name.
func TestCredentialsReachTheProvider(t *testing.T) {
	ds := start(t)
	commit(t, ds, `{"subscriber-management": {
	  "subscriber-profiles": {"subscriber-profile": [{"config": {"name": "ppp", "aaa-policy": "peers"}}]},
	  "aaa": {
	    "policies": {"policy": [{"config": {"name": "peers", "authentication-provider": "LOCAL", "username-format": "$peer-id$"}}]},
	    "users": {"user": [{"config": {"username": "alice", "password": "secret"}}, {"config": {"username": "line-7"}}]}
	  }}}`)
	s := New(nil, ds)
	challenge := []byte("0123456789abcdef")
	h := md5.New()
	h.Write([]byte{9})
	h.Write([]byte("secret"))
	h.Write(challenge)
	good := h.Sum(nil)
	bad := append([]byte{}, good...)
	bad[0] ^= 1
	cases := []struct {
		name string
		peer string
		cred pipeline.Credentials
		want string
	}{
		{"pap accepted", "alice", pipeline.Credentials{Protocol: "PAP", Password: "secret"}, ""},
		{"pap refused", "alice", pipeline.Credentials{Protocol: "PAP", Password: "wrong"}, "pap password does not match"},
		{"pap passwordless", "line-7", pipeline.Credentials{Protocol: "PAP", Password: "anything"}, ""},
		{"chap accepted", "alice", pipeline.Credentials{Protocol: "CHAP", ChapID: 9, ChapChallenge: challenge, ChapResponse: good}, ""},
		{"chap refused", "alice", pipeline.Credentials{Protocol: "CHAP", ChapID: 9, ChapChallenge: challenge, ChapResponse: bad}, "chap response does not match"},
		{"chap passwordless", "line-7", pipeline.Credentials{Protocol: "CHAP", ChapID: 9, ChapChallenge: challenge, ChapResponse: good}, "cannot be verified"},
		{"none", "alice", pipeline.Credentials{}, ""},
		{"unknown", "alice", pipeline.Credentials{Protocol: "EAP"}, "unsupported credential protocol"},
	}
	for _, c := range cases {
		res, err := s.Authenticate(pipeline.AuthRequest{SubscriberProfile: "ppp", Evidence: pipeline.Evidence{PeerID: c.peer}, Credentials: c.cred})
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: refused: %v", c.name, err)
		case c.want == "" && res.Username != c.peer:
			t.Errorf("%s: username %q", c.name, res.Username)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
	if err := CheckFormat("$peer-id$@$remote-id$"); err != nil {
		t.Fatal(err)
	}
}
