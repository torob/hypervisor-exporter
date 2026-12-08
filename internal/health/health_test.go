// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package health

import (
	"bufio"
	"bytes"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func TestValues(t *testing.T) {
	if OK != 0 || Warning != 1 || Critical != 2 || Unknown != 3 {
		t.Errorf("values: %d %d %d %d, want 0 1 2 3", OK, Warning, Critical, Unknown)
	}
	for _, s := range []string{StateNominal, StateWarning, StateCritical, StateNoReading} {
		if s != strings.ToLower(s) {
			t.Errorf("IPMI state %q is not lowercase", s)
		}
	}
}

func TestESXi(t *testing.T) {
	cases := []struct {
		key   string
		value Value
		state string
	}{
		{"green", OK, "green"},
		{"Green", OK, "green"},
		{"GREEN", OK, "green"},
		{" green\n", OK, "green"},
		{"yellow", Warning, "yellow"},
		{"Yellow", Warning, "yellow"},
		{"red", Critical, "red"},
		{"Red", Critical, "red"},
		{"gray", Unknown, "gray"},
		{"Gray", Unknown, "gray"},
		{"unknown", Unknown, "unknown"},
		{"Unknown", Unknown, "unknown"},
		{"", Unknown, "unknown"},
		{"  ", Unknown, "unknown"},
		{"Purple", Unknown, "purple"},
	}
	for _, c := range cases {
		v, state := ESXi(c.key)
		if v != c.value || state != c.state {
			t.Errorf("ESXi(%q) = %d, %q, want %d, %q", c.key, v, state, c.value, c.state)
		}
	}
}

func TestRAID(t *testing.T) {
	cases := []struct {
		text  string
		value Value
	}{
		{"OK", OK},
		{"Optl", OK},
		{"Not Configured", OK},
		{"Predictive Failure", Warning},
		{"Interim Recovery Mode", Warning},
		{"Rbld", Warning},
		{"Failed", Critical},
		{"UBUnsp", Critical},
		{"Rec", Warning},
		{"Permanently Disabled", Warning},
		// The text before " (" is used when the full text is not known.
		{"Failed (Replace Batteries/Capacitors)", Critical},
		{"Rebuilding (40% done)", Warning},
		{"OK (charging)", OK},
		{"Unknown (x)", Unknown},
		{" (Failed)", Unknown},
		// The text must be exact.
		{"ok", Unknown},
		{"OK ", Unknown},
		{"failed", Unknown},
		{"", Unknown},
		{"unsupported driver nvme", Unknown},
		{"Some new state", Unknown},
	}
	for _, c := range cases {
		if got := RAID(c.text); got != c.value {
			t.Errorf("RAID(%q) = %d, want %d", c.text, got, c.value)
		}
	}
}

var (
	raidRowRE = regexp.MustCompile(`^\| ([0-3]) \| (.*) \|$`)
	codeRE    = regexp.MustCompile("`([^`]+)`")
)

// TestRAIDMatchesDocs checks that the RAID table has the same states as the
// "RAID states" table in docs/metrics.md.
func TestRAIDMatchesDocs(t *testing.T) {
	md, err := os.ReadFile("../../docs/metrics.md")
	if err != nil {
		t.Fatal(err)
	}
	_, after, found := bytes.Cut(md, []byte("RAID states (exact text):"))
	if !found {
		t.Fatal(`docs/metrics.md has no "RAID states (exact text):" table`)
	}
	docs := map[string]Value{}
	sc := bufio.NewScanner(bytes.NewReader(after))
	for sc.Scan() {
		line := sc.Text()
		if line == "" && len(docs) > 0 {
			break
		}
		m := raidRowRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		v, _ := strconv.Atoi(m[1])
		for _, c := range codeRE.FindAllStringSubmatch(m[2], -1) {
			docs[c[1]] = Value(v)
		}
	}
	if len(docs) == 0 {
		t.Fatal("no states found in the RAID table of docs/metrics.md")
	}
	for text, want := range docs {
		if got := RAID(text); got != want {
			t.Errorf("RAID(%q) = %d, docs/metrics.md says %d", text, got, want)
		}
	}
	for text := range raid {
		if _, ok := docs[text]; !ok {
			t.Errorf("state %q is not in docs/metrics.md", text)
		}
	}
}
