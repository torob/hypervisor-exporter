// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strconv"
	"syscall"
)

// The size limits of the files that this package reads.
const (
	maxConfigSize = 1 << 20 // 1 MiB
	maxSecretSize = 4 << 10 // 4 KiB
	maxCASize     = 1 << 20 // 1 MiB
)

// readFile reads the regular file at path. A file that is not a regular
// file, or is larger than limit bytes, is an error. The error text does not
// contain the path or the file content.
//
// O_NONBLOCK makes the open of a FIFO return at once. It has no effect on
// the reads of a regular file.
func readFile(path string, limit int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, withoutPath(err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, withoutPath(err)
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("it is not a regular file")
	}
	tooLarge := fmt.Errorf("it is larger than %s", formatSize(limit))
	if st.Size() > limit {
		return nil, tooLarge
	}
	// Read at most limit+1 bytes: the file can grow after the Stat.
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, withoutPath(err)
	}
	if int64(len(data)) > limit {
		return nil, tooLarge
	}
	return data, nil
}

// withoutPath returns the cause of a *fs.PathError, for example
// syscall.ENOENT. errors.Is(err, fs.ErrNotExist) stays true.
func withoutPath(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

// formatSize writes a size limit, for example 4 KiB.
func formatSize(n int64) string {
	switch {
	case n >= 1<<20 && n%(1<<20) == 0:
		return strconv.FormatInt(n>>20, 10) + " MiB"
	case n >= 1<<10 && n%(1<<10) == 0:
		return strconv.FormatInt(n>>10, 10) + " KiB"
	}
	return strconv.FormatInt(n, 10) + " bytes"
}

// ReadCAFile reads a PEM file with CA certificates, for esxi.ca_file,
// proxmox.push.ca_file and esxi.listen.client_ca_file. It expands the path
// with ExpandPath. The file must be a regular file of at most 1 MiB. Each PEM
// block of type CERTIFICATE must parse; blocks of other types are skipped.
// The file must have at least one certificate.
func ReadCAFile(path string) (*x509.CertPool, error) {
	p, err := ExpandPath(path)
	if err != nil {
		return nil, err
	}
	data, err := readFile(p, maxCASize)
	if err != nil {
		return nil, fmt.Errorf("read CA file %s: %w", p, err)
	}
	pool := x509.NewCertPool()
	n := 0
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse certificate %d in CA file %s: %w", n+1, p, err)
		}
		pool.AddCert(c)
		n++
	}
	if n == 0 {
		return nil, fmt.Errorf("CA file %s has no PEM certificate", p)
	}
	return pool, nil
}
