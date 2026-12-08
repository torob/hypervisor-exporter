// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package pve

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/torob/hypervisor-exporter/internal/devmapper"
	"github.com/torob/hypervisor-exporter/internal/health"
	"github.com/torob/hypervisor-exporter/internal/metric"
)

// storage is one section of storage.cfg of the type dir, lvm or lvmthin.
type storage struct {
	id, typ  string
	path     string // dir
	mount    string // dir: the path that must be a mount point, or ""
	vg, pool string // lvm, lvmthin
	export   bool   // a dir or lvmthin storage that this host writes
}

// readStorageConfig reads /etc/pve/storage.cfg into r.storages. A missing
// file gives no storages.
func (r *Reader) readStorageConfig() {
	data, err := r.f.read(r.root+"/etc/pve/storage.cfg", true)
	if err != nil {
		if !errors.Is(err, syscall.ENOENT) {
			r.log.Debug("cannot read the storage configuration", "error", err)
		}
		return
	}
	r.storages = parseStorageConfig(data, r.hostname, r.storages[:0])
	slices.SortFunc(r.storages, func(a, b storage) int { return strings.Compare(a.id, b.id) })
}

// parseStorageConfig parses storage.cfg and appends the dir, lvm and lvmthin
// storages to out. hostname is compared with the nodes lists.
//
// It works as the SectionConfig parser of Proxmox VE, also for a file that
// was edited by hand: a section starts with a header "<type>: <id>" at
// column 0 and ends only at an empty line. A line with only spaces or tabs
// does not end a section. In a section, a line that is not indented (also a
// section header) is ignored, and the section continues. If a property is
// set more than one time, the first valid value is used. A later section
// with the same ID replaces the earlier section.
func parseStorageConfig(b []byte, hostname string, out []storage) []storage {
	start := len(out)
	var (
		cur                                    storage
		section, keep                          bool // in a section; the section is kept
		hasDisable, disabled, hasNodes, onNode bool
		isMountpoint, path                     string
	)
	end := func() {
		if keep {
			switch cur.typ {
			case "dir":
				cur.path = path
				cur.mount = mountPath(isMountpoint, path)
				cur.export = path != ""
			case "lvmthin":
				cur.export = cur.vg != "" && cur.pool != ""
			}
			cur.export = cur.export && !disabled && onNode
			out = append(out, cur)
		}
		section, keep = false, false
	}
	for len(b) > 0 {
		var line []byte
		line, b = nextLine(b)
		t := trim(line)
		switch {
		case len(line) == 0:
			end()
		case len(t) > 0 && t[0] == '#':
		case section:
			if !keep || !isSpace(line[0]) || len(t) == 0 {
				continue
			}
			key, value := nextField(t)
			value = trim(value)
			switch string(key) {
			case "disable":
				// A boolean flag: no value means true. Proxmox VE
				// ignores an invalid value.
				v, ok := parseBool(string(value))
				if len(value) == 0 {
					v, ok = true, true
				}
				if ok && !hasDisable {
					hasDisable, disabled = true, v
				}
			case "nodes":
				if !hasNodes && len(value) > 0 {
					hasNodes, onNode = true, hasNode(string(value), hostname)
				}
			case "path":
				setOnce(&path, value)
			case "is_mountpoint":
				setOnce(&isMountpoint, value)
			case "vgname":
				setOnce(&cur.vg, value)
			case "thinpool":
				setOnce(&cur.pool, value)
			}
		default:
			typ, id, ok := sectionHeader(line)
			if !ok {
				continue
			}
			section = true
			// A later section with the same ID replaces the earlier one.
			kept := slices.DeleteFunc(out[start:], func(s storage) bool { return s.id == string(id) })
			out = out[:start+len(kept)]
			switch string(typ) {
			case "dir", "lvm", "lvmthin":
				keep = true
				cur = storage{id: string(id), typ: string(typ)}
				hasDisable, disabled, hasNodes, onNode, isMountpoint, path = false, false, false, true, "", ""
			}
		}
	}
	end()
	return out
}

// sectionHeader parses a section header "<type>: <id>" as Proxmox VE does
// (the regular expression ^(\S+):\s*(\S+)\s*$): the type starts at column
// 0, and the type and the ID are one word each.
func sectionHeader(line []byte) (typ, id []byte, ok bool) {
	if len(line) == 0 || isSpace(line[0]) {
		return nil, nil, false
	}
	first, rest := nextField(trim(line))
	id, rest = nextField(rest)
	if len(rest) > 0 {
		return nil, nil, false
	}
	if len(id) == 0 { // "<type>:<id>"
		i := bytes.LastIndexByte(first, ':')
		if i <= 0 || i == len(first)-1 {
			return nil, nil, false
		}
		return first[:i], first[i+1:], true
	}
	typ, ok = bytes.CutSuffix(first, []byte(":"))
	if !ok || len(typ) == 0 {
		return nil, nil, false
	}
	return typ, id, true
}

// setOnce sets *dst to v if *dst is empty: the first value of a property is
// used.
func setOnce(dst *string, v []byte) {
	if *dst == "" {
		*dst = string(v)
	}
}

// hasNode reports if the comma-separated list nodes has the host name.
func hasNode(nodes, hostname string) bool {
	for n := range strings.SplitSeq(nodes, ",") {
		if n = strings.TrimSpace(n); n != "" && n == hostname {
			return true
		}
	}
	return false
}

// mountPath returns the path that must be a mount point, from the value of
// is_mountpoint (as the Proxmox VE dir plugin): a true boolean means the
// storage path, a false boolean or no value means no check, and any other
// value is the path.
func mountPath(isMountpoint, path string) string {
	if v, ok := parseBool(isMountpoint); ok {
		if v {
			return path
		}
		return ""
	}
	return isMountpoint
}

// parseBool parses a boolean value as Proxmox VE does: 1, on, yes or true;
// 0, off, no or false (any case).
func parseBool(s string) (value, ok bool) {
	switch strings.ToLower(s) {
	case "1", "on", "yes", "true":
		return true, true
	case "0", "off", "no", "false":
		return false, true
	}
	return false, false
}

// dirProbeTimeout is the time limit of one probe of a dir storage (statfs and
// mount check). The limit does not depend on the read context.
const dirProbeTimeout = 5 * time.Second

// dirProbe is the result of the statfs and the mount check of a dir storage.
type dirProbe struct {
	capacity, used float64
	// state is "ok" or "missing". It is "" after another statfs error (in
	// err): then the storage has no series.
	state string
	err   error
	// mount is the mount path with resolved symlinks, as a path in the
	// root. It is "" if the probe had no mount path, if the mount path does
	// not exist, or if it is not in the root.
	mount string
}

// probeDir does the statfs of the dir storage path. If mountPath is not "",
// it also resolves the symlinks of mountPath for the mount check. Both paths
// are absolute paths in the reader root. It runs in its own goroutine, so it
// uses only fields of r that do not change after New.
func (r *Reader) probeDir(path, mountPath string) dirProbe {
	var st syscall.Statfs_t
	if err := r.statfs(r.root+path, &st); err != nil {
		if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ENOTDIR) {
			return dirProbe{state: "missing"}
		}
		return dirProbe{err: err}
	}
	bsize := float64(st.Bsize)
	p := dirProbe{
		capacity: float64(st.Blocks) * bsize,
		used:     float64(st.Blocks-st.Bfree) * bsize,
		state:    "ok",
	}
	if mountPath != "" {
		p.mount = resolveIn(r.root, mountPath)
	}
	return p
}

// resolveIn resolves the symlinks of path (an absolute path in root), as
// Proxmox VE does with realpath before the mount check. It returns the result
// as a path in root, or "" if the path does not exist or the result is not in
// root. root is "" for the real root.
func resolveIn(root, path string) string {
	p, err := filepath.EvalSymlinks(root + path)
	if err != nil {
		return ""
	}
	if root == "" {
		return p
	}
	base, err := filepath.EvalSymlinks(root)
	if err != nil {
		return ""
	}
	rel, err := filepath.Rel(base, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return ""
	}
	return filepath.Clean("/" + rel)
}

// isMounted reports if path (a path in the root with resolved symlinks) is a
// mount point in Root/proc/self/mountinfo, as Proxmox VE checks
// is_mountpoint with the mount table. The reader reads the file at most one
// time for each read, and only when a storage needs it.
func (r *Reader) isMounted(path string) bool {
	if path == "" {
		return false
	}
	if !r.mountinfoOK {
		r.mountinfoOK = true
		data, err := r.f.read(r.root+"/proc/self/mountinfo", true)
		if err != nil {
			r.log.Debug("cannot read the mount table", "error", err)
		}
		r.mountinfo = append(r.mountinfo[:0], data...)
	}
	for b := r.mountinfo; len(b) > 0; {
		var line []byte
		line, b = nextLine(b)
		mp, _ := nextField(skipFields(line, 4))
		if string(unescapeOctal(mp)) == path {
			return true
		}
	}
	return false
}

// unescapeOctal decodes the octal escapes "\ooo" that the kernel writes in
// the mount table for a space ("\040"), a tab, a newline and a backslash.
func unescapeOctal(b []byte) []byte {
	if bytes.IndexByte(b, '\\') < 0 {
		return b
	}
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); i++ {
		if b[i] == '\\' && i+3 < len(b) && b[i+1] >= '0' && b[i+1] <= '3' && isOctal(b[i+2]) && isOctal(b[i+3]) {
			out = append(out, (b[i+1]-'0')<<6|(b[i+2]-'0')<<3|(b[i+3]-'0'))
			i += 3
			continue
		}
		out = append(out, b[i])
	}
	return out
}

func isOctal(c byte) bool { return c >= '0' && c <= '7' }

// probeKey is the key of a dir probe: the storage path and the mount path
// (or ""), as paths in the root.
type probeKey struct{ path, mount string }

// dirKey returns the probe key of a dir storage.
func dirKey(s *storage) probeKey {
	k := probeKey{path: filepath.Clean("/" + s.path)}
	if m := filepath.Clean("/" + s.mount); s.mount != "" && m != "/" {
		k.mount = m // "/" is always a mount point
	}
	return k
}

// dirWait is the probe of one storage in a read.
type dirWait struct {
	key  probeKey
	src  int           // the index of the wait with the probe; -1: the key is stuck
	ch   chan dirProbe // the probe of this wait, if src is its own index
	p    dirProbe      // the result, if done
	done bool
}

// probeDirs starts the probes of all dir storages that this host writes at
// the same time, each in its own goroutine, and waits for them until
// dirProbeTimeout after the start. It stops waiting when ctx ends, and then
// returns ctx.Err(). r.dirWaits[i] is the probe of r.storages[i].
//
// A probe that does not return in time (for example on a hung NFS mount)
// blocks only its own goroutine: its key is marked as stuck, and the reader
// starts no new probe of the key until that probe returns. So at most one
// goroutine waits for each key. Storages with the same key share one probe.
func (r *Reader) probeDirs(ctx context.Context) error {
	waits := r.dirWaits[:0]
	started := false
	for i := range r.storages {
		s := &r.storages[i]
		w := dirWait{src: -1}
		if s.export && s.typ == "dir" {
			w.key = dirKey(s)
			r.stuckMu.Lock()
			stuck := r.stuck[w.key]
			r.stuckMu.Unlock()
			for j := range waits {
				if waits[j].ch != nil && waits[j].key == w.key {
					w.src = j
				}
			}
			if !stuck && w.src < 0 {
				w.src, w.ch, started = i, make(chan dirProbe, 1), true
				go func(k probeKey, ch chan<- dirProbe) { ch <- r.probeDir(k.path, k.mount) }(w.key, w.ch)
			}
		}
		waits = append(waits, w)
	}
	r.dirWaits = waits
	if !started {
		return nil
	}
	timeout := r.after(dirProbeTimeout)
	var err error
	expired := false
	for i := range waits {
		w := &waits[i]
		if w.ch == nil {
			continue
		}
		if !expired && err == nil {
			select {
			case w.p = <-w.ch:
				w.done = true
			case <-timeout:
				expired = true
			case <-ctx.Done():
				err = ctx.Err()
			}
		}
		if !w.done {
			select {
			case w.p = <-w.ch:
				w.done = true
			default:
				r.markStuck(w.key, w.ch)
			}
		}
	}
	return err
}

// markStuck marks the probe key as stuck until the probe sends to ch.
func (r *Reader) markStuck(key probeKey, ch <-chan dirProbe) {
	r.stuckMu.Lock()
	r.stuck[key] = true
	r.stuckMu.Unlock()
	go func() {
		<-ch
		r.stuckMu.Lock()
		delete(r.stuck, key)
		r.stuckMu.Unlock()
	}()
	r.log.Warn("a dir storage does not respond", "path", key.path, "timeout", dirProbeTimeout)
}

// thinResult is the state of one lvmthin storage.
type thinResult struct {
	pool devmapper.ThinPool
	err  error
}

// readStorages writes the series of the dir and lvmthin storages, sorted by
// storage ID.
func (r *Reader) readStorages(ctx context.Context) error {
	thin := r.readThinPools()
	if err := r.probeDirs(ctx); err != nil {
		return err
	}
	for i := range r.storages {
		s := &r.storages[i]
		if !s.export {
			continue
		}
		switch s.typ {
		case "dir":
			r.writeDir(s, &r.dirWaits[i])
		case "lvmthin":
			if tr, ok := thin[s.id]; ok {
				r.writeThin(s, tr)
			}
		}
	}
	return nil
}

// readThinPools reads the thin pools of the lvmthin storages. On an error
// other than ErrNoDevice, it returns no pools and logs one warning (again
// only when the error text changes).
func (r *Reader) readThinPools() map[string]thinResult {
	var m map[string]thinResult
	for i := range r.storages {
		s := &r.storages[i]
		if !s.export || s.typ != "lvmthin" || r.dm == nil {
			continue
		}
		pool, err := r.dm.ThinPool(devmapper.Name(s.vg, s.pool) + "-tpool")
		if err != nil && !errors.Is(err, devmapper.ErrNoDevice) {
			if msg := err.Error(); msg != r.dmErr {
				r.dmErr = msg
				r.log.Warn("cannot read the thin pools; the lvmthin storages have no series", "error", err)
			}
			return nil
		}
		if m == nil {
			m = map[string]thinResult{}
		}
		m[s.id] = thinResult{pool, err}
	}
	r.dmErr = ""
	return m
}

func (r *Reader) writeThin(s *storage, tr thinResult) {
	l := r.labels(r.node, s.id, "lvmthin")
	if tr.err != nil {
		r.add(metric.StorageHealth, float64(health.Critical), r.labels(r.node, s.id, "lvmthin", "missing"))
		return
	}
	p := tr.pool
	v, state := thinHealth(p.Mode)
	if state != "fail" {
		block := float64(p.DataBlockSectors) * sector
		r.add(metric.StorageCapacityBytes, float64(p.DataTotal)*block, l)
		r.add(metric.StorageUsedBytes, float64(p.DataUsed)*block, l)
		r.add(metric.StorageMetadataCapacityBytes, float64(p.MetaTotal)*4096, l)
		r.add(metric.StorageMetadataUsedBytes, float64(p.MetaUsed)*4096, l)
	}
	r.add(metric.StorageHealth, float64(v), r.labels(r.node, s.id, "lvmthin", state))
}

// thinHealth converts a thin-pool mode to a health value and state text. A
// mode that is not known counts as fail.
func thinHealth(mode string) (health.Value, string) {
	switch strings.ToLower(mode) {
	case "rw":
		return health.OK, "rw"
	case "ro":
		return health.Critical, "ro"
	case "out_of_data_space":
		return health.Critical, "out_of_data_space"
	}
	return health.Critical, "fail"
}

// writeDir writes the series of a dir storage from its probe w.
func (r *Reader) writeDir(s *storage, w *dirWait) {
	if w.src < 0 || !r.dirWaits[w.src].done {
		r.add(metric.StorageHealth, float64(health.Critical), r.labels(r.node, s.id, "dir", "not_responding"))
		return
	}
	p := r.dirWaits[w.src].p
	if p.state == "ok" && w.key.mount != "" && !r.isMounted(p.mount) {
		p.state = "not_mounted"
	}
	switch p.state {
	case "":
		r.log.Debug("cannot read a dir storage", "storage", s.id, "error", p.err)
	case "ok":
		l := r.labels(r.node, s.id, "dir")
		r.add(metric.StorageCapacityBytes, p.capacity, l)
		r.add(metric.StorageUsedBytes, p.used, l)
		r.add(metric.StorageHealth, float64(health.OK), r.labels(r.node, s.id, "dir", p.state))
	default:
		r.add(metric.StorageHealth, float64(health.Critical), r.labels(r.node, s.id, "dir", p.state))
	}
}
