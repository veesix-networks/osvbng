// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/openconfig/goyang/pkg/yang"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/veesix-networks/osvbng/internal/cp/builtin"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

const planted = "pl4nted-s3cret"

// document is one of everything the schema has under e, the planted word in
// each leaf it marks as a secret.
func document(s *config.Schema, e *yang.Entry) any {
	if e != nil && !e.IsDir() {
		if _, secret := s.Ext(e, "sensitive"); secret {
			return planted
		}
		return "x"
	}
	out := map[string]any{}
	for name, next := range s.Children(e) {
		v := document(s, next)
		if next.IsList() {
			v = []any{v}
		}
		out[name] = v
	}
	return out
}

// SUP-2: what the schema marks is left out wherever it is, so a secret is
// one by its mark; and every leaf that is one by its name has the mark.
func TestACaptureHasNoSecretOfTheModel(t *testing.T) {
	s, err := builtin.Schema()
	if err != nil {
		t.Fatal(err)
	}
	whole := document(s, nil)
	raw, _ := json.Marshal(whole)
	if n := bytes.Count(raw, []byte(planted)); n < 15 {
		t.Fatalf("only %d secrets in the model", n)
	}
	kept, _ := json.Marshal(withoutSecrets(s, nil, whole))
	if bytes.Contains(kept, []byte(planted)) {
		t.Fatal("a secret is in the capture")
	}
	if got := withoutSecrets(s, nil, map[string]any{"no-such-node": "word"}); got.(map[string]any)["no-such-node"] != leftOut {
		t.Fatalf("a name the schema does not have: %v", got)
	}
	named := regexp.MustCompile(`password|secret|token|(^|-)key$`)
	notSecret := map[string]bool{"partner-key": true, "actor-key": true}
	var walk func(e *yang.Entry)
	walk = func(e *yang.Entry) {
		for name, next := range s.Children(e) {
			if next.IsDir() {
				walk(next)
				continue
			}
			if _, marked := s.Ext(next, "sensitive"); !marked && named.MatchString(name) && !notSecret[name] {
				t.Errorf("%s is a secret by its name and not marked osvbng:sensitive", next.Path())
			}
		}
	}
	walk(nil)
}

// SUP-4: a subscriber's address, MAC and username are words that cannot be
// turned back, the same for the same one; what is not one of them stays.
func TestScrubReplacesWhoASubscriberIs(t *testing.T) {
	in := `{"time":"2026-12-24T21:08:01.521Z","msg":"dhcp reply","mac":"02:00:00:00:00:28","ip":"10.1.1.31","ipv6":"2001:db8:2::16","prefix":"2001:db8:200:1500::/56","ac":"olt-ipoe","username":"alice \"a\" smith","id":"sess-olt-ipoe@28-020000000028"}
21:33:34 session 02-00-00-00-00-28 up at fe80::ff:fe00:28, was 10.1.1.31:67, osvbng 1.2.0 version 26.06`
	out := string(scrub([]byte(in)))
	// The link-local address by its own text, not by "fe80": a word put
	// in place of an address is eight hex digits of a key made for the
	// run, and one run in some thousands spells fe80 in one of them
	// (mac-684efe80, in the gate of osvbng #1108).
	for _, gone := range []string{"02:00:00:00:00:28", "02-00-00-00-00-28", "10.1.1.31", "2001:db8", "fe80::", "ff:fe00:28", "alice", "smith", "020000000028"} {
		if strings.Contains(out, gone) {
			t.Errorf("%s is still there: %s", gone, out)
		}
	}
	for _, stays := range []string{"2026-12-24T21:08:01.521Z", "dhcp reply", "olt-ipoe", "21:33:34", "osvbng 1.2.0", "26.06"} {
		if !strings.Contains(out, stays) {
			t.Errorf("%s is gone: %s", stays, out)
		}
	}
	words := regexp.MustCompile(`ip-[0-9a-f]{8}`).FindAllString(out, -1)
	if len(words) < 5 || words[0] != words[len(words)-1] {
		t.Errorf("one address is one word through the file: %v in %s", words, out)
	}
}

// cpStub answers a Get from documents by path.
type cpStub struct {
	gpb.GNMIClient
	state, configuration, shows map[string]string
	refuse                      string
}

func (c *cpStub) Get(_ context.Context, r *gpb.GetRequest, _ ...grpc.CallOption) (*gpb.GetResponse, error) {
	p, from := fromGNMI(nil, r.Path[0]).String(), c.state
	switch {
	case r.Path[0].Origin == showOrigin:
		from = c.shows
	case r.Type == gpb.GetRequest_CONFIG:
		from = c.configuration
	}
	if p == c.refuse {
		return nil, status.Error(codes.Unavailable, "gone")
	}
	doc, ok := from[p]
	if !ok {
		return nil, status.Error(codes.NotFound, p)
	}
	return &gpb.GetResponse{Notification: []*gpb.Notification{{Update: []*gpb.Update{{Val: &gpb.TypedValue{Value: &gpb.TypedValue_JsonVal{JsonVal: []byte(doc)}}}}}}}, nil
}

// SUP-1 to SUP-4: one file of one's own with what was asked for, what could
// not be read said in it, no secret, and no subscriber but the one named.
func TestCaptureWritesOneFile(t *testing.T) {
	s, err := builtin.Schema()
	if err != nil {
		t.Fatal(err)
	}
	c := &cpStub{
		configuration: map[string]string{
			"/subscriber-management": `{"aaa":{"users":{"user":[{"username":"alice","config":{"username":"alice","password":"` + planted + `"}}]},"radius":{"server-groups":{"server-group":[{"name":"g1","servers":{"server":[{"address":"192.0.2.9","config":{"address":"192.0.2.9","secret-key":"` + planted + `"}}]}}]}}}}`},
		state: map[string]string{
			"/user-planes": `{"user-plane":[{"name":"up-1","state":{"associated":true}}]}`,
			"/subscriber-management/subscribers/subscriber[id=sess-1]": `{"id":"sess-1","state":{"username":"bob"}}`},
		shows:  map[string]string{"/support[user-plane=up-1]": `{"dataplane":{"log":"client 02:00:00:00:00:28"}}`, "/errors[user-plane=up-1]": `[{"node":"ip4-input","count":7}]`},
		refuse: "/system",
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "cp.log")
	if err := os.WriteFile(log, []byte(`{"username":"alice"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	read := func(ask captureAsk) map[string]string {
		t.Helper()
		ask.file = filepath.Join(dir, "out"+ask.subscriber+".tar.gz")
		var said strings.Builder
		if err := capture(context.Background(), c, s, ask, &said); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(said.String(), "Nothing was sent") || !strings.Contains(said.String(), "configuration.json") {
			t.Fatalf("it says what it holds: %s", said.String())
		}
		st, _ := os.Stat(ask.file)
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("mode %v", st.Mode())
		}
		f, _ := os.Open(ask.file)
		defer f.Close()
		gz, err := gzip.NewReader(f)
		if err != nil {
			t.Fatal(err)
		}
		files := map[string]string{}
		for tr := tar.NewReader(gz); ; {
			h, err := tr.Next()
			if err == io.EOF {
				return files
			}
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(tr)
			files[strings.TrimPrefix(h.Name, "osvbng-support/")] = string(body)
		}
	}
	files := read(captureAsk{logs: []string{log}, times: 2})
	for name, want := range map[string]string{
		"README.txt": "state-1.json", "configuration.json": "192.0.2.9", "state-1.json": "associated", "state-2.json": "gone",
		"up-1/support.json": "client mac-", "up-1/errors.json": "ip4-input", "up-1/punt.json": "not-read", "logs/cp.log": "name-"} {
		if !strings.Contains(files[name], want) {
			t.Errorf("%s has no %q: %s", name, want, files[name])
		}
	}
	for name, body := range files {
		for _, gone := range []string{planted, "alice", "bob", "02:00:00"} {
			if strings.Contains(body, gone) {
				t.Errorf("%s has %q: %s", name, gone, body)
			}
		}
	}
	if !strings.Contains(files["configuration.json"], `"local-users-left-out": 1`) {
		t.Errorf("the users are counted: %s", files["configuration.json"])
	}
	if files := read(captureAsk{subscriber: "sess-1", times: 1}); !strings.Contains(files["subscriber.json"], "bob") {
		t.Errorf("the subscriber named: %v", files)
	}
	// A file that is there is not written over, and a capture that fails
	// leaves none.
	if err := capture(context.Background(), c, s, captureAsk{file: log, times: 1}, io.Discard); err == nil {
		t.Error("written over a file")
	}
	for _, ask := range []captureAsk{{subscriber: "nobody", times: 1}, {logs: []string{dir + "/none"}, times: 1}} {
		ask.file = filepath.Join(dir, "failed.tar.gz")
		if err := capture(context.Background(), c, s, ask, io.Discard); err == nil {
			t.Errorf("no error: %+v", ask)
		}
		if _, err := os.Stat(ask.file); err == nil {
			t.Error("a failed capture left its file")
		}
	}
}

func TestSupportStateIsInTheSchema(t *testing.T) {
	s, err := builtin.Schema()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range supportState {
		if _, err := s.Resolve(config.MustParsePath(p)); err != nil {
			t.Error(err)
		}
	}
	for args, ok := range map[string]bool{"support-capture out.tgz": true, "support-capture -log a -log b -times 1 -every 1s out.tgz": true,
		"support-capture": false, "support-capture -times 0 out.tgz": false, "support-capture -nope out.tgz": false} {
		if _, err := parse(strings.Fields(args)); (err == nil) != ok {
			t.Errorf("%s: %v", args, err)
		}
	}
}

// failsAt takes its first n writes and refuses the rest.
type failsAt struct{ n, writes int }

func (f *failsAt) Write(p []byte) (int, error) {
	f.writes++
	if f.writes > f.n {
		return 0, errors.New("no space left on device")
	}
	return len(p), nil
}

// SUP-1: a capture that cannot be written whole is an error, at
// whichever of its files the disk stopped taking: nobody is handed
// half a capture as if it were one.
func TestACaptureTheDiskStopsTakingFails(t *testing.T) {
	s, err := builtin.Schema()
	if err != nil {
		t.Fatal(err)
	}
	c := &cpStub{
		configuration: map[string]string{"/system": `{"config":{"name":"bng-1"}}`},
		// A member beside the list is not a user plane.
		state: map[string]string{
			"/user-planes": `{"count":1,"user-plane":[{"name":"up-1","state":{"associated":true}}]}`,
			"/subscriber-management/subscribers/subscriber[id=sess-1]": `{"id":"sess-1","state":{"username":"bob"}}`},
		shows: map[string]string{"/support[user-plane=up-1]": `{}`},
	}
	log := filepath.Join(t.TempDir(), "cp.log")
	// A name that is empty is nobody's and stays as it is.
	if err := os.WriteFile(log, []byte(`{"username":"","user":"alice"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ask := captureAsk{logs: []string{log}, subscriber: "sess-1", times: 2, every: time.Millisecond}
	refused := 0
	for n := 0; ; n++ {
		if n > 200 {
			t.Fatal("the capture never ran out of writes")
		}
		disk := &failsAt{n: n}
		a := &archive{tar: tar.NewWriter(disk), at: time.Now()}
		err := a.fill(context.Background(), c, s, ask, io.Discard)
		if disk.writes <= n {
			if err != nil {
				t.Fatalf("with every write taken: %v", err)
			}
			break
		}
		if err == nil || !strings.Contains(err.Error(), "no space left on device") {
			t.Fatalf("write %d refused: %v", n, err)
		}
		refused++
	}
	// The configuration, two states, three shows, the subscriber, the
	// log and the README: each has a header and a body to refuse.
	if refused < 9 {
		t.Fatalf("only %d writes were refused", refused)
	}
	if out := string(scrub([]byte(`{"username":"","user":"alice"}`))); !strings.Contains(out, `"username":""`) || strings.Contains(out, "alice") {
		t.Fatalf("an empty name beside a name: %s", out)
	}

	// A capture cut short between two reads of the state leaves no file.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	file := filepath.Join(t.TempDir(), "cut.tar.gz")
	if err := capture(ctx, c, s, captureAsk{file: file, times: 2, every: time.Hour}, io.Discard); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a capture cut short: %v", err)
	}
	if _, err := os.Stat(file); err == nil {
		t.Fatal("a capture cut short left its file")
	}
}
