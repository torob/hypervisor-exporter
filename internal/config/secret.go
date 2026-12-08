// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// credPrefix is the only variable that a *_file path can use. systemd sets
// CREDENTIALS_DIRECTORY for a service with LoadCredential.
const credPrefix = "${CREDENTIALS_DIRECTORY}/"

// ExpandPath expands ${CREDENTIALS_DIRECTORY} at the start of path. It
// expands no other variable. It is an error if path uses the variable and
// the variable is not set.
func ExpandPath(path string) (string, error) {
	rest, ok := strings.CutPrefix(path, credPrefix)
	if !ok {
		return path, nil
	}
	dir := os.Getenv("CREDENTIALS_DIRECTORY")
	if dir == "" {
		return "", fmt.Errorf("path %s uses ${CREDENTIALS_DIRECTORY}, but the variable is not set", path)
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("path %s uses ${CREDENTIALS_DIRECTORY}, but its value %q is not an absolute path", path, dir)
	}
	return strings.TrimSuffix(dir, "/") + "/" + rest, nil
}

// ReadSecret reads a password file. It expands the path with ExpandPath and
// removes one newline ("\n" or "\r\n") at the end. The file must be a
// regular file of at most 4 KiB. An empty result is an error. The error text
// never contains the secret.
func ReadSecret(path string) (string, error) {
	p, err := ExpandPath(path)
	if err != nil {
		return "", err
	}
	data, err := readFile(p, maxSecretSize)
	if err != nil {
		return "", fmt.Errorf("read secret file %s: %w", p, err)
	}
	s := string(data)
	if t, ok := strings.CutSuffix(s, "\r\n"); ok {
		s = t
	} else {
		s = strings.TrimSuffix(s, "\n")
	}
	if s == "" {
		return "", fmt.Errorf("secret file %s is empty", p)
	}
	return s, nil
}
