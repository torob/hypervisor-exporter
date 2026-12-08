// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package pve

import (
	"context"
	"fmt"
	"testing"
)

// BenchmarkRead reads a fake root with 64 CPUs and 100 or 300 VMs (90 % of
// them run). The dir storages use the real statfs.
func BenchmarkRead(b *testing.B) {
	for _, vms := range []int{100, 300} {
		b.Run(fmt.Sprintf("vms=%d", vms), func(b *testing.B) {
			root := newRoot(b, vms)
			r := New(Options{Root: root.Dir, Node: "pve01", Hostname: "pve01", DM: root.DM()})
			ctx := context.Background()
			s, err := r.Read(ctx)
			if err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := r.Read(ctx); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(len(s)), "samples")
		})
	}
}
