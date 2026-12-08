// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package metric

import (
	"io"
	"math"
	"strconv"
	"time"
	"unicode/utf8"
)

// WriteOptions controls the output of Write.
type WriteOptions struct {
	// Meta writes the "# HELP" and "# TYPE" lines of each family.
	Meta bool
	// Timestamp, if it is not zero, is added to each sample in milliseconds.
	Timestamp time.Time
}

const flushSize = 32 << 10

// Write writes the results in the Prometheus text format. It merges the
// results by metric name: a family has the samples of the first result, then
// the samples of the second result, and so on. Each result must be sorted (see
// NewResult).
//
// Write replaces invalid UTF-8 in label values and in HELP texts with U+FFFD,
// because the text format must be valid UTF-8.
func Write(w io.Writer, opt WriteOptions, results ...Result) error {
	buf := make([]byte, 0, flushSize+flushSize/2)
	var ts []byte
	if !opt.Timestamp.IsZero() {
		ts = strconv.AppendInt(nil, opt.Timestamp.UnixMilli(), 10)
	}
	idx := make([]int, len(results))
	for {
		name, found := "", false
		for i, r := range results {
			if idx[i] < len(r) {
				if n := r[idx[i]].Desc.Name; !found || n < name {
					name, found = n, true
				}
			}
		}
		if !found {
			break
		}
		meta := opt.Meta
		for i, r := range results {
			for idx[i] < len(r) && r[idx[i]].Desc.Name == name {
				s := &r[idx[i]]
				if meta {
					buf = appendMeta(buf, s.Desc)
					meta = false
				}
				buf = appendSample(buf, s, ts)
				idx[i]++
				if len(buf) >= flushSize {
					if _, err := w.Write(buf); err != nil {
						return err
					}
					buf = buf[:0]
				}
			}
		}
	}
	if len(buf) > 0 {
		_, err := w.Write(buf)
		return err
	}
	return nil
}

func appendMeta(buf []byte, d *Desc) []byte {
	buf = append(buf, "# HELP "...)
	buf = append(buf, d.Name...)
	buf = append(buf, ' ')
	buf = appendEscaped(buf, d.Help, false)
	buf = append(buf, "\n# TYPE "...)
	buf = append(buf, d.Name...)
	buf = append(buf, ' ')
	buf = append(buf, d.Kind.String()...)
	return append(buf, '\n')
}

func appendSample(buf []byte, s *Sample, ts []byte) []byte {
	buf = append(buf, s.Desc.Name...)
	open := false
	for i, v := range s.Labels {
		if v == "" {
			continue
		}
		if open {
			buf = append(buf, ',')
		} else {
			buf = append(buf, '{')
			open = true
		}
		buf = append(buf, s.Desc.Labels[i]...)
		buf = append(buf, '=', '"')
		buf = appendEscaped(buf, v, true)
		buf = append(buf, '"')
	}
	if open {
		buf = append(buf, '}')
	}
	buf = append(buf, ' ')
	buf = appendValue(buf, s.Value)
	if ts != nil {
		buf = append(buf, ' ')
		buf = append(buf, ts...)
	}
	return append(buf, '\n')
}

func appendValue(buf []byte, v float64) []byte {
	switch {
	case math.IsNaN(v):
		return append(buf, "NaN"...)
	case math.IsInf(v, 1):
		return append(buf, "+Inf"...)
	case math.IsInf(v, -1):
		return append(buf, "-Inf"...)
	}
	// A small integer has the same text as with AppendFloat, but AppendInt
	// is faster. Health values and flags are small integers.
	if i := int64(v); float64(i) == v && i > -1e6 && i < 1e6 && (i != 0 || !math.Signbit(v)) {
		return strconv.AppendInt(buf, i, 10)
	}
	return strconv.AppendFloat(buf, v, 'g', -1, 64)
}

// special marks the bytes that appendEscaped must look at.
var special = func() (t [256]bool) {
	t['\\'], t['\n'], t['"'] = true, true, true
	for c := utf8.RuneSelf; c < len(t); c++ {
		t[c] = true
	}
	return t
}()

// appendEscaped escapes a backslash and a newline, and also a double quote if
// quote is true (label values). Each run of invalid UTF-8 bytes becomes one
// U+FFFD, as strings.ToValidUTF8 does.
func appendEscaped(buf []byte, s string, quote bool) []byte {
	start := 0 // Start of the bytes that are not copied yet.
	for i := 0; i < len(s); {
		c := s[i]
		if !special[c] {
			i++
			continue
		}
		if c >= utf8.RuneSelf {
			r, size := utf8.DecodeRuneInString(s[i:])
			if r != utf8.RuneError || size != 1 {
				i += size
				continue
			}
			buf = append(buf, s[start:i]...)
			buf = append(buf, "\uFFFD"...)
			for i++; i < len(s) && s[i] >= utf8.RuneSelf; i++ {
				if r, size := utf8.DecodeRuneInString(s[i:]); r != utf8.RuneError || size != 1 {
					break
				}
			}
			start = i
			continue
		}
		var esc string
		switch c {
		case '\\':
			esc = `\\`
		case '\n':
			esc = `\n`
		default: // A double quote.
			if !quote {
				i++
				continue
			}
			esc = `\"`
		}
		buf = append(buf, s[start:i]...)
		buf = append(buf, esc...)
		i++
		start = i
	}
	return append(buf, s[start:]...)
}
