// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package push

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	stdlog "log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/torob/hypervisor-exporter/internal/metric"
)

const (
	testUser     = "pve01"
	testPassword = "s3cret-push-password"
	testAgent    = "hypervisor-exporter/test"
)

var start = time.Date(2026, 1, 2, 3, 4, 5, 678_000_000, time.UTC)

// fakeClock is a clock that moves only when the test moves it.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// syncBuffer is a bytes.Buffer that is safe for concurrent use.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// request is one request that the test server got.
type request struct {
	method string
	header http.Header
	user   string
	pass   string
	authOK bool
	body   []byte
}

// reply is the answer of the test server to one request.
type reply struct {
	status int
	body   string
}

// server is a TLS test server that records the requests. It answers with
// the queued replies, then with 204.
type server struct {
	*httptest.Server
	mu      sync.Mutex
	reqs    []request
	replies []reply
}

func newServer(t *testing.T, replies ...reply) *server {
	t.Helper()
	s := &server{replies: replies}
	s.Server = startTLS(t, http.HandlerFunc(s.handle))
	return s
}

// startTLS starts a TLS test server that does not log TLS errors.
func startTLS(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	srv.Config.ErrorLog = stdlog.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

func (s *server) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	user, pass, ok := r.BasicAuth()
	s.mu.Lock()
	s.reqs = append(s.reqs, request{
		method: r.Method, header: r.Header.Clone(),
		user: user, pass: pass, authOK: ok, body: body,
	})
	rep := reply{status: http.StatusNoContent}
	if len(s.replies) > 0 {
		rep, s.replies = s.replies[0], s.replies[1:]
	}
	s.mu.Unlock()
	if rep.status >= 300 && rep.status < 400 {
		w.Header().Set("Location", "/other")
	}
	w.WriteHeader(rep.status)
	_, _ = io.WriteString(w, rep.body)
}

func (s *server) requests() []request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]request(nil), s.reqs...)
}

func (s *server) pool() *x509.CertPool {
	pool := x509.NewCertPool()
	pool.AddCert(s.Certificate())
	return pool
}

// testOptions returns options for a push to s.
func testOptions(s *server, clock *fakeClock, log *syncBuffer) Options {
	return Options{
		URL:          s.URL + "/api/v1/import/prometheus",
		Username:     testUser,
		Password:     testPassword,
		RootCAs:      s.pool(),
		Timeout:      5 * time.Second,
		MaxBufferAge: 10 * time.Minute,
		Host:         "pve01",
		UserAgent:    testAgent,
		Logger:       slog.New(slog.NewTextHandler(log, nil)),
		Now:          clock.Now,
	}
}

func newPusher(t *testing.T, opt Options) *Pusher {
	t.Helper()
	p, err := New(opt)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// testResult returns a small sorted result with value v.
func testResult(t *testing.T, v float64) metric.Result {
	t.Helper()
	r, errs := metric.NewResult([]metric.Sample{
		metric.HostCPUCount.New(v, "pve01"),
		metric.HostCPUCores.New(32, "pve01"),
		metric.CollectorSuccess.New(1, "pve01", "host"),
	})
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	return r
}

// members splits a body into its gzip members and returns the text of each.
// It also checks that a multistream reader reads the same text.
func members(t *testing.T, body []byte) []string {
	t.Helper()
	br := bytes.NewReader(body)
	zr, err := gzip.NewReader(br)
	if err != nil {
		t.Fatalf("body is not gzip: %v", err)
	}
	var out []string
	for {
		zr.Multistream(false)
		b, err := io.ReadAll(zr)
		if err != nil {
			t.Fatalf("read gzip member %d: %v", len(out), err)
		}
		out = append(out, string(b))
		if err := zr.Reset(br); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("gzip member %d: %v", len(out), err)
		}
	}

	all, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(all)
	if err != nil {
		t.Fatalf("multistream read: %v", err)
	}
	if got, want := string(b), strings.Join(out, ""); got != want {
		t.Fatalf("multistream text differs from the members:\n%s\nwant\n%s", got, want)
	}
	return out
}

// payloadText is the expected text of one payload with the test result.
func payloadText(at time.Time, v float64, buffered, dropped, failures int) string {
	ts := strconv.FormatInt(at.UnixMilli(), 10)
	lines := []string{
		`hypervisor_collector_success{host="pve01",collector="host"} 1`,
		`hypervisor_host_cpu_cores{host="pve01"} 32`,
		`hypervisor_host_cpu_count{host="pve01"} ` + strconv.FormatFloat(v, 'g', -1, 64),
		`hypervisor_push_buffered{host="pve01"} ` + strconv.Itoa(buffered),
		`hypervisor_push_dropped_total{host="pve01"} ` + strconv.Itoa(dropped),
		`hypervisor_push_failures_total{host="pve01"} ` + strconv.Itoa(failures),
	}
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l + " " + ts + "\n")
	}
	return b.String()
}

// checkCounts compares the push series of p with the wanted values.
func checkCounts(t *testing.T, p *Pusher, buffered, dropped, failures int) {
	t.Helper()
	var b bytes.Buffer
	if err := metric.Write(&b, metric.WriteOptions{}, p.Samples()); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("hypervisor_push_buffered{host=\"pve01\"} %d\n"+
		"hypervisor_push_dropped_total{host=\"pve01\"} %d\n"+
		"hypervisor_push_failures_total{host=\"pve01\"} %d\n", buffered, dropped, failures)
	if b.String() != want {
		t.Errorf("push series:\n%s\nwant\n%s", b.String(), want)
	}
}

func TestPushRequest(t *testing.T) {
	srv := newServer(t)
	clock := &fakeClock{t: start}
	var log syncBuffer
	p := newPusher(t, testOptions(srv, clock, &log))

	if err := p.Push(t.Context(), testResult(t, 64)); err != nil {
		t.Fatal(err)
	}
	reqs := srv.requests()
	if len(reqs) != 1 {
		t.Fatalf("%d requests, want 1", len(reqs))
	}
	r := reqs[0]
	if r.method != http.MethodPost {
		t.Errorf("method %s, want POST", r.method)
	}
	for k, want := range map[string]string{
		"Content-Type":     "text/plain",
		"Content-Encoding": "gzip",
		"User-Agent":       testAgent,
		"Content-Length":   strconv.Itoa(len(r.body)),
	} {
		if got := r.header.Get(k); got != want {
			t.Errorf("header %s = %q, want %q", k, got, want)
		}
	}
	if !r.authOK || r.user != testUser || r.pass != testPassword {
		t.Errorf("basic auth %q %q %v, want %q %q", r.user, r.pass, r.authOK, testUser, testPassword)
	}

	got := members(t, r.body)
	want := []string{payloadText(start, 64, 0, 0, 0)}
	if len(got) != 1 || got[0] != want[0] {
		t.Errorf("body:\n%q\nwant\n%q", got, want)
	}
	if strings.Contains(got[0], "#") {
		t.Error("body has a # line")
	}
	checkCounts(t, p, 0, 0, 0)
	if log.String() != "" {
		t.Errorf("unexpected log: %s", log.String())
	}
}

func TestPushRetryOrder(t *testing.T) {
	longBody := strings.Repeat("x", 2000)
	srv := newServer(t,
		reply{status: http.StatusServiceUnavailable, body: "busy " + longBody},
		reply{status: http.StatusBadGateway},
	)
	clock := &fakeClock{t: start}
	var log syncBuffer
	p := newPusher(t, testOptions(srv, clock, &log))

	var times []time.Time
	for i := range 3 {
		if i > 0 {
			clock.Add(30 * time.Second)
		}
		times = append(times, clock.Now())
		err := p.Push(t.Context(), testResult(t, float64(i)))
		if i < 2 {
			var se *statusError
			if !errors.As(err, &se) {
				t.Fatalf("push %d: error %v, want a statusError", i, err)
			}
			checkCounts(t, p, i+1, 0, i+1)
			continue
		}
		if err != nil {
			t.Fatalf("push %d: %v", i, err)
		}
	}
	checkCounts(t, p, 0, 0, 2)

	reqs := srv.requests()
	if len(reqs) != 3 {
		t.Fatalf("%d requests, want 3", len(reqs))
	}
	// Each request has all kept payloads, oldest first, then the new one.
	for n, r := range reqs {
		got := members(t, r.body)
		if len(got) != n+1 {
			t.Fatalf("request %d: %d members, want %d", n, len(got), n+1)
		}
		for i := range got {
			if want := payloadText(times[i], float64(i), i, 0, i); got[i] != want {
				t.Errorf("request %d member %d:\n%s\nwant\n%s", n, i, got[i], want)
			}
		}
	}

	out := log.String()
	if strings.Contains(out, testPassword) {
		t.Error("log has the password")
	}
	if !strings.Contains(out, "status=503") || !strings.Contains(out, "status=502") {
		t.Errorf("log has no status: %s", out)
	}
	if !strings.Contains(out, `body="busy xxx`) {
		t.Errorf("log has no response body: %s", out)
	}
	if strings.Contains(out, strings.Repeat("x", maxLogBody)) {
		t.Error("log has more than 512 bytes of the response body")
	}
}

func TestPushStatus(t *testing.T) {
	tests := []struct {
		status int
		ok     bool
	}{
		{http.StatusOK, true},
		{http.StatusAccepted, true},
		{http.StatusNoContent, true},
		{http.StatusMovedPermanently, false},
		{http.StatusTemporaryRedirect, false},
		{http.StatusBadRequest, false},
		{http.StatusUnauthorized, false},
		{http.StatusTooManyRequests, false},
		{http.StatusInternalServerError, false},
	}
	for _, tt := range tests {
		t.Run(strconv.Itoa(tt.status), func(t *testing.T) {
			srv := newServer(t, reply{status: tt.status})
			clock := &fakeClock{t: start}
			var log syncBuffer
			p := newPusher(t, testOptions(srv, clock, &log))
			err := p.Push(t.Context(), testResult(t, 1))
			if (err == nil) != tt.ok {
				t.Fatalf("error %v, want ok %v", err, tt.ok)
			}
			if n := len(srv.requests()); n != 1 {
				t.Errorf("%d requests, want 1 (no redirect)", n)
			}
			if tt.ok {
				checkCounts(t, p, 0, 0, 0)
			} else {
				checkCounts(t, p, 1, 0, 1)
			}
		})
	}
}

func TestPushTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := startTLS(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() { close(release) }) // Runs before srv.Close.

	clock := &fakeClock{t: start}
	var log syncBuffer
	opt := testOptions(&server{Server: srv}, clock, &log)
	opt.Timeout = 100 * time.Millisecond
	p := newPusher(t, opt)

	begin := time.Now()
	err := p.Push(t.Context(), testResult(t, 1))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error %v, want a deadline error", err)
	}
	if d := time.Since(begin); d > 5*time.Second {
		t.Errorf("push took %s", d)
	}
	checkCounts(t, p, 1, 0, 1)
	if !strings.Contains(log.String(), "push failed") {
		t.Errorf("no warning: %s", log.String())
	}
}

func TestPushCanceled(t *testing.T) {
	srv := newServer(t)
	clock := &fakeClock{t: start}
	var log syncBuffer
	p := newPusher(t, testOptions(srv, clock, &log))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := p.Push(ctx, testResult(t, 1)); !errors.Is(err, context.Canceled) {
		t.Fatalf("error %v, want context.Canceled", err)
	}
	checkCounts(t, p, 1, 0, 1)
}

// TestPushNoTLSAnswer pushes to a server that accepts TCP connections but
// never answers the TLS handshake. The transport keeps a dial running after
// the request ends, so the dial needs its own time limit. After the pushes,
// no connection and no goroutine must stay.
func TestPushNoTLSAnswer(t *testing.T) {
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var (
		mu    sync.Mutex
		conns []net.Conn
	)
	closed := make(chan struct{}, 100)
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
			go func() {
				// Read until the client closes the connection.
				_, _ = io.Copy(io.Discard, c)
				closed <- struct{}{}
			}()
		}
	}()
	base := runtime.NumGoroutine()

	p := newPusher(t, Options{
		URL:          "https://" + ln.Addr().String() + "/api/v1/import/prometheus",
		RootCAs:      x509.NewCertPool(),
		Timeout:      100 * time.Millisecond,
		MaxBufferAge: 10 * time.Minute,
		Host:         "pve01",
	})

	const pushes = 5
	for range pushes {
		if err := p.Push(t.Context(), testResult(t, 1)); err == nil {
			t.Fatal("push did not fail")
		}
	}

	deadline := time.After(10 * time.Second)
	for i := range pushes {
		select {
		case <-closed:
		case <-deadline:
			t.Fatalf("%d of %d connections stay open", pushes-i, pushes)
		}
	}
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for runtime.NumGoroutine() > base {
		select {
		case <-tick.C:
		case <-deadline:
			t.Fatalf("%d goroutines, want at most %d", runtime.NumGoroutine(), base)
		}
	}
}

func TestTransportTimeouts(t *testing.T) {
	p := newPusher(t, Options{
		URL:     "https://vmauth.example.com:8427/api/v1/import/prometheus",
		RootCAs: x509.NewCertPool(),
		Timeout: 7 * time.Second,
	})
	tr, ok := p.client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport %T, want *http.Transport", p.client.Transport)
	}
	if tr.TLSHandshakeTimeout != 7*time.Second || tr.ResponseHeaderTimeout != 7*time.Second {
		t.Errorf("TLS handshake timeout %s, response header timeout %s, want 7s",
			tr.TLSHandshakeTimeout, tr.ResponseHeaderTimeout)
	}
}

// logLine is one line of the JSON log.
type logLine struct {
	Level        string `json:"level"`
	Msg          string `json:"msg"`
	Status       int    `json:"status"`
	Reason       string `json:"reason"`
	FailedPushes int    `json:"failed_pushes"`
}

func TestPushLog(t *testing.T) {
	srv := newServer(t,
		reply{status: http.StatusServiceUnavailable, body: "busy 1"},
		reply{status: http.StatusServiceUnavailable, body: "busy 2"},
		reply{status: http.StatusBadGateway},
		reply{status: http.StatusNoContent},
		reply{status: http.StatusServiceUnavailable},
	)
	clock := &fakeClock{t: start}
	var log syncBuffer
	opt := testOptions(srv, clock, &log)
	opt.MaxBufferAge = 0 // Each failed push deletes its payload.
	opt.Logger = slog.New(slog.NewJSONHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	p := newPusher(t, opt)
	for range 5 {
		clock.Add(30 * time.Second)
		_ = p.Push(t.Context(), testResult(t, 1))
	}
	checkCounts(t, p, 0, 4, 4)

	want := []logLine{
		{Level: "WARN", Msg: "push failed", Status: 503},
		{Level: "WARN", Msg: "push data deleted", Reason: "max_buffer_age"},
		{Level: "DEBUG", Msg: "push failed", Status: 503}, // Other body, same status.
		{Level: "DEBUG", Msg: "push data deleted", Reason: "max_buffer_age"},
		{Level: "WARN", Msg: "push failed", Status: 502},
		{Level: "DEBUG", Msg: "push data deleted", Reason: "max_buffer_age"},
		{Level: "INFO", Msg: "push works again", FailedPushes: 3},
		{Level: "WARN", Msg: "push failed", Status: 503}, // A new outage.
		{Level: "WARN", Msg: "push data deleted", Reason: "max_buffer_age"},
	}
	out := log.String()
	var got []logLine
	for line := range strings.Lines(out) {
		var l logLine
		if err := json.Unmarshal([]byte(line), &l); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		got = append(got, l)
	}
	if !slices.Equal(got, want) {
		t.Errorf("log:\n%+v\nwant\n%+v", got, want)
	}
	if strings.Contains(out, testPassword) {
		t.Error("log has the password")
	}
}

func TestFailKey(t *testing.T) {
	// reset is the error of a connection reset, with a local port.
	reset := func(port int) error {
		return fmt.Errorf("push: %w", &url.Error{
			Op:  "Post",
			URL: "https://vmauth.example.com:8427/api/v1/import/prometheus",
			Err: &net.OpError{
				Op:     "read",
				Net:    "tcp",
				Source: &net.TCPAddr{IP: net.IPv4(192, 0, 2, 5), Port: port},
				Addr:   &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 8427},
				Err:    errors.New("connection reset by peer"),
			},
		})
	}
	tests := []struct {
		name string
		a, b error
		same bool
	}{
		{"same status, other body", &statusError{Code: 503, Body: "busy 1"}, &statusError{Code: 503, Body: "busy 2"}, true},
		{"other status", &statusError{Code: 503}, &statusError{Code: 502}, false},
		{"other local port", reset(40001), reset(40002), true},
		{"other error", reset(40001), fmt.Errorf("push: %w", context.DeadlineExceeded), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, b := failKey(tt.a), failKey(tt.b)
			if (a == b) != tt.same {
				t.Errorf("keys %q and %q, want same %v", a, b, tt.same)
			}
		})
	}
}

func TestPushUnknownCA(t *testing.T) {
	srv := newServer(t)
	clock := &fakeClock{t: start}
	var log syncBuffer
	opt := testOptions(srv, clock, &log)
	opt.RootCAs = x509.NewCertPool()
	p := newPusher(t, opt)
	err := p.Push(t.Context(), testResult(t, 1))
	var ve *tls.CertificateVerificationError
	if !errors.As(err, &ve) {
		t.Fatalf("error %v, want a certificate error", err)
	}
	checkCounts(t, p, 1, 0, 1)
	if n := len(srv.requests()); n != 0 {
		t.Errorf("%d requests, want 0", n)
	}
}

func TestMaxBufferAge(t *testing.T) {
	fail := reply{status: http.StatusInternalServerError}
	srv := newServer(t, fail, fail, fail, fail)
	clock := &fakeClock{t: start}
	var log syncBuffer
	p := newPusher(t, testOptions(srv, clock, &log)) // Max age 10m.

	// The counts are the values after the push.
	steps := []struct {
		after                       time.Duration
		buffered, dropped, failures int
	}{
		{0, 1, 0, 1},                // t0 fails.
		{5 * time.Minute, 2, 0, 2},  // t1 = t0+5m fails.
		{5 * time.Minute, 3, 0, 3},  // t2 = t0+10m fails; t0 is exactly 10m old: kept.
		{time.Millisecond, 3, 1, 4}, // t3: t0 is older than 10m: deleted. t1-t3 fail.
		{5 * time.Minute, 0, 2, 4},  // t4 = t0+15m+1ms: t1 deleted; t2, t3, t4 sent.
		{time.Hour, 0, 2, 4},        // Nothing kept: nothing to delete.
	}
	var times []time.Time
	for i, s := range steps {
		clock.Add(s.after)
		times = append(times, clock.Now())
		_ = p.Push(t.Context(), testResult(t, float64(i)))
		checkCounts(t, p, s.buffered, s.dropped, s.failures)
		if t.Failed() {
			t.Fatalf("step %d", i)
		}
	}

	reqs := srv.requests()
	if len(reqs) != len(steps) {
		t.Fatalf("%d requests, want %d", len(reqs), len(steps))
	}
	got := members(t, reqs[4].body)
	want := []string{
		payloadText(times[2], 2, 2, 0, 2),
		payloadText(times[3], 3, 2, 1, 3),
		payloadText(times[4], 4, 2, 2, 4),
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("request 5:\n%q\nwant\n%q", got, want)
	}
	if !strings.Contains(log.String(), "reason=max_buffer_age") {
		t.Errorf("no warning for the deleted data: %s", log.String())
	}
}

func TestMaxBufferAgeZero(t *testing.T) {
	srv := newServer(t, reply{status: http.StatusServiceUnavailable})
	clock := &fakeClock{t: start}
	var log syncBuffer
	opt := testOptions(srv, clock, &log)
	opt.MaxBufferAge = 0
	p := newPusher(t, opt)

	if err := p.Push(t.Context(), testResult(t, 1)); err == nil {
		t.Fatal("push did not fail")
	}
	checkCounts(t, p, 0, 1, 1)

	clock.Add(30 * time.Second)
	if err := p.Push(t.Context(), testResult(t, 2)); err != nil {
		t.Fatal(err)
	}
	checkCounts(t, p, 0, 1, 1)
	if err := p.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}

	reqs := srv.requests()
	if len(reqs) != 2 {
		t.Fatalf("%d requests, want 2", len(reqs))
	}
	got := members(t, reqs[1].body)
	if want := payloadText(clock.Now(), 2, 0, 1, 1); len(got) != 1 || got[0] != want {
		t.Errorf("request 2:\n%q\nwant\n%q", got, want)
	}
}

func TestBufferSizeLimit(t *testing.T) {
	fail := reply{status: http.StatusInternalServerError}
	srv := newServer(t, fail, fail, fail)
	clock := &fakeClock{t: start}
	var log syncBuffer
	p := newPusher(t, testOptions(srv, clock, &log))

	var times []time.Time
	for i := range 4 {
		clock.Add(30 * time.Second)
		times = append(times, clock.Now())
		err := p.Push(t.Context(), testResult(t, float64(i)))
		switch i {
		case 0:
			// Room for two payloads, not for three.
			size := p.keptSize
			p.maxBytes = 2*size + size/2
			checkCounts(t, p, 1, 0, 1)
		case 1:
			checkCounts(t, p, 2, 0, 2)
		case 2:
			checkCounts(t, p, 2, 1, 3)
		case 3:
			if err != nil {
				t.Fatal(err)
			}
			checkCounts(t, p, 0, 1, 3)
		}
	}

	got := members(t, srv.requests()[3].body)
	want := []string{
		payloadText(times[1], 1, 1, 0, 1),
		payloadText(times[2], 2, 2, 0, 2),
		payloadText(times[3], 3, 2, 1, 3),
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("request 4:\n%q\nwant\n%q", got, want)
	}
	if !strings.Contains(log.String(), "reason=buffer_size") {
		t.Errorf("no warning for the deleted data: %s", log.String())
	}

	// A payload that is larger than the limit is not kept.
	srv.mu.Lock()
	srv.replies = []reply{fail}
	srv.mu.Unlock()
	p.maxBytes = 1
	if err := p.Push(t.Context(), testResult(t, 9)); err == nil {
		t.Fatal("push did not fail")
	}
	checkCounts(t, p, 0, 2, 4)
	if p.keptSize != 0 {
		t.Errorf("kept size %d, want 0", p.keptSize)
	}
}

func TestFlush(t *testing.T) {
	fail := reply{status: http.StatusServiceUnavailable}
	srv := newServer(t, fail, fail)
	clock := &fakeClock{t: start}
	var log syncBuffer
	p := newPusher(t, testOptions(srv, clock, &log))

	// Nothing kept: no request.
	if err := p.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := len(srv.requests()); n != 0 {
		t.Fatalf("%d requests, want 0", n)
	}

	if err := p.Push(t.Context(), testResult(t, 1)); err == nil {
		t.Fatal("push did not fail")
	}
	clock.Add(30 * time.Second)
	if err := p.Flush(t.Context()); err == nil {
		t.Fatal("flush did not fail")
	}
	checkCounts(t, p, 1, 0, 2)
	clock.Add(30 * time.Second)
	if err := p.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	checkCounts(t, p, 0, 0, 2)

	// Flush sends only the kept payload, with its own time.
	reqs := srv.requests()
	if len(reqs) != 3 {
		t.Fatalf("%d requests, want 3", len(reqs))
	}
	want := payloadText(start, 1, 0, 0, 0)
	for _, r := range reqs {
		if got := members(t, r.body); len(got) != 1 || got[0] != want {
			t.Errorf("body:\n%q\nwant\n%q", got, want)
		}
	}

	// Flush deletes old payloads and sends nothing.
	srv.mu.Lock()
	srv.replies = []reply{fail}
	srv.mu.Unlock()
	if err := p.Push(t.Context(), testResult(t, 2)); err == nil {
		t.Fatal("push did not fail")
	}
	clock.Add(10*time.Minute + time.Second)
	if err := p.Flush(t.Context()); err != nil {
		t.Fatal(err)
	}
	checkCounts(t, p, 0, 1, 3)
	if n := len(srv.requests()); n != 4 {
		t.Errorf("%d requests, want 4", n)
	}
}

func TestSamplesConcurrent(t *testing.T) {
	fail := reply{status: http.StatusServiceUnavailable}
	srv := newServer(t, fail, fail)
	clock := &fakeClock{t: start}
	var log syncBuffer
	p := newPusher(t, testOptions(srv, clock, &log))

	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for {
			select {
			case <-done:
				return
			default:
				if s := p.Samples(); len(s) != 3 {
					panic("wrong number of push samples")
				}
			}
		}
	}()
	for range 4 {
		clock.Add(30 * time.Second)
		_ = p.Push(t.Context())
	}
	close(done)
	<-finished
	checkCounts(t, p, 0, 0, 2)

	// A push with no results has only the push series.
	got := members(t, srv.requests()[3].body)
	ts := " " + strconv.FormatInt(clock.Now().UnixMilli(), 10) + "\n"
	want := `hypervisor_push_buffered{host="pve01"} 0` + ts +
		`hypervisor_push_dropped_total{host="pve01"} 0` + ts +
		`hypervisor_push_failures_total{host="pve01"} 2` + ts
	if len(got) != 1 || got[0] != want {
		t.Errorf("body:\n%q\nwant\n%q", got, want)
	}
}

func TestNew(t *testing.T) {
	pool := x509.NewCertPool()
	valid := Options{
		URL:          "https://vmauth.example.com:8427/api/v1/import/prometheus",
		Username:     testUser,
		Password:     testPassword,
		RootCAs:      pool,
		Timeout:      10 * time.Second,
		MaxBufferAge: 10 * time.Minute,
	}
	tests := []struct {
		name string
		edit func(*Options)
		want string // Part of the error; empty means no error.
	}{
		{"valid", func(*Options) {}, ""},
		{"max age 0", func(o *Options) { o.MaxBufferAge = 0 }, ""},
		{"no logger, no clock", func(o *Options) { o.Logger, o.Now = nil, nil }, ""},
		{"http", func(o *Options) { o.URL = "http://vmauth.example.com/" }, "must use https"},
		{"no scheme", func(o *Options) { o.URL = "vmauth.example.com" }, "must use https"},
		{"no host", func(o *Options) { o.URL = "https:///api" }, "no host"},
		{"user info", func(o *Options) { o.URL = "https://u:hidden@vmauth.example.com/" }, "user name"},
		{"bad port", func(o *Options) { o.URL = "https://u:hidden@vmauth.example.com:x/" }, "not valid"},
		{"bad text", func(o *Options) { o.URL = "https://hidden\x7f.example.com/" }, "not valid"},
		{"no ca", func(o *Options) { o.RootCAs = nil }, "ca certificates"},
		{"no timeout", func(o *Options) { o.Timeout = 0 }, "timeout"},
		{"negative age", func(o *Options) { o.MaxBufferAge = -time.Second }, "max buffer age"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opt := valid
			tt.edit(&opt)
			p, err := New(opt)
			if tt.want == "" {
				if err != nil || p == nil {
					t.Fatalf("New: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("New did not fail")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q, want %q", err, tt.want)
			}
			if strings.Contains(err.Error(), "hidden") {
				t.Errorf("error %q shows a secret part of the URL", err)
			}
		})
	}
}
