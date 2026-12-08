// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package metric

import (
	"bytes"
	"io"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestKindString(t *testing.T) {
	if got := Gauge.String(); got != "gauge" {
		t.Errorf("Gauge: got %q", got)
	}
	if got := Counter.String(); got != "counter" {
		t.Errorf("Counter: got %q", got)
	}
}

func TestNewResult(t *testing.T) {
	a := &Desc{Name: "a", Labels: []string{"host"}}
	b := &Desc{Name: "b", Labels: []string{"host", "x"}}
	c := &Desc{Name: "c", Labels: []string{}}
	in := []Sample{
		c.New(1),
		b.New(2, "h", "1"),
		a.New(3, "h"),
		{Value: 4},    // No description.
		b.New(5, "h"), // Too few label values.
		b.New(6, "h", "2"),
		a.New(7, "h", "x"), // Too many label values.
		a.New(8, "h"),
		c.New(9),
	}
	got, errs := NewResult(in)
	want := []float64{3, 8, 2, 6, 1, 9}
	var values []float64
	for _, s := range got {
		values = append(values, s.Value)
	}
	if !slices.Equal(values, want) {
		t.Errorf("got values %v, want %v", values, want)
	}
	wantErrs := []string{
		"sample without a metric description",
		"metric b: 1 label values, want 2",
		"metric a: 2 label values, want 1",
	}
	var gotErrs []string
	for _, err := range errs {
		gotErrs = append(gotErrs, err.Error())
	}
	if !slices.Equal(gotErrs, wantErrs) {
		t.Errorf("got errors %q, want %q", gotErrs, wantErrs)
	}
	// The removed samples at the end of the input are cleared, so that
	// they do not keep memory.
	for i, s := range in[len(got):] {
		if s.Desc != nil || s.Labels != nil {
			t.Errorf("in[%d] is not cleared: %+v", len(got)+i, s)
		}
	}
}

func TestNewResultEmpty(t *testing.T) {
	for _, in := range [][]Sample{nil, {}} {
		got, errs := NewResult(in)
		if len(got) != 0 || len(errs) != 0 {
			t.Errorf("NewResult(%v) = %v, %v", in, got, errs)
		}
	}
}

var (
	nameRE  = regexp.MustCompile(`^hypervisor_[a-z0-9_]*[a-z0-9]$`)
	labelRE = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
)

// TestAll checks the rules of docs/metrics.md for each metric description.
func TestAll(t *testing.T) {
	if len(All) == 0 {
		t.Fatal("All is empty")
	}
	if !slices.IsSortedFunc(All, func(a, b *Desc) int { return strings.Compare(a.Name, b.Name) }) {
		t.Error("All is not sorted by name")
	}
	names := map[string]bool{}
	for _, d := range All {
		t.Run(d.Name, func(t *testing.T) {
			if names[d.Name] {
				t.Error("name is used two times")
			}
			names[d.Name] = true
			if !nameRE.MatchString(d.Name) {
				t.Errorf("name does not match %s", nameRE)
			}
			if d.Kind != Gauge && d.Kind != Counter {
				t.Errorf("unknown kind %d", d.Kind)
			}
			if total := strings.HasSuffix(d.Name, "_total"); total != (d.Kind == Counter) {
				t.Errorf("kind %s, but name ends with _total = %v", d.Kind, total)
			}
			if d.Help == "" || strings.ContainsAny(d.Help, "\n\\`") || strings.HasSuffix(d.Help, ".") {
				t.Errorf("bad help %q", d.Help)
			}
			if !utf8.ValidString(d.Help) {
				t.Errorf("help is not valid UTF-8")
			}
			if d.Labels == nil {
				t.Error("labels are nil, want an empty slice")
			}
			if d.Name == "hypervisor_exporter_build_info" {
				if slices.Contains(d.Labels, "host") {
					t.Error("build_info has a host label")
				}
			} else if len(d.Labels) == 0 || d.Labels[0] != "host" {
				t.Errorf("first label is not host: %v", d.Labels)
			}
			seen := map[string]bool{}
			for _, l := range d.Labels {
				if !labelRE.MatchString(l) || strings.HasPrefix(l, "__") {
					t.Errorf("bad label name %q", l)
				}
				if seen[l] {
					t.Errorf("label %q is used two times", l)
				}
				seen[l] = true
			}
		})
	}
}

// parseLine parses one sample line with at most one label. It returns the
// label value, or ok = false if the line has no correct format.
func parseLine(line, name, label string) (value string, hasLabel, ok bool) {
	rest, found := strings.CutPrefix(line, name)
	if !found {
		return "", false, false
	}
	if strings.HasPrefix(rest, " ") {
		return "", false, rest == " 1"
	}
	rest, found = strings.CutPrefix(rest, "{"+label+`="`)
	if !found {
		return "", false, false
	}
	var b strings.Builder
	for i := 0; i < len(rest); i++ {
		switch c := rest[i]; c {
		case '\\':
			if i+1 == len(rest) {
				return "", false, false
			}
			i++
			switch rest[i] {
			case '\\':
				b.WriteByte('\\')
			case '"':
				b.WriteByte('"')
			case 'n':
				b.WriteByte('\n')
			default:
				return "", false, false
			}
		case '"':
			return b.String(), true, rest[i+1:] == "} 1"
		case '\n':
			return "", false, false
		default:
			b.WriteByte(c)
		}
	}
	return "", false, false
}

// unescapeHelp reverses the escape of a HELP text.
func unescapeHelp(s string) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '\\' {
			b.WriteByte(c)
			continue
		}
		if i+1 == len(s) {
			return "", false
		}
		i++
		switch s[i] {
		case '\\':
			b.WriteByte('\\')
		case 'n':
			b.WriteByte('\n')
		default:
			return "", false
		}
	}
	return b.String(), true
}

// FuzzEscape checks that each label value and HELP text parses back to the
// same text (with invalid UTF-8 replaced by U+FFFD).
func FuzzEscape(f *testing.F) {
	for _, s := range []string{"", "a", `\`, `"`, "\n", `a\"b\\n` + "\n", "\xff", "a\xffb\xfe\xfdc", "é�", "\xe2\x82"} {
		f.Add(s, s)
	}
	f.Fuzz(func(t *testing.T, value, help string) {
		d := &Desc{Name: "x", Labels: []string{"l"}, Help: help}
		var b bytes.Buffer
		if err := Write(&b, WriteOptions{Meta: true}, Result{d.New(1, value)}); err != nil {
			t.Fatal(err)
		}
		out := b.String()
		if !utf8.ValidString(out) {
			t.Fatalf("output is not valid UTF-8: %q", out)
		}
		lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
		if len(lines) != 3 {
			t.Fatalf("got %d lines, want 3: %q", len(lines), out)
		}
		gotHelp, ok := unescapeHelp(strings.TrimPrefix(lines[0], "# HELP x "))
		if !ok || !strings.HasPrefix(lines[0], "# HELP x ") {
			t.Fatalf("bad HELP line %q", lines[0])
		}
		if want := strings.ToValidUTF8(help, "�"); gotHelp != want {
			t.Errorf("HELP: got %q, want %q", gotHelp, want)
		}
		if lines[1] != "# TYPE x gauge" {
			t.Errorf("bad TYPE line %q", lines[1])
		}
		got, hasLabel, ok := parseLine(lines[2], "x", "l")
		if !ok {
			t.Fatalf("bad sample line %q", lines[2])
		}
		if hasLabel != (value != "") {
			t.Errorf("label written = %v for value %q", hasLabel, value)
		}
		if want := strings.ToValidUTF8(value, "�"); got != want {
			t.Errorf("label value: got %q, want %q", got, want)
		}
	})
}

// FuzzValue checks that appendValue writes the same text as
// strconv.FormatFloat(v, 'g', -1, 64).
func FuzzValue(f *testing.F) {
	for _, v := range []float64{0, math.Copysign(0, -1), 1, -1, 3, 999999, -999999, 1e6, 123456, 0.5, 1e21, math.MaxInt64, math.MinInt64, 1 << 53} {
		f.Add(v)
	}
	f.Fuzz(func(t *testing.T, v float64) {
		want := strconv.FormatFloat(v, 'g', -1, 64)
		switch {
		case math.IsNaN(v):
			want = "NaN"
		case math.IsInf(v, 1):
			want = "+Inf"
		}
		if got := string(appendValue(nil, v)); got != want {
			t.Errorf("appendValue(%v) = %q, want %q", v, got, want)
		}
	})
}

// benchResults returns 3 results like a Proxmox host with 100 VMs: the host
// reader (host and VMs), the ipmi reader and the storage reader. Samples of a
// VM are in VM order, as a reader makes them, so NewResult must sort them.
func benchResults() []Result {
	const host = "pve01"
	var hostSamples, ipmi, storage []Sample
	vmLabel := map[string]int{}
	for _, d := range All {
		if strings.HasPrefix(d.Name, "hypervisor_vm_") {
			vmLabel[d.Name] = len(d.Labels)
		}
	}
	values := func(n int, fixed ...string) []string {
		l := make([]string, n)
		copy(l, fixed)
		for i := len(fixed); i < n; i++ {
			l[i] = "value" + strconv.Itoa(i)
		}
		return l
	}
	for _, d := range All {
		if strings.HasPrefix(d.Name, "hypervisor_host_") && len(d.Labels) <= 3 {
			for i := range 8 {
				hostSamples = append(hostSamples, Sample{Desc: d, Labels: values(len(d.Labels), host, "sd"+strconv.Itoa(i)), Value: float64(i)})
			}
		}
	}
	for vm := range 100 {
		id := strconv.Itoa(100 + vm)
		name := "vm-" + id + ".example.com"
		for _, d := range All {
			n, ok := vmLabel[d.Name]
			if !ok {
				continue
			}
			parts := 1
			if n > 3 {
				parts = 2 // Two disks, two interfaces.
			}
			for p := range parts {
				hostSamples = append(hostSamples, Sample{Desc: d, Labels: values(n, host, name, id, "scsi"+strconv.Itoa(p)), Value: benchValue(d, vm)})
			}
		}
	}
	for i := range 400 {
		sensor := "Temp " + strconv.Itoa(i)
		ipmi = append(ipmi,
			HostSensorValue.New(41.5, host, sensor, "temperature", "celsius", ""),
			HostSensorHealth.New(0, host, sensor, "temperature", "", "nominal"),
		)
	}
	for i := range 60 {
		storage = append(storage, HostStorageHealth.New(0, host, "physicaldrive", "Smart Array P408i-a SR Gen10/physicaldrive 1I:1:"+strconv.Itoa(i), "OK"))
	}
	var out []Result
	for _, s := range [][]Sample{hostSamples, ipmi, storage} {
		r, _ := NewResult(s)
		out = append(out, r)
	}
	return out
}

// benchValue returns a value like a real one: a counter in bytes, a
// duration in seconds, or a small integer.
func benchValue(d *Desc, vm int) float64 {
	switch {
	case strings.HasSuffix(d.Name, "_bytes_total"), strings.HasSuffix(d.Name, "_bytes"):
		return float64(vm+1) * 68719476736
	case strings.Contains(d.Name, "_seconds"):
		return float64(vm+1) * 12345.678
	}
	return float64(vm % 4)
}

func BenchmarkWrite(b *testing.B) {
	results := benchResults()
	n := 0
	for _, r := range results {
		n += len(r)
	}
	b.Logf("%d samples in %d results", n, len(results))
	for _, meta := range []bool{false, true} {
		b.Run("meta="+strconv.FormatBool(meta), func(b *testing.B) {
			var out bytes.Buffer
			if err := Write(&out, WriteOptions{Meta: meta}, results...); err != nil {
				b.Fatal(err)
			}
			b.SetBytes(int64(out.Len()))
			b.ReportAllocs()
			for b.Loop() {
				if err := Write(io.Discard, WriteOptions{Meta: meta}, results...); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkNewResult(b *testing.B) {
	var all []Sample
	for _, r := range benchResults() {
		all = append(all, r...)
	}
	// Put the samples back in reader order: each VM after the other.
	slices.SortStableFunc(all, func(x, y Sample) int { return strings.Compare(x.Labels[len(x.Labels)-1], y.Labels[len(y.Labels)-1]) })
	in := make([]Sample, len(all))
	b.ReportAllocs()
	for b.Loop() {
		copy(in, all)
		NewResult(in)
	}
}
