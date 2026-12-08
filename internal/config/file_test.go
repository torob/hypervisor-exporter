// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestReadFileLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	if data, err := readFile(path, 10); err != nil || string(data) != "0123456789" {
		t.Errorf("readFile(limit 10) = %q, %v", data, err)
	}
	if _, err := readFile(path, 9); err == nil || err.Error() != "it is larger than 9 bytes" {
		t.Errorf("readFile(limit 9) error = %v", err)
	}
}

// A file in /proc has the size 0 in Stat, but has content. The read limit
// still applies.
func TestReadFileLimitWithoutSize(t *testing.T) {
	const path = "/proc/self/status"
	if _, err := os.Stat(path); err != nil {
		t.Skip(err)
	}
	if _, err := readFile(path, 16); err == nil || err.Error() != "it is larger than 16 bytes" {
		t.Errorf("readFile(%s, 16) error = %v", path, err)
	}
}

func TestFormatSize(t *testing.T) {
	tests := []struct {
		n    int64
		want string
	}{
		{1 << 20, "1 MiB"},
		{4 << 10, "4 KiB"},
		{1536, "1536 bytes"},
		{0, "0 bytes"},
	}
	for _, tt := range tests {
		if got := formatSize(tt.n); got != tt.want {
			t.Errorf("formatSize(%d) = %q, want %q", tt.n, got, tt.want)
		}
	}
}

// newCertPEM returns a self-signed CA certificate in PEM form.
func newCertPEM(t *testing.T, name string) (*x509.Certificate, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Unix(0, 0),
		NotAfter:              time.Unix(0, 0).Add(100 * 365 * 24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestReadCAFile(t *testing.T) {
	cert1, pem1 := newCertPEM(t, "ca1.example.com")
	cert2, pem2 := newCertPEM(t, "ca2.example.com")
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("not a key")})
	badPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("not a certificate")})
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, []byte("# comment\n")) }

	dir := t.TempDir()
	write := func(name string, data []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	fifo := filepath.Join(dir, "fifo.pem")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	large := write("large.pem", append(pem1, strings.Repeat("#", 1<<20)...))

	tests := []struct {
		name  string
		path  string
		certs []*x509.Certificate // The certificates of a good file.
		err   string
	}{
		{"one certificate", write("one.pem", pem1), []*x509.Certificate{cert1}, ""},
		{"two certificates and a key", write("two.pem", join(pem1, keyPEM, pem2)), []*x509.Certificate{cert1, cert2}, ""},
		{"not PEM", write("text.pem", []byte("not PEM\n")), nil, "CA file " + dir + "/text.pem has no PEM certificate"},
		{"empty", write("empty.pem", nil), nil, "CA file " + dir + "/empty.pem has no PEM certificate"},
		{"key only", write("key.pem", keyPEM), nil, "CA file " + dir + "/key.pem has no PEM certificate"},
		{"bad certificate", write("bad.pem", badPEM), nil, "parse certificate 1 in CA file " + dir + "/bad.pem: x509: malformed certificate"},
		{"bad second certificate", write("bad2.pem", join(pem1, badPEM)), nil, "parse certificate 2 in CA file " + dir + "/bad2.pem: x509: malformed certificate"},
		{"directory", dir, nil, "read CA file " + dir + ": it is not a regular file"},
		{"fifo", fifo, nil, "read CA file " + fifo + ": it is not a regular file"},
		{"larger than 1 MiB", large, nil, "read CA file " + large + ": it is larger than 1 MiB"},
		{"missing", dir + "/missing.pem", nil, "read CA file " + dir + "/missing.pem: no such file or directory"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pool, err := ReadCAFile(tt.path)
			if tt.err != "" {
				if err == nil || err.Error() != tt.err {
					t.Errorf("ReadCAFile error = %v, want %q", err, tt.err)
				}
				if pool != nil {
					t.Error("ReadCAFile returned a pool with the error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := x509.NewCertPool()
			for _, c := range tt.certs {
				want.AddCert(c)
			}
			if !pool.Equal(want) {
				t.Error("the pool does not have the certificates of the file")
			}
		})
	}
}

func TestReadCAFileCredentialsDirectory(t *testing.T) {
	dir := t.TempDir()
	_, data := newCertPEM(t, "ca.example.com")
	if err := os.WriteFile(filepath.Join(dir, "ca.pem"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREDENTIALS_DIRECTORY", dir)
	if _, err := ReadCAFile("${CREDENTIALS_DIRECTORY}/ca.pem"); err != nil {
		t.Errorf("ReadCAFile: %v", err)
	}
	_, err := ReadCAFile("${CREDENTIALS_DIRECTORY}/missing.pem")
	if !errors.Is(err, fs.ErrNotExist) || !strings.Contains(err.Error(), filepath.Join(dir, "missing.pem")) {
		t.Errorf("ReadCAFile of a missing file: %v", err)
	}

	t.Setenv("CREDENTIALS_DIRECTORY", "")
	if _, err := ReadCAFile("${CREDENTIALS_DIRECTORY}/ca.pem"); err == nil || !strings.Contains(err.Error(), "the variable is not set") {
		t.Errorf("ReadCAFile without the variable: %v", err)
	}
}
