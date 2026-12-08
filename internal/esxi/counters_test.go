// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package esxi

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCounterTableMatchesNotes compares the counter tables with the
// counter table in docs/implementation-notes.md: the same counters, in the
// same order, with the same entity and metric.
func TestCounterTableMatchesNotes(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "implementation-notes.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, after, ok := strings.Cut(string(b), "### Counter table")
	if !ok {
		t.Fatal("no counter table in the implementation notes")
	}
	var doc []string
	for _, line := range strings.Split(after, "\n") {
		if strings.HasPrefix(line, "### ") {
			break
		}
		cells := strings.Split(line, "|")
		if len(cells) < 6 || !strings.HasPrefix(strings.TrimSpace(cells[1]), "`") {
			continue
		}
		counter := strings.Trim(strings.TrimSpace(cells[1]), "`")
		entity := strings.TrimSpace(cells[2])
		m := strings.TrimSpace(cells[4])
		m = strings.Trim(m[:strings.IndexAny(m+"{;`", "{;")], "`")
		doc = append(doc, entity+" "+counter+" "+m)
	}

	var code []string
	for _, d := range hostCounters {
		code = append(code, "Host "+d.name+" "+d.desc.Name)
	}
	for _, d := range vmCounters {
		code = append(code, "VM "+d.name+" "+d.desc.Name)
	}
	if strings.Join(doc, "\n") != strings.Join(code, "\n") {
		t.Errorf("counter tables differ:\n%s", diff(strings.Join(doc, "\n"), strings.Join(code, "\n")))
	}
}

func TestCounterTableConsistency(t *testing.T) {
	for _, table := range [][]counterDef{hostCounters, vmCounters} {
		names := make(map[string]bool)
		for _, d := range table {
			if names[d.name] {
				t.Errorf("counter %s is two times in a table", d.name)
			}
			names[d.name] = true
			if d.desc == nil || d.conv == 0 {
				t.Errorf("counter %s has no metric or conversion", d.name)
			}
		}
		for _, d := range table {
			for _, ops := range []string{d.readOps, d.writeOps} {
				if ops != "" && !names[ops] {
					t.Errorf("counter %s: ops counter %s is not in the table", d.name, ops)
				}
			}
		}
	}
}
