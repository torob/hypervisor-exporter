// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

// Command gen writes internal/metric/desc_gen.go from docs/metrics.md.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/torob/hypervisor-exporter/internal/metric/internal/mdgen"
)

func main() {
	in := flag.String("in", "../../docs/metrics.md", "the metrics document")
	out := flag.String("out", "desc_gen.go", "the Go file to write")
	flag.Parse()
	if err := run(*in, *out); err != nil {
		fmt.Fprintln(os.Stderr, "gen:", err)
		os.Exit(1)
	}
}

func run(in, out string) error {
	md, err := os.ReadFile(in)
	if err != nil {
		return err
	}
	metrics, err := mdgen.Parse(md)
	if err != nil {
		return fmt.Errorf("%s: %w", in, err)
	}
	src, err := mdgen.Render(metrics)
	if err != nil {
		return err
	}
	return os.WriteFile(out, src, 0o644) //nolint:gosec // A source file in the repository.
}
