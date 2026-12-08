// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package pve

import (
	"bytes"
	"math"
)

// nextLine returns the first line of b without the newline, and the rest.
func nextLine(b []byte) (line, rest []byte) {
	if i := bytes.IndexByte(b, '\n'); i >= 0 {
		return b[:i], b[i+1:]
	}
	return b, nil
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' }

// nextField returns the first field of b (fields are separated by spaces or
// tabs), and the rest after the field.
func nextField(b []byte) (field, rest []byte) {
	i := 0
	for i < len(b) && isSpace(b[i]) {
		i++
	}
	j := i
	for j < len(b) && !isSpace(b[j]) {
		j++
	}
	return b[i:j], b[j:]
}

// skipFields returns b after its first n fields.
func skipFields(b []byte, n int) []byte {
	for range n {
		_, b = nextField(b)
	}
	return b
}

// trim removes spaces, tabs, newlines and NUL bytes at both ends.
func trim(b []byte) []byte {
	return bytes.Trim(b, " \t\r\n\x00")
}

// parseUint parses a decimal number without a sign.
func parseUint(b []byte) (uint64, bool) {
	if len(b) == 0 {
		return 0, false
	}
	var v uint64
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, false
		}
		d := uint64(c - '0')
		if v > (math.MaxUint64-d)/10 {
			return 0, false
		}
		v = v*10 + d
	}
	return v, true
}

// parseInt parses a decimal number with an optional "-".
func parseInt(b []byte) (int64, bool) {
	neg := len(b) > 0 && b[0] == '-'
	if neg {
		b = b[1:]
	}
	v, ok := parseUint(b)
	if !ok || v > math.MaxInt64 {
		return 0, false
	}
	if neg {
		return -int64(v), true
	}
	return int64(v), true
}

// parseHex parses a hexadecimal number with an optional "0x" prefix, for
// example the ioerr_cnt file of a SCSI device.
func parseHex(b []byte) (uint64, bool) {
	if len(b) > 2 && b[0] == '0' && (b[1] == 'x' || b[1] == 'X') {
		b = b[2:]
	}
	if len(b) == 0 || len(b) > 16 {
		return 0, false
	}
	var v uint64
	for _, c := range b {
		var d byte
		switch {
		case c >= '0' && c <= '9':
			d = c - '0'
		case c >= 'a' && c <= 'f':
			d = c - 'a' + 10
		case c >= 'A' && c <= 'F':
			d = c - 'A' + 10
		default:
			return 0, false
		}
		v = v<<4 | uint64(d)
	}
	return v, true
}

// parseUints parses the fields of b as decimal numbers into out, and returns
// the number of fields that it parsed. It stops at the first field that is
// not a number.
func parseUints(b []byte, out []uint64) int {
	for i := range out {
		var f []byte
		f, b = nextField(b)
		v, ok := parseUint(f)
		if !ok {
			return i
		}
		out[i] = v
	}
	return len(out)
}

// keyValue splits a line "key: value" at the first ":" and trims both parts.
func keyValue(line []byte) (key, value []byte, ok bool) {
	i := bytes.IndexByte(line, ':')
	if i < 0 {
		return nil, nil, false
	}
	return trim(line[:i]), trim(line[i+1:]), true
}

// pressure is one PSI file: the "total=" values (microseconds) of the
// "some" and "full" lines.
type pressure struct {
	some, full       uint64
	hasSome, hasFull bool
}

var totalKey = []byte("total=")

// parsePressure parses a PSI file such as /proc/pressure/cpu or the cgroup
// cpu.pressure.
func parsePressure(b []byte) pressure {
	var p pressure
	for len(b) > 0 {
		var line []byte
		line, b = nextLine(b)
		scope, rest := nextField(line)
		i := bytes.Index(rest, totalKey)
		if i < 0 {
			continue
		}
		v, ok := parseUint(trim(rest[i+len(totalKey):]))
		if !ok {
			continue
		}
		switch string(scope) {
		case "some":
			p.some, p.hasSome = v, true
		case "full":
			p.full, p.hasFull = v, true
		}
	}
	return p
}
