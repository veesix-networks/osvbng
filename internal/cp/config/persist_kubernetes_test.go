// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package config

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/veesix-networks/osvbng/internal/kube"
)

// fakeAPI is the slice of the Kubernetes API the store calls: secrets
// in one namespace, the label selector, paged lists, merge patches of
// data, Status objects on failure. It checks the bearer token against
// the token file on every request, which is what proves the client
// re-reads a rotated token.
type fakeAPI struct {
	t         *testing.T
	srv       *httptest.Server
	dir       string
	namespace string

	mu      sync.Mutex
	secrets map[string]kube.Secret
	// fail answers "<METHOD>" or "<METHOD> <name>" with that code and a
	// Status body; a request that matches is not otherwise served.
	fail  map[string]int
	calls []string
}

func newFakeAPI(t *testing.T) *fakeAPI {
	f := &fakeAPI{t: t, namespace: "osvbng", secrets: map[string]kube.Secret{}, fail: map[string]int{}}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	f.dir = t.TempDir()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.srv.Certificate().Raw})
	f.write("ca.crt", string(ca))
	f.write("namespace", f.namespace+"\n")
	f.write("token", "tok-1\n")
	u, _ := url.Parse(f.srv.URL)
	host, port, _ := net.SplitHostPort(u.Host)
	t.Setenv("KUBERNETES_SERVICE_HOST", host)
	t.Setenv("KUBERNETES_SERVICE_PORT_HTTPS", port)
	return f
}

func (f *fakeAPI) write(name, content string) {
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte(content), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeAPI) status(w http.ResponseWriter, code int, reason, msg string) {
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]any{"kind": "Status", "status": "Failure", "reason": reason, "message": msg, "code": code})
}

func (f *fakeAPI) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	token, _ := os.ReadFile(filepath.Join(f.dir, "token"))
	if r.Header.Get("Authorization") != "Bearer "+strings.TrimSpace(string(token)) {
		f.status(w, http.StatusUnauthorized, "Unauthorized", "token "+r.Header.Get("Authorization"))
		return
	}
	prefix := "/api/v1/namespaces/" + f.namespace + "/secrets"
	if !strings.HasPrefix(r.URL.Path, prefix) {
		f.status(w, http.StatusNotFound, "NotFound", r.URL.Path)
		return
	}
	name := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, prefix), "/")
	f.calls = append(f.calls, strings.TrimSpace(r.Method+" "+name))
	for _, k := range []string{r.Method + " " + name, r.Method} {
		if code, ok := f.fail[k]; ok {
			f.status(w, code, http.StatusText(code), "injected")
			return
		}
	}
	body, _ := io.ReadAll(r.Body)
	switch {
	case r.Method == http.MethodPost && name == "":
		var s kube.Secret
		if err := json.Unmarshal(body, &s); err != nil || s.Kind != "Secret" || r.Header.Get("Content-Type") != "application/json" {
			f.status(w, http.StatusBadRequest, "BadRequest", "body")
			return
		}
		if _, dup := f.secrets[s.Metadata.Name]; dup {
			f.status(w, http.StatusConflict, "AlreadyExists", "secrets \""+s.Metadata.Name+"\" already exists")
			return
		}
		f.secrets[s.Metadata.Name] = s
		w.WriteHeader(http.StatusCreated)
		w.Write(body)
	case r.Method == http.MethodGet && name == "":
		f.list(w, r)
	case r.Method == http.MethodGet:
		s, ok := f.secrets[name]
		if !ok {
			f.status(w, http.StatusNotFound, "NotFound", "secrets \""+name+"\" not found")
			return
		}
		json.NewEncoder(w).Encode(s)
	case r.Method == http.MethodPatch:
		s, ok := f.secrets[name]
		if !ok || r.Header.Get("Content-Type") != "application/merge-patch+json" {
			f.status(w, http.StatusNotFound, "NotFound", name)
			return
		}
		var p struct{ Data map[string][]byte }
		json.Unmarshal(body, &p)
		for k, v := range p.Data {
			s.Data[k] = v
		}
		f.secrets[name] = s
		json.NewEncoder(w).Encode(s)
	case r.Method == http.MethodDelete:
		if _, ok := f.secrets[name]; !ok {
			f.status(w, http.StatusNotFound, "NotFound", name)
			return
		}
		delete(f.secrets, name)
		w.Write([]byte(`{"kind":"Status","status":"Success"}`))
	default:
		f.status(w, http.StatusMethodNotAllowed, "MethodNotAllowed", r.Method)
	}
}

// list serves the label selector "k=v" and pages of limit by name,
// with the continue token the index of the next item.
func (f *fakeAPI) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	k, v, _ := strings.Cut(q.Get("labelSelector"), "=")
	var names []string
	for n, s := range f.secrets {
		if s.Metadata.Labels[k] == v {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	start, _ := strconv.Atoi(q.Get("continue"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	end := min(start+limit, len(names))
	var out kube.SecretList
	for _, n := range names[start:end] {
		out.Items = append(out.Items, f.secrets[n])
	}
	if end < len(names) {
		out.Metadata.Continue = strconv.Itoa(end)
	}
	json.NewEncoder(w).Encode(out)
}

func (f *fakeAPI) store(t *testing.T, instance string, retain int) *Kubernetes {
	t.Helper()
	api, err := kube.InCluster(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	k, err := newKubernetes(slog.Default(), api, instance, retain)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func (f *fakeAPI) names() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n []string
	for name := range f.secrets {
		n = append(n, name)
	}
	sort.Strings(n)
	return n
}

// HLM-5, HLM-6: generations round-trip through Secrets, the history is
// pruned to the retention, and a reopened datastore restores running
// at the same generation from the Secrets alone.
func TestKubernetesStoreSurvivesReopen(t *testing.T) {
	f := newFakeAPI(t)
	d := openTest(t, f.store(t, "cp", 3))
	for _, host := range []string{"a", "b", "c", "d", "e"} {
		setHost(t, d, "op", host)
		if _, err := d.Commit(CommitRequest{Principal: "op", Frontend: "test"}); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Join(f.names(), ","); got != "cp-gen-3,cp-gen-4,cp-gen-5" {
		t.Fatalf("retained %s", got)
	}
	s := f.secrets["cp-gen-5"]
	if s.Type != generationSecretType || s.Metadata.Labels[instanceLabel] != "cp" {
		t.Fatalf("secret shape %+v", s.Metadata)
	}
	d2 := openTest(t, f.store(t, "cp", 3))
	tree, gen := d2.Running()
	if n, _ := tree.Get(mustPath(t, "/system/hostname")); gen != 5 || n.Lexical() != "e" {
		t.Fatalf("reopen restored generation %d hostname %v", gen, n)
	}
	// Generation 6 after a reopen prunes 3 by the numbers Load learned.
	setHost(t, d2, "op", "f")
	if _, err := d2.Commit(CommitRequest{Principal: "op", Frontend: "test"}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.names(), ","); got != "cp-gen-4,cp-gen-5,cp-gen-6" {
		t.Fatalf("retained after reopen %s", got)
	}
}

// Load orders by generation number, not by the API's name order
// (gen-10 lists before gen-9), across pages, and ignores another
// instance's Secrets and a labelled Secret of another type.
func TestKubernetesStoreLoadOrderAndScope(t *testing.T) {
	f := newFakeAPI(t)
	k := f.store(t, "cp", 50)
	other := f.store(t, "other", 50)
	for n := uint64(1); n <= 12; n++ {
		if err := k.Save(Record{Number: n, Tree: []byte(`{}`)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := other.Save(Record{Number: 1}); err != nil {
		t.Fatal(err)
	}
	f.secrets["cp-stray"] = kube.Secret{Metadata: kube.Meta{Name: "cp-stray", Labels: map[string]string{instanceLabel: "cp"}}, Type: "Opaque"}
	records, err := k.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 12 {
		t.Fatalf("%d records", len(records))
	}
	for i, r := range records {
		if r.Number != uint64(i+1) {
			t.Fatalf("record %d is generation %d", i, r.Number)
		}
	}
}

// A confirmed commit's Secret carries the unconfirmed flag until the
// confirmation patches it; a restart in between reverts (CFG-40).
func TestKubernetesStoreConfirm(t *testing.T) {
	f := newFakeAPI(t)
	k := f.store(t, "cp", 5)
	d := openTest(t, k)
	setHost(t, d, "op", "a")
	if _, err := d.Commit(CommitRequest{Principal: "op", Frontend: "test"}); err != nil {
		t.Fatal(err)
	}
	setHost(t, d, "op", "b")
	if _, err := d.Commit(CommitRequest{Principal: "op", Frontend: "test", Confirmed: true, ConfirmToken: "x"}); err != nil {
		t.Fatal(err)
	}
	r, err := decodeRecord(ptr(f.secrets["cp-gen-2"]))
	if err != nil || !r.Unconfirmed || r.RevertTo != 1 {
		t.Fatalf("unconfirmed record %+v %v", r, err)
	}
	if err := d.Confirm("x"); err != nil {
		t.Fatal(err)
	}
	r, _ = decodeRecord(ptr(f.secrets["cp-gen-2"]))
	if r.Unconfirmed {
		t.Fatal("confirm did not patch the secret")
	}
	if !contains(f.calls, "PATCH cp-gen-2") {
		t.Fatalf("calls %v", f.calls)
	}
	// A pruned or unknown generation has nothing to confirm.
	if err := k.Confirm(9); err != nil {
		t.Fatal(err)
	}
	// HLM-9: the store's whole life is create, get, list, patch and
	// delete on secrets in its own namespace (the fake answers any
	// other path 404, which would have failed a call above), the Role
	// the chart renders and nothing more.
	if _, err := k.Load(); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.calls {
		if verb, _, _ := strings.Cut(c, " "); !strings.Contains("POST GET PATCH DELETE", verb) {
			t.Fatalf("call %q outside the store's verbs", c)
		}
	}
}

func ptr(s kube.Secret) *kube.Secret { return &s }

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// The token is read on every request: a rotated token is used at once.
func TestKubernetesClientRereadsToken(t *testing.T) {
	f := newFakeAPI(t)
	k := f.store(t, "cp", 5)
	if err := k.Save(Record{Number: 1}); err != nil {
		t.Fatal(err)
	}
	f.write("token", "tok-2")
	if _, err := k.Load(); err != nil {
		t.Fatalf("rotated token not used: %v", err)
	}
	os.Remove(filepath.Join(f.dir, "token"))
	if _, err := k.Load(); err == nil || !strings.Contains(err.Error(), "service account token") {
		t.Fatalf("missing token: %v", err)
	}
}

// HLM-5: a generation over the Secret limit is refused naming the
// size before it reaches the API (the datastore fails the commit on
// any Save error and running does not move).
func TestKubernetesStoreRefusesOversizeGeneration(t *testing.T) {
	f := newFakeAPI(t)
	k := f.store(t, "cp", 5)
	big := make([]byte, 3<<20/2)
	rand.Read(big)
	err := k.Save(Record{Number: 1, Tree: big})
	if err == nil || !strings.Contains(err.Error(), "bytes gzipped, over the 1048576 byte limit") {
		t.Fatalf("oversize: %v", err)
	}
	if len(f.secrets) != 0 {
		t.Fatal("oversize generation reached the API")
	}
}

// Every API refusal reaches the caller with the Status message; a
// failed prune does not fail a saved generation and is retried.
func TestKubernetesStoreFailures(t *testing.T) {
	f := newFakeAPI(t)
	k := f.store(t, "cp", 1)
	f.fail["POST"] = http.StatusForbidden
	err := k.Save(Record{Number: 1})
	if err == nil || !strings.Contains(err.Error(), "403 Forbidden: injected") {
		t.Fatalf("create refused: %v", err)
	}
	delete(f.fail, "POST")
	if err := k.Save(Record{Number: 1}); err != nil {
		t.Fatal(err)
	}
	// Generation 1 already exists: the conflict is an error.
	if err := k.Save(Record{Number: 1}); err == nil || !strings.Contains(err.Error(), "AlreadyExists") {
		t.Fatalf("duplicate: %v", err)
	}
	f.fail["DELETE cp-gen-1"] = http.StatusInternalServerError
	if err := k.Save(Record{Number: 2}); err != nil {
		t.Fatalf("a failed prune failed the save: %v", err)
	}
	if got := strings.Join(f.names(), ","); got != "cp-gen-1,cp-gen-2" {
		t.Fatalf("after failed prune %s", got)
	}
	delete(f.fail, "DELETE cp-gen-1")
	// The next save retries the prune; one already gone is fine.
	delete(f.secrets, "cp-gen-1")
	if err := k.Save(Record{Number: 3}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.names(), ","); got != "cp-gen-3" {
		t.Fatalf("after retry %s", got)
	}

	f.fail["GET cp-gen-3"] = http.StatusForbidden
	if err := k.Confirm(3); err == nil {
		t.Fatal("confirm get refused")
	}
	delete(f.fail, "GET cp-gen-3")
	f.fail["PATCH"] = http.StatusForbidden
	if err := k.Confirm(3); err == nil {
		t.Fatal("confirm patch refused")
	}
	delete(f.fail, "PATCH")
	f.fail["GET"] = http.StatusForbidden
	if _, err := k.Load(); err == nil {
		t.Fatal("list refused")
	}
	delete(f.fail, "GET")

	// A Secret whose record does not decode fails Load and Confirm by
	// name rather than opening on a partial history.
	f.secrets["cp-gen-3"] = kube.Secret{Metadata: kube.Meta{Name: "cp-gen-3", Labels: map[string]string{instanceLabel: "cp"}},
		Type: generationSecretType, Data: map[string][]byte{recordKey: []byte("not gzip")}}
	if _, err := k.Load(); err == nil || !strings.Contains(err.Error(), "secret cp-gen-3") {
		t.Fatalf("bad record: %v", err)
	}
	if err := k.Confirm(3); err == nil {
		t.Fatal("confirm of a bad record")
	}
}

func TestKubernetesRecordDecodeErrors(t *testing.T) {
	gz := func(b []byte) []byte {
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		zw.Write(b)
		zw.Close()
		return buf.Bytes()
	}
	notJSON := &kube.Secret{Data: map[string][]byte{recordKey: gz([]byte("{"))}}
	if _, err := decodeRecord(notJSON); err == nil {
		t.Fatal("gzipped non-JSON decoded")
	}
	full := gz([]byte(`{"Number":1}`))
	truncated := &kube.Secret{Data: map[string][]byte{recordKey: full[:len(full)-6]}}
	if _, err := decodeRecord(truncated); err == nil {
		t.Fatal("truncated gzip decoded")
	}
}

func TestKubernetesInstanceName(t *testing.T) {
	f := newFakeAPI(t)
	api, _ := kube.InCluster(f.dir)
	for _, bad := range []string{"", "CP", "-cp", "cp-", "cp_1", strings.Repeat("a", 39)} {
		if _, err := newKubernetes(slog.Default(), api, bad, 5); err == nil {
			t.Fatalf("instance %q accepted", bad)
		}
	}
	k, err := newKubernetes(slog.Default(), api, strings.Repeat("a", 38), 0)
	if err != nil || k.retain != 1 {
		t.Fatalf("38 characters: %v", err)
	}
	if n := len(k.name(^uint64(0))); n != 63 {
		t.Fatalf("longest name %d characters", n)
	}
}

// The store opens as the pod's service account and refuses by name
// outside a pod; the client's own refusals are internal/kube's tests.
func TestNewKubernetesOutsideAPod(t *testing.T) {
	f := newFakeAPI(t)
	old := kube.ServiceAccountDir
	kube.ServiceAccountDir = f.dir
	defer func() { kube.ServiceAccountDir = old }()
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	if _, err := NewKubernetes(slog.Default(), "cp", 5); err == nil {
		t.Fatal("NewKubernetes outside a pod")
	}
	t.Setenv("KUBERNETES_SERVICE_HOST", "127.0.0.1")
	if _, err := NewKubernetes(slog.Default(), "cp", 5); err != nil {
		t.Fatal(err)
	}
}
