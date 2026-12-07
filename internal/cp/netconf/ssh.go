// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package netconf

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net"
	"os"
	"path/filepath"
	"unicode/utf8"

	"golang.org/x/crypto/ssh"
)

// The SSH transport (rfc6242; ADR 0061 point 9; NC-4, NC-5, NC-40,
// NC-41, NC-45): the client authenticates by password against the
// credentials file or by a public key in its OpenSSH authorized_keys
// file before anything else happens (rfc6242 6); the SSH username is
// the NETCONF username unmodified and a username XML cannot carry
// drops the session (rfc6242 3); one session channel's "netconf"
// subsystem request starts the session and every other request on the
// channel (shell, exec, pty-req, another subsystem) is refused (3).
// Every authentication outcome is one audit line with the username
// attempted and the peer, never the credential (GL-22).

// serveConn runs the SSH handshake and the channels of one connection.
func (s *Server) serveConn(nconn net.Conn, hostKey ssh.Signer) {
	defer nconn.Close()
	peer := nconn.RemoteAddr().String()
	cfg := &ssh.ServerConfig{
		ServerVersion:    "SSH-2.0-osvbng-cp",
		PasswordCallback: s.passwordCallback,
		PublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			return s.publicKeyCallback(conn, key)
		},
		AuthLogCallback: func(conn ssh.ConnMetadata, method string, err error) {
			if err == nil {
				s.log.Info("netconf authenticated", "username", conn.User(), "method", method, "peer", peer)
			} else if method != "none" {
				// The "none" probe is how a client asks which methods
				// exist, not an attempt (RFC 4252 5.2).
				s.log.Warn("netconf refused", "username", conn.User(), "method", method, "peer", peer, "outcome", err.Error())
			}
		},
	}
	cfg.AddHostKey(hostKey)
	sconn, chans, reqs, err := ssh.NewServerConn(nconn, cfg)
	if err != nil {
		s.log.Warn("netconf connection refused", "peer", peer, "outcome", err.Error())
		return
	}
	defer sconn.Close()
	go ssh.DiscardRequests(reqs)
	for ch := range chans {
		if ch.ChannelType() != "session" {
			ch.Reject(ssh.UnknownChannelType, "only session channels carry the netconf subsystem") //nolint:errcheck // the client is gone or not interested
			continue
		}
		go s.serveChannel(sconn, ch, peer)
	}
}

// passwordCallback checks a password user against the credentials
// file (ADR 0061 point 9: the gNMI users; tokens do not apply to SSH).
func (s *Server) passwordCallback(conn ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
	if !xmlSafe(conn.User()) {
		return nil, errors.New("username is not representable in XML (rfc6242 3)")
	}
	if s.store == nil || !s.store.CheckPassword(conn.User(), string(password)) {
		return nil, errors.New("unknown user or wrong password")
	}
	return &ssh.Permissions{}, nil
}

// publicKeyCallback accepts a key listed in the user's authorized_keys
// file under the keys directory, OpenSSH's format line by line
// (sshd(8)); options on a line are not interpreted.
func (s *Server) publicKeyCallback(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
	if !xmlSafe(conn.User()) {
		return nil, errors.New("username is not representable in XML (rfc6242 3)")
	}
	if s.keysDir == "" {
		return nil, errors.New("no authorized keys directory")
	}
	// The file is the user's name; a name with a path separator could
	// name a file outside the directory and is refused.
	if conn.User() != filepath.Base(conn.User()) || conn.User() == "." || conn.User() == ".." {
		return nil, errors.New("username is not a file name")
	}
	data, err := os.ReadFile(filepath.Join(s.keysDir, conn.User()))
	if err != nil {
		return nil, errors.New("no authorized keys for the user")
	}
	want := key.Marshal()
	for len(data) > 0 {
		k, _, _, rest, err := ssh.ParseAuthorizedKey(data)
		if err != nil {
			break
		}
		if bytes.Equal(k.Marshal(), want) {
			return &ssh.Permissions{}, nil
		}
		data = rest
	}
	return nil, errors.New("key is not authorized for the user")
}

// xmlSafe reports whether every rune of the username is an XML Char
// (XML 1.0 2.2), rfc6242 3's representability test.
func xmlSafe(user string) bool {
	if user == "" || !utf8.ValidString(user) {
		return false
	}
	for _, r := range user {
		switch {
		case r == 0x9 || r == 0xA || r == 0xD:
		case r >= 0x20 && r <= 0xD7FF:
		case r >= 0xE000 && r <= 0xFFFD:
		case r >= 0x10000 && r <= 0x10FFFF:
		default:
			return false
		}
	}
	return true
}

// serveChannel answers one session channel's requests: the netconf
// subsystem starts the session once, everything else is refused.
func (s *Server) serveChannel(conn *ssh.ServerConn, nc ssh.NewChannel, peer string) {
	ch, reqs, err := nc.Accept()
	if err != nil { // covskip: Accept fails only when the connection is already gone
		return
	}
	started := false
	for req := range reqs {
		switch {
		case req.Type == "subsystem" && subsystemName(req.Payload) == "netconf" && !started:
			started = true
			req.Reply(true, nil) //nolint:errcheck // the reply's loss is the channel's end, seen by the session
			go s.runSession(ch, conn.User(), peer)
		default:
			s.log.Warn("netconf channel request refused", "username", conn.User(), "peer", peer, "request", req.Type, "subsystem", subsystemName(req.Payload))
			req.Reply(false, nil) //nolint:errcheck // as above
		}
	}
	if !started {
		ch.Close()
	}
}

// subsystemName reads a subsystem request's payload: a string in SSH
// wire form (RFC 4254 6.5), uint32 length and the bytes.
func subsystemName(payload []byte) string {
	if len(payload) < 4 {
		return ""
	}
	n := binary.BigEndian.Uint32(payload)
	if uint32(len(payload)-4) < n {
		return ""
	}
	return string(payload[4 : 4+n])
}
