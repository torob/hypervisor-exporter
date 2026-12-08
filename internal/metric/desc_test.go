// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package metric

import (
	"bytes"
	"os"
	"testing"

	"github.com/torob/hypervisor-exporter/internal/metric/internal/mdgen"
)

// TestDescsMatchDocs checks that desc_gen.go is the output of the generator
// for the current docs/metrics.md.
func TestDescsMatchDocs(t *testing.T) {
	md, err := os.ReadFile("../../docs/metrics.md")
	if err != nil {
		t.Fatal(err)
	}
	metrics, err := mdgen.Parse(md)
	if err != nil {
		t.Fatal(err)
	}
	want, err := mdgen.Render(metrics)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile("desc_gen.go")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("desc_gen.go is not up to date: run go generate ./internal/metric")
	}
}
