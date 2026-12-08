// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

// Package metric defines the metrics of the exporter and writes them in the
// Prometheus text format.
//
// The metric descriptions in desc_gen.go come from docs/metrics.md. To change a
// metric, change docs/metrics.md and run "go generate ./internal/metric".
package metric

//go:generate go run ./internal/mdgen/gen -in ../../docs/metrics.md -out desc_gen.go

import (
	"fmt"
	"slices"
	"strings"
)

// Kind is the type of a metric.
type Kind uint8

// The metric types.
const (
	Gauge Kind = iota
	Counter
)

// String returns the name of the type in the text format.
func (k Kind) String() string {
	if k == Counter {
		return "counter"
	}
	return "gauge"
}

// Desc describes one metric family.
type Desc struct {
	Name   string
	Kind   Kind
	Labels []string // Label names, in output order.
	Help   string
}

// Sample is one series value. Labels holds the label values in the order of
// Desc.Labels. A label with an empty value is not written.
type Sample struct {
	Desc   *Desc
	Labels []string
	Value  float64
}

// New returns a sample of d. The label values must be in the order of
// d.Labels.
func (d *Desc) New(value float64, labels ...string) Sample {
	return Sample{Desc: d, Labels: labels, Value: value}
}

// Result is a list of samples sorted by metric name. Samples with the same
// name keep their order.
type Result []Sample

// NewResult sorts the samples by metric name and removes each sample that is
// not valid (no description, or a wrong number of label values). It returns
// one error for each removed sample. NewResult changes the order of the
// samples slice and keeps it.
func NewResult(samples []Sample) (Result, []error) {
	var errs []error
	valid := samples[:0]
	for _, s := range samples {
		switch {
		case s.Desc == nil:
			errs = append(errs, fmt.Errorf("sample without a metric description"))
		case len(s.Labels) != len(s.Desc.Labels):
			errs = append(errs, fmt.Errorf("metric %s: %d label values, want %d",
				s.Desc.Name, len(s.Labels), len(s.Desc.Labels)))
		default:
			valid = append(valid, s)
		}
	}
	clear(samples[len(valid):])
	slices.SortStableFunc(valid, func(a, b Sample) int {
		return strings.Compare(a.Desc.Name, b.Desc.Name)
	})
	return Result(valid), errs
}
