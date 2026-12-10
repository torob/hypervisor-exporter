// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

// Package server serves the /metrics endpoint of "esxi run": HTTP/1.1 only,
// with basic auth. TLS is optional. With TLS, the server uses TLS 1.3 only and
// can require a client certificate. Without TLS, it serves plain HTTP.
package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	metricsPath = "/metrics"
	contentType = "text/plain; version=0.0.4; charset=utf-8"
	authHeader  = `Basic realm="hypervisor-exporter"`

	readHeaderTimeout = 5 * time.Second
	readTimeout       = 10 * time.Second
	writeTimeout      = 30 * time.Second
	idleTimeout       = 2 * time.Minute
	maxHeaderBytes    = 8 << 10
	shutdownTimeout   = 5 * time.Second

	// maxConns is the maximum number of open connections. More connections
	// wait in the listen queue of the kernel.
	maxConns = 64
	// authWarnInterval is the shortest time between two warnings about
	// failed basic auth.
	authWarnInterval = time.Minute
)

// Options configures a Server.
type Options struct {
	// Address is the TCP address for ListenAndServe, for example ":9272".
	Address string
	// CertFile is a PEM file with the server certificate, then the
	// intermediate CA certificates. KeyFile is a PEM file with its private key.
	// Set both for TLS. If both are empty, the server uses plain HTTP.
	CertFile, KeyFile string
	// ClientCAs are the CAs of the client certificates. If it is not nil,
	// each client must send a certificate that one of these CAs signed. If it
	// is nil, the server asks for no client certificate. It needs CertFile
	// and KeyFile.
	ClientCAs *x509.CertPool
	// Username and Password are the basic auth credentials. Both are required.
	Username, Password string
	// Logger gets the logs of the server. Nil: no logs.
	Logger *slog.Logger
}

// Server serves /metrics. Make one with New.
type Server struct {
	addr       string
	log        *slog.Logger
	write      func(io.Writer) error
	tlsConfig  *tls.Config // nil: plain HTTP
	user       [sha256.Size]byte
	pass       [sha256.Size]byte
	srv        *http.Server
	bufs       sync.Pool
	lastSize   atomic.Int64 // size of the last good response
	authWarner authWarner

	// shutdownTimeout is the time limit of a graceful shutdown. Tests change it.
	shutdownTimeout time.Duration
}

// New loads and checks the TLS certificate and the key, if they are set, and
// returns a Server. An error means that a file is missing or not correct, that
// only one of the two TLS files is set, that ClientCAs is set without TLS, or
// that a credential is empty. New opens no port.
//
// write writes the metrics in the Prometheus text format. The server calls
// it for each GET or HEAD request that passes all checks, possibly from many
// goroutines at the same time. If write returns an error, the response is
// 500 and nothing that write wrote is sent.
func New(opt Options, write func(w io.Writer) error) (*Server, error) {
	if write == nil {
		return nil, errors.New("metrics server: write function is nil")
	}
	if opt.Username == "" {
		return nil, errors.New("metrics server: basic auth username is empty")
	}
	if strings.Contains(opt.Username, ":") {
		return nil, errors.New("metrics server: basic auth username contains a colon")
	}
	if opt.Password == "" {
		return nil, errors.New("metrics server: basic auth password is empty")
	}
	cfg, err := newTLSConfig(opt)
	if err != nil {
		return nil, err
	}
	logger := opt.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	s := &Server{
		addr:            opt.Address,
		log:             logger,
		write:           write,
		tlsConfig:       cfg,
		user:            sha256.Sum256([]byte(opt.Username)),
		pass:            sha256.Sum256([]byte(opt.Password)),
		authWarner:      authWarner{log: logger},
		shutdownTimeout: shutdownTimeout,
	}
	s.bufs.New = func() any { return new(bytes.Buffer) }

	// Only HTTP/1.1. Without TLS, this also turns off HTTP/2 over plain TCP
	// (h2c).
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	s.srv = &http.Server{
		Handler:                      http.HandlerFunc(s.serveHTTP),
		ReadHeaderTimeout:            readHeaderTimeout,
		ReadTimeout:                  readTimeout,
		WriteTimeout:                 writeTimeout,
		IdleTimeout:                  idleTimeout,
		MaxHeaderBytes:               maxHeaderBytes,
		ErrorLog:                     log.New(errorLog{logger}, "", 0),
		DisableGeneralOptionsHandler: true,
		Protocols:                    &protocols,
	}
	return s, nil
}

// newTLSConfig returns the TLS configuration of opt, or nil for plain HTTP.
func newTLSConfig(opt Options) (*tls.Config, error) {
	switch {
	case opt.CertFile == "" && opt.KeyFile == "":
		if opt.ClientCAs != nil {
			return nil, errors.New("metrics server: a client CA needs a TLS certificate and key")
		}
		return nil, nil
	case opt.CertFile == "":
		return nil, errors.New("metrics server: the TLS key is set, but the TLS certificate is not")
	case opt.KeyFile == "":
		return nil, errors.New("metrics server: the TLS certificate is set, but the TLS key is not")
	}
	cert, err := loadCertificate(opt.CertFile, opt.KeyFile, time.Now())
	if err != nil {
		return nil, err
	}
	cfg := &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		// Only HTTP/1.1. A client that offers only "h2" fails the handshake.
		NextProtos: []string{"http/1.1"},
	}
	if opt.ClientCAs != nil {
		cfg.ClientCAs = opt.ClientCAs
		cfg.ClientAuth = tls.RequireAndVerifyClientCert
	}
	return cfg, nil
}

// ListenAndServe listens on Options.Address and then calls Serve.
func (s *Server) ListenAndServe(ctx context.Context) error {
	if s.addr == "" {
		return errors.New("metrics server: listen address is empty")
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", s.addr)
	if err != nil {
		return fmt.Errorf("metrics server: %w", err)
	}
	return s.Serve(ctx, ln)
}

// Serve accepts TCP connections on ln and serves /metrics on them, with TLS if
// it is configured, until ctx ends. At most 64 connections are open at the
// same time; more connections wait until one closes. When ctx ends, Serve
// stops: it closes ln, waits up to 5 s for the active requests, and closes
// the connections that remain. Serve closes ln in all cases. It returns nil
// after ctx ends, or an error if the server stopped for another reason. Call
// ListenAndServe or Serve only one time.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	useTLS := s.tlsConfig != nil
	s.log.Info("metrics server started", "address", ln.Addr().String(), "tls", useTLS,
		"client_cert", useTLS && s.tlsConfig.ClientAuth == tls.RequireAndVerifyClientCert)
	var l net.Listener = newLimitListener(ln, maxConns)
	if useTLS {
		l = tls.NewListener(l, s.tlsConfig)
	} else {
		s.log.Warn("metrics server uses plain HTTP: the basic auth password and the metrics are not encrypted")
	}
	errc := make(chan error, 1)
	go func() { errc <- s.srv.Serve(l) }()

	select {
	case err := <-errc:
		_ = s.srv.Close()
		return fmt.Errorf("metrics server: %w", err)
	case <-ctx.Done():
	}

	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.shutdownTimeout)
	defer cancel()
	if err := s.srv.Shutdown(sctx); err != nil {
		s.log.Warn("metrics server did not stop in time, closing connections",
			"limit", s.shutdownTimeout, "error", err)
		_ = s.srv.Close()
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		s.log.Warn("metrics server stopped with an error", "error", err)
	}
	s.log.Info("metrics server stopped")
	return nil
}

// serveHTTP checks the request in this order: path (404), basic auth (401),
// method (405). Then it sends the metrics. After a 404, 401 or 405 response
// the connection closes, so a client that fails a check keeps no idle
// connection.
func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != metricsPath {
		w.Header().Set("Connection", "close")
		http.NotFound(w, r)
		return
	}
	if !s.authorized(r) {
		s.log.Debug("metrics request with missing or wrong basic auth", "remote", r.RemoteAddr)
		s.authWarner.fail(r.RemoteAddr)
		w.Header().Set("Connection", "close")
		w.Header().Set("WWW-Authenticate", authHeader)
		http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Connection", "close")
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}

	buf := s.bufs.Get().(*bytes.Buffer)
	buf.Reset()
	defer s.bufs.Put(buf)
	// The GC often empties the pool between two scrapes. Grow the buffer to
	// the last size, plus 1/8 for small changes, so that write does not grow
	// it step by step.
	n := int(s.lastSize.Load())
	buf.Grow(n + n/8)
	if err := s.write(buf); err != nil {
		s.log.Error("write metrics failed", "error", err)
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	s.lastSize.Store(int64(buf.Len()))
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("Content-Length", strconv.Itoa(buf.Len()))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	if _, err := w.Write(buf.Bytes()); err != nil {
		s.log.Debug("send metrics failed", "remote", r.RemoteAddr, "error", err)
	}
}

// authorized reports whether the request has the correct basic auth user and
// password. It compares SHA-256 digests in constant time, so the time does
// not depend on the length or the content of the values. It always checks
// both values.
func (s *Server) authorized(r *http.Request) bool {
	user, pass, ok := r.BasicAuth()
	u := sha256.Sum256([]byte(user))
	p := sha256.Sum256([]byte(pass))
	match := subtle.ConstantTimeCompare(u[:], s.user[:]) & subtle.ConstantTimeCompare(p[:], s.pass[:])
	return ok && match == 1
}

// loadCertificate loads the server certificate chain and its key, and checks
// that the certificate is not expired at now.
func loadCertificate(certFile, keyFile string, now time.Time) (tls.Certificate, error) {
	certPEM, err := os.ReadFile(certFile)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("read tls certificate: %w", err)
	}
	keyPEM, err := os.ReadFile(keyFile)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("read tls key: %w", err)
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("load tls certificate %s and key %s: %w", certFile, keyFile, err)
	}
	leaf := cert.Leaf
	if leaf == nil {
		if leaf, err = x509.ParseCertificate(cert.Certificate[0]); err != nil {
			return tls.Certificate{}, fmt.Errorf("parse tls certificate %s: %w", certFile, err)
		}
	}
	if now.After(leaf.NotAfter) {
		return tls.Certificate{}, fmt.Errorf("tls certificate %s expired at %s",
			certFile, leaf.NotAfter.UTC().Format(time.RFC3339))
	}
	return cert, nil
}

// authWarner logs a warning about failed basic auth at most once per
// authWarnInterval. The first failure after a quiet interval is logged at
// once. Later failures are counted, and a timer logs the count at the end of
// the interval. A warning has the count and the last remote address, never a
// user name or a password.
type authWarner struct {
	log    *slog.Logger
	mu     sync.Mutex
	count  int         // failed requests since the last warning
	remote string      // remote address of the last failed request
	timer  *time.Timer // nil: no warning in the last interval
}

// fail records a failed request from the remote address.
func (a *authWarner) fail(remote string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.count++
	a.remote = remote
	if a.timer == nil {
		a.warnLocked()
		a.timer = time.AfterFunc(authWarnInterval, a.tick)
	}
}

// tick runs at the end of an interval. It logs the failures of the interval
// and starts a new interval, or it stops if there were no failures.
func (a *authWarner) tick() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.count == 0 {
		a.timer = nil
		return
	}
	a.warnLocked()
	a.timer.Reset(authWarnInterval)
}

func (a *authWarner) warnLocked() {
	a.log.Warn("basic auth failed for metrics requests", "count", a.count, "last_remote", a.remote)
	a.count = 0
}

// limitListener accepts at most cap(sem) connections at the same time. A
// connection holds its slot from Accept until Close. It is like
// golang.org/x/net/netutil.LimitListener.
type limitListener struct {
	net.Listener
	sem       chan struct{}
	done      chan struct{} // closed by Close
	closeOnce sync.Once
}

func newLimitListener(ln net.Listener, n int) *limitListener {
	return &limitListener{Listener: ln, sem: make(chan struct{}, n), done: make(chan struct{})}
}

// Accept waits for a free slot, then accepts a connection.
func (l *limitListener) Accept() (net.Conn, error) {
	select {
	case l.sem <- struct{}{}:
	case <-l.done:
		return nil, net.ErrClosed
	}
	c, err := l.Listener.Accept()
	if err != nil {
		<-l.sem
		return nil, err
	}
	return &limitConn{Conn: c, sem: l.sem}, nil
}

// Close closes the listener and stops the Accept calls that wait for a slot.
func (l *limitListener) Close() error {
	err := l.Listener.Close()
	l.closeOnce.Do(func() { close(l.done) })
	return err
}

// limitConn frees its slot of a limitListener on the first Close.
type limitConn struct {
	net.Conn
	sem       chan struct{}
	closeOnce sync.Once
}

func (c *limitConn) Close() error {
	err := c.Conn.Close()
	c.closeOnce.Do(func() { <-c.sem })
	return err
}

// errorLog sends the log lines of http.Server to slog. TLS handshake errors
// go to the debug level, because scanners and port checks cause many of them.
// The other lines go to the warn level.
type errorLog struct{ log *slog.Logger }

func (e errorLog) Write(p []byte) (int, error) {
	level := slog.LevelWarn
	if bytes.Contains(p, []byte("TLS handshake error")) {
		level = slog.LevelDebug
	}
	ctx := context.Background()
	if e.log.Enabled(ctx, level) {
		e.log.Log(ctx, level, "metrics server", "detail", strings.TrimSpace(string(p)))
	}
	return len(p), nil
}
