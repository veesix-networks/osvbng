// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/openconfig/goyang/pkg/yang"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// The support capture (ADR 0134, osvbng #912): what someone who helps an
// operator asks for, in one file on the machine the command runs on. It is
// read as any client reads, so it holds nothing the login may not read, and
// it is sent nowhere. Secrets are left out by the schema's own mark and
// subscribers by what is asked for: the state here is keyed by what the
// configuration sizes, never by a subscriber.

// supportState is the state a capture holds, each time it is read. The
// lists that grow with subscribers are not under any of them; the metrics
// scrape the same subtrees for the same reason (internal/cp/metrics).
var supportState = []string{
	"/system", "/user-planes", "/access/resilience-groups",
	"/subscriber-management/statistics", "/subscriber-management/drops",
	"/subscriber-management/ipoe", "/subscriber-management/pppoe", "/subscriber-management/aaa/radius",
	"/subscriber-management/ipv4-pools", "/subscriber-management/ipv6-pools", "/subscriber-management/pd-pools",
}

// supportShows are read once of each user plane: its host and dataplane, the
// reasons for its drops, and its punt path.
var supportShows = []string{"support", "errors", "punt"}

// leftOut takes the place of what is in the datastore and not in a capture.
const leftOut = "(left out)"

type captureAsk struct {
	file       string
	logs       []string
	subscriber string
	times      int
	every      time.Duration
}

// capture writes the file, readable by its owner alone, and says what is in
// it. What one part could not be read is said in the file and the rest is
// there: a capture is asked for when something is wrong.
func capture(ctx context.Context, c gpb.GNMIClient, s *config.Schema, ask captureAsk, w io.Writer) error {
	f, err := os.OpenFile(ask.file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	a := &archive{gz: gzip.NewWriter(f), at: time.Now()}
	a.tar = tar.NewWriter(a.gz)
	err = a.fill(ctx, c, s, ask, w)
	for _, close := range []func() error{a.tar.Close, a.gz.Close, f.Close} {
		if e := close(); err == nil {
			err = e
		}
	}
	if err != nil {
		os.Remove(ask.file)
		return err
	}
	fmt.Fprintf(w, "\nwritten to %s, readable by you alone. Nothing was sent. Look through it before you give it to anyone.\n", ask.file)
	return nil
}

type archive struct {
	gz   *gzip.Writer
	tar  *tar.Writer
	at   time.Time
	list strings.Builder
}

func (a *archive) add(name, about string, body []byte) error {
	if about != "" {
		fmt.Fprintf(&a.list, "%-28s %s\n", name, about)
	}
	if err := a.tar.WriteHeader(&tar.Header{Name: "osvbng-support/" + name, Mode: 0o600, Size: int64(len(body)), ModTime: a.at}); err != nil {
		return err
	}
	_, err := a.tar.Write(body)
	return err
}

func (a *archive) addJSON(name, about string, v any) error {
	body, err := json.MarshalIndent(v, "", " ")
	if err != nil { // covskip: every value came from a JSON document
		return err
	}
	return a.add(name, about, body)
}

func (a *archive) fill(ctx context.Context, c gpb.GNMIClient, s *config.Schema, ask captureAsk, w io.Writer) error {
	cfg := map[string]any{}
	for name, e := range s.Children(nil) {
		v, err := getType(ctx, c, config.Path{{Name: name}}, gpb.GetRequest_CONFIG)
		if status.Code(err) == codes.NotFound {
			continue
		}
		if err != nil {
			cfg[name] = unread(err)
			continue
		}
		cfg[name] = withoutSecrets(s, e, v)
	}
	if n := withoutUsers(cfg); n > 0 {
		cfg["local-users-left-out"] = n
	}
	if err := a.addJSON("configuration.json", "the running configuration, each secret and local user left out", cfg); err != nil {
		return err
	}
	var ups []string
	for i := range ask.times {
		if i > 0 {
			select {
			case <-time.After(ask.every):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		state := map[string]any{"read-at": time.Now().UTC().Format(time.RFC3339Nano)}
		for _, p := range supportState {
			path := config.MustParsePath(p)
			v, err := get(ctx, c, path, "")
			if status.Code(err) == codes.NotFound {
				continue
			}
			if err != nil {
				state[p] = unread(err)
				continue
			}
			if p == "/user-planes" {
				ups = userPlaneNames(v)
			}
			e, _ := s.Resolve(path) // TestSupportStateIsInTheSchema resolves every one
			state[p] = withoutSecrets(s, e, v)
		}
		about := ""
		if i == 0 {
			about = fmt.Sprintf("the state, %d times %s apart: workers, queues, drops, pools, counts of sessions", ask.times, ask.every)
		}
		if err := a.addJSON(fmt.Sprintf("state-%d.json", i+1), about, state); err != nil {
			return err
		}
	}
	for _, up := range ups {
		for _, show := range supportShows {
			var doc any
			p := config.Path{{Name: show, Keys: map[string]string{"user-plane": up}}}
			doc, err := get(ctx, c, p, showOrigin)
			if err != nil {
				doc = unread(err)
			}
			about := map[string]string{"support": "its host, its dataplane's settings and log", "errors": "the dataplane's reasons for each drop", "punt": "its path to the control plane"}[show]
			if err := a.addJSON(up+"/"+show+".json", about, scrubbed(doc)); err != nil {
				return err
			}
		}
	}
	if ask.subscriber != "" {
		v, err := get(ctx, c, config.Path{{Name: "subscriber-management"}, {Name: "subscribers"}, {Name: "subscriber", Keys: map[string]string{"id": ask.subscriber}}}, "")
		if err != nil {
			return fmt.Errorf("subscriber %s: %w", ask.subscriber, err)
		}
		if err := a.addJSON("subscriber.json", "THE SUBSCRIBER YOU NAMED, with address, MAC and username", v); err != nil {
			return err
		}
	}
	for _, name := range ask.logs {
		raw, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		if err := a.add("logs/"+filepath.Base(name), "the log you gave, each address, MAC and username replaced", scrub(raw)); err != nil {
			return err
		}
	}
	about := "An osvbng support capture, " + a.at.UTC().Format(time.RFC3339) + ".\n\n" + a.list.String()
	fmt.Fprint(w, about)
	return a.add("README.txt", "", []byte(about))
}

func unread(err error) map[string]any { return map[string]any{"not-read": errorText(err)} }

// userPlaneNames is every user plane in a read of them.
func userPlaneNames(v any) []string {
	m, _ := v.(map[string]any)
	var out []string
	for k, l := range m {
		if simple(k) != "user-plane" {
			continue
		}
		list, _ := l.([]any)
		for _, en := range list {
			e, _ := en.(map[string]any)
			if name, ok := e["name"].(string); ok {
				out = append(out, name)
			}
		}
	}
	return out
}

// withoutSecrets is v, read at e, with every leaf the schema marks
// osvbng:sensitive left out. A name the schema does not have is left out as
// well: what it holds is not known.
func withoutSecrets(s *config.Schema, e *yang.Entry, v any) any {
	switch x := v.(type) {
	case []any:
		out := make([]any, len(x))
		for i := range x {
			out[i] = withoutSecrets(s, e, x[i])
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, below := range x {
			next := s.Children(e)[simple(k)]
			if next == nil {
				out[k] = leftOut
				continue
			}
			if _, secret := s.Ext(next, "sensitive"); secret {
				out[k] = leftOut
				continue
			}
			out[k] = withoutSecrets(s, next, below)
		}
		return out
	}
	return v
}

// withoutUsers takes the local users, who are subscribers, out of the
// configuration and says how many there were.
func withoutUsers(cfg map[string]any) int {
	at := cfg
	for _, name := range []string{"subscriber-management", "aaa"} {
		at, _ = at[name].(map[string]any)
	}
	users, _ := at["users"].(map[string]any)
	list, _ := users["user"].([]any)
	delete(at, "users")
	return len(list)
}

var (
	macs      = regexp.MustCompile(`\b[0-9A-Fa-f]{2}(?:[:-][0-9A-Fa-f]{2}){5}\b`)
	macInID   = regexp.MustCompile(`-[0-9a-f]{12}\b`)
	ipv4s     = regexp.MustCompile(`\b(?:[0-9]{1,3}\.){3}[0-9]{1,3}\b`)
	ipv6s     = regexp.MustCompile(`(?:[0-9A-Fa-f]{1,4}:){2,7}(?::?[0-9A-Fa-f]{1,4})*(?:::)?|[0-9A-Fa-f]{1,4}(?::[0-9A-Fa-f]{1,4})*::(?:[0-9A-Fa-f]{1,4}(?::[0-9A-Fa-f]{1,4})*)?`)
	clock     = regexp.MustCompile(`^[0-9]{2}(?::[0-9]{2}){2}$`)
	usernames = regexp.MustCompile(`("(?:user|username|user-name|user_name|identity|agent_remote_id|agent_circuit_id|circuit_id|remote_id|hostname)":")((?:[^"\\]|\\.)*)(")`)
	scrubKey  = func() []byte {
		k := make([]byte, 32)
		rand.Read(k)
		return k
	}()
)

// scrub puts in place of each address, MAC and username a word made of it,
// the same all through one capture, so that the lines of one subscriber can
// be told together and not whose they are. The key is made for the capture
// and kept nowhere.
func scrub(raw []byte) []byte {
	word := func(kind string) func(string) string {
		return func(what string) string {
			m := hmac.New(sha256.New, scrubKey)
			io.WriteString(m, strings.ToLower(what))
			return kind + "-" + hex.EncodeToString(m.Sum(nil)[:4])
		}
	}
	t := usernames.ReplaceAllStringFunc(string(raw), func(hit string) string {
		p := usernames.FindStringSubmatch(hit)
		if p[2] == "" {
			return hit
		}
		return p[1] + word("name")(p[2]) + p[3]
	})
	t = macs.ReplaceAllStringFunc(t, word("mac"))
	t = macInID.ReplaceAllStringFunc(t, func(hit string) string { return "-" + word("mac")(hit[1:]) })
	t = ipv4s.ReplaceAllStringFunc(t, word("ip"))
	t = ipv6s.ReplaceAllStringFunc(t, func(hit string) string {
		if clock.MatchString(hit) {
			return hit // a time of day
		}
		return word("ip")(hit)
	})
	return []byte(t)
}

// scrubbed is scrub on every string of a document but the names of things.
func scrubbed(v any) any {
	switch x := v.(type) {
	case string:
		return string(scrub([]byte(x)))
	case []any:
		out := make([]any, len(x))
		for i := range x {
			out[i] = scrubbed(x[i])
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for _, k := range slices.Sorted(maps.Keys(x)) {
			out[k] = scrubbed(x[k])
		}
		return out
	}
	return v
}
