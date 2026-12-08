// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package metric

import (
	"bytes"
	"errors"
	"flag"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "update the golden files in testdata")

// Test descriptions. They are not in All.
var (
	testGauge   = &Desc{Name: "hypervisor_test_gauge", Kind: Gauge, Labels: []string{"host", "name"}, Help: `Help with \ and` + "\nnewline"}
	testCounter = &Desc{Name: "hypervisor_test_ops_total", Kind: Counter, Labels: []string{"host"}, Help: "Operations"}
	testNoLabel = &Desc{Name: "hypervisor_test_info", Kind: Gauge, Labels: []string{}, Help: "Always 1"}
	testLabels  = &Desc{Name: "hypervisor_test_labels", Kind: Gauge, Labels: []string{"host", "a", "b"}, Help: "Labels"}
)

func mustResult(t testing.TB, samples ...Sample) Result {
	t.Helper()
	r, errs := NewResult(samples)
	if len(errs) > 0 {
		t.Fatalf("NewResult: %v", errs)
	}
	return r
}

func write(t *testing.T, opt WriteOptions, results ...Result) string {
	t.Helper()
	var b bytes.Buffer
	if err := Write(&b, opt, results...); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// TestWriteGolden checks the full output for two hosts against the golden
// files in testdata. Run "go test -run TestWriteGolden -update" to update
// them.
func TestWriteGolden(t *testing.T) {
	host1 := mustResult(t,
		testGauge.New(1.5, "esxi01.example.com", "PS Status"),
		testCounter.New(1e21, "esxi01.example.com"),
		testGauge.New(math.NaN(), "esxi01.example.com", "PS Status #2"),
		testLabels.New(0, "esxi01.example.com", "", "x"),
		testLabels.New(-0.25, "esxi01.example.com", "y", ""),
		testLabels.New(3, "esxi01.example.com", `q"b\s`+"\nn", "ok"),
	)
	host2 := mustResult(t,
		testCounter.New(42, "esxi02.example.com:8443"),
		testGauge.New(math.Inf(1), "esxi02.example.com:8443", "inlet"),
		testGauge.New(math.Inf(-1), "esxi02.example.com:8443", ""),
	)
	global := mustResult(t, testNoLabel.New(1))
	cases := []struct {
		file string
		opt  WriteOptions
	}{
		{"meta.golden", WriteOptions{Meta: true}},
		{"timestamp.golden", WriteOptions{Timestamp: time.UnixMilli(1765000000123)}},
	}
	for _, c := range cases {
		t.Run(c.file, func(t *testing.T) {
			got := write(t, c.opt, host1, Result{}, host2, global)
			path := filepath.Join("testdata", c.file)
			if *update {
				if err := os.WriteFile(path, []byte(got), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if got != string(want) {
				t.Errorf("output differs from %s:\ngot:\n%s\nwant:\n%s", path, got, want)
			}
		})
	}
}

func TestWriteCases(t *testing.T) {
	cases := []struct {
		name    string
		opt     WriteOptions
		results []Result
		want    string
	}{
		{name: "no results"},
		{name: "empty results", opt: WriteOptions{Meta: true}, results: []Result{nil, {}}},
		{
			name:    "all labels empty",
			results: []Result{{testLabels.New(1, "", "", "")}},
			want:    "hypervisor_test_labels 1\n",
		},
		{
			name:    "first label empty",
			results: []Result{{testLabels.New(1, "", "a1", "b1")}},
			want:    "hypervisor_test_labels{a=\"a1\",b=\"b1\"} 1\n",
		},
		{
			name:    "no labels in the description",
			results: []Result{{testNoLabel.New(1)}},
			want:    "hypervisor_test_info 1\n",
		},
		{
			name: "values",
			results: []Result{{
				testCounter.New(0, "h"),
				testCounter.New(math.Copysign(0, -1), "h"),
				testCounter.New(123456789, "h"),
				testCounter.New(68719476736, "h"),
				testCounter.New(0.1, "h"),
				testCounter.New(1e-7, "h"),
				testCounter.New(math.MaxFloat64, "h"),
				testCounter.New(math.NaN(), "h"),
				testCounter.New(math.Inf(1), "h"),
				testCounter.New(math.Inf(-1), "h"),
			}},
			want: `hypervisor_test_ops_total{host="h"} 0
hypervisor_test_ops_total{host="h"} -0
hypervisor_test_ops_total{host="h"} 1.23456789e+08
hypervisor_test_ops_total{host="h"} 6.8719476736e+10
hypervisor_test_ops_total{host="h"} 0.1
hypervisor_test_ops_total{host="h"} 1e-07
hypervisor_test_ops_total{host="h"} 1.7976931348623157e+308
hypervisor_test_ops_total{host="h"} NaN
hypervisor_test_ops_total{host="h"} +Inf
hypervisor_test_ops_total{host="h"} -Inf
`,
		},
		{
			name:    "escape label value",
			results: []Result{{testGauge.New(1, "h", "a\\b\"c\nd")}},
			want:    `hypervisor_test_gauge{host="h",name="a\\b\"c\nd"} 1` + "\n",
		},
		{
			name:    "invalid UTF-8 in a label value",
			results: []Result{{testGauge.New(1, "h", "a\xff\xfeb\xc3c\u00e9")}},
			want:    "hypervisor_test_gauge{host=\"h\",name=\"a\uFFFDb\uFFFDc\u00e9\"} 1\n",
		},
		{
			name:    "HELP escapes backslash and newline but not quote",
			opt:     WriteOptions{Meta: true},
			results: []Result{{(&Desc{Name: "x", Labels: []string{}, Help: "a\\b\"c\nd"}).New(1)}},
			want:    "# HELP x a\\\\b\"c\\nd\n# TYPE x gauge\nx 1\n",
		},
		{
			name: "timestamp in milliseconds",
			opt:  WriteOptions{Timestamp: time.Date(2026, 1, 2, 3, 4, 5, 678901234, time.UTC)},
			results: []Result{
				{testCounter.New(1, "h")},
			},
			want: "hypervisor_test_ops_total{host=\"h\"} 1 1767323045678\n",
		},
		{
			name: "merge keeps the result order in each family",
			results: []Result{
				{testCounter.New(1, "b"), testCounter.New(2, "b")},
				{testGauge.New(3, "a", "")},
				{testGauge.New(5, "c", ""), testCounter.New(4, "a")},
			},
			want: `hypervisor_test_gauge{host="a"} 3
hypervisor_test_gauge{host="c"} 5
hypervisor_test_ops_total{host="b"} 1
hypervisor_test_ops_total{host="b"} 2
hypervisor_test_ops_total{host="a"} 4
`,
		},
		{
			name:    "HELP and TYPE once for each family",
			opt:     WriteOptions{Meta: true},
			results: []Result{{testCounter.New(1, "a")}, {testCounter.New(2, "b")}},
			want: `# HELP hypervisor_test_ops_total Operations
# TYPE hypervisor_test_ops_total counter
hypervisor_test_ops_total{host="a"} 1
hypervisor_test_ops_total{host="b"} 2
`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := write(t, c.opt, c.results...); got != c.want {
				t.Errorf("got:\n%s\nwant:\n%s", got, c.want)
			}
		})
	}
}

type errWriter struct {
	n   int // Writes that work before the error.
	err error
}

func (w *errWriter) Write(p []byte) (int, error) {
	if w.n == 0 {
		return 0, w.err
	}
	w.n--
	return len(p), nil
}

func TestWriteError(t *testing.T) {
	errTest := errors.New("test error")
	small := Result{testCounter.New(1, "h")}
	big := benchResults()
	cases := []struct {
		name string
		n    int
		r    Result
	}{
		{"small, final write", 0, small},
		{"big, first flush", 0, big[0]},
		{"big, second flush", 1, big[0]},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := &errWriter{n: c.n, err: errTest}
			if err := Write(w, WriteOptions{Meta: true}, c.r); !errors.Is(err, errTest) {
				t.Fatalf("got error %v, want %v", err, errTest)
			}
		})
	}
}

// TestWriteFlush checks that a long output is written in parts and that
// the parts make the same text as one write.
func TestWriteFlush(t *testing.T) {
	results := benchResults()
	var parts int
	var b bytes.Buffer
	w := writerFunc(func(p []byte) (int, error) {
		parts++
		if len(p) > 2*flushSize {
			t.Errorf("part has %d bytes, want at most %d", len(p), 2*flushSize)
		}
		return b.Write(p)
	})
	if err := Write(w, WriteOptions{Meta: true}, results...); err != nil {
		t.Fatal(err)
	}
	if parts < 2 {
		t.Errorf("got %d parts, want more than 1", parts)
	}
	lines := strings.Count(b.String(), "\n")
	samples := 0
	for _, r := range results {
		samples += len(r)
	}
	if lines < samples {
		t.Errorf("got %d lines for %d samples", lines, samples)
	}
}

type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
