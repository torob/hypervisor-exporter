// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

// Package pve reads a Proxmox VE host, its VMs and its storages from files:
// /proc, /sys, the cgroups, /etc/pve, /run/qemu-server and pvecfg.pm. It uses
// no Proxmox API and no QMP. The LVM thin pools come from a device-mapper
// source.
package pve

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/torob/hypervisor-exporter/internal/devmapper"
	"github.com/torob/hypervisor-exporter/internal/metric"
)

// Options configures a Reader.
type Options struct {
	// Root is the file system root. The reader reads all files under it,
	// and it does the statfs of the dir storages under it. Use "/" in
	// production.
	Root string
	// Node is the value of the host label (proxmox.node).
	Node string
	// Hostname is the real short host name. The reader compares the nodes
	// list of a storage in storage.cfg with it.
	Hostname string
	// DM reads the LVM thin pools. If it is nil, the reader writes no
	// lvmthin storages.
	DM devmapper.Source
	// Logger gets the warnings. If it is nil, the reader logs nothing.
	Logger *slog.Logger
}

// Reader reads the host, its VMs and its storages. It implements the
// loop.Reader interface. Read calls run one at a time.
type Reader struct {
	root     string
	node     string
	hostname string
	dm       devmapper.Source
	log      *slog.Logger

	// statfs does the statfs of a dir storage path. Tests replace it.
	statfs func(path string, st *syscall.Statfs_t) error
	// after is time.After. Tests replace it to end a dir probe.
	after func(time.Duration) <-chan time.Time

	hostLabels     []string
	pressureLabels [len(pressureResources)][2][]string

	mu     sync.Mutex
	f      files
	static staticInfo
	hint   int    // number of samples of the last read
	dmErr  string // text of the last logged device-mapper error

	stuckMu sync.Mutex
	stuck   map[probeKey]bool // dir probes that did not return

	// State of one read.
	out      []metric.Sample
	arena    []string
	btime    uint64
	disks    map[string]diskStat
	taps     map[string]netStat
	dmDevs   []string
	dmMap    map[string]string
	dmMapOK  bool
	storages []storage
	names    []string
	tasks    []string
	ids      []uint64
	vm       vmConfig
	dirWaits []dirWait
	// mountinfo is Root/proc/self/mountinfo, if mountinfoOK is true.
	mountinfo   []byte
	mountinfoOK bool
}

// New returns a Reader. It does no I/O.
func New(opt Options) *Reader {
	root := strings.TrimRight(opt.Root, "/")
	logger := opt.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	r := &Reader{
		root:       root,
		node:       opt.Node,
		hostname:   opt.Hostname,
		dm:         opt.DM,
		log:        logger,
		statfs:     syscall.Statfs,
		after:      time.After,
		hostLabels: []string{opt.Node},
		stuck:      map[probeKey]bool{},
		disks:      map[string]diskStat{},
		taps:       map[string]netStat{},
		dmMap:      map[string]string{},
	}
	for i, res := range pressureResources {
		r.pressureLabels[i][0] = []string{opt.Node, res, "some"}
		r.pressureLabels[i][1] = []string{opt.Node, res, "full"}
	}
	return r
}

// Read reads the host, its VMs and its storages. It fails only if
// /proc/stat or /proc/meminfo cannot be read, if /etc/pve is not mounted,
// or if ctx ends.
func (r *Reader) Read(ctx context.Context) ([]metric.Sample, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	defer r.endRead()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var st syscall.Stat_t
	if err := syscall.Stat(r.root+"/etc/pve/.version", &st); err != nil {
		return nil, fmt.Errorf("/etc/pve is not mounted: stat %s/etc/pve/.version: %w", r.root, err)
	}
	r.out = make([]metric.Sample, 0, r.hint)
	if err := r.readHost(); err != nil {
		return nil, err
	}
	r.readDiskstats()
	r.readHostDisks()
	r.readNetwork()
	r.readStorageConfig()
	if err := r.readStorages(ctx); err != nil {
		return nil, err
	}
	if err := r.readVMs(ctx); err != nil {
		return nil, err
	}
	out := r.out
	r.hint = len(out)
	return out, nil
}

// endRead drops the state of one read.
func (r *Reader) endRead() {
	r.out = nil
	r.arena = nil
	clear(r.disks)
	clear(r.taps)
	clear(r.dmMap)
	r.dmMapOK = false
	r.mountinfoOK = false
	r.dmDevs = r.dmDevs[:0]
	clear(r.storages)
	r.storages = r.storages[:0]
	clear(r.dirWaits)
	r.dirWaits = r.dirWaits[:0]
}

// add appends one sample. labels can be shared by more samples.
func (r *Reader) add(d *metric.Desc, v float64, labels []string) {
	r.out = append(r.out, metric.Sample{Desc: d, Labels: labels, Value: v})
}

// labels returns a slice with the given values. The slices of one read come
// from a few large blocks, which saves allocations.
func (r *Reader) labels(values ...string) []string {
	n := len(values)
	if cap(r.arena)-len(r.arena) < n {
		r.arena = make([]string, 0, max(1024, n))
	}
	start := len(r.arena)
	r.arena = append(r.arena, values...)
	return r.arena[start:len(r.arena):len(r.arena)]
}

func boolValue(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
