// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

// Package loop runs a reader at a fixed interval and keeps its last result.
package loop

import (
	"context"

	"github.com/torob/hypervisor-exporter/internal/metric"
)

// Reader reads one host or one data source.
type Reader interface {
	// Read returns the samples of one read. The host label is the first
	// label of each sample. Read fails only when the whole read fails: a
	// single object that disappears during the read, or a missing optional
	// file, is skipped without an error. Read must return when ctx ends.
	Read(ctx context.Context) ([]metric.Sample, error)
}
