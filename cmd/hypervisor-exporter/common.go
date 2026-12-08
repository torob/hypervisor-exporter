// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"io"
	"sync"
	"sync/atomic"

	"github.com/torob/hypervisor-exporter/internal/buildinfo"
	"github.com/torob/hypervisor-exporter/internal/config"
	"github.com/torob/hypervisor-exporter/internal/loop"
	"github.com/torob/hypervisor-exporter/internal/metric"
)

// buildInfoResult returns the hypervisor_exporter_build_info series.
func buildInfoResult() metric.Result {
	info := buildinfo.Get()
	r, _ := metric.NewResult([]metric.Sample{
		metric.ExporterBuildInfo.New(1, info.Version, info.Revision, info.GoVersion),
	})
	return r
}

// resultsFunc returns a function that collects the build info and the last
// result of each loop, in loop order.
func resultsFunc(build metric.Result, loops []*loop.Loop) func() []metric.Result {
	return func() []metric.Result {
		rs := make([]metric.Result, 0, len(loops)+1)
		rs = append(rs, build)
		for _, l := range loops {
			rs = append(rs, l.Result())
		}
		return rs
	}
}

// expandPaths expands ${CREDENTIALS_DIRECTORY} in each path. An empty path
// stays empty.
func expandPaths(paths ...*string) error {
	for _, p := range paths {
		if *p == "" {
			continue
		}
		v, err := config.ExpandPath(*p)
		if err != nil {
			return err
		}
		*p = v
	}
	return nil
}

// readAll reads each loop one time, all at the same time. It returns the
// number of reads that failed.
func readAll(ctx context.Context, loops []*loop.Loop) int {
	var wg sync.WaitGroup
	var failed atomic.Int32
	for _, l := range loops {
		wg.Go(func() {
			if err := l.ReadOnce(ctx); err != nil {
				failed.Add(1)
			}
		})
	}
	wg.Wait()
	return int(failed.Load())
}

// writeOnce writes the results of --once to w, with HELP and TYPE lines and
// without timestamps.
func writeOnce(w io.Writer, results []metric.Result) error {
	return metric.Write(w, metric.WriteOptions{Meta: true}, results...)
}

// onceExit returns the exit code of --once.
func onceExit(failed int, writeErr error) int {
	if writeErr != nil || failed > 0 {
		return exitReadFailed
	}
	return exitOK
}
