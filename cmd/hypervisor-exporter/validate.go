// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"io"

	"github.com/torob/hypervisor-exporter/internal/config"
)

// runValidate checks the configuration file. It writes each error on its own
// line to stderr, and writes nothing when the file is correct.
func runValidate(path string, stderr io.Writer) int {
	if _, errs := config.Load(path, config.ScopeValidate); len(errs) > 0 {
		printErrors(stderr, path, errs)
		return exitConfig
	}
	return exitOK
}

// printErrors writes configuration errors, one for each line.
func printErrors(w io.Writer, path string, errs []error) {
	for _, err := range errs {
		fmt.Fprintf(w, "%s: %v\n", path, err)
	}
}
