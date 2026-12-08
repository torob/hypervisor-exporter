// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

// Package buildinfo holds the version data of the binary.
package buildinfo

import (
	"runtime"
	"runtime/debug"
)

// These values are set at build time with -ldflags "-X ...". Revision and
// Date fall back to the VCS data that the Go tool records.
var (
	Version  = "dev"
	Revision = ""
	Date     = ""
)

// Info is the version data of the binary.
type Info struct {
	Version   string
	Revision  string
	Date      string
	GoVersion string
}

// Get returns the version data.
func Get() Info {
	info := Info{
		Version:   Version,
		Revision:  Revision,
		Date:      Date,
		GoVersion: runtime.Version(),
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				if info.Revision == "" {
					info.Revision = s.Value
				}
			case "vcs.time":
				if info.Date == "" {
					info.Date = s.Value
				}
			}
		}
	}
	return info
}
