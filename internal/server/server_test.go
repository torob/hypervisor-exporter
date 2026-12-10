// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

const (
	testUser = "vmagent"
	testPass = "correct-horse-battery-staple"
	testBody = "hypervisor_exporter_build_info{version=\"test\"} 1\n"
)

// logBuffer collects the logs of a test. It is safe for concurrent use.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func newLogger() (*slog.Logger, *logBuffer) {
	lb := new(logBuffer)
	return slog.New(slog.NewTextHandler(lb, &slog.HandlerOptions{Level: slog.LevelDebug})), lb
}

// options returns good options. A nil logger discards the logs.
func (f *fixture) options(logger *slog.Logger) Options {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return Options{
		Address:  "127.0.0.1:0",
		CertFile: f.certFile,
		KeyFile:  f.keyFile,
		Username: testUser,
		Password: testPass,
		Logger:   logger,
	}
}

func writeBody(w io.Writer) error {
	_, err := io.WriteString(w, testBody)
	return err
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	return ln
}

// serve runs s on a loopback port until the test ends. It returns the address.
func serve(t *testing.T, s *Server) string {
	t.Helper()
	ln := listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	return ln.Addr().String()
}

func start(t *testing.T, opt Options, write func(io.Writer) error) string {
	t.Helper()
	s, err := New(opt, write)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return serve(t, s)
}

// newClient returns an HTTP client that trusts the test CA and offers h2.
func newClient(t *testing.T, roots *x509.CertPool, certs ...tls.Certificate) *http.Client {
	t.Helper()
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{
			MinVersion:   tls.VersionTLS13,
			RootCAs:      roots,
			Certificates: certs,
		},
		ForceAttemptHTTP2: true,
	}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr}
}

type response struct {
	status int
	header http.Header
	proto  string
	body   string
	close  bool // the server closes the connection after the response
}

func do(t *testing.T, c *http.Client, method, url string, auth func(*http.Request)) (response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, nil)
	if err != nil {
		return response{}, err
	}
	if auth != nil {
		auth(req)
	}
	resp, err := c.Do(req)
	if err != nil {
		return response{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return response{}, err
	}
	return response{status: resp.StatusCode, header: resp.Header, proto: resp.Proto, body: string(body), close: resp.Close}, nil
}

func basic(user, pass string) func(*http.Request) {
	return func(r *http.Request) { r.SetBasicAuth(user, pass) }
}

var goodAuth = basic(testUser, testPass)

func TestRequests(t *testing.T) {
	f := newFixture(t)
	logger, logs := newLogger()
	addr := start(t, f.options(logger), writeBody)
	c := newClient(t, f.roots)
	base := "https://" + addr

	const (
		wantNoHeader = "-"
		realm        = `Basic realm="hypervisor-exporter"`
	)
	tests := []struct {
		name     string
		method   string
		path     string
		auth     func(*http.Request)
		status   int
		wwwAuth  string // wantNoHeader: the header must not be set
		allow    string
		wantBody string
	}{
		{"unknown path without auth", http.MethodGet, "/", nil, 404, wantNoHeader, "", ""},
		{"unknown path with good auth", http.MethodGet, "/foo", goodAuth, 404, wantNoHeader, "", ""},
		{"unknown path with wrong auth", http.MethodGet, "/foo", basic("x", "y"), 404, wantNoHeader, "", ""},
		{"path with slash", http.MethodGet, "/metrics/", nil, 404, wantNoHeader, "", ""},
		{"post to unknown path", http.MethodPost, "/foo", nil, 404, wantNoHeader, "", ""},
		{"no auth", http.MethodGet, "/metrics", nil, 401, realm, "", ""},
		{"wrong user", http.MethodGet, "/metrics", basic("admin", testPass), 401, realm, "", ""},
		{"wrong password", http.MethodGet, "/metrics", basic(testUser, "wrong-password-1"), 401, realm, "", ""},
		{"wrong user and password", http.MethodGet, "/metrics", basic("admin", "wrong-password-2"), 401, realm, "", ""},
		{"password prefix", http.MethodGet, "/metrics", basic(testUser, testPass[:5]), 401, realm, "", ""},
		{"empty credentials", http.MethodGet, "/metrics", basic("", ""), 401, realm, "", ""},
		{"bearer token", http.MethodGet, "/metrics", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+testPass) }, 401, realm, "", ""},
		{"head without auth", http.MethodHead, "/metrics", nil, 401, realm, "", ""},
		{"post without auth", http.MethodPost, "/metrics", nil, 401, realm, "", ""},
		{"post with wrong auth", http.MethodPost, "/metrics", basic(testUser, "wrong-password-3"), 401, realm, "", ""},
		{"post with good auth", http.MethodPost, "/metrics", goodAuth, 405, wantNoHeader, "GET, HEAD", ""},
		{"delete with good auth", http.MethodDelete, "/metrics", goodAuth, 405, wantNoHeader, "GET, HEAD", ""},
		{"options with good auth", http.MethodOptions, "/metrics", goodAuth, 405, wantNoHeader, "GET, HEAD", ""},
		{"get", http.MethodGet, "/metrics", goodAuth, 200, wantNoHeader, "", testBody},
		{"get with query", http.MethodGet, "/metrics?x=1", goodAuth, 200, wantNoHeader, "", testBody},
		{"head", http.MethodHead, "/metrics", goodAuth, 200, wantNoHeader, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, err := do(t, c, tt.method, base+tt.path, tt.auth)
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			if r.status != tt.status {
				t.Errorf("status = %d, want %d", r.status, tt.status)
			}
			if r.proto != "HTTP/1.1" {
				t.Errorf("proto = %q, want HTTP/1.1", r.proto)
			}
			if got, ok := r.header["Www-Authenticate"]; tt.wwwAuth == wantNoHeader && ok {
				t.Errorf("WWW-Authenticate = %q, want no header", got)
			} else if tt.wwwAuth != wantNoHeader && (len(got) != 1 || got[0] != tt.wwwAuth) {
				t.Errorf("WWW-Authenticate = %q, want %q", got, tt.wwwAuth)
			}
			if got := r.header.Get("Allow"); got != tt.allow {
				t.Errorf("Allow = %q, want %q", got, tt.allow)
			}
			if got := r.header.Get("Content-Encoding"); got != "" {
				t.Errorf("Content-Encoding = %q, want none", got)
			}
			// A 404, 401 or 405 response closes the connection.
			if want := tt.status != 200; r.close != want {
				t.Errorf("connection close = %v, want %v", r.close, want)
			}
			if tt.status != 200 {
				return
			}
			if got := r.header.Get("Content-Type"); got != contentType {
				t.Errorf("Content-Type = %q, want %q", got, contentType)
			}
			if got, want := r.header.Get("Content-Length"), strconv.Itoa(len(testBody)); got != want {
				t.Errorf("Content-Length = %q, want %q", got, want)
			}
			if r.body != tt.wantBody {
				t.Errorf("body = %q, want %q", r.body, tt.wantBody)
			}
		})
	}

	// No credential goes to the log, but each failed auth is logged at the
	// debug level. The first failed auth also gives a warning; the next
	// warning comes after authWarnInterval.
	out := logs.String()
	for _, secret := range []string{
		testUser, "admin", testPass, "wrong-password", "Authorization", "Basic ", "Bearer",
		base64.StdEncoding.EncodeToString([]byte(testUser + ":" + testPass)),
	} {
		if strings.Contains(out, secret) {
			t.Errorf("log contains %q:\n%s", secret, out)
		}
	}
	if !strings.Contains(out, "level=DEBUG msg=\"metrics request with missing or wrong basic auth\" remote=127.0.0.1:") {
		t.Errorf("log has no debug line for failed auth:\n%s", out)
	}
	if n := strings.Count(out, "level=WARN"); n != 1 ||
		!strings.Contains(out, "level=WARN msg=\"basic auth failed for metrics requests\" count=1 last_remote=127.0.0.1:") {
		t.Errorf("log has %d warnings, want 1 for failed auth:\n%s", n, out)
	}
}

func TestConcurrentRequests(t *testing.T) {
	f := newFixture(t)
	big := strings.Repeat("hypervisor_test_metric{host=\"esxi01.example.com\"} 1\n", 4096)
	addr := start(t, f.options(nil), func(w io.Writer) error {
		_, err := io.WriteString(w, big)
		return err
	})
	c := newClient(t, f.roots)

	const n = 16
	errc := make(chan error, n)
	for range n {
		go func() {
			r, err := do(t, c, http.MethodGet, "https://"+addr+"/metrics", goodAuth)
			switch {
			case err != nil:
				errc <- err
			case r.status != 200 || r.body != big:
				errc <- errors.New("bad response")
			default:
				errc <- nil
			}
		}()
	}
	for range n {
		if err := <-errc; err != nil {
			t.Error(err)
		}
	}
}

func TestWriteError(t *testing.T) {
	f := newFixture(t)
	logger, logs := newLogger()
	addr := start(t, f.options(logger), func(w io.Writer) error {
		_, _ = io.WriteString(w, "partial_output 1\n")
		return errors.New("result store closed")
	})
	c := newClient(t, f.roots)

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		r, err := do(t, c, method, "https://"+addr+"/metrics", goodAuth)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		if r.status != http.StatusInternalServerError {
			t.Errorf("%s: status = %d, want 500", method, r.status)
		}
		if strings.Contains(r.body, "partial_output") {
			t.Errorf("%s: body has the partial output: %q", method, r.body)
		}
	}
	if out := logs.String(); !strings.Contains(out, `level=ERROR msg="write metrics failed" error="result store closed"`) {
		t.Errorf("log has no error line:\n%s", out)
	}
}

func TestTLSVersions(t *testing.T) {
	f := newFixture(t)
	addr := start(t, f.options(nil), writeBody)

	tests := []struct {
		name      string
		max       uint16
		protos    []string
		wantErr   bool
		wantProto string
	}{
		{"tls 1.2", tls.VersionTLS12, nil, true, ""},
		{"tls 1.3", tls.VersionTLS13, nil, false, ""},
		{"tls 1.3 with h2 and http/1.1", tls.VersionTLS13, []string{"h2", "http/1.1"}, false, "http/1.1"},
		{"tls 1.3 with only h2", tls.VersionTLS13, []string{"h2"}, true, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := tls.Dialer{Config: &tls.Config{
				RootCAs:    f.roots,
				MaxVersion: tt.max,
				NextProtos: tt.protos,
			}}
			conn, err := d.DialContext(t.Context(), "tcp", addr)
			if tt.wantErr {
				if err == nil {
					_ = conn.Close()
					t.Fatal("handshake: got no error")
				}
				return
			}
			if err != nil {
				t.Fatalf("handshake: %v", err)
			}
			defer conn.Close()
			st := conn.(*tls.Conn).ConnectionState()
			if st.Version != tls.VersionTLS13 {
				t.Errorf("version = %x, want TLS 1.3", st.Version)
			}
			if st.NegotiatedProtocol != tt.wantProto {
				t.Errorf("ALPN = %q, want %q", st.NegotiatedProtocol, tt.wantProto)
			}
		})
	}
}

func TestClientCertificate(t *testing.T) {
	f := newFixture(t)
	opt := f.options(nil)
	opt.ClientCAs = f.roots
	addr := start(t, opt, writeBody)
	url := "https://" + addr + "/metrics"

	tests := []struct {
		name    string
		certs   []tls.Certificate
		auth    func(*http.Request)
		wantErr bool
		status  int
	}{
		{"no client certificate", nil, goodAuth, true, 0},
		{"client certificate of another ca", []tls.Certificate{f.otherClient}, goodAuth, true, 0},
		{"good client certificate", []tls.Certificate{f.client}, goodAuth, false, 200},
		{"good client certificate without auth", []tls.Certificate{f.client}, nil, false, 401},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, err := do(t, newClient(t, f.roots, tt.certs...), http.MethodGet, url, tt.auth)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("request: got status %d, want an error", r.status)
				}
				return
			}
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			if r.status != tt.status {
				t.Errorf("status = %d, want %d", r.status, tt.status)
			}
		})
	}
}

func TestNewErrors(t *testing.T) {
	f := newFixture(t)
	notPEM := writeFile(t, "garbage.pem", []byte("this is not PEM\n"))

	tests := []struct {
		name    string
		change  func(*Options)
		write   func(io.Writer) error
		wantErr string
	}{
		{"missing cert file", func(o *Options) { o.CertFile = "/nonexistent/cert.pem" }, writeBody, "read tls certificate: open /nonexistent/cert.pem"},
		{"missing key file", func(o *Options) { o.KeyFile = "/nonexistent/key.pem" }, writeBody, "read tls key: open /nonexistent/key.pem"},
		{"cert file not pem", func(o *Options) { o.CertFile = notPEM }, writeBody, "load tls certificate"},
		{"key file not pem", func(o *Options) { o.KeyFile = notPEM }, writeBody, "load tls certificate"},
		{"key does not match", func(o *Options) { o.KeyFile = f.otherKeyFile }, writeBody, "load tls certificate"},
		{"expired cert", func(o *Options) { o.CertFile, o.KeyFile = f.expiredCertFile, f.expiredKeyFile }, writeBody, "expired at"},
		{"cert without key", func(o *Options) { o.KeyFile = "" }, writeBody, "the TLS certificate is set, but the TLS key is not"},
		{"key without cert", func(o *Options) { o.CertFile = "" }, writeBody, "the TLS key is set, but the TLS certificate is not"},
		{"client ca without tls", func(o *Options) { o.CertFile, o.KeyFile, o.ClientCAs = "", "", f.roots }, writeBody, "a client CA needs a TLS certificate and key"},
		{"empty username", func(o *Options) { o.Username = "" }, writeBody, "username is empty"},
		{"username with colon", func(o *Options) { o.Username = "a:b" }, writeBody, "username contains a colon"},
		{"empty password", func(o *Options) { o.Password = "" }, writeBody, "password is empty"},
		{"nil write", func(*Options) {}, nil, "write function is nil"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opt := f.options(nil)
			tt.change(&opt)
			s, err := New(opt, tt.write)
			if err == nil {
				t.Fatalf("New: got %v, want an error", s)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %q, want it to contain %q", err, tt.wantErr)
			}
			if strings.Contains(err.Error(), testPass) {
				t.Errorf("error contains the password: %q", err)
			}
		})
	}

	t.Run("good files", func(t *testing.T) {
		opt := f.options(nil)
		opt.ClientCAs = f.roots
		if _, err := New(opt, writeBody); err != nil {
			t.Fatalf("New: %v", err)
		}
	})
}

// plainOptions returns good options for a server without TLS.
func (f *fixture) plainOptions(logger *slog.Logger) Options {
	opt := f.options(logger)
	opt.CertFile, opt.KeyFile = "", ""
	return opt
}

func TestPlainHTTP(t *testing.T) {
	f := newFixture(t)
	logger, logs := newLogger()
	addr := start(t, f.plainOptions(logger), writeBody)
	url := "http://" + addr + "/metrics"
	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	c := &http.Client{Transport: tr}

	tests := []struct {
		name   string
		method string
		auth   func(*http.Request)
		status int
		body   string
	}{
		{"get", http.MethodGet, goodAuth, 200, testBody},
		{"head", http.MethodHead, goodAuth, 200, ""},
		{"no auth", http.MethodGet, nil, 401, ""},
		{"wrong password", http.MethodGet, basic(testUser, "wrong-password-4"), 401, ""},
		{"post with good auth", http.MethodPost, goodAuth, 405, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, err := do(t, c, tt.method, url, tt.auth)
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			if r.status != tt.status {
				t.Errorf("status = %d, want %d", r.status, tt.status)
			}
			if r.proto != "HTTP/1.1" {
				t.Errorf("proto = %q, want HTTP/1.1", r.proto)
			}
			if tt.status == 200 && r.body != tt.body {
				t.Errorf("body = %q, want %q", r.body, tt.body)
			}
		})
	}

	t.Run("tls client", func(t *testing.T) {
		d := tls.Dialer{Config: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: f.roots}}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		conn, err := d.DialContext(ctx, "tcp", addr)
		if err == nil {
			_ = conn.Close()
			t.Fatal("TLS handshake with a plain HTTP server: got no error")
		}
	})

	t.Run("h2c", func(t *testing.T) {
		var protocols http.Protocols
		protocols.SetUnencryptedHTTP2(true)
		tr := &http.Transport{Protocols: &protocols}
		t.Cleanup(tr.CloseIdleConnections)
		r, err := do(t, &http.Client{Transport: tr}, http.MethodGet, url, goodAuth)
		if err == nil {
			t.Fatalf("HTTP/2 without TLS: got status %d with %s, want an error", r.status, r.proto)
		}
	})

	out := logs.String()
	if !strings.Contains(out, `level=INFO msg="metrics server started" address=`+addr+` tls=false client_cert=false`) {
		t.Errorf("log has no start line with tls=false:\n%s", out)
	}
	if !strings.Contains(out, `level=WARN msg="metrics server uses plain HTTP: `) {
		t.Errorf("log has no plain HTTP warning:\n%s", out)
	}
	if strings.Contains(out, testPass) {
		t.Errorf("log contains the password:\n%s", out)
	}
}

func TestStartLogTLS(t *testing.T) {
	f := newFixture(t)
	logger, logs := newLogger()
	opt := f.options(logger)
	opt.ClientCAs = f.roots
	addr := start(t, opt, writeBody)
	// Serve logs the start line before it answers a request.
	r, err := do(t, newClient(t, f.roots, f.client), http.MethodGet, "https://"+addr+"/metrics", goodAuth)
	if err != nil || r.status != 200 {
		t.Fatalf("request: status %d, error %v", r.status, err)
	}
	out := logs.String()
	if !strings.Contains(out, `level=INFO msg="metrics server started" address=`+addr+` tls=true client_cert=true`) {
		t.Errorf("log has no start line with tls=true:\n%s", out)
	}
	if strings.Contains(out, "plain HTTP") {
		t.Errorf("log has a plain HTTP warning with TLS:\n%s", out)
	}
}

func TestListenAndServeErrors(t *testing.T) {
	f := newFixture(t)

	t.Run("empty address", func(t *testing.T) {
		opt := f.options(nil)
		opt.Address = ""
		s, err := New(opt, writeBody)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := s.ListenAndServe(t.Context()); err == nil || !strings.Contains(err.Error(), "listen address is empty") {
			t.Errorf("ListenAndServe = %v, want an empty address error", err)
		}
	})

	t.Run("port in use", func(t *testing.T) {
		ln := listen(t)
		defer ln.Close()
		opt := f.options(nil)
		opt.Address = ln.Addr().String()
		s, err := New(opt, writeBody)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if err := s.ListenAndServe(t.Context()); err == nil || !strings.Contains(err.Error(), "address already in use") {
			t.Errorf("ListenAndServe = %v, want an address in use error", err)
		}
	})
}

// blockingServer starts a server whose write function blocks until release is
// closed. started gets a value when write starts.
func blockingServer(t *testing.T, f *fixture) (s *Server, started <-chan struct{}, release chan struct{}) {
	t.Helper()
	st := make(chan struct{}, 1)
	release = make(chan struct{})
	s, err := New(f.options(nil), func(w io.Writer) error {
		st <- struct{}{}
		<-release
		return writeBody(w)
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s, st, release
}

func TestGracefulShutdown(t *testing.T) {
	f := newFixture(t)
	s, started, release := blockingServer(t, f)
	shutdown := make(chan struct{})
	s.srv.RegisterOnShutdown(func() { close(shutdown) })

	ln := listen(t)
	addr := ln.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, ln) }()

	type result struct {
		r   response
		err error
	}
	resc := make(chan result, 1)
	c := newClient(t, f.roots)
	go func() {
		r, err := do(t, c, http.MethodGet, "https://"+addr+"/metrics", goodAuth)
		resc <- result{r, err}
	}()

	<-started
	cancel()
	<-shutdown

	// The shutdown has started and the listener is closed, but Serve waits
	// for the active request.
	select {
	case err := <-done:
		t.Fatalf("Serve returned %v before the active request ended", err)
	default:
	}
	if conn, err := new(net.Dialer).DialContext(t.Context(), "tcp", addr); err == nil {
		_ = conn.Close()
		t.Error("dial after shutdown start: got no error")
	}

	close(release)
	res := <-resc
	if res.err != nil {
		t.Fatalf("active request: %v", res.err)
	}
	if res.r.status != 200 || res.r.body != testBody {
		t.Errorf("active request: status %d, body %q", res.r.status, res.r.body)
	}
	if err := <-done; err != nil {
		t.Errorf("Serve: %v", err)
	}
}

func TestShutdownTimeout(t *testing.T) {
	f := newFixture(t)
	s, started, release := blockingServer(t, f)
	defer close(release)
	s.shutdownTimeout = 10 * time.Millisecond

	ln := listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, ln) }()

	errc := make(chan error, 1)
	c := newClient(t, f.roots)
	go func() {
		_, err := do(t, c, http.MethodGet, "https://"+ln.Addr().String()+"/metrics", goodAuth)
		errc <- err
	}()

	<-started
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Serve: %v", err)
	}
	// The server closed the connection of the active request.
	if err := <-errc; err == nil {
		t.Error("active request: got no error after the forced close")
	}
}

func TestServeAfterCancel(t *testing.T) {
	f := newFixture(t)
	s, err := New(f.options(nil), writeBody)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ln := listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Serve(ctx, ln); err != nil {
		t.Errorf("Serve: %v", err)
	}
	// Serve closed the listener.
	if _, err := ln.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("Accept after Serve = %v, want net.ErrClosed", err)
	}
}

// failListener fails each Accept call with a permanent error.
type failListener struct{ net.Listener }

func (failListener) Accept() (net.Conn, error) { return nil, errors.New("accept failed") }

func TestServeAcceptError(t *testing.T) {
	f := newFixture(t)
	s, err := New(f.options(nil), writeBody)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	err = s.Serve(t.Context(), failListener{listen(t)})
	if err == nil || !strings.Contains(err.Error(), "metrics server: accept failed") {
		t.Errorf("Serve = %v, want the accept error", err)
	}
}

func TestErrorLogLevels(t *testing.T) {
	tests := []struct {
		line string
		want string
	}{
		{"http: TLS handshake error from 192.0.2.1:40000: EOF\n", "level=DEBUG"},
		{"http: Accept error: too many open files; retrying in 5ms\n", "level=WARN"},
	}
	for _, tt := range tests {
		logger, logs := newLogger()
		w := errorLog{logger}
		n, err := w.Write([]byte(tt.line))
		if err != nil || n != len(tt.line) {
			t.Errorf("Write(%q) = %d, %v", tt.line, n, err)
		}
		out := logs.String()
		if !strings.HasPrefix(out, "time=") || !strings.Contains(out, tt.want) {
			t.Errorf("Write(%q): log = %q, want %s", tt.line, out, tt.want)
		}
		if strings.Contains(out, `\n"`) {
			t.Errorf("Write(%q): log keeps the newline: %q", tt.line, out)
		}
	}
}

func TestNilLogger(t *testing.T) {
	f := newFixture(t)
	opt := f.options(nil)
	opt.Logger = nil
	s, err := New(opt, writeBody)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if s.log.Enabled(context.Background(), slog.LevelError) {
		t.Error("nil Logger: the server logs, want no logs")
	}
}

// dialTLS opens a TLS connection to the server. The test closes it at the end.
func dialTLS(t *testing.T, f *fixture, addr string) net.Conn {
	t.Helper()
	d := tls.Dialer{Config: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: f.roots}}
	conn, err := d.DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	// A safety limit, so that a wrong server cannot block the test.
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	return conn
}

// roundTrip sends a raw HTTP/1.1 request on conn, reads the response from br
// and returns its status.
func roundTrip(t *testing.T, conn net.Conn, br *bufio.Reader, request string) int {
	t.Helper()
	if _, err := io.WriteString(conn, request); err != nil {
		t.Fatalf("write request: %v", err)
	}
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode
}

var rawAuth = "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(testUser+":"+testPass)) + "\r\n"

// TestConnectionClose checks on the wire that the server closes the
// connection after a 404, 401 or 405 response, and keeps it after a 200.
func TestConnectionClose(t *testing.T) {
	f := newFixture(t)
	addr := start(t, f.options(nil), writeBody)

	tests := []struct {
		name    string
		request string
		status  int
	}{
		{"404", "GET / HTTP/1.1\r\nHost: localhost\r\n" + rawAuth + "\r\n", 404},
		{"401", "GET /metrics HTTP/1.1\r\nHost: localhost\r\n\r\n", 401},
		{"405", "POST /metrics HTTP/1.1\r\nHost: localhost\r\n" + rawAuth + "Content-Length: 0\r\n\r\n", 405},
		{"200", "GET /metrics HTTP/1.1\r\nHost: localhost\r\n" + rawAuth + "\r\n", 200},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn := dialTLS(t, f, addr)
			br := bufio.NewReader(conn)
			if got := roundTrip(t, conn, br, tt.request); got != tt.status {
				t.Fatalf("status = %d, want %d", got, tt.status)
			}
			if tt.status == 200 {
				// The connection stays open for the next request.
				if got := roundTrip(t, conn, br, tt.request); got != 200 {
					t.Errorf("second request: status = %d, want 200", got)
				}
				return
			}
			if _, err := br.ReadByte(); !errors.Is(err, io.EOF) {
				t.Errorf("read after the response = %v, want EOF", err)
			}
		})
	}
}

func TestConnectionLimit(t *testing.T) {
	f := newFixture(t)
	addr := start(t, f.options(nil), writeBody)
	get := "GET /metrics HTTP/1.1\r\nHost: localhost\r\n" + rawAuth + "\r\n"

	// Hold maxConns connections. After a request, each one is idle and stays
	// open for the idle timeout.
	conns := make([]net.Conn, maxConns)
	for i := range conns {
		conns[i] = dialTLS(t, f, addr)
		if got := roundTrip(t, conns[i], bufio.NewReader(conns[i]), get); got != 200 {
			t.Fatalf("connection %d: status = %d, want 200", i, got)
		}
	}

	// The server accepts no more connections, so the TLS handshake of the
	// next connection does not end. This check cannot fail by chance: with
	// the limit, the handshake always times out.
	d := tls.Dialer{Config: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: f.roots}}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	conn, err := d.DialContext(ctx, "tcp", addr)
	cancel()
	if err == nil {
		_ = conn.Close()
		t.Fatal("handshake over the limit: got no error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("handshake over the limit = %v, want a timeout", err)
	}

	// Closing one connection frees a slot.
	_ = conns[0].Close()
	conn = dialTLS(t, f, addr)
	if got := roundTrip(t, conn, bufio.NewReader(conn), get); got != 200 {
		t.Errorf("after close: status = %d, want 200", got)
	}
}

// fakeListener gives a new fakeConn for each Accept call until Close.
type fakeListener struct{ closed chan struct{} }

func (l *fakeListener) Accept() (net.Conn, error) {
	select {
	case <-l.closed:
		return nil, net.ErrClosed
	default:
		return fakeConn{}, nil
	}
}

func (l *fakeListener) Close() error   { close(l.closed); return nil }
func (l *fakeListener) Addr() net.Addr { return &net.TCPAddr{} }

type fakeConn struct{ net.Conn }

func (fakeConn) Close() error { return nil }

func TestLimitListener(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ln := newLimitListener(&fakeListener{closed: make(chan struct{})}, maxConns)
		conns := make([]net.Conn, maxConns)
		for i := range conns {
			c, err := ln.Accept()
			if err != nil {
				t.Fatalf("Accept %d: %v", i, err)
			}
			conns[i] = c
		}

		type result struct {
			conn net.Conn
			err  error
		}
		res := make(chan result, 1)
		accept := func() {
			go func() {
				c, err := ln.Accept()
				res <- result{c, err}
			}()
			synctest.Wait()
		}
		waiting := func(what string) {
			t.Helper()
			select {
			case r := <-res:
				t.Fatalf("%s: Accept returned (%v, %v), want it to wait", what, r.conn, r.err)
			default:
			}
		}

		// All slots are held: Accept waits.
		accept()
		waiting("all slots held")

		// Closing a connection frees its slot. A second Close frees nothing.
		_ = conns[0].Close()
		_ = conns[0].Close()
		synctest.Wait()
		select {
		case r := <-res:
			if r.err != nil {
				t.Fatalf("Accept after Close of a connection: %v", r.err)
			}
		default:
			t.Fatal("Accept still waits after Close of a connection")
		}
		accept()
		waiting("after a second Close of the same connection")

		// Close of the listener stops the waiting Accept.
		if err := ln.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		synctest.Wait()
		select {
		case r := <-res:
			if !errors.Is(r.err, net.ErrClosed) {
				t.Errorf("Accept after Close of the listener = %v, want net.ErrClosed", r.err)
			}
		default:
			t.Fatal("Accept still waits after Close of the listener")
		}
	})
}

func TestAuthWarner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logger, logs := newLogger()
		a := &authWarner{log: logger}
		const msg = `level=WARN msg="basic auth failed for metrics requests" `
		check := func(want ...string) {
			t.Helper()
			synctest.Wait()
			var got []string
			for line := range strings.Lines(logs.String()) {
				if _, warn, ok := strings.Cut(line, msg); ok {
					got = append(got, strings.TrimSpace(warn))
				}
			}
			if strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("warnings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		}
		const (
			first  = "count=1 last_remote=192.0.2.1:40001"
			second = "count=2 last_remote=192.0.2.3:40003"
			third  = "count=1 last_remote=192.0.2.4:40004"
		)

		// The first failure gives a warning at once.
		a.fail("192.0.2.1:40001")
		check(first)

		// In the interval, failures are only counted.
		time.Sleep(10 * time.Second)
		a.fail("192.0.2.2:40002")
		a.fail("192.0.2.3:40003")
		check(first)

		// At the end of the interval, one warning has the count and the
		// last remote address.
		time.Sleep(authWarnInterval - 9*time.Second)
		check(first, second)

		// A quiet interval gives no warning.
		time.Sleep(authWarnInterval)
		check(first, second)

		// After a quiet interval, the first failure gives a warning at once.
		a.fail("192.0.2.4:40004")
		check(first, second, third)
	})
}

func TestBufferGrow(t *testing.T) {
	f := newFixture(t)
	big := strings.Repeat("hypervisor_test_metric{host=\"esxi01.example.com\"} 1\n", 4096)
	var caps []int
	s, err := New(f.options(nil), func(w io.Writer) error {
		caps = append(caps, w.(*bytes.Buffer).Cap())
		_, err := io.WriteString(w, big)
		return err
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for i := range 2 {
		// Empty the buffer pool, as the GC often does between two scrapes.
		runtime.GC()
		runtime.GC()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil)
		req.SetBasicAuth(testUser, testPass)
		rec := httptest.NewRecorder()
		s.serveHTTP(rec, req)
		if rec.Code != 200 || rec.Body.String() != big {
			t.Fatalf("request %d: status %d, body length %d", i, rec.Code, rec.Body.Len())
		}
	}
	// The second scrape gets a buffer with room for the size of the first.
	if len(caps) != 2 || caps[1] < len(big) {
		t.Errorf("buffer capacities at write = %v, want the second >= %d", caps, len(big))
	}
}
