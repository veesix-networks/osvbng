// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package kube

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAPI is the slice of the Kubernetes API the client calls: secrets
// and leases in one namespace, Status objects on failure, the bearer
// token checked against the token file on every request (which is what
// proves the client re-reads a rotated token), and the resourceVersion
// discipline of a Lease update.
type fakeAPI struct {
	t         *testing.T
	srv       *httptest.Server
	dir       string
	namespace string

	mu      sync.Mutex
	secrets map[string]Secret
	leases  map[string]Lease
	version int
	// fail answers "<METHOD> <resource>" with that code and a Status
	// body.
	fail  map[string]int
	calls []string
}

func newFakeAPI(t *testing.T) *fakeAPI {
	f := &fakeAPI{t: t, namespace: "osvbng", secrets: map[string]Secret{}, leases: map[string]Lease{}, fail: map[string]int{}}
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

func (f *fakeAPI) client(t *testing.T) *Client {
	t.Helper()
	c, err := InCluster(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	return c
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
	var resource, name string
	for _, prefix := range []string{"/api/v1/namespaces/" + f.namespace + "/secrets", "/apis/coordination.k8s.io/v1/namespaces/" + f.namespace + "/leases"} {
		if strings.HasPrefix(r.URL.Path, prefix) {
			resource = path.Base(prefix)
			name = strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, prefix), "/")
		}
	}
	if resource == "" {
		f.status(w, http.StatusNotFound, "NotFound", r.URL.Path)
		return
	}
	f.calls = append(f.calls, strings.TrimSpace(r.Method+" "+resource+" "+name))
	if code, ok := f.fail[r.Method+" "+resource]; ok {
		f.status(w, code, http.StatusText(code), "injected")
		return
	}
	body, _ := io.ReadAll(r.Body)
	if resource == "leases" {
		f.serveLease(w, r, name, body)
		return
	}
	switch {
	case r.Method == http.MethodPost && name == "":
		var s Secret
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
		var out SecretList
		for _, n := range names[start:end] {
			out.Items = append(out.Items, f.secrets[n])
		}
		if end < len(names) {
			out.Metadata.Continue = strconv.Itoa(end)
		}
		json.NewEncoder(w).Encode(out)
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

// serveLease is the API's create, get and update of a Lease: a create
// of an existing name conflicts, an update must carry the current
// resourceVersion, and every write moves the version.
func (f *fakeAPI) serveLease(w http.ResponseWriter, r *http.Request, name string, body []byte) {
	var l Lease
	if r.Method != http.MethodGet {
		if err := json.Unmarshal(body, &l); err != nil || l.Kind != "Lease" {
			f.status(w, http.StatusBadRequest, "BadRequest", "body")
			return
		}
	}
	switch r.Method {
	case http.MethodPost:
		if _, dup := f.leases[l.Metadata.Name]; dup {
			f.status(w, http.StatusConflict, "AlreadyExists", "leases \""+l.Metadata.Name+"\" already exists")
			return
		}
		f.version++
		l.Metadata.ResourceVersion = strconv.Itoa(f.version)
		f.leases[l.Metadata.Name] = l
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(l)
	case http.MethodGet:
		cur, ok := f.leases[name]
		if !ok {
			f.status(w, http.StatusNotFound, "NotFound", "leases \""+name+"\" not found")
			return
		}
		json.NewEncoder(w).Encode(cur)
	case http.MethodPut:
		cur, ok := f.leases[name]
		if !ok {
			f.status(w, http.StatusNotFound, "NotFound", "leases \""+name+"\" not found")
			return
		}
		if l.Metadata.ResourceVersion != cur.Metadata.ResourceVersion {
			f.status(w, http.StatusConflict, "Conflict", "the object has been modified")
			return
		}
		f.version++
		l.Metadata.ResourceVersion = strconv.Itoa(f.version)
		f.leases[name] = l
		json.NewEncoder(w).Encode(l)
	default:
		f.status(w, http.StatusMethodNotAllowed, "MethodNotAllowed", r.Method)
	}
}

// The in-cluster client refuses by name outside a pod and with a
// broken service account mount, and takes KUBERNETES_SERVICE_PORT as
// the fallback for the HTTPS port.
func TestInClusterRefusals(t *testing.T) {
	f := newFakeAPI(t)
	port := os.Getenv("KUBERNETES_SERVICE_PORT_HTTPS")
	t.Setenv("KUBERNETES_SERVICE_PORT_HTTPS", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", port)
	c := f.client(t)
	if c.Namespace() != "osvbng" {
		t.Fatalf("namespace %q", c.Namespace())
	}
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	if _, err := InCluster(f.dir); err == nil || !strings.Contains(err.Error(), "reachable only from a pod") {
		t.Fatalf("outside a pod: %v", err)
	}
	t.Setenv("KUBERNETES_SERVICE_HOST", "127.0.0.1")
	for _, c := range []struct{ file, content, want string }{
		{"ca.crt", "", "holds no certificate"},
		{"ca.crt", "-", "service account CA"},
		{"namespace", "-", "service account namespace"},
		{"token", "-", "service account token"},
	} {
		dir := t.TempDir()
		for _, n := range []string{"ca.crt", "namespace", "token"} {
			data, _ := os.ReadFile(filepath.Join(f.dir, n))
			os.WriteFile(filepath.Join(dir, n), data, 0o600)
		}
		if c.content == "-" {
			os.Remove(filepath.Join(dir, c.file))
		} else {
			os.WriteFile(filepath.Join(dir, c.file), []byte(c.content), 0o600)
		}
		if _, err := InCluster(dir); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s %q: %v", c.file, c.content, err)
		}
	}
}

// The five Secret calls round-trip through the API, paged lists
// included, and the token is read on every request: a rotated token
// is used at once and a missing one is the error.
func TestSecretCallsAndTokenReread(t *testing.T) {
	f := newFakeAPI(t)
	c := f.client(t)
	for i := 1; i <= 12; i++ {
		s := &Secret{Metadata: Meta{Name: "gen-" + strconv.Itoa(i), Labels: map[string]string{"instance": "cp"}}, Type: "x", Data: map[string][]byte{"k": []byte("v")}}
		if err := c.CreateSecret(s); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.CreateSecret(&Secret{Metadata: Meta{Name: "gen-1"}}); !IsConflict(err) {
		t.Fatalf("duplicate create: %v", err)
	}
	f.write("token", "tok-2")
	all, err := c.ListSecrets("instance=cp")
	if err != nil || len(all) != 12 {
		t.Fatalf("list with the rotated token: %d %v", len(all), err)
	}
	if err := c.PatchSecretData("gen-1", map[string][]byte{"k": []byte("w")}); err != nil {
		t.Fatal(err)
	}
	s, err := c.GetSecret("gen-1")
	if err != nil || string(s.Data["k"]) != "w" {
		t.Fatalf("get after patch: %+v %v", s, err)
	}
	if err := c.DeleteSecret("gen-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetSecret("gen-1"); !IsNotFound(err) || IsConflict(err) {
		t.Fatalf("get after delete: %v", err)
	}
	if IsNotFound(errors.New("not the API's")) || IsNotFound(nil) {
		t.Fatal("a plain error read as the API's 404")
	}
	if err := c.DeleteSecret("gen-1"); !IsNotFound(err) {
		t.Fatalf("second delete: %v", err)
	}
	os.Remove(filepath.Join(f.dir, "token"))
	if _, err := c.ListSecrets("instance=cp"); err == nil || !strings.Contains(err.Error(), "service account token") {
		t.Fatalf("missing token: %v", err)
	}
}

// The three Lease calls (ADR 0055 point 1): a create returns the
// stored object with its resourceVersion, a get of nothing is
// NotFound, an update with the version it was read at succeeds and
// one with a stale version conflicts, and the times survive the wire
// at microsecond precision.
func TestLeaseCallsAndResourceVersion(t *testing.T) {
	f := newFakeAPI(t)
	c := f.client(t)
	ctx := context.Background()
	if _, err := c.GetLease(ctx, "cp-shard-0"); !IsNotFound(err) {
		t.Fatalf("get of nothing: %v", err)
	}
	holder, dur, tr := "cp-0", int32(15), int32(0)
	now := MicroTime{time.Date(2026, 11, 12, 10, 0, 0, 123456789, time.UTC)}
	created, err := c.CreateLease(ctx, &Lease{Metadata: Meta{Name: "cp-shard-0"},
		Spec: LeaseSpec{HolderIdentity: &holder, LeaseDurationSeconds: &dur, AcquireTime: &now, RenewTime: &now, LeaseTransitions: &tr}})
	if err != nil {
		t.Fatal(err)
	}
	if created.Metadata.ResourceVersion == "" || *created.Spec.HolderIdentity != "cp-0" {
		t.Fatalf("created %+v", created)
	}
	if created.Spec.RenewTime.Time != now.Truncate(time.Microsecond) {
		t.Fatalf("renew time %v on the wire, sent %v", created.Spec.RenewTime, now)
	}
	if _, err := c.CreateLease(ctx, &Lease{Metadata: Meta{Name: "cp-shard-0"}}); !IsConflict(err) {
		t.Fatalf("second create: %v", err)
	}
	got, err := c.GetLease(ctx, "cp-shard-0")
	if err != nil || got.Metadata.ResourceVersion != created.Metadata.ResourceVersion {
		t.Fatalf("get %+v %v", got, err)
	}
	stale := *got
	other := "cp-1"
	got.Spec.HolderIdentity = &other
	updated, err := c.UpdateLease(ctx, got)
	if err != nil || updated.Metadata.ResourceVersion == got.Metadata.ResourceVersion || *updated.Spec.HolderIdentity != "cp-1" {
		t.Fatalf("update %+v %v", updated, err)
	}
	if _, err := c.UpdateLease(ctx, &stale); !IsConflict(err) {
		t.Fatalf("stale update: %v", err)
	}
	if _, err := c.UpdateLease(ctx, &Lease{Metadata: Meta{Name: "nope"}}); !IsNotFound(err) {
		t.Fatalf("update of nothing: %v", err)
	}
	f.fail["GET leases"] = http.StatusForbidden
	if _, err := c.GetLease(ctx, "cp-shard-0"); err == nil || !strings.Contains(err.Error(), "403 Forbidden: injected") {
		t.Fatalf("forbidden: %v", err)
	}
	// Every call this package makes is one the chart's Role grants:
	// create, get, list, patch and delete on secrets; get, create and
	// update on leases (ADR 0050 point 2, ADR 0055 point 1).
	for _, call := range f.calls {
		verb, rest, _ := strings.Cut(call, " ")
		resource, _, _ := strings.Cut(rest, " ")
		allowed := map[string]string{"secrets": "POST GET PATCH DELETE", "leases": "POST GET PUT"}[resource]
		if !strings.Contains(allowed, verb) {
			t.Fatalf("call %q outside the Role's verbs", call)
		}
	}
	// A cancelled context ends the request before the API answers.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := c.GetLease(cancelled, "cp-shard-0"); err == nil {
		t.Fatal("cancelled context")
	}
}

// MicroTime is the API's RFC 3339 form with microseconds; null and a
// malformed value are the decoder's errors, not a zero time.
func TestMicroTime(t *testing.T) {
	var spec LeaseSpec
	if err := json.Unmarshal([]byte(`{"renewTime":null,"acquireTime":"2026-11-12T10:00:00.000001Z"}`), &spec); err != nil {
		t.Fatal(err)
	}
	if spec.RenewTime != nil || spec.AcquireTime.Nanosecond() != 1000 {
		t.Fatalf("decoded %+v", spec)
	}
	if err := json.Unmarshal([]byte(`{"renewTime":"yesterday"}`), &spec); err == nil {
		t.Fatal("malformed time decoded")
	}
	var mt MicroTime
	if err := mt.UnmarshalJSON([]byte("null")); err != nil || !mt.IsZero() {
		t.Fatalf("null: %v %v", err, mt)
	}
}

// The transport failures of one request: a URL that does not parse, a
// server that is gone, a body cut short, a 2xx body that is not JSON,
// and a failure without a Status body.
func TestTransportErrors(t *testing.T) {
	f := newFakeAPI(t)
	c := f.client(t)
	c.base = "://nowhere"
	if _, err := c.GetSecret("x"); err == nil {
		t.Fatal("bad base URL")
	}
	odd := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("labelSelector") {
		case "short":
			w.Header().Set("Content-Length", "100")
			w.Write([]byte("{"))
		case "notjson":
			w.Write([]byte("<html>"))
		default:
			w.WriteHeader(http.StatusBadGateway)
			w.Write([]byte("upstream"))
		}
	}))
	defer odd.Close()
	c.base = odd.URL
	c.http = odd.Client()
	if _, err := c.ListSecrets("short"); err == nil {
		t.Fatal("short body")
	}
	if _, err := c.ListSecrets("notjson"); err == nil {
		t.Fatal("non-JSON body")
	}
	if _, err := c.ListSecrets("other"); err == nil || !strings.Contains(err.Error(), "502 Bad Gateway") {
		t.Fatalf("no Status body: %v", err)
	}
	odd.Close()
	if _, err := c.ListSecrets("x"); err == nil {
		t.Fatal("server gone")
	}
}
