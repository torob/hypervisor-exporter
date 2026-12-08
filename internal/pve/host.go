// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package pve

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/torob/hypervisor-exporter/internal/metric"
)

const (
	userHZ   = 100  // clock ticks per second in /proc
	pageSize = 4096 // bytes
	sector   = 512  // bytes
)

var pressureResources = [...]string{"cpu", "memory", "io"}

// staticInfo is the data that does not change while the host runs. Each
// part is read again at each read until it was read once.
type staticInfo struct {
	cpuModel                string
	threads, sockets, cores int     // 0 until /proc/cpuinfo was read
	mhz                     float64 // "cpu MHz" of the first processor
	freqHz                  float64 // 0 until a frequency was read
	vendor, model, serial   string
	dmiRead                 [len(dmiFiles)]bool // the DMI file was read
}

// dmiFiles are the DMI files of vendor, model and serial.
var dmiFiles = [...]string{"sys_vendor", "product_name", "product_serial"}

// loadStatic reads the parts of r.static that were not read yet:
// /proc/cpuinfo, the CPU frequency and each DMI file.
func (r *Reader) loadStatic() {
	s := &r.static
	if s.threads == 0 {
		r.loadCPUInfo()
	}
	if s.freqHz == 0 {
		cpufreq := r.root + "/sys/devices/system/cpu/cpu0/cpufreq/"
		if khz, ok := r.readUint(cpufreq + "base_frequency"); ok && khz > 0 {
			s.freqHz = float64(khz) * 1e3
		} else if khz, ok := r.readUint(cpufreq + "cpuinfo_max_freq"); ok && khz > 0 {
			s.freqHz = float64(khz) * 1e3
		} else {
			s.freqHz = s.mhz * 1e6
		}
	}
	values := [len(dmiFiles)]*string{&s.vendor, &s.model, &s.serial}
	for i, name := range dmiFiles {
		if s.dmiRead[i] {
			continue
		}
		data, err := r.f.read(r.root+"/sys/class/dmi/id/"+name, false)
		if err != nil {
			continue
		}
		*values[i] = string(trim(data))
		s.dmiRead[i] = true
	}
}

// loadCPUInfo reads /proc/cpuinfo into r.static. It changes nothing if the
// file cannot be read or has no processor.
func (r *Reader) loadCPUInfo() {
	data, err := r.f.read(r.root+"/proc/cpuinfo", true)
	if err != nil {
		r.log.Debug("cannot read the CPU information", "error", err)
		return
	}
	c, mhz := parseCPUInfo(data)
	if c.threads == 0 {
		r.log.Debug("no processor in /proc/cpuinfo")
		return
	}
	s := &r.static
	s.cpuModel, s.threads, s.sockets, s.cores, s.mhz = c.cpuModel, c.threads, c.sockets, c.cores, mhz
}

// parseCPUInfo parses /proc/cpuinfo. It also returns the "cpu MHz" value of
// the first processor.
func parseCPUInfo(b []byte) (s *staticInfo, mhz float64) {
	s = &staticInfo{}
	type core struct{ socket, core uint64 }
	sockets := map[uint64]bool{}
	cores := map[core]bool{}
	var socket uint64
	hasSocket := false
	for len(b) > 0 {
		var line []byte
		line, b = nextLine(b)
		key, value, ok := keyValue(line)
		if !ok {
			continue
		}
		switch string(key) {
		case "processor":
			s.threads++
		case "model name":
			if s.cpuModel == "" {
				s.cpuModel = string(value)
			}
		case "cpu MHz":
			if mhz == 0 {
				mhz, _ = strconv.ParseFloat(string(value), 64)
			}
		case "physical id":
			if v, ok := parseUint(value); ok {
				socket, hasSocket = v, true
				sockets[v] = true
			}
		case "core id":
			if v, ok := parseUint(value); ok && hasSocket {
				cores[core{socket, v}] = true
			}
		}
	}
	s.sockets, s.cores = len(sockets), len(cores)
	if s.threads > 0 && s.sockets == 0 {
		s.sockets = 1
	}
	if s.threads > 0 && s.cores == 0 {
		s.cores = s.threads
	}
	return s, mhz
}

// readUint reads a single-record file with one decimal number.
func (r *Reader) readUint(path string) (uint64, bool) {
	data, err := r.f.read(path, false)
	if err != nil {
		return 0, false
	}
	return parseUint(trim(data))
}

// readString reads a file with one text value and trims it.
func (r *Reader) readString(path string) string {
	data, err := r.f.read(path, false)
	if err != nil {
		return ""
	}
	return string(trim(data))
}

// cpuStat is the data of /proc/stat.
type cpuStat struct {
	used  uint64 // ticks: user, nice, system, irq, softirq and steal
	btime uint64
}

// parseStat parses /proc/stat.
func parseStat(b []byte) (cpuStat, error) {
	var s cpuStat
	hasCPU, hasBtime := false, false
	for len(b) > 0 && (!hasCPU || !hasBtime) {
		var line []byte
		line, b = nextLine(b)
		switch {
		case bytes.HasPrefix(line, []byte("cpu ")):
			var v [8]uint64 // user nice system idle iowait irq softirq steal
			if parseUints(line[4:], v[:]) < 7 {
				return s, errors.New("parse /proc/stat: bad cpu line")
			}
			s.used = v[0] + v[1] + v[2] + v[5] + v[6] + v[7]
			hasCPU = true
		case bytes.HasPrefix(line, []byte("btime ")):
			v, ok := parseUint(trim(line[6:]))
			if !ok {
				return s, errors.New("parse /proc/stat: bad btime line")
			}
			s.btime, hasBtime = v, true
		}
	}
	if !hasCPU || !hasBtime {
		return s, errors.New("parse /proc/stat: no cpu or btime line")
	}
	return s, nil
}

// memInfo is the data of /proc/meminfo in bytes.
type memInfo struct {
	total, free, available, swapTotal, swapFree uint64
}

// parseMeminfo parses /proc/meminfo.
func parseMeminfo(b []byte) (memInfo, error) {
	var m memInfo
	found := 0
	for len(b) > 0 && found < 5 {
		var line []byte
		line, b = nextLine(b)
		key, value, ok := keyValue(line)
		if !ok {
			continue
		}
		var dst *uint64
		switch string(key) {
		case "MemTotal":
			dst = &m.total
		case "MemFree":
			dst = &m.free
		case "MemAvailable":
			dst = &m.available
		case "SwapTotal":
			dst = &m.swapTotal
		case "SwapFree":
			dst = &m.swapFree
		default:
			continue
		}
		num, unit := nextField(value)
		v, ok := parseUint(num)
		if !ok {
			return m, fmt.Errorf("parse /proc/meminfo: bad %s line", key)
		}
		if string(trim(unit)) == "kB" {
			v *= 1024
		}
		*dst = v
		found++
	}
	if found < 5 {
		return m, errors.New("parse /proc/meminfo: missing lines")
	}
	return m, nil
}

// readHost writes the host series that do not come from diskstats or
// net/dev.
func (r *Reader) readHost() error {
	data, err := r.f.read(r.root+"/proc/stat", true)
	if err != nil {
		return err
	}
	cs, err := parseStat(data)
	if err != nil {
		return err
	}
	data, err = r.f.read(r.root+"/proc/meminfo", true)
	if err != nil {
		return err
	}
	mem, err := parseMeminfo(data)
	if err != nil {
		return err
	}
	r.btime = cs.btime

	r.loadStatic()
	s := &r.static
	hl := r.hostLabels
	r.add(metric.HostInfo, 1, r.labels(r.node, "proxmox", r.readVersion(), s.vendor, s.model, s.serial, s.cpuModel))
	r.add(metric.HostBootTimeSeconds, float64(cs.btime), hl)
	if s.threads > 0 {
		r.add(metric.HostCPUCount, float64(s.threads), hl)
		r.add(metric.HostCPUSockets, float64(s.sockets), hl)
		r.add(metric.HostCPUCores, float64(s.cores), hl)
		r.add(metric.HostCPUThreads, float64(s.threads), hl)
	}
	if s.freqHz > 0 {
		r.add(metric.HostCPUFrequencyHertz, s.freqHz, hl)
	}
	r.add(metric.HostCPUUsedSecondsTotal, float64(cs.used)/userHZ, hl)
	for i, res := range pressureResources {
		data, err := r.f.read(r.root+"/proc/pressure/"+res, false)
		if err != nil {
			continue
		}
		p := parsePressure(data)
		if p.hasSome {
			r.add(metric.HostPressureStallSecondsTotal, float64(p.some)/1e6, r.pressureLabels[i][0])
		}
		if p.hasFull {
			r.add(metric.HostPressureStallSecondsTotal, float64(p.full)/1e6, r.pressureLabels[i][1])
		}
	}

	r.add(metric.HostMemoryTotalBytes, float64(mem.total), hl)
	used, cache := memoryTypes(mem)
	r.add(metric.HostMemoryBytes, used, r.labels(r.node, "used"))
	r.add(metric.HostMemoryBytes, cache, r.labels(r.node, "cache"))
	r.add(metric.HostMemoryBytes, float64(mem.free), r.labels(r.node, "free"))
	if v, ok := r.readUint(r.root + "/sys/kernel/mm/ksm/pages_sharing"); ok {
		r.add(metric.HostMemorySharingSavedBytes, float64(v)*pageSize, hl)
	}
	r.add(metric.HostMemorySwapTotalBytes, float64(mem.swapTotal), hl)
	r.add(metric.HostMemorySwapUsedBytes, float64(mem.swapTotal)-float64(mem.swapFree), hl)
	if data, err := r.f.read(r.root+"/proc/vmstat", true); err == nil {
		in, out, ok := parseVmstat(data)
		if ok {
			r.add(metric.HostMemorySwapInBytesTotal, float64(in)*pageSize, hl)
			r.add(metric.HostMemorySwapOutBytesTotal, float64(out)*pageSize, hl)
		}
	}
	return nil
}

// memoryTypes returns the used and cache memory in bytes: cache =
// MemAvailable - MemFree, used = MemTotal - MemFree - cache. With free =
// MemFree, the three types add up to MemTotal. No value is negative.
func memoryTypes(m memInfo) (used, cache float64) {
	cache = max(0, float64(m.available)-float64(m.free))
	used = max(0, float64(m.total)-float64(m.free)-cache)
	return used, cache
}

// parseVmstat returns pswpin and pswpout from /proc/vmstat.
func parseVmstat(b []byte) (in, out uint64, ok bool) {
	hasIn, hasOut := false, false
	for len(b) > 0 && (!hasIn || !hasOut) {
		var line []byte
		line, b = nextLine(b)
		key, value := nextField(line)
		switch string(key) {
		case "pswpin":
			in, hasIn = parseUint(trim(value))
		case "pswpout":
			out, hasOut = parseUint(trim(value))
		}
	}
	return in, out, hasIn && hasOut
}

// readVersion returns the pve-manager version from pvecfg.pm, or "".
func (r *Reader) readVersion() string {
	data, err := r.f.read(r.root+"/usr/share/perl5/PVE/pvecfg.pm", true)
	if err != nil {
		return ""
	}
	return parseVersion(data)
}

// parseVersion finds "sub version { return '<v>'; }" in pvecfg.pm.
func parseVersion(b []byte) string {
	key := []byte("sub version")
	for {
		i := bytes.Index(b, key)
		if i < 0 {
			return ""
		}
		b = b[i+len(key):]
		rest := bytes.TrimLeft(b, " \t\r\n")
		if len(rest) == 0 || rest[0] != '{' {
			continue // for example "sub version_text"
		}
		rest = bytes.TrimLeft(rest[1:], " \t\r\n")
		rest, ok := bytes.CutPrefix(rest, []byte("return"))
		if !ok {
			return ""
		}
		rest = bytes.TrimLeft(rest, " \t\r\n")
		if len(rest) == 0 || (rest[0] != '\'' && rest[0] != '"') {
			return ""
		}
		end := bytes.IndexByte(rest[1:], rest[0])
		if end < 0 {
			return ""
		}
		return string(rest[1 : 1+end])
	}
}

// diskStat is one row of /proc/diskstats.
type diskStat struct {
	reads, readSectors, readMs    uint64
	writes, writeSectors, writeMs uint64
}

// readDiskstats reads /proc/diskstats into r.disks.
func (r *Reader) readDiskstats() {
	data, err := r.f.read(r.root+"/proc/diskstats", true)
	if err != nil {
		r.log.Debug("cannot read the disk statistics", "error", err)
		return
	}
	parseDiskstats(data, r.disks)
}

// parseDiskstats parses /proc/diskstats into m.
func parseDiskstats(b []byte, m map[string]diskStat) {
	for len(b) > 0 {
		var line []byte
		line, b = nextLine(b)
		name, rest := nextField(skipFields(line, 2))
		var v [8]uint64
		if len(name) == 0 || parseUints(rest, v[:]) < 8 {
			continue
		}
		m[string(name)] = diskStat{
			reads: v[0], readSectors: v[2], readMs: v[3],
			writes: v[4], writeSectors: v[6], writeMs: v[7],
		}
	}
}

// hostDisk reports if the /sys/block entry name can be a host disk.
func hostDisk(name string) bool {
	for _, p := range [...]string{"loop", "zram", "dm-", "ram"} {
		if strings.HasPrefix(name, p) {
			return false
		}
	}
	return true
}

// readHostDisks writes the host disk series: the /sys/block entries with a
// device link that are not virtual (hostDisk) and not removable. It also
// keeps the dm-* entries of /sys/block for the VM disks.
func (r *Reader) readHostDisks() {
	block := r.root + "/sys/block/"
	names, err := r.f.dirNames(block, r.names)
	r.names = names
	if err != nil {
		r.log.Debug("cannot read the block devices", "error", err)
		return
	}
	var disks []string
	for _, n := range names {
		switch {
		case strings.HasPrefix(n, "dm-"):
			r.dmDevs = append(r.dmDevs, n)
		case hostDisk(n) && exists(block+n+"/device") && !r.removable(block+n):
			disks = append(disks, n)
		}
	}
	slices.Sort(disks)
	for _, d := range disks {
		dir := block + d
		sectors, ok := r.readUint(dir + "/size")
		if ok {
			r.add(metric.HostDiskCapacityBytes, float64(sectors)*sector,
				r.labels(r.node, d, r.readString(dir+"/device/model")))
		}
		dl := r.labels(r.node, d)
		if st, ok := r.disks[d]; ok {
			r.addDiskStats(st, dl, hostDiskDescs)
		}
		if data, err := r.f.read(dir+"/device/ioerr_cnt", false); err == nil {
			if v, ok := parseHex(trim(data)); ok {
				r.add(metric.HostDiskIOErrorsTotal, float64(v), dl)
			}
		}
	}
}

// removable reports if the block device in the sysfs directory dir is
// removable (a CD-ROM drive, a USB stick). A missing file means no.
func (r *Reader) removable(dir string) bool {
	v, ok := r.readUint(dir + "/removable")
	return ok && v == 1
}

// diskDescs are the six I/O metrics of a disk.
type diskDescs struct {
	reads, writes, readBytes, writtenBytes, readTime, writeTime *metric.Desc
}

var (
	hostDiskDescs = diskDescs{
		metric.HostDiskReadsCompletedTotal, metric.HostDiskWritesCompletedTotal,
		metric.HostDiskReadBytesTotal, metric.HostDiskWrittenBytesTotal,
		metric.HostDiskReadTimeSecondsTotal, metric.HostDiskWriteTimeSecondsTotal,
	}
	vmDiskDescs = diskDescs{
		metric.VMDiskReadsCompletedTotal, metric.VMDiskWritesCompletedTotal,
		metric.VMDiskReadBytesTotal, metric.VMDiskWrittenBytesTotal,
		metric.VMDiskReadTimeSecondsTotal, metric.VMDiskWriteTimeSecondsTotal,
	}
)

func (r *Reader) addDiskStats(st diskStat, labels []string, d diskDescs) {
	r.add(d.reads, float64(st.reads), labels)
	r.add(d.writes, float64(st.writes), labels)
	r.add(d.readBytes, float64(st.readSectors)*sector, labels)
	r.add(d.writtenBytes, float64(st.writeSectors)*sector, labels)
	r.add(d.readTime, float64(st.readMs)/1e3, labels)
	r.add(d.writeTime, float64(st.writeMs)/1e3, labels)
}

// netStat is one row of /proc/net/dev.
type netStat struct {
	rxBytes, rxPackets, rxErrs, rxDrop uint64
	txBytes, txPackets, txErrs, txDrop uint64
}

// parseNetDevLine parses one interface row of /proc/net/dev.
func parseNetDevLine(line []byte) (name []byte, st netStat, ok bool) {
	i := bytes.IndexByte(line, ':')
	if i < 0 {
		return nil, st, false
	}
	name = trim(line[:i])
	var v [16]uint64
	if len(name) == 0 || parseUints(line[i+1:], v[:]) < 12 {
		return nil, st, false
	}
	return name, netStat{
		rxBytes: v[0], rxPackets: v[1], rxErrs: v[2], rxDrop: v[3],
		txBytes: v[8], txPackets: v[9], txErrs: v[10], txDrop: v[11],
	}, true
}

// skipInterface reports if a host interface has no series: lo, the VM tap
// interfaces, the container veth interfaces and the firewall interfaces.
func skipInterface(name []byte) bool {
	if string(name) == "lo" {
		return true
	}
	for _, p := range [...]string{"tap", "veth", "fwbr", "fwpr", "fwln"} {
		if bytes.HasPrefix(name, []byte(p)) {
			return true
		}
	}
	return false
}

type hostIf struct {
	name string
	st   netStat
}

// readNetwork reads /proc/net/dev: it writes the host interface series and
// keeps the tap rows in r.taps for the VMs.
func (r *Reader) readNetwork() {
	data, err := r.f.read(r.root+"/proc/net/dev", true)
	if err != nil {
		r.log.Debug("cannot read the network statistics", "error", err)
		return
	}
	var ifs []hostIf
	for len(data) > 0 {
		var line []byte
		line, data = nextLine(data)
		name, st, ok := parseNetDevLine(line)
		switch {
		case !ok:
		case bytes.HasPrefix(name, []byte("tap")):
			r.taps[string(name)] = st
		case !skipInterface(name):
			ifs = append(ifs, hostIf{string(name), st})
		}
	}
	slices.SortFunc(ifs, func(a, b hostIf) int { return strings.Compare(a.name, b.name) })
	for _, ifc := range ifs {
		dir := r.root + "/sys/class/net/" + ifc.name + "/"
		l := r.labels(r.node, ifc.name, r.ifaceKind(dir))
		r.add(metric.HostNetworkUp, boolValue(r.ifaceUp(dir)), l)
		if data, err := r.f.read(dir+"speed", false); err == nil {
			if mbps, ok := parseInt(trim(data)); ok && mbps > 0 {
				r.add(metric.HostNetworkSpeedBytes, float64(mbps)*1e6/8, l)
			}
		}
		st := ifc.st
		r.add(metric.HostNetworkReceiveBytesTotal, float64(st.rxBytes), l)
		r.add(metric.HostNetworkTransmitBytesTotal, float64(st.txBytes), l)
		r.add(metric.HostNetworkReceivePacketsTotal, float64(st.rxPackets), l)
		r.add(metric.HostNetworkTransmitPacketsTotal, float64(st.txPackets), l)
		r.add(metric.HostNetworkReceiveDropsTotal, float64(st.rxDrop), l)
		r.add(metric.HostNetworkTransmitDropsTotal, float64(st.txDrop), l)
		r.add(metric.HostNetworkReceiveErrorsTotal, float64(st.rxErrs), l)
		r.add(metric.HostNetworkTransmitErrorsTotal, float64(st.txErrs), l)
	}
}

// ifaceKind returns the kind label of the interface in the sysfs directory
// dir: DEVTYPE from uevent (bond, bridge, vlan), else physical if it has a
// device, else other.
func (r *Reader) ifaceKind(dir string) string {
	if data, err := r.f.read(dir+"uevent", false); err == nil {
		for len(data) > 0 {
			var line []byte
			line, data = nextLine(data)
			if v, ok := bytes.CutPrefix(line, []byte("DEVTYPE=")); ok {
				switch string(trim(v)) {
				case "bond":
					return "bond"
				case "bridge":
					return "bridge"
				case "vlan":
					return "vlan"
				}
				break
			}
		}
	}
	if exists(dir + "device") {
		return "physical"
	}
	return "other"
}

// ifaceUp: operstate "up" is up; "unknown" uses carrier; else down.
func (r *Reader) ifaceUp(dir string) bool {
	data, err := r.f.read(dir+"operstate", false)
	if err != nil {
		return false
	}
	switch string(trim(data)) {
	case "up":
		return true
	case "unknown":
		v, ok := r.readUint(dir + "carrier")
		return ok && v == 1
	}
	return false
}
