// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

// Package raid reads the state of the RAID controllers, logical drives and
// physical drives of a Proxmox host. It finds the controllers from their PCI
// drivers and runs ssacli (HPE Smart Array) or storcli (Broadcom MegaRAID).
package raid

import (
	"context"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

	"github.com/torob/hypervisor-exporter/internal/health"
	"github.com/torob/hypervisor-exporter/internal/metric"
	"github.com/torob/hypervisor-exporter/internal/sensor"
)

// Values of the component label.
const (
	compController = "controller"
	compCache      = "cache"
	compBattery    = "battery"
	compOther      = "other"
	compLogical    = "logical_drive"
	compPhysical   = "physical_drive"
)

const (
	defaultTimeout = 120 * time.Second
	// waitDelay is exec.Cmd.WaitDelay: the time that Wait waits for the
	// pipes after the tool ends or after the kill.
	waitDelay = 2 * time.Second
)

// Options are the inputs of a Reader.
type Options struct {
	// Root is the file system root. The reader finds the PCI devices in
	// Root/sys/bus/pci/devices. Production: "/". Empty means "/".
	Root string
	// SSACLIPath is the path of ssacli. The reader runs it only if a
	// controller has the driver smartpqi or hpsa.
	SSACLIPath string
	// StorCLIPath is the path of storcli64. The reader runs it only if a
	// controller has the driver megaraid_sas.
	StorCLIPath string
	// Timeout is the time limit for each tool command. Zero or less means 2
	// minutes.
	Timeout time.Duration
	// Host is the value of the host label.
	Host string
	// Logger gets debug messages about the tool commands. Nil discards them.
	Logger *slog.Logger
}

// Reader reads the RAID controllers of the host. It implements loop.Reader.
type Reader struct {
	opt Options
	log *slog.Logger

	// waitDelay and stopWait are fixed in production. Tests change them.
	waitDelay time.Duration // exec.Cmd.WaitDelay
	stopWait  time.Duration // after the time limit: wait this long for Wait

	mu sync.Mutex
	// stuck is not nil while a tool command that did not stop after the
	// kill still runs. It is closed when that command ends.
	stuck chan struct{}
}

// New returns a Reader with the given options.
func New(opt Options) *Reader {
	if opt.Root == "" {
		opt.Root = "/"
	}
	if opt.Timeout <= 0 {
		opt.Timeout = defaultTimeout
	}
	log := opt.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Reader{
		opt:       opt,
		log:       log,
		waitDelay: waitDelay,
		stopWait:  waitDelay + time.Second,
	}
}

// part is one storage part: a controller, cache, battery or drive.
type part struct {
	component string
	name      string
	state     string // The exact text of the tool.
}

// Read finds the RAID controllers, runs the tools that they need and returns
// one hypervisor_host_storage_health sample for each part. The read fails if
// a tool is missing, stops with an exit code that is not 0, does not end in
// the time limit, or writes output that does not parse.
func (r *Reader) Read(ctx context.Context) ([]metric.Sample, error) {
	pci, err := scanPCI(filepath.Join(r.opt.Root, "sys/bus/pci/devices"))
	if err != nil {
		return nil, err
	}
	var parts []part
	if pci.hpe {
		status, err := r.run(ctx, r.opt.SSACLIPath, "ctrl", "all", "show", "status")
		if err != nil {
			return nil, err
		}
		config, err := r.run(ctx, r.opt.SSACLIPath, "ctrl", "all", "show", "config")
		if err != nil {
			return nil, err
		}
		p, err := parseSSACLI(status, config)
		if err != nil {
			return nil, err
		}
		parts = append(parts, p...)
	}
	if pci.megaraid {
		out, err := r.run(ctx, r.opt.StorCLIPath, "/call", "show", "all", "J", "nolog")
		if err != nil {
			return nil, err
		}
		p, err := parseStorCLI(out)
		if err != nil {
			return nil, err
		}
		parts = append(parts, p...)
	}
	for _, d := range pci.unsupported {
		state := "unsupported driver " + d.driver
		if d.driver == "" {
			state = "no driver"
		}
		parts = append(parts, part{component: compController, name: d.addr, state: state})
	}
	return samples(r.opt.Host, parts), nil
}

// samples converts the parts to samples. A repeated name gets " #2", " #3".
func samples(host string, parts []part) []metric.Sample {
	var names sensor.Names
	out := make([]metric.Sample, 0, len(parts))
	for _, p := range parts {
		v := float64(health.RAID(p.state))
		out = append(out, metric.HostStorageHealth.New(v, host, p.component, names.Unique(p.name), p.state))
	}
	return out
}
