// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"flag"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	journalv1 "github.com/veesix-networks/osvbng/gen/journal/v1"
	leasev1 "github.com/veesix-networks/osvbng/gen/lease/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
	"github.com/veesix-networks/osvbng/internal/cp/dataformat"
	"github.com/veesix-networks/osvbng/internal/cp/replica"
	"github.com/veesix-networks/osvbng/internal/journal"
	"github.com/veesix-networks/osvbng/internal/kube"
)

// TestMain keeps SIGTERM registered for the whole binary. The tests stop
// main by sending SIGTERM to this process (sigterm), and main's own
// registration ends with each life: a signal that landed between two
// lives, or before a slow start registered, took Go's default action
// and killed the test binary ("signal: terminated" on a loaded runner).
func TestMain(m *testing.M) {
	signal.Notify(make(chan os.Signal, 1), syscall.SIGTERM)
	os.Exit(m.Run())
}

// The replica lifecycle is main's wiring (rule 6), so it is proved by
// running main in process against a fake API server: the gate, the
// follower's listeners, the loss and the release. exit is replaced by
// a panic the runner recovers, so a refusal or the deposed leader's
// exit ends main with its code instead of the test binary.

type exitCode int

// life is one run of main: its log lines as they arrive and the code
// it ended with.
type life struct {
	mu       sync.Mutex
	lines    []string
	done     chan int
	finished atomic.Bool
}

func (l *life) log() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

// await waits for a log line holding every fragment and returns it.
// The bound is 15 s: a full-tree coverage run loads every core and
// the takeover test's snapshot and acquisition missed a 5 s bound
// once while passing alone in under half a second.
func (l *life) await(t *testing.T, fragments ...string) string {
	t.Helper()
	// 30 s, a ceiling only: a start opens the journal and fsyncs its
	// epoch, which a disk under a nightly has held for 10 s.
	for i := 0; i < 3000; i++ {
		l.mu.Lock()
		for _, line := range l.lines {
			hit := true
			for _, f := range fragments {
				hit = hit && strings.Contains(line, f)
			}
			if hit {
				l.mu.Unlock()
				return line
			}
		}
		l.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no log line with %q in:\n%s", fragments, l.log())
	return ""
}

// field reads one string field of a JSON log line.
func field(t *testing.T, line, name string) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		t.Fatalf("%s: %v", line, err)
	}
	v, _ := m[name].(string)
	return v
}

// run starts main with args, its stderr on a pipe, and returns the
// life; exit ends it with the code, a return with 0.
func run(t *testing.T, args ...string) *life {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr = w
	flag.CommandLine = flag.NewFlagSet("osvbng-cp", flag.ContinueOnError)
	os.Args = append([]string{"osvbng-cp"}, args...)
	l := &life{done: make(chan int, 1)}
	exit = func(code int) { panic(exitCode(code)) }
	// The life is done once its last log line is in: the pipe's write
	// end closes after main, the scanner reads to the end, then the
	// code is handed over (a hosted runner read an empty log once).
	scanned := make(chan struct{})
	go func() {
		defer close(scanned)
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			l.mu.Lock()
			l.lines = append(l.lines, sc.Text())
			l.mu.Unlock()
		}
	}()
	go func() {
		code := 0
		defer func() {
			if v := recover(); v != nil {
				c, ok := v.(exitCode)
				if !ok {
					panic(v)
				}
				code = int(c)
			}
			w.Close()
			<-scanned
			l.finished.Store(true)
			l.done <- code
		}()
		main()
	}()
	// A test that fails mid-life must not leave its main running under
	// the next test.
	t.Cleanup(func() {
		if !l.finished.Load() {
			sigterm(t)
			select {
			case <-l.done:
			case <-time.After(30 * time.Second):
			}
		}
	})
	return l
}

func (l *life) wait(t *testing.T) int {
	t.Helper()
	select {
	case code := <-l.done:
		return code
	case <-time.After(30 * time.Second):
		var stacks strings.Builder
		_ = pprof.Lookup("goroutine").WriteTo(&stacks, 1)
		t.Fatalf("main did not end:\n%s\ngoroutines:\n%s", l.log(), stacks.String())
		return -1
	}
}

func sigterm(t *testing.T) {
	t.Helper()
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
}

// fakeAPI is the API server the lifecycle needs: the Lease, the empty
// Secret list the store loads, and the failures a test injects.
type fakeAPI struct {
	t   *testing.T
	srv *httptest.Server
	dir string

	mu      sync.Mutex
	lease   map[string]any
	version int
	fail    bool
	// secrets are the configuration generations the store lists.
	secrets []kube.Secret
	// onRelease runs on the update that empties the holder, under the
	// lock, so the test can look at the process at that instant.
	onRelease func()
	calls     []string
}

func newFakeAPI(t *testing.T) *fakeAPI {
	f := &fakeAPI{t: t}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	f.dir = t.TempDir()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.srv.Certificate().Raw})
	for name, content := range map[string]string{"ca.crt": string(ca), "namespace": "osvbng\n", "token": "tok\n"} {
		if err := os.WriteFile(filepath.Join(f.dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	u, _ := url.Parse(f.srv.URL)
	host, port, _ := net.SplitHostPort(u.Host)
	t.Setenv("KUBERNETES_SERVICE_HOST", host)
	t.Setenv("KUBERNETES_SERVICE_PORT_HTTPS", port)
	old := kube.ServiceAccountDir
	kube.ServiceAccountDir = f.dir
	t.Cleanup(func() { kube.ServiceAccountDir = old })
	return f
}

func (f *fakeAPI) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	if f.fail {
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte(`{"kind":"Status","status":"Failure","reason":"ServiceUnavailable","message":"injected","code":503}`))
		return
	}
	body, _ := io.ReadAll(r.Body)
	switch {
	case strings.HasSuffix(r.URL.Path, "/secrets") && r.Method == http.MethodGet:
		json.NewEncoder(w).Encode(kube.SecretList{Items: f.secrets})
	case strings.HasSuffix(r.URL.Path, "/secrets"):
		w.WriteHeader(http.StatusCreated)
		w.Write(body)
	case strings.Contains(r.URL.Path, "/leases"):
		var l map[string]any
		if r.Method != http.MethodGet {
			json.Unmarshal(body, &l)
		}
		switch r.Method {
		case http.MethodGet:
			if f.lease == nil {
				w.WriteHeader(http.StatusNotFound)
				w.Write([]byte(`{"kind":"Status","status":"Failure","reason":"NotFound","message":"leases not found","code":404}`))
				return
			}
			json.NewEncoder(w).Encode(f.lease)
		case http.MethodPost:
			if f.lease != nil {
				w.WriteHeader(http.StatusConflict)
				return
			}
			f.store(l)
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(f.lease)
		case http.MethodPut:
			if f.lease == nil || l["metadata"].(map[string]any)["resourceVersion"] != f.lease["metadata"].(map[string]any)["resourceVersion"] {
				w.WriteHeader(http.StatusConflict)
				w.Write([]byte(`{"kind":"Status","status":"Failure","reason":"Conflict","message":"modified","code":409}`))
				return
			}
			f.store(l)
			if f.holderLocked() == "" && f.onRelease != nil {
				f.onRelease()
			}
			json.NewEncoder(w).Encode(f.lease)
		}
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeAPI) store(l map[string]any) {
	f.version++
	l["metadata"].(map[string]any)["resourceVersion"] = strconv.Itoa(f.version)
	f.lease = l
}

func (f *fakeAPI) holderLocked() string {
	if f.lease == nil {
		return "<none>"
	}
	h, _ := f.lease["spec"].(map[string]any)["holderIdentity"].(string)
	return h
}

func (f *fakeAPI) holder() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.holderLocked()
}

// held writes the Lease as another replica's renew would.
func (f *fakeAPI) held(by string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000000Z07:00")
	f.store(map[string]any{"metadata": map[string]any{"name": "osvbng-cp-shard-0"},
		"spec": map[string]any{"holderIdentity": by, "leaseDurationSeconds": 600, "acquireTime": now, "renewTime": now, "leaseTransitions": 4}})
}

// generation stores one configuration generation as the Kubernetes
// store writes it: a gzipped JSON record in a Secret of the store's
// type under the instance label.
func (f *fakeAPI) generation(t *testing.T, number uint64, tree string) {
	t.Helper()
	js, err := json.Marshal(config.Record{Number: number, Principal: "bootstrap", Frontend: "seed", At: time.Now(), Tree: []byte(tree)})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	zw.Write(js)
	zw.Close()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.secrets = append(f.secrets, kube.Secret{
		Metadata: kube.Meta{Name: "osvbng-cp-gen-" + strconv.FormatUint(number, 10), Labels: map[string]string{"osvbng.veesix.net/config-instance": "osvbng-cp"}},
		Type:     "veesix.net/config-generation", Data: map[string][]byte{"record": buf.Bytes()}})
}

func (f *fakeAPI) setFail(fail bool) {
	f.mu.Lock()
	f.fail = fail
	f.mu.Unlock()
}

// freePort is an address nothing listens on until main binds it. The
// port is below the range the kernel hands out for a bind to port 0,
// and one no earlier call of this process was given. A control plane
// binds its SCi only once it leads, seconds after the port was picked:
// a port from the kernel's own range was taken in that time by another
// listener that asked for any (this test's voters, the control
// plane's own metrics and vote listeners, another package's tests),
// and the start failed on "address already in use" and read as a
// control plane that never served.
func freePort(t *testing.T) string {
	t.Helper()
	handedMu.Lock()
	defer handedMu.Unlock()
	for tries := 0; tries < portSpan; tries++ {
		port := portBase + (nextPort % portSpan)
		nextPort++
		addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
		l, err := net.Listen("tcp", addr)
		if err != nil {
			continue
		}
		l.Close()
		return addr
	}
	t.Fatal("no free port below the kernel's range")
	return ""
}

// 20000 to 29999: below the default ip_local_port_range, 32768 up.
// The first port is the process's own, so two test binaries on one
// host start in different places.
const (
	portBase = 20000
	portSpan = 10000
)

var (
	handedMu sync.Mutex
	nextPort = os.Getpid() * 31
)

func refused(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
	if err == nil {
		c.Close()
	}
	return err != nil
}

func scrape(t *testing.T, addr string) string {
	t.Helper()
	resp, err := http.Get("http://" + addr + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// counting is a Redis stand-in that counts connections.
func counting(t *testing.T) (string, func() int) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	var mu sync.Mutex
	n := 0
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			n++
			mu.Unlock()
			c.Close()
		}
	}()
	return l.Addr().String(), func() int {
		mu.Lock()
		defer mu.Unlock()
		return n
	}
}

// candidateArgs is a CP as a Lease candidate against the fake, every
// listener on a port the test knows, the durations shortened in the
// reference's proportions.
func candidateArgs(t *testing.T, data, sci, cpri, gnmi, redis string, extra ...string) []string {
	t.Helper()
	return append([]string{"-lease", "kubernetes", "-config-store", "kubernetes", "-data", data,
		"-listen", sci, "-cpri-listen", cpri, "-gnmi-listen", gnmi, "-gnmi-insecure-loopback",
		"-metrics-listen", "127.0.0.1:0", "-redis", redis, "-replica-name", "cp-test", "-log-level", "debug",
		"-lease-duration", "600ms", "-lease-renew-deadline", "400ms", "-lease-retry-period", "50ms"}, extra...)
}

// CPT-18 and CPT-22: a Lease with the file store is refused at start,
// as is an unknown lease mode and a duration set the reference would
// refuse; none leaves the start sequence as it was.
func TestLeaseWithFileStoreIsRefused(t *testing.T) {
	for _, c := range []struct {
		name, want string
		args       []string
	}{
		{"file store", "needs -config-store kubernetes", []string{"-lease", "kubernetes"}},
		{"unknown mode", "none, kubernetes or pair", []string{"-lease", "etcd"}},
		{"pair on the file store", "needs -config-store journal", []string{"-lease", "pair"}},
		{"pair with one voter", "names 1 voters", []string{"-lease", "pair", "-config-store", "journal", "-lease-voters", "127.0.0.1:1"}},
		{"pair voter with no port", "missing port in address", []string{"-lease", "pair", "-config-store", "journal", "-lease-voters", "peer,w:1"}},
		{"pair durations", "must be greater than the renew deadline", []string{"-lease", "pair", "-config-store", "journal", "-lease-voters", "127.0.0.1:1,127.0.0.1:2", "-lease-vote-listen", "127.0.0.1:0", "-lease-renew-deadline", "1m"}},
		{"pair vote listener", "vote listen", []string{"-lease", "pair", "-config-store", "journal", "-lease-voters", "127.0.0.1:1,127.0.0.1:2", "-lease-vote-listen", "127.0.0.1:-1"}},
		{"outside a pod", "reachable only from a pod", []string{"-lease", "kubernetes", "-config-store", "kubernetes"}},
	} {
		t.Setenv("KUBERNETES_SERVICE_HOST", "")
		l := run(t, append([]string{"-data", t.TempDir()}, c.args...)...)
		if code := l.wait(t); code != 1 || !strings.Contains(l.log(), c.want) {
			t.Fatalf("%s: exit %d, log:\n%s", c.name, code, l.log())
		}
	}
	f := newFakeAPI(t)
	l := run(t, candidateArgs(t, t.TempDir(), freePort(t), freePort(t), freePort(t), "127.0.0.1:1", "-lease-renew-deadline", "1s")...)
	if code := l.wait(t); code != 1 || !strings.Contains(l.log(), "lease duration 600ms must be greater than the renew deadline 1s") {
		t.Fatalf("durations: exit %d, log:\n%s", code, l.log())
	}
	if len(f.calls) != 0 {
		t.Fatalf("a refused start called the API: %v", f.calls)
	}
	// The follower's one listener failing to bind is a refusal too, as
	// is a ship address with no port to dial the holder on.
	f.held("cp-other")
	l = run(t, candidateArgs(t, t.TempDir(), freePort(t), freePort(t), freePort(t), "127.0.0.1:1", "-metrics-listen", "127.0.0.1:-1")...)
	if code := l.wait(t); code != 1 || !strings.Contains(l.log(), `"msg":"metrics listen"`) {
		t.Fatalf("metrics bind: exit %d, log:\n%s", code, l.log())
	}
	l = run(t, candidateArgs(t, t.TempDir(), freePort(t), freePort(t), freePort(t), "127.0.0.1:1", "-ship-listen", "nonsense")...)
	if code := l.wait(t); code != 1 || !strings.Contains(l.log(), `"msg":"ship listen"`) {
		t.Fatalf("ship address: exit %d, log:\n%s", code, l.log())
	}
	// A leader whose ship port cannot bind refuses to serve.
	f.mu.Lock()
	f.lease = nil
	f.mu.Unlock()
	l = run(t, candidateArgs(t, t.TempDir(), freePort(t), freePort(t), freePort(t), "127.0.0.1:1", "-ship-listen", "127.0.0.1:-1")...)
	if code := l.wait(t); code != 1 || !strings.Contains(l.log(), `"msg":"ship listen"`) || !strings.Contains(l.log(), `"msg":"lease acquired"`) {
		t.Fatalf("ship bind: exit %d, log:\n%s", code, l.log())
	}
}

// CPT-2 and CPT-19: while another replica holds the Lease the CP is a
// follower with its metrics listener and nothing else: no SCi, CPRi
// or gNMI port, no Redis connection, no state assembly; a stop while
// following is a clean exit that leaves the Lease alone.
func TestFollowerServesNothing(t *testing.T) {
	f := newFakeAPI(t)
	f.held("cp-other")
	redis, connections := counting(t)
	sci, cpri, gnmi := freePort(t), freePort(t), freePort(t)
	l := run(t, candidateArgs(t, t.TempDir(), sci, cpri, gnmi, redis)...)
	following := l.await(t, `"msg":"osvbng-cp following"`, `"lease":"osvbng-cp-shard-0"`, `"replica":"cp-test"`)
	// Three attempts refused by the valid holder: the follower has
	// been a follower for a while.
	for i := 0; i < 3; i++ {
		l.await(t, `"msg":"lease held"`, `"holder":"cp-other"`)
		f.held("cp-other")
		time.Sleep(60 * time.Millisecond)
	}
	for name, addr := range map[string]string{"sci": sci, "cpri": cpri, "gnmi": gnmi} {
		if !refused(addr) {
			t.Fatalf("the follower listens on %s", name)
		}
	}
	if connections() != 0 {
		t.Fatal("the follower connected to Redis")
	}
	metrics := scrape(t, field(t, following, "metrics"))
	if !strings.Contains(metrics, "osvbng_cp_leader 0\n") || !strings.Contains(metrics, "osvbng_cp_lease_transitions_total 4\n") || strings.Contains(metrics, "osvbng_system_converged") {
		t.Fatalf("follower metrics:\n%s", metrics)
	}
	if strings.Contains(l.log(), `"msg":"osvbng-cp serving"`) {
		t.Fatal("the follower served")
	}
	sigterm(t)
	if code := l.wait(t); code != 0 || !strings.Contains(l.log(), "stopping while following") {
		t.Fatalf("stop while following: exit %d, log:\n%s", code, l.log())
	}
	if f.holder() != "cp-other" {
		t.Fatalf("the follower touched the lease: holder %s", f.holder())
	}
}

// CPT-2, CPT-6 and CPT-21: the gate holds the start sequence until the
// Lease is held, then the CP serves as a leader, its metrics the tree's
// and the replica's; a graceful stop releases the Lease after the
// listeners are closed, so the holder is empty when the process ends.
func TestGateWaitsForTheLease(t *testing.T) {
	f := newFakeAPI(t)
	f.held("cp-other")
	sci, cpri, gnmi := freePort(t), freePort(t), freePort(t)
	l := run(t, candidateArgs(t, t.TempDir(), sci, cpri, gnmi, "127.0.0.1:1")...)
	l.await(t, `"msg":"lease held"`)
	if !refused(sci) {
		t.Fatal("served before the lease")
	}
	// The holder steps down: acquired at the next attempt, term 5.
	f.mu.Lock()
	f.lease["spec"].(map[string]any)["holderIdentity"] = ""
	f.mu.Unlock()
	l.await(t, `"msg":"lease acquired"`, `"term":5`)
	serving := l.await(t, `"msg":"osvbng-cp serving"`)
	if refused(sci) || refused(cpri) {
		t.Fatal("the leader does not listen")
	}
	if f.holder() != "cp-test" {
		t.Fatalf("holder %s", f.holder())
	}
	metrics := scrape(t, field(t, serving, "metrics"))
	if !strings.Contains(metrics, "osvbng_cp_leader 1\n") || !strings.Contains(metrics, "osvbng_cp_lease_transitions_total 5\n") || !strings.Contains(metrics, "osvbng_system_converged") {
		t.Fatalf("leader metrics:\n%s", metrics)
	}
	// The release lands after the SCi listener is closed (the
	// associations ended) and after the components stopped.
	var sciOpenAtRelease bool
	f.mu.Lock()
	f.onRelease = func() { sciOpenAtRelease = !refused(sci) }
	f.mu.Unlock()
	sigterm(t)
	if code := l.wait(t); code != 0 {
		t.Fatalf("graceful stop: exit %d, log:\n%s", code, l.log())
	}
	if f.holder() != "" || sciOpenAtRelease {
		t.Fatalf("after the stop: holder %q, sci open at the release %v", f.holder(), sciOpenAtRelease)
	}
	if !strings.Contains(l.log(), `"msg":"lease released"`) {
		t.Fatalf("no release in:\n%s", l.log())
	}
	// The next life acquires the released Lease at once; a release the
	// API refuses at the stop is logged and the stop is still clean.
	l = run(t, candidateArgs(t, t.TempDir(), sci, cpri, gnmi, "127.0.0.1:1")...)
	l.await(t, `"msg":"osvbng-cp serving"`)
	f.setFail(true)
	sigterm(t)
	if code := l.wait(t); code != 0 || !strings.Contains(l.log(), `"msg":"lease release"`) {
		t.Fatalf("stop with the API away: exit %d, log:\n%s", code, l.log())
	}
	f.setFail(false)
	if f.holder() != "cp-test" {
		t.Fatalf("holder %q after a refused release", f.holder())
	}
}

// CPT-4: a leader that cannot renew within the renew deadline stops
// its listeners and exits with status 2, with the loss logged and the
// Lease untouched by its exit.
func TestLossEndsAssociationsAndExits(t *testing.T) {
	f := newFakeAPI(t)
	sci, cpri, gnmi := freePort(t), freePort(t), freePort(t)
	// No metrics listener at all: the follower and the leader log an
	// empty address for it.
	l := run(t, candidateArgs(t, t.TempDir(), sci, cpri, gnmi, "127.0.0.1:1", "-metrics-listen", "")...)
	if following := l.await(t, `"msg":"osvbng-cp following"`); field(t, following, "metrics") != "" {
		t.Fatalf("a metrics address without a listener: %s", following)
	}
	serving := l.await(t, `"msg":"osvbng-cp serving"`)
	if field(t, serving, "metrics") != "" {
		t.Fatalf("a metrics address without a listener: %s", serving)
	}
	f.setFail(true)
	started := time.Now()
	l.await(t, `"msg":"lease lost"`, `"reason":"renewal failed for the renew deadline"`)
	l.await(t, `"msg":"osvbng-cp stopping"`, `"lease_lost":true`)
	code := l.wait(t)
	if code != 2 {
		t.Fatalf("deposed leader exit %d, log:\n%s", code, l.log())
	}
	if took := time.Since(started); took > 5*time.Second {
		t.Fatalf("the loss took %s", took)
	}
	if !refused(sci) || !refused(cpri) {
		t.Fatal("a deposed leader still listens")
	}
	f.setFail(false)
	if f.holder() != "cp-test" {
		t.Fatalf("the exit wrote the lease: holder %s", f.holder())
	}
}

// CPT-18, CPT-12, ADR 0055 points 3 to 5: a follower is fed the
// holder's journal while it follows and takes over from it on
// acquisition: the shipping client stopped first, the term written
// before the first record, the running generation loaded from the
// store every replica reads, the shipped state epoch and metadata
// kept, and the leader's own ship port open for the next follower.
func TestTakeoverLoadsTheRunningGeneration(t *testing.T) {
	f := newFakeAPI(t)
	// The holder's name resolves to the loopback the test's shipper
	// listens on, as a pod's name resolves through the headless
	// Service.
	f.held("127.0.0.2")
	f.generation(t, 1, `{"osvbng-system:system": {"config": {"name": "shipped"}}}`)
	leaderJ, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer leaderJ.Close()
	var epoch [8]byte
	binary.BigEndian.PutUint64(epoch[:], 4242)
	if err := leaderJ.SetMeta(journal.StateEpochMetaKey, epoch[:]); err != nil {
		t.Fatal(err)
	}
	if err := replica.WriteTerm(leaderJ, 4); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		leaderJ.Append(&journalv1.Record{Kind: journalv1.Kind_KIND_LEASE, Key: "k" + strconv.Itoa(i),
			Body: &journalv1.Record_Lease{Lease: &journalv1.Lease{Address: "10.0.0.2"}}})
	}
	if err := leaderJ.SetMeta("accounting_on_acked/g1", []byte{1}); err != nil {
		t.Fatal(err)
	}
	shipLis, err := net.Listen("tcp", "127.0.0.2:0")
	if err != nil {
		t.Fatal(err)
	}
	_, shipPort, _ := net.SplitHostPort(shipLis.Addr().String())
	shipper := replica.NewShipper(slog.Default(), leaderJ)
	sg := grpc.NewServer()
	shipper.Register(sg)
	go sg.Serve(shipLis)
	defer sg.Stop()

	data := t.TempDir()
	sci, cpri, gnmi := freePort(t), freePort(t), freePort(t)
	l := run(t, candidateArgs(t, data, sci, cpri, gnmi, "127.0.0.1:1", "-ship-listen", "127.0.0.1:"+shipPort)...)
	l.await(t, `"msg":"shipping from"`, `"holder":"127.0.0.2"`)
	l.await(t, `"msg":"snapshot applied"`)
	for i := 0; ; i++ {
		fs := shipper.Followers()
		if len(fs) == 1 && fs[0].Name == "cp-test" && fs[0].Acked == leaderJ.Last() && fs[0].Lag == 0 {
			break
		}
		if i == 1500 {
			t.Fatalf("the follower never caught up: %v", fs)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The holder steps down: the follower takes over from the shipped
	// journal, its client gone before the term is written.
	f.mu.Lock()
	f.lease["spec"].(map[string]any)["holderIdentity"] = ""
	f.mu.Unlock()
	l.await(t, `"msg":"lease acquired"`, `"term":5`)
	serving := l.await(t, `"msg":"osvbng-cp serving"`)
	if field(t, serving, "ship") != "127.0.0.1:"+shipPort {
		t.Fatalf("the leader's ship port: %s", serving)
	}
	if fs := shipper.Followers(); len(fs) != 0 {
		t.Fatalf("the client outlived the takeover: %v", fs)
	}
	l.await(t, `"msg":"component converged"`, `"component":"system"`, `"generation":1`)
	sigterm(t)
	if code := l.wait(t); code != 0 {
		t.Fatalf("stop: exit %d, log:\n%s", code, l.log())
	}
	j, err := journal.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if raw, _, _ := j.GetMeta(journal.StateEpochMetaKey); !bytes.Equal(raw, epoch[:]) {
		t.Fatalf("state epoch after the takeover %v", raw)
	}
	if _, acked, _ := j.GetMeta("accounting_on_acked/g1"); !acked {
		t.Fatal("the shipped acknowledgement is gone")
	}
	terms, err := replica.Terms(j)
	if err != nil || len(terms) != 2 || terms[1] != (replica.Term{Term: 5, Start: 5}) {
		t.Fatalf("terms %v %v", terms, err)
	}
	if j.Last() != 5 {
		t.Fatalf("the takeover's journal is at %d", j.Last())
	}
}

// CPP-6: a pair CP whose terms file cannot be read refuses to start
// and leaves the file as it was: a voter that started from no terms
// could grant a term it already granted another candidate, so the
// damage is the operator's to see, never written over.
func TestPairRefusesAnUnreadableTermsFile(t *testing.T) {
	data := t.TempDir()
	terms := filepath.Join(data, replica.TermsFile)
	if err := os.WriteFile(terms, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	l := run(t, "-lease", "pair", "-config-store", "journal", "-data", data,
		"-lease-voters", "127.0.0.1:1,127.0.0.1:2", "-lease-vote-listen", "127.0.0.1:0")
	if code := l.wait(t); code != 1 || !strings.Contains(l.log(), `"msg":"lease"`) || !strings.Contains(l.log(), "voter terms "+terms) {
		t.Fatalf("exit %d, log:\n%s", code, l.log())
	}
	if raw, err := os.ReadFile(terms); err != nil || string(raw) != "{" {
		t.Fatalf("the terms file after the refusal %q %v", raw, err)
	}
}

// pairVoter is one of the two voters a pair CP under test dials, the
// peer's or the witness's, past its silence.
func pairVoter(t *testing.T, d time.Duration) (*replica.Voter, string) {
	t.Helper()
	v, err := replica.NewVoter(slog.Default(), filepath.Join(t.TempDir(), replica.TermsFile), d)
	if err != nil {
		t.Fatal(err)
	}
	stop, addr, err := replica.ServeVotes(slog.Default(), "127.0.0.1:0", v)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	return v, addr
}

func pairVote(t *testing.T, addr, cand string, d time.Duration) *leasev1.VoteReply {
	t.Helper()
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	r, err := leasev1.NewLeaseVoteServiceClient(conn).Vote(context.Background(), &leasev1.VoteRequest{Lease: "osvbng-cp-shard-0", Candidate: cand, DurationMs: uint32(d / time.Millisecond)})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// CPP-3, CPP-10, CPP-13: a pair CP follows the holder its voters
// name, takes the holder's journal, generations included, and once the
// holder's grants are gone it leads on the two other voters, loads the
// shipped running generation and serves; a graceful stop frees both
// voters at once (CPP-8).
func TestPairTakeoverLoadsTheShippedGeneration(t *testing.T) {
	// The lease is wall clock on both sides, and the CP under test runs
	// in this process: its components start in the first renew deadline
	// after the acquisition, beside this test's own voters. At 600 ms
	// and 400 ms a loaded box (the gate beside the nightly, or -cpu 1)
	// starved the renewal and the lease was lost before the CP served,
	// 9 runs in 30 with -cpu 1; at 2 s and 1.5 s it holds.
	const d = 2 * time.Second
	_, peer := pairVoter(t, d)
	_, witness := pairVoter(t, d)
	time.Sleep(d)
	// The old leader holds the peer's and the witness's votes, under a
	// name that resolves to the loopback its shipper listens on.
	holdUntil := make(chan struct{})
	go func() {
		for {
			pairVote(t, peer, "127.0.0.2", d)
			pairVote(t, witness, "127.0.0.2", d)
			select {
			case <-holdUntil:
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
	}()
	leaderJ, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer leaderJ.Close()
	var epoch [8]byte
	binary.BigEndian.PutUint64(epoch[:], 99)
	if err := leaderJ.SetMeta(journal.StateEpochMetaKey, epoch[:]); err != nil {
		t.Fatal(err)
	}
	if err := config.NewJournal(slog.Default(), leaderJ, 50).Save(config.Record{Number: 1, Principal: "bootstrap", Frontend: "seed", At: time.Now(),
		Tree: []byte(`{"osvbng-system:system": {"config": {"name": "shipped"}}}`)}); err != nil {
		t.Fatal(err)
	}
	shipLis, err := net.Listen("tcp", "127.0.0.2:0")
	if err != nil {
		t.Fatal(err)
	}
	_, shipPort, _ := net.SplitHostPort(shipLis.Addr().String())
	shipper := replica.NewShipper(slog.Default(), leaderJ)
	sg := grpc.NewServer()
	shipper.Register(sg)
	go sg.Serve(shipLis)
	defer sg.Stop()

	data := t.TempDir()
	sci, cpri, gnmi := freePort(t), freePort(t), freePort(t)
	l := run(t, "-lease", "pair", "-config-store", "journal", "-lease-voters", peer+","+witness, "-lease-vote-listen", "127.0.0.1:0",
		"-data", data, "-listen", sci, "-cpri-listen", cpri, "-gnmi-listen", gnmi, "-gnmi-insecure-loopback",
		"-metrics-listen", "127.0.0.1:0", "-redis", "127.0.0.1:1", "-replica-name", "cp-test", "-log-level", "debug",
		"-lease-duration", "2s", "-lease-renew-deadline", "1500ms", "-lease-retry-period", "50ms", "-ship-listen", "127.0.0.1:"+shipPort)
	l.await(t, `"msg":"lease candidate"`, `"backend":"pair"`)
	l.await(t, `"msg":"shipping from"`, `"holder":"127.0.0.2"`)
	l.await(t, `"msg":"snapshot applied"`)
	if !refused(sci) {
		t.Fatal("the follower serves")
	}
	close(holdUntil)
	// The term the CP leads at is the one after the old holder's, 1 when
	// the old holder kept its grants to the end; a loaded box can let
	// them lapse and the holder take them again under a term of its own,
	// so the term is read, not assumed, and the release is checked
	// against it.
	var acquired struct {
		Term int32 `json:"term"`
	}
	if err := json.Unmarshal([]byte(l.await(t, `"msg":"lease acquired"`)), &acquired); err != nil || acquired.Term == 0 {
		t.Fatalf("the acquisition's term %v %v", acquired, err)
	}
	l.await(t, `"msg":"osvbng-cp serving"`)
	l.await(t, `"msg":"component converged"`, `"component":"system"`, `"generation":1`)
	sigterm(t)
	if code := l.wait(t); code != 0 || !strings.Contains(l.log(), `"msg":"lease released"`) {
		t.Fatalf("stop: exit %d, log:\n%s", code, l.log())
	}
	if r := pairVote(t, peer, "127.0.0.3", d); !r.Granted || r.Term != acquired.Term {
		t.Fatalf("the peer's vote after the release %v, the CP led at term %d", r, acquired.Term)
	}
	if r := pairVote(t, witness, "127.0.0.3", d); !r.Granted {
		t.Fatalf("the witness's vote after the release %v", r)
	}
	j, err := journal.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if raw, _, _ := j.GetMeta(journal.StateEpochMetaKey); !bytes.Equal(raw, epoch[:]) {
		t.Fatalf("state epoch after the takeover %v", raw)
	}
	if gens, err := config.NewJournal(slog.Default(), j, 50).Load(); err != nil || len(gens) != 1 {
		t.Fatalf("generations after the takeover %v %v", gens, err)
	}
}

// CPP-14: the recovery of a pair that lost a box and the witness
// together: the survivor started with -lease none on the journal store
// leads at once and runs the generation its journal holds.
func TestNoLeaseOnTheJournalStoreLeadsFromIt(t *testing.T) {
	data := t.TempDir()
	j, err := journal.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := config.NewJournal(slog.Default(), j, 50).Save(config.Record{Number: 3, Principal: "bootstrap", Frontend: "seed", At: time.Now(),
		Tree: []byte(`{"osvbng-system:system": {"config": {"name": "shipped"}}}`)}); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	sci, cpri, gnmi := freePort(t), freePort(t), freePort(t)
	l := run(t, "-lease", "none", "-config-store", "journal", "-data", data, "-listen", sci, "-cpri-listen", cpri,
		"-gnmi-listen", gnmi, "-gnmi-insecure-loopback", "-metrics-listen", "", "-redis", "127.0.0.1:1", "-log-level", "debug")
	l.await(t, `"msg":"osvbng-cp serving"`)
	l.await(t, `"msg":"component converged"`, `"component":"system"`, `"generation":3`)
	sigterm(t)
	if code := l.wait(t); code != 0 {
		t.Fatalf("stop: exit %d, log:\n%s", code, l.log())
	}
}

// CPP-9: the witness serves its vote and nothing of a CP: no journal,
// no SCi, CPRi or gNMI listener; it is silent for its lease duration
// after start, then grants; a stop is a clean exit.
func TestWitnessServesVotesOnly(t *testing.T) {
	data := t.TempDir()
	vote, sci := freePort(t), freePort(t)
	l := run(t, "-lease-witness", vote, "-data", data, "-listen", sci, "-lease-duration", "300ms")
	l.await(t, `"msg":"osvbng-cp witness"`)
	if r := pairVote(t, vote, "cp-a", 300*time.Millisecond); r.Granted {
		t.Fatalf("a witness just started granted %v", r)
	}
	time.Sleep(350 * time.Millisecond)
	if r := pairVote(t, vote, "cp-a", 300*time.Millisecond); !r.Granted {
		t.Fatalf("after its silence %v", r)
	}
	if !refused(sci) {
		t.Fatal("the witness serves the SCi")
	}
	sigterm(t)
	if code := l.wait(t); code != 0 {
		t.Fatalf("stop: exit %d, log:\n%s", code, l.log())
	}
	entries, _ := os.ReadDir(data)
	for _, e := range entries {
		if e.Name() != replica.TermsFile {
			t.Fatalf("the witness wrote %s", e.Name())
		}
	}
	l = run(t, "-lease-witness", "127.0.0.1:-1", "-data", t.TempDir())
	if code := l.wait(t); code != 1 || !strings.Contains(l.log(), `"msg":"witness"`) {
		t.Fatalf("bad listen: exit %d, log:\n%s", code, l.log())
	}
}

// ADR 0098 point 7, ADR 0103: -convert-data-to takes a stopped
// control plane's data back to an earlier format and exits, the stamp
// with it; a format this release does not convert to is refused.
func TestConvertDataToTakesTheDataBackAndExits(t *testing.T) {
	dir := t.TempDir()
	if err := dataformat.Check(dir); err != nil {
		t.Fatal(err)
	}
	l := run(t, "-data", dir, "-convert-data-to", "1")
	if code := l.wait(t); code != 0 || !strings.Contains(l.log(), "data converted") {
		t.Fatalf("exit %d: %s", code, l.log())
	}
	if stamp, _ := os.ReadFile(filepath.Join(dir, dataformat.File)); strings.TrimSpace(string(stamp)) != "1" {
		t.Fatalf("the stamp is %q", stamp)
	}
	l = run(t, "-data", dir, "-convert-data-to", "7")
	if code := l.wait(t); code != 1 || !strings.Contains(l.log(), "converts to formats 1 to") {
		t.Fatalf("format 7: exit %d: %s", code, l.log())
	}
}
