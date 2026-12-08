// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestExpandPath(t *testing.T) {
	tests := []struct {
		name, env, in, want, err string
	}{
		{"set", "/run/credentials/hve.service", "${CREDENTIALS_DIRECTORY}/push-password", "/run/credentials/hve.service/push-password", ""},
		{"trailing slash", "/run/credentials/hve.service/", "${CREDENTIALS_DIRECTORY}/push-password", "/run/credentials/hve.service/push-password", ""},
		{"no variable", "", "/etc/hypervisor-exporter/push-password", "/etc/hypervisor-exporter/push-password", ""},
		{"other variable", "/run/c", "/etc/${HOME}/push-password", "/etc/${HOME}/push-password", ""},
		{"not set", "", "${CREDENTIALS_DIRECTORY}/push-password", "",
			"path ${CREDENTIALS_DIRECTORY}/push-password uses ${CREDENTIALS_DIRECTORY}, but the variable is not set"},
		{"relative", "run/c", "${CREDENTIALS_DIRECTORY}/push-password", "",
			`path ${CREDENTIALS_DIRECTORY}/push-password uses ${CREDENTIALS_DIRECTORY}, but its value "run/c" is not an absolute path`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("CREDENTIALS_DIRECTORY", tt.env)
			got, err := ExpandPath(tt.in)
			if tt.err != "" {
				if err == nil || err.Error() != tt.err {
					t.Errorf("ExpandPath(%q) error = %v, want %q", tt.in, err, tt.err)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("ExpandPath(%q) = %q, %v; want %q", tt.in, got, err, tt.want)
			}
		})
	}
}

func TestReadSecret(t *testing.T) {
	tests := []struct {
		name, content, want string
		empty               bool
	}{
		{"one newline", "s3cret\n", "s3cret", false},
		{"no newline", "s3cret", "s3cret", false},
		{"two newlines", "s3cret\n\n", "s3cret\n", false},
		{"crlf", "s3cret\r\n", "s3cret", false},
		{"two crlf", "s3cret\r\n\r\n", "s3cret\r\n", false},
		{"spaces stay", " s3cret \n", " s3cret ", false},
		{"empty", "", "", true},
		{"only newline", "\n", "", true},
		{"only crlf", "\r\n", "", true},
	}
	dir := t.TempDir()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(dir, strings.ReplaceAll(tt.name, " ", "-"))
			if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := ReadSecret(path)
			if tt.empty {
				if err == nil || err.Error() != "secret file "+path+" is empty" {
					t.Errorf("ReadSecret = %q, %v; want the empty error", got, err)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("ReadSecret = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

func TestReadSecretCredentialsDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "push-password"), []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREDENTIALS_DIRECTORY", dir)
	got, err := ReadSecret("${CREDENTIALS_DIRECTORY}/push-password")
	if err != nil || got != "s3cret" {
		t.Errorf("ReadSecret = %q, %v; want s3cret", got, err)
	}

	_, err = ReadSecret("${CREDENTIALS_DIRECTORY}/missing")
	if err == nil || !strings.Contains(err.Error(), filepath.Join(dir, "missing")) {
		t.Errorf("ReadSecret of a missing file: %v", err)
	}

	t.Setenv("CREDENTIALS_DIRECTORY", "")
	_, err = ReadSecret("${CREDENTIALS_DIRECTORY}/push-password")
	if err == nil || !strings.Contains(err.Error(), "the variable is not set") {
		t.Errorf("ReadSecret without the variable: %v", err)
	}
}

// ReadSecret refuses a file that is not a regular file, or is larger than
// 4 KiB. The error does not show the content.
func TestReadSecretFileChecks(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	limit := filepath.Join(dir, "limit")
	if err := os.WriteFile(limit, []byte(strings.Repeat("s3cret", 4096/6)+"\nxxx"), 0o600); err != nil {
		t.Fatal(err)
	}
	large := filepath.Join(dir, "large")
	if err := os.WriteFile(large, []byte(strings.Repeat("s3cret", 4096/6)+"\nxxxx"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, path, want string
	}{
		{"directory", dir, "read secret file " + dir + ": it is not a regular file"},
		{"fifo", fifo, "read secret file " + fifo + ": it is not a regular file"},
		{"larger than 4 KiB", large, "read secret file " + large + ": it is larger than 4 KiB"},
		{"4 KiB", limit, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ReadSecret(tt.path)
			if tt.want == "" {
				if err != nil || len(got) != 4096 {
					t.Errorf("ReadSecret = %d bytes, %v; want 4096 bytes", len(got), err)
				}
				return
			}
			if err == nil || err.Error() != tt.want {
				t.Errorf("ReadSecret error = %v, want %q", err, tt.want)
			}
		})
	}
}
