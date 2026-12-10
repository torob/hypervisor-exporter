// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/torob/hypervisor-exporter/internal/esxi/esxitest"
)

// runCmd runs the command in-process and returns the exit code, stdout and
// stderr.
func runCmd(ctx context.Context, args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := run(ctx, args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestUsage(t *testing.T) {
	tests := []struct {
		args []string
		code int
	}{
		{nil, exitConfig},
		{[]string{"unknown"}, exitConfig},
		{[]string{"esxi"}, exitConfig},
		{[]string{"esxi", "start"}, exitConfig},
		{[]string{"proxmox", "run", "extra"}, exitConfig},
		{[]string{"esxi", "run", "--unknown"}, exitConfig},
		{[]string{"esxi", "run", "--log-level", "trace"}, exitConfig},
		{[]string{"esxi", "run", "--log-format", "xml"}, exitConfig},
		{[]string{"validate", "--once"}, exitConfig},
		{[]string{"version", "extra"}, exitConfig},
		{[]string{"esxi", "run", "-h"}, exitOK},
		{[]string{"--help"}, exitOK},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, "_"), func(t *testing.T) {
			code, _, _ := runCmd(t.Context(), tt.args...)
			if code != tt.code {
				t.Errorf("exit code %d, want %d", code, tt.code)
			}
		})
	}
}

func TestVersion(t *testing.T) {
	code, out, _ := runCmd(t.Context(), "version")
	if code != exitOK || !strings.HasPrefix(out, "hypervisor-exporter ") || !strings.Contains(out, "go:") {
		t.Fatalf("code %d, output %q", code, out)
	}
}

func TestValidate(t *testing.T) {
	for _, f := range []string{"../../examples/esxi.yaml", "../../examples/proxmox.yaml"} {
		code, out, errOut := runCmd(t.Context(), "validate", "--config", f)
		if code != exitOK || out != "" || errOut != "" {
			t.Errorf("%s: code %d, stdout %q, stderr %q", f, code, out, errOut)
		}
	}
	bad := writeFile(t, t.TempDir(), "bad.yaml", "esxi:\n  hosts: []\n  unknown_key: 1\n")
	code, _, errOut := runCmd(t.Context(), "validate", "--config", bad)
	if code != exitConfig {
		t.Fatalf("code %d, want %d", code, exitConfig)
	}
	lines := strings.Split(strings.TrimSpace(errOut), "\n")
	if len(lines) < 2 {
		t.Fatalf("want one line for each error, got %q", errOut)
	}
	for _, l := range lines {
		if !strings.HasPrefix(l, bad+": ") {
			t.Errorf("error line without the file name: %q", l)
		}
	}
}

func TestESXiOnce(t *testing.T) {
	sim := esxitest.New(t, esxitest.Options{VMs: 2})
	dir := t.TempDir()
	cfg := esxiConfig(t, dir, sim, "127.0.0.1:1", certFiles{})
	code, out, errOut := runCmd(t.Context(), "esxi", "run", "--once", "--config", cfg)
	if code != exitOK {
		t.Fatalf("code %d, stderr:\n%s", code, errOut)
	}
	for _, want := range []string{
		"# HELP hypervisor_vm_info ",
		"# TYPE hypervisor_host_cpu_used_seconds_total counter",
		fmt.Sprintf("hypervisor_collector_success{host=%q,collector=\"esxi\"} 1", sim.Host),
		fmt.Sprintf("hypervisor_esxi_login_backoff{host=%q} 0", sim.Host),
		"hypervisor_exporter_build_info{",
		"hypervisor_vm_info{",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output has no %q", want)
		}
	}
	if strings.Contains(out+errOut, esxitest.DefaultPassword) {
		t.Error("the password is in the output")
	}
}

func TestESXiOnceReadFails(t *testing.T) {
	sim := esxitest.New(t, esxitest.Options{VMs: 1})
	dir := t.TempDir()
	cfg := esxiConfig(t, dir, sim, "127.0.0.1:1", certFiles{})
	// A wrong password: the login fails.
	writeFile(t, dir, "esxi-password", "wrong\n")
	code, out, _ := runCmd(t.Context(), "esxi", "run", "--once", "--config", cfg)
	if code != exitReadFailed {
		t.Fatalf("code %d, want %d", code, exitReadFailed)
	}
	if !strings.Contains(out, fmt.Sprintf("hypervisor_collector_success{host=%q,collector=\"esxi\"} 0", sim.Host)) {
		t.Errorf("no failed collector series in:\n%s", out)
	}
}

func TestESXiService(t *testing.T) {
	t.Run("https", func(t *testing.T) { testESXiService(t, true) })
	t.Run("plain http", func(t *testing.T) { testESXiService(t, false) })
}

// testESXiService runs esxi run and scrapes /metrics. With useTLS false, the
// configuration has no TLS files and the server uses plain HTTP.
func testESXiService(t *testing.T, useTLS bool) {
	sim := esxitest.New(t, esxitest.Options{VMs: 2})
	dir := t.TempDir()
	certs := certFiles{plain: true}
	if useTLS {
		certs = newCertFiles(t, dir)
	}
	addr := freeAddr(t)
	cfg := esxiConfig(t, dir, sim, addr, certs)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan int, 1)
	var stderr syncBuffer
	go func() { done <- run(ctx, []string{"esxi", "run", "--config", cfg}, io.Discard, &stderr) }()

	tr := &http.Transport{}
	url := "http://" + addr + "/metrics"
	if useTLS {
		tr.TLSClientConfig = &tls.Config{RootCAs: certs.pool, MinVersion: tls.VersionTLS13}
		url = "https://" + addr + "/metrics"
	}
	t.Cleanup(tr.CloseIdleConnections)
	client := &http.Client{Transport: tr}
	want := fmt.Sprintf("hypervisor_collector_success{host=%q,collector=\"esxi\"} 1", sim.Host)
	deadline := time.Now().Add(20 * time.Second)
	for {
		body, status := scrape(t, client, url, "vmagent", "listen-password")
		if status == http.StatusOK && strings.Contains(body, want) {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("no good scrape: status %d, stderr:\n%s", status, stderr.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	if _, status := scrape(t, client, url, "vmagent", "wrong"); status != http.StatusUnauthorized {
		t.Errorf("wrong password: status %d, want 401", status)
	}
	if got, wantTLS := stderr.String(), fmt.Sprintf("tls=%t", useTLS); !strings.Contains(got, wantTLS) {
		t.Errorf("log has no %s:\n%s", wantTLS, got)
	}

	cancel()
	select {
	case code := <-done:
		if code != exitOK {
			t.Fatalf("exit code %d, stderr:\n%s", code, stderr.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatal("esxi run did not stop after the context ended")
	}
}

func TestProxmoxPush(t *testing.T) {
	bodies := make(chan string, 8)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "pve01" || pass != "push-password" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		b, _ := io.ReadAll(zr)
		select {
		case bodies <- string(b):
		default:
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)

	cfg := proxmoxPushConfig(t, srv)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan int, 1)
	var stderr syncBuffer
	go func() { done <- run(ctx, []string{"proxmox", "run", "--config", cfg}, io.Discard, &stderr) }()

	// The host reader reads the real root of this machine. It fails if
	// this is not a Proxmox host, but the push still sends the
	// exporter series.
	select {
	case body := <-bodies:
		for _, want := range []string{
			"hypervisor_exporter_build_info{",
			`hypervisor_collector_success{host="pve01",collector="host"} `,
			`hypervisor_push_failures_total{host="pve01"} 0 `,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("push body has no %q:\n%s", want, body)
			}
		}
		if strings.Contains(body, "# HELP") {
			t.Error("push body has HELP lines")
		}
	case <-time.After(20 * time.Second):
		cancel()
		t.Fatalf("no push, stderr:\n%s", stderr.String())
	}
	cancel()
	select {
	case code := <-done:
		if code != exitOK {
			t.Fatalf("exit code %d, stderr:\n%s", code, stderr.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatal("proxmox run did not stop after the context ended")
	}
}

// TestProxmoxFlushOnStop checks the SIGTERM path: the push of the first
// host read fails, the context ends, and the command sends the kept data one
// more time before it stops.
func TestProxmoxFlushOnStop(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	bodies := make(chan string, 8)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		b, _ := io.ReadAll(zr)
		select {
		case bodies <- string(b):
		default:
		}
		if fail.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	cfg := proxmoxPushConfig(t, srv)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan int, 1)
	var stderr syncBuffer
	go func() { done <- run(ctx, []string{"proxmox", "run", "--config", cfg}, io.Discard, &stderr) }()

	select {
	case <-bodies: // The first push; the server refuses it.
	case <-time.After(20 * time.Second):
		cancel()
		t.Fatalf("no push, stderr:\n%s", stderr.String())
	}
	fail.Store(false)
	cancel()
	select {
	case body := <-bodies:
		if !strings.Contains(body, "hypervisor_exporter_build_info{") {
			t.Errorf("the flush has no kept data:\n%s", body)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("no flush after the context ended, stderr:\n%s", stderr.String())
	}
	select {
	case code := <-done:
		if code != exitOK {
			t.Fatalf("exit code %d, stderr:\n%s", code, stderr.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatal("proxmox run did not stop after the context ended")
	}
}

// proxmoxPushConfig writes a proxmox run configuration that pushes to srv.
func proxmoxPushConfig(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	dir := t.TempDir()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	writeFile(t, dir, "push-ca.pem", string(ca))
	writeFile(t, dir, "push-password", "push-password\n")
	return writeFile(t, dir, "config.yaml", fmt.Sprintf(`proxmox:
  node: pve01
  interval: 10s
  push:
    url: %s/api/v1/import/prometheus
    password_file: %s
    ca_file: %s
`, srv.URL, filepath.Join(dir, "push-password"), filepath.Join(dir, "push-ca.pem")))
}

// esxiConfig writes the files of an esxi run configuration and returns the
// path of the configuration file.
func esxiConfig(t *testing.T, dir string, sim *esxitest.Server, addr string, c certFiles) string {
	t.Helper()
	writeFile(t, dir, "esxi-password", esxitest.DefaultPassword+"\n")
	writeFile(t, dir, "esxi-ca.pem", string(sim.CAPEM()))
	writeFile(t, dir, "listen-password", "listen-password\n")
	tlsKeys := ""
	if !c.plain {
		cert, key := c.cert, c.key
		if cert == "" {
			cert, key = filepath.Join(dir, "missing-cert.pem"), filepath.Join(dir, "missing-key.pem")
		}
		tlsKeys = fmt.Sprintf("    tls_cert_file: %s\n    tls_key_file: %s\n", cert, key)
	}
	return writeFile(t, dir, "config.yaml", fmt.Sprintf(`esxi:
  listen:
    address: %q
%s    username: vmagent
    password_file: %s
  hosts: [%q]
  username: %s
  password_file: %s
  ca_file: %s
  interval: 20s
  timeout: 10s
`, addr, tlsKeys, filepath.Join(dir, "listen-password"), sim.Host, esxitest.DefaultUsername,
		filepath.Join(dir, "esxi-password"), filepath.Join(dir, "esxi-ca.pem")))
}

// certFiles are the TLS files of /metrics. The zero value names files that do
// not exist. plain: the configuration has no TLS files.
type certFiles struct {
	cert, key string
	pool      *x509.CertPool
	plain     bool
}

// newCertFiles writes a self-signed server certificate for 127.0.0.1.
func newCertFiles(t *testing.T, dir string) certFiles {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "hypervisor-exporter test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return certFiles{
		cert: writeFile(t, dir, "tls-cert.pem", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))),
		key:  writeFile(t, dir, "tls-key.pem", string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))),
		pool: pool,
	}
}

func scrape(t *testing.T, c *http.Client, url, user, pass string) (string, int) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.SetBasicAuth(user, pass)
	resp, err := c.Do(req)
	if err != nil {
		return "", 0
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b), resp.StatusCode
}

// freeAddr returns a loopback address with a port that is free now.
func freeAddr(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func writeFile(t *testing.T, dir, name, data string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// syncBuffer is a bytes.Buffer that is safe for concurrent use.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
