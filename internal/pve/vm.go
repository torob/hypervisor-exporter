// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package pve

import (
	"bytes"
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/torob/hypervisor-exporter/internal/devmapper"
	"github.com/torob/hypervisor-exporter/internal/metric"
)

const defaultMemoryMiB = 512

// vmDisk is one disk of a VM configuration.
type vmDisk struct {
	key, storage, volume string
	size                 float64 // bytes, from size=
	hasSize              bool
}

// vmConfig is the data of one qemu-server configuration file.
type vmConfig struct {
	name, ostype          string
	cores, sockets, vcpus uint64
	memMiB                uint64
	disks                 []vmDisk
	nets                  []string // keys, for example "net0"
	snapshots             int
	oldest                int64 // the oldest snaptime
	hasOldest             bool
	onboot                bool // onboot: the VM starts when the host starts
	template              bool // template: the VM is a template
}

// cpuCount returns vcpus, else cores * sockets (default 1 each).
func (c *vmConfig) cpuCount() uint64 {
	if c.vcpus > 0 {
		return c.vcpus
	}
	return max(c.cores, 1) * max(c.sockets, 1)
}

// parse parses a VM configuration. It reads only the main section, counts
// the snapshot sections and finds the oldest snaptime.
func (c *vmConfig) parse(b []byte) {
	*c = vmConfig{disks: c.disks[:0], nets: c.nets[:0], memMiB: defaultMemoryMiB}
	snapshot := false // in a snapshot section
	for main := true; len(b) > 0; {
		var line []byte
		line, b = nextLine(b)
		if len(line) == 0 || line[0] == '#' {
			continue
		}
		if line[0] == '[' {
			main = false
			end := bytes.IndexByte(line, ']')
			if end < 0 {
				snapshot = false
				continue
			}
			name := line[1:end]
			snapshot = len(name) > 0 && string(name) != "PENDING" && !bytes.HasPrefix(name, []byte("special:"))
			if snapshot {
				c.snapshots++
			}
			continue
		}
		key, value, ok := keyValue(line)
		if !ok {
			continue
		}
		if !main {
			if snapshot && string(key) == "snaptime" {
				if t, ok := parseInt(value); ok && (!c.hasOldest || t < c.oldest) {
					c.oldest, c.hasOldest = t, true
				}
			}
			continue
		}
		c.parseKey(key, value)
	}
}

func (c *vmConfig) parseKey(key, value []byte) {
	switch string(key) {
	case "name":
		c.name = string(value)
	case "ostype":
		c.ostype = string(value)
	case "cores":
		c.cores, _ = parseUint(value)
	case "sockets":
		c.sockets, _ = parseUint(value)
	case "vcpus":
		c.vcpus, _ = parseUint(value)
	case "memory":
		if v, ok := parseMemory(value); ok {
			c.memMiB = v
		}
	case "onboot":
		c.onboot, _ = parseBool(string(value))
	case "template":
		c.template, _ = parseBool(string(value))
	default:
		switch {
		case isKey(key, "net"):
			c.nets = append(c.nets, string(key))
		case isKey(key, "scsi"), isKey(key, "virtio"), isKey(key, "sata"), isKey(key, "ide"):
			if d, ok := parseDrive(value); ok {
				d.key = string(key)
				c.disks = append(c.disks, d)
			}
		}
	}
}

// isKey reports if key is prefix followed by one or more digits.
func isKey(key []byte, prefix string) bool {
	rest, ok := bytes.CutPrefix(key, []byte(prefix))
	if !ok {
		return false
	}
	_, ok = parseUint(rest)
	return ok
}

// parseMemory parses "4096" or "current=4096" (MiB).
func parseMemory(b []byte) (uint64, bool) {
	if v, ok := parseUint(b); ok {
		return v, true
	}
	for len(b) > 0 {
		var part []byte
		part, b, _ = bytes.Cut(b, []byte(","))
		if v, ok := bytes.CutPrefix(trim(part), []byte("current=")); ok {
			return parseUint(v)
		}
	}
	return 0, false
}

// parseDrive parses the value of a disk key, for example
// "local-lvm:vm-100-disk-0,iothread=1,size=32G". It returns false for a
// value without "<storage>:<volume>", for "none" and for a CD-ROM drive.
func parseDrive(b []byte) (vmDisk, bool) {
	var d vmDisk
	var file []byte
	for len(b) > 0 {
		var part []byte
		part, b, _ = bytes.Cut(b, []byte(","))
		k, v, hasValue := bytes.Cut(part, []byte("="))
		switch {
		case !hasValue:
			if file == nil {
				file = part
			}
		case string(k) == "file":
			file = v
		case string(k) == "media":
			if string(v) == "cdrom" {
				return d, false
			}
		case string(k) == "size":
			d.size, d.hasSize = parseSize(string(v))
		}
	}
	storage, volume, ok := bytes.Cut(file, []byte(":"))
	if !ok || len(storage) == 0 || len(volume) == 0 || bytes.IndexByte(storage, '/') >= 0 {
		return d, false
	}
	d.storage, d.volume = string(storage), string(volume)
	return d, true
}

// parseSize parses a disk size: a number with an optional K, M, G or T unit
// (base 1024). A number without a unit is bytes.
func parseSize(s string) (float64, bool) {
	mult := 1.0
	if n := len(s); n > 0 {
		switch s[n-1] {
		case 'K':
			mult = 1 << 10
		case 'M':
			mult = 1 << 20
		case 'G':
			mult = 1 << 30
		case 'T':
			mult = 1 << 40
		}
		if mult != 1 {
			s = s[:n-1]
		}
	}
	// The number is digits with an optional fraction, as in Proxmox VE.
	digits, frac, hasFrac := strings.Cut(s, ".")
	if _, ok := parseUint([]byte(digits)); !ok {
		return 0, false
	}
	if _, ok := parseUint([]byte(frac)); hasFrac && !ok {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v < 0 {
		return 0, false
	}
	return v * mult, true
}

// vmIDFromName returns the VMID of a configuration file name "<vmid>.conf".
func vmIDFromName(name string) (uint64, bool) {
	id, ok := strings.CutSuffix(name, ".conf")
	if !ok || len(id) > 9 || (len(id) > 1 && id[0] == '0') {
		return 0, false
	}
	v, ok := parseUint([]byte(id))
	return v, ok && v > 0
}

// readVMs writes the series of the VMs in /etc/pve/qemu-server, sorted by
// VMID.
func (r *Reader) readVMs(ctx context.Context) error {
	dir := r.root + "/etc/pve/qemu-server/"
	names, err := r.f.dirNames(dir, r.names)
	r.names = names
	if err != nil {
		r.log.Debug("cannot read the VM configurations", "error", err)
		return nil
	}
	ids := r.ids[:0]
	for _, n := range names {
		if id, ok := vmIDFromName(n); ok {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	r.ids = ids
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		r.readVM(dir, strconv.FormatUint(id, 10))
	}
	return nil
}

// readVM writes the series of one VM. A VM whose file disappears is
// skipped.
func (r *Reader) readVM(dir, id string) {
	data, err := r.f.read(dir+id+".conf", true)
	if err != nil {
		return
	}
	c := &r.vm
	c.parse(data)
	name := c.name
	if name == "" {
		name = "VM " + id
	}
	pid, start, running := r.vmProcess(id)

	l := r.labels(r.node, name, id)
	r.add(metric.VMInfo, 1, r.labels(r.node, name, id, c.ostype))
	if !c.template {
		r.add(metric.VMAutostartEnabled, boolValue(c.onboot), l)
	}
	r.add(metric.VMRunning, boolValue(running), l)
	if running {
		r.add(metric.VMBootTimeSeconds, float64(r.btime)+float64(start)/userHZ, l)
	}
	r.add(metric.VMSnapshots, float64(c.snapshots), l)
	if c.hasOldest {
		r.add(metric.VMSnapshotOldestTimestampSeconds, float64(c.oldest), l)
	}
	r.add(metric.VMCPUCount, float64(c.cpuCount()), l)
	r.add(metric.VMMemoryAssignedBytes, float64(c.memMiB)*(1<<20), l)
	if running {
		r.readCgroup(id, name, l)
		r.readCPUReady(pid, l)
	}

	slices.SortFunc(c.disks, func(a, b vmDisk) int { return strings.Compare(a.key, b.key) })
	for i := range c.disks {
		r.writeVMDisk(&c.disks[i], name, id, running)
	}
	slices.Sort(c.nets)
	for _, n := range c.nets {
		st, ok := r.taps["tap"+id+"i"+n[len("net"):]]
		if !ok {
			continue
		}
		nl := r.labels(r.node, name, id, n)
		// The tap interface sends what the VM receives.
		r.add(metric.VMNetworkReceiveBytesTotal, float64(st.txBytes), nl)
		r.add(metric.VMNetworkTransmitBytesTotal, float64(st.rxBytes), nl)
		r.add(metric.VMNetworkReceivePacketsTotal, float64(st.txPackets), nl)
		r.add(metric.VMNetworkTransmitPacketsTotal, float64(st.rxPackets), nl)
		r.add(metric.VMNetworkReceiveDropsTotal, float64(st.txDrop), nl)
		r.add(metric.VMNetworkTransmitDropsTotal, float64(st.rxDrop), nl)
	}
}

// vmProcess returns the QEMU process of a VM: its pid and start time (clock
// ticks after boot). The VM runs if the pid file exists, the process is in
// the cgroup of the VM (a stale pid file can have the PID of another
// process now), and /proc/<pid>/stat exists.
func (r *Reader) vmProcess(id string) (pid string, start uint64, running bool) {
	data, err := r.f.read(r.root+"/run/qemu-server/"+id+".pid", false)
	if err != nil {
		return "", 0, false
	}
	p, ok := parseUint(trim(data))
	if !ok || p == 0 {
		return "", 0, false
	}
	pid = strconv.FormatUint(p, 10)
	data, err = r.f.read(r.root+"/proc/"+pid+"/cgroup", false)
	if err != nil || !inVMScope(data, id) {
		return "", 0, false
	}
	data, err = r.f.read(r.root+"/proc/"+pid+"/stat", false)
	if err != nil {
		return "", 0, false
	}
	start, _ = parseStartTime(data)
	return pid, start, true
}

// inVMScope reports if the /proc/<pid>/cgroup data has the cgroup of the VM
// id: "/qemu.slice/<id>.scope".
func inVMScope(cgroup []byte, id string) bool {
	return bytes.Contains(cgroup, []byte("/qemu.slice/"+id+".scope"))
}

// parseStartTime returns field 22 (starttime) of /proc/<pid>/stat. The
// fields are counted after the last ")", because the command name can have
// spaces and ")".
func parseStartTime(b []byte) (uint64, bool) {
	i := bytes.LastIndexByte(b, ')')
	if i < 0 {
		return 0, false
	}
	f, _ := nextField(skipFields(b[i+1:], 19))
	return parseUint(f)
}

// readCgroup writes the series from the cgroup of a running VM.
func (r *Reader) readCgroup(id, name string, l []string) {
	dir := r.root + "/sys/fs/cgroup/qemu.slice/" + id + ".scope/"
	if data, err := r.f.read(dir+"cpu.stat", false); err == nil {
		usage, throttled, hasUsage, hasThrottled := parseCPUStat(data)
		if hasUsage {
			r.add(metric.VMCPUUsedSecondsTotal, float64(usage)/1e6, l)
		}
		if hasThrottled {
			r.add(metric.VMCPULimitedSecondsTotal, float64(throttled)/1e6, l)
		}
	}
	if v, ok := r.readUint(dir + "memory.current"); ok {
		r.add(metric.VMMemoryUsedBytes, float64(v), l)
	}
	if v, ok := r.readUint(dir + "memory.swap.current"); ok {
		r.add(metric.VMMemorySwappedBytes, float64(v), l)
	}
	for _, res := range pressureResources {
		data, err := r.f.read(dir+res+".pressure", false)
		if err != nil {
			continue
		}
		p := parsePressure(data)
		if p.hasSome {
			r.add(metric.VMPressureStallSecondsTotal, float64(p.some)/1e6, r.labels(r.node, name, id, res, "some"))
		}
		if p.hasFull {
			r.add(metric.VMPressureStallSecondsTotal, float64(p.full)/1e6, r.labels(r.node, name, id, res, "full"))
		}
	}
}

// parseCPUStat returns usage_usec and throttled_usec of a cgroup cpu.stat.
func parseCPUStat(b []byte) (usage, throttled uint64, hasUsage, hasThrottled bool) {
	for len(b) > 0 {
		var line []byte
		line, b = nextLine(b)
		key, value := nextField(line)
		switch string(key) {
		case "usage_usec":
			usage, hasUsage = parseUint(trim(value))
		case "throttled_usec":
			throttled, hasThrottled = parseUint(trim(value))
		}
	}
	return usage, throttled, hasUsage, hasThrottled
}

// readCPUReady writes the run delay of the vCPU threads ("CPU <n>/KVM") of
// a QEMU process.
func (r *Reader) readCPUReady(pid string, l []string) {
	dir := r.root + "/proc/" + pid + "/task/"
	tasks, err := r.f.dirNames(dir, r.tasks)
	r.tasks = tasks
	if err != nil {
		return
	}
	var sum uint64
	found := false
	for _, tid := range tasks {
		comm, err := r.f.read(dir+tid+"/comm", false)
		if err != nil || !isVCPUThread(trim(comm)) {
			continue
		}
		data, err := r.f.read(dir+tid+"/schedstat", false)
		if err != nil {
			continue
		}
		f, _ := nextField(skipFields(data, 1))
		if v, ok := parseUint(trim(f)); ok {
			sum += v
			found = true
		}
	}
	if found {
		r.add(metric.VMCPUReadySecondsTotal, float64(sum)/1e9, l)
	}
}

// isVCPUThread reports if comm is "CPU <n>/KVM".
func isVCPUThread(comm []byte) bool {
	n, ok := bytes.CutPrefix(comm, []byte("CPU "))
	if !ok {
		return false
	}
	n, ok = bytes.CutSuffix(n, []byte("/KVM"))
	if !ok {
		return false
	}
	_, ok = parseUint(n)
	return ok
}

// writeVMDisk writes the series of one VM disk. A disk of a running VM on an
// lvm or lvmthin storage uses its device-mapper device: capacity from its
// size, I/O from diskstats. Other disks use size= and have no I/O series.
func (r *Reader) writeVMDisk(d *vmDisk, name, id string, running bool) {
	if running {
		if dev, ok := r.vmDiskDevice(d); ok {
			if sectors, ok := r.readUint(r.root + "/sys/block/" + dev + "/size"); ok {
				r.add(metric.VMDiskCapacityBytes, float64(sectors)*sector, r.labels(r.node, name, id, d.key, d.storage))
				if st, ok := r.disks[dev]; ok {
					r.addDiskStats(st, r.labels(r.node, name, id, d.key), vmDiskDescs)
				}
				return
			}
		}
	}
	if d.hasSize {
		r.add(metric.VMDiskCapacityBytes, d.size, r.labels(r.node, name, id, d.key, d.storage))
	}
}

// vmDiskDevice returns the dm-N device of a disk on an lvm or lvmthin
// storage.
func (r *Reader) vmDiskDevice(d *vmDisk) (string, bool) {
	var vg string
	for i := range r.storages {
		s := &r.storages[i]
		if s.id == d.storage {
			if s.typ == "lvm" || s.typ == "lvmthin" {
				vg = s.vg
			}
			break
		}
	}
	if vg == "" {
		return "", false
	}
	lv := d.volume
	if i := strings.LastIndexByte(lv, '/'); i >= 0 {
		lv = lv[i+1:] // a linked clone: "base-100-disk-0/vm-101-disk-0"
	}
	if !r.dmMapOK {
		r.readDMNames()
	}
	dev, ok := r.dmMap[devmapper.Name(vg, lv)]
	return dev, ok
}

// readDMNames makes the map device-mapper name -> dm-N from
// /sys/block/dm-*/dm/name.
func (r *Reader) readDMNames() {
	r.dmMapOK = true
	for _, dev := range r.dmDevs {
		data, err := r.f.read(r.root+"/sys/block/"+dev+"/dm/name", false)
		if err != nil {
			continue
		}
		if n := trim(data); len(n) > 0 {
			r.dmMap[string(n)] = dev
		}
	}
}
