// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package pve

import (
	"io"
	"os"
	"syscall"
)

// files reads files and directories into buffers that it reuses. The data
// that it returns is valid only until the next call.
type files struct {
	buf  []byte // file data
	dbuf []byte // directory entries
}

const (
	fileBufSize = 64 << 10
	dirBufSize  = 16 << 10
)

// fdReader reads from a file descriptor with one read(2) for each call.
type fdReader int

func (fd fdReader) Read(p []byte) (int, error) {
	for {
		n, err := syscall.Read(int(fd), p)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return 0, err
		}
		if n == 0 && len(p) > 0 {
			return 0, io.EOF
		}
		return n, nil
	}
}

// read returns the data of the file at path. If whole is true, it reads to
// EOF: a short read is not the end (long /proc files). If whole is false, one
// read is enough (single-record files: sysfs, cgroup, comm, schedstat,
// /proc/<pid>/stat), unless that read fills the buffer.
func (f *files) read(path string, whole bool) ([]byte, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	data, err := f.fill(fdReader(fd), whole)
	_ = syscall.Close(fd)
	if err != nil {
		return nil, &os.PathError{Op: "read", Path: path, Err: err}
	}
	return data, nil
}

// fill reads r into the buffer; see read for whole.
func (f *files) fill(r io.Reader, whole bool) ([]byte, error) {
	if f.buf == nil {
		f.buf = make([]byte, fileBufSize)
	}
	n := 0
	for {
		if n == len(f.buf) {
			f.buf = append(f.buf, make([]byte, len(f.buf))...)
		}
		m, err := r.Read(f.buf[n:])
		n += m
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if !whole && m > 0 && n < len(f.buf) {
			break
		}
	}
	return f.buf[:n], nil
}

// dirNames appends the names of the entries of the directory at path to
// names[:0], without "." and "..". The order is not sorted.
func (f *files) dirNames(path string, names []string) ([]string, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return names[:0], &os.PathError{Op: "open", Path: path, Err: err}
	}
	defer func() { _ = syscall.Close(fd) }()
	if f.dbuf == nil {
		f.dbuf = make([]byte, dirBufSize)
	}
	names = names[:0]
	for {
		n, err := syscall.ReadDirent(fd, f.dbuf)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return names, &os.PathError{Op: "readdirent", Path: path, Err: err}
		}
		if n <= 0 {
			return names, nil
		}
		_, _, names = syscall.ParseDirent(f.dbuf[:n], -1, names)
	}
}

// exists tells if path exists. It does not follow a symlink in the last
// path element.
func exists(path string) bool {
	var st syscall.Stat_t
	return syscall.Lstat(path, &st) == nil
}
