// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

// Package pvetest writes a fake Proxmox VE root file system for tests of the
// host reader: /proc, /sys (with real symlinks), the cgroups, /etc/pve,
// /run/qemu-server and pvecfg.pm. It also has a fake device-mapper source.
// Only tests import this package.
//
// The content is deterministic: it depends only on the Config. The VM with
// index i (VMID FirstVMID+i) has variant i%3:
//
//   - 0: name "web<vmid>", 4 vCPUs (cores), 4096 MiB, scsi0 on local-lvm
//     (lvmthin), ide2 CD-ROM, net0 with firewall, two snapshots with snaptime,
//     "onboot: 1".
//   - 1: no name, vcpus 3, "memory: current=8192", scsi0 on local-lvm,
//     virtio1 on vmdata (lvm), sata0 on local (dir), a pass-through disk,
//     net0 with firewall and net1 without, [PENDING] and [special:cloudinit]
//     sections.
//   - 2: name "db<vmid>", 2 vCPUs, default memory, scsi0 a linked clone on
//     local-lvm, scsi1 on fast (lvmthin), net0, one snapshot without
//     snaptime.
//
// A VM with i%10 == 2 is stopped (no pid file). A VM with i%10 == 9 is
// stopped and has a stale pid file: its PID belongs to another process now
// (not in the cgroup of the VM). All other VMs run.
//
// /proc/self/mountinfo has /mnt/backup as a bind mount of a directory of the
// root file system (the same device as "/"), and no /mnt/archive.
package pvetest

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/torob/hypervisor-exporter/internal/devmapper"
)

// Config describes a fake root. Zero fields get the default values.
type Config struct {
	// Node is the node name: /etc/pve/nodes/<Node>. Default "pve01".
	Node string
	// CPUs is the number of logical CPUs. Default 64.
	CPUs int
	// Sockets is the number of CPU sockets. Default 2. Each core has two
	// threads.
	Sockets int
	// VMs is the number of VMs. Default 3.
	VMs int
	// FirstVMID is the VMID of the first VM. Default 100.
	FirstVMID int
}

func (c *Config) defaults() {
	if c.Node == "" {
		c.Node = "pve01"
	}
	if c.CPUs <= 0 {
		c.CPUs = 64
	}
	if c.Sockets <= 0 {
		c.Sockets = 2
	}
	if c.VMs < 0 {
		c.VMs = 0
	} else if c.VMs == 0 {
		c.VMs = 3
	}
	if c.FirstVMID <= 0 {
		c.FirstVMID = 100
	}
}

// Root is a fake root that Write made.
type Root struct {
	// Dir is the root directory.
	Dir string
	// Config is the configuration with the default values.
	Config Config
	// Pools are the thin pools of the fake root by device-mapper name.
	// The pool of the storage "spare" does not exist.
	Pools map[string]devmapper.ThinPool
}

// Path returns the path of rel (an absolute path in the fake root) on the
// real file system.
func (r *Root) Path(rel string) string {
	return filepath.Join(r.Dir, filepath.FromSlash(rel))
}

// DM returns a fake device-mapper source with the thin pools of r.
func (r *Root) DM() *DM {
	return &DM{Pools: r.Pools}
}

// DM is a fake devmapper.Source.
type DM struct {
	// Pools are the thin pools by device-mapper name.
	Pools map[string]devmapper.ThinPool
	// Err, if it is not nil, is the error of each call.
	Err error
	// Calls counts the calls of ThinPool.
	Calls int
}

// ThinPool returns the pool name from d.Pools, or an error that wraps
// devmapper.ErrNoDevice.
func (d *DM) ThinPool(name string) (devmapper.ThinPool, error) {
	d.Calls++
	if d.Err != nil {
		return devmapper.ThinPool{}, d.Err
	}
	p, ok := d.Pools[name]
	if !ok {
		return devmapper.ThinPool{}, fmt.Errorf("thin pool %s: %w", name, devmapper.ErrNoDevice)
	}
	return p, nil
}

// Boot time of the fake host.
const btime = 1700000000

// Mountinfo is the content of /proc/self/mountinfo in the fake root.
const Mountinfo = `22 28 0:21 / /sys rw,nosuid,nodev,noexec,relatime shared:7 - sysfs sysfs rw
23 28 0:22 / /proc rw,nosuid,nodev,noexec,relatime shared:12 - proc proc rw
24 28 0:5 / /dev rw,nosuid,relatime shared:2 - devtmpfs udev rw,size=131899320k,nr_inodes=32974830,mode=755,inode64
26 28 0:24 / /run rw,nosuid,nodev,noexec,relatime shared:5 - tmpfs tmpfs rw,size=26384256k,mode=755,inode64
28 1 252:1 / / rw,relatime shared:1 - ext4 /dev/mapper/pve-root rw,errors=remount-ro
30 22 0:26 / /sys/fs/cgroup rw,nosuid,nodev,noexec,relatime shared:9 - cgroup2 cgroup2 rw,nsdelegate,memory_recursiveprot
45 28 259:2 / /boot/efi rw,relatime shared:31 - vfat /dev/nvme0n1p2 rw,fmask=0022,dmask=0022,codepage=437,iocharset=iso8859-1
51 28 0:47 / /etc/pve rw,nosuid,nodev,relatime shared:85 - fuse /dev/fuse rw,user_id=0,group_id=0,default_permissions,allow_other
52 28 252:1 /srv/backup /mnt/backup rw,relatime shared:1 - ext4 /dev/mapper/pve-root rw,errors=remount-ro
53 28 0:50 / /mnt/pve/shared-nfs rw,relatime shared:90 - nfs4 192.0.2.10:/export/pve rw,vers=4.2,addr=192.0.2.10
54 28 8:33 / /media/usb\040stick rw,relatime shared:91 - vfat /dev/sdc1 rw
`

// Write writes a fake root to dir. The directory can exist; Write does not
// remove files that are in it.
func Write(dir string, cfg Config) (*Root, error) {
	cfg.defaults()
	w := &writer{dir: dir}
	g := &gen{w: w, cfg: cfg}
	g.plan()
	g.writeProc()
	g.writeCPU()
	g.writeBlock()
	g.writeNet()
	g.writePVE()
	g.writeVMs()
	if w.err != nil {
		return nil, w.err
	}
	return &Root{Dir: dir, Config: cfg, Pools: g.pools}, nil
}

// writer writes files and keeps the first error.
type writer struct {
	dir string
	err error
}

func (w *writer) path(rel string) string {
	return filepath.Join(w.dir, filepath.FromSlash(rel))
}

func (w *writer) mkdir(rel string) {
	if w.err == nil {
		w.err = os.MkdirAll(w.path(rel), 0o750)
	}
}

func (w *writer) file(rel, data string) {
	w.mkdir(filepath.Dir(rel))
	if w.err == nil {
		w.err = os.WriteFile(w.path(rel), []byte(data), 0o600)
	}
}

// link makes the symlink rel with the target target (as written).
func (w *writer) link(rel, target string) {
	w.mkdir(filepath.Dir(rel))
	if w.err == nil {
		err := os.Symlink(target, w.path(rel))
		if errors.Is(err, os.ErrExist) {
			if old, lerr := os.Readlink(w.path(rel)); lerr == nil && old == target {
				err = nil
			}
		}
		w.err = err
	}
}

// dmDev is one device-mapper device.
type dmDev struct {
	dev, name string
	sectors   uint64
}

// vmDisk is one disk of a VM on an lvm or lvmthin storage.
type vmDisk struct {
	vg, lv string
	bytes  uint64
	active bool // the device-mapper device exists
}

// vm is one VM of the fake root.
type vm struct {
	i, id, variant int
	running, stale bool
	pid            int
	vcpus          int
	disks          []vmDisk
	nets           []int // netN numbers
	firewall       []bool
}

type iface struct {
	name, kind string // kind: physical, bond, bridge, vlan, other, tap, fw
	operstate  string
	carrier    int
	speed      int // Mb/s; 0: no speed file
}

type gen struct {
	w     *writer
	cfg   Config
	vms   []vm
	dms   []dmDev
	ifs   []iface
	pools map[string]devmapper.ThinPool
}

const (
	gib = 1 << 30
	tib = 1 << 40
)

// plan computes the VMs, the device-mapper devices and the interfaces.
func (g *gen) plan() {
	g.pools = map[string]devmapper.ThinPool{
		"pve-data-tpool": {
			DataBlockSectors: 128, DataTotal: 26214400, DataUsed: 1234567 + uint64(g.cfg.VMs)*1000,
			MetaTotal: 4161600, MetaUsed: 23456, Mode: "rw",
		},
		"nvme--vg-fastpool-tpool": {
			DataBlockSectors: 256, DataTotal: 1638400, DataUsed: 1638400,
			MetaTotal: 262144, MetaUsed: 1024, Mode: "out_of_data_space",
		},
	}
	add := func(name string, bytes uint64) {
		g.dms = append(g.dms, dmDev{fmt.Sprintf("dm-%d", len(g.dms)), name, bytes / 512})
	}
	add("pve-swap", 8*gib)
	add("pve-root", 96*gib)
	add("pve-data_tmeta", 16*gib)
	add("pve-data_tdata", 1600*gib)
	add("pve-data-tpool", 1600*gib)
	add("pve-data", 1600*gib)
	add("nvme--vg-fastpool_tmeta", 1*gib)
	add("nvme--vg-fastpool_tdata", 400*gib)
	add("nvme--vg-fastpool-tpool", 400*gib)
	add("nvme--vg-fastpool", 400*gib)
	add("pve-base--9000--disk--0", 16*gib)

	for i := range g.cfg.VMs {
		v := vm{i: i, id: g.cfg.FirstVMID + i, variant: i % 3}
		v.stale = i%10 == 9
		v.running = i%10 != 2 && !v.stale
		v.pid = 2000 + i*50
		id := v.id
		switch v.variant {
		case 0:
			v.vcpus = 4
			v.disks = []vmDisk{
				{vg: "pve", lv: fmt.Sprintf("vm-%d-disk-0", id), bytes: 32 * gib, active: true},
			}
			v.nets, v.firewall = []int{0}, []bool{true}
		case 1:
			v.vcpus = 3
			v.disks = []vmDisk{
				{vg: "pve", lv: fmt.Sprintf("vm-%d-disk-0", id), bytes: 64 * gib, active: true},
				{vg: "vmdata", lv: fmt.Sprintf("vm-%d-disk-1", id), bytes: 100 * gib, active: v.running},
			}
			v.nets, v.firewall = []int{0, 1}, []bool{true, false}
		case 2:
			v.vcpus = 2
			v.disks = []vmDisk{
				{vg: "pve", lv: fmt.Sprintf("vm-%d-disk-0", id), bytes: 16 * gib, active: true},
				{vg: "nvme-vg", lv: fmt.Sprintf("vm-%d-disk-1", id), bytes: tib, active: true},
			}
			v.nets, v.firewall = []int{0}, []bool{false}
		}
		for _, d := range v.disks {
			if d.vg != "" && d.active {
				add(devmapper.Name(d.vg, d.lv), d.bytes)
			}
		}
		g.vms = append(g.vms, v)
	}

	g.ifs = []iface{
		{"lo", "other", "unknown", 1, 0},
		{"eno1", "physical", "up", 1, 10000},
		{"eno2", "physical", "up", 1, 10000},
		{"eno3", "physical", "down", 0, -1},
		{"bond0", "bond", "up", 1, 20000},
		{"bond0.100", "vlan", "up", 1, 20000},
		{"vmbr0", "bridge", "up", 1, 0},
		{"vmbr1", "bridge", "unknown", 1, 0},
		{"dummy0", "other", "unknown", 0, 0},
	}
	for _, v := range g.vms {
		if !v.running {
			continue
		}
		for k, n := range v.nets {
			g.ifs = append(g.ifs, iface{fmt.Sprintf("tap%di%d", v.id, n), "tap", "unknown", 1, 10})
			if v.firewall[k] {
				for _, f := range []string{"fwbr%di%d", "fwpr%dp%d", "fwln%di%d"} {
					g.ifs = append(g.ifs, iface{fmt.Sprintf(f, v.id, n), "fw", "up", 1, 10000})
				}
			}
		}
	}
	// The interface of an LXC container.
	g.ifs = append(g.ifs, iface{"veth200i0", "other", "up", 1, 10000})
}

// writeProc writes /proc/stat, meminfo, vmstat, pressure and cpuinfo.
func (g *gen) writeProc() {
	w, n := g.w, g.cfg.CPUs
	var b strings.Builder
	fmt.Fprintf(&b, "cpu  %d %d %d %d %d %d %d %d %d %d\n",
		123456789, 2345, 34567890, 987654321, 45678, 0, 56789, 678, 4567890, 0)
	for c := range n {
		fmt.Fprintf(&b, "cpu%d %d %d %d %d %d %d %d %d %d %d\n",
			c, 1929012+c, 36+c, 540123+c, 15432098+c, 713+c, 0, 887+c, 10+c, 71373+c, 0)
	}
	b.WriteString("intr 987654321")
	for k := range 1500 {
		fmt.Fprintf(&b, " %d", (k*7919)%1000)
	}
	b.WriteString("\nctxt 123456789012\n")
	fmt.Fprintf(&b, "btime %d\n", btime)
	b.WriteString("processes 4567890\nprocs_running 3\nprocs_blocked 0\n")
	b.WriteString("softirq 123456789 12 23456789 345 4567890 56789 0 678901 7890123 0 8901234\n")
	w.file("/proc/stat", b.String())

	w.file("/proc/meminfo", `MemTotal:       263842560 kB
MemFree:        12345678 kB
MemAvailable:   98765432 kB
Buffers:          456789 kB
Cached:         67890123 kB
SwapCached:         1234 kB
Active:         89012345 kB
Inactive:       45678901 kB
Active(anon):   78901234 kB
Inactive(anon):  1234567 kB
Active(file):   10111213 kB
Inactive(file): 44444444 kB
Unevictable:       12345 kB
Mlocked:           12345 kB
SwapTotal:       8388604 kB
SwapFree:        8000000 kB
Zswap:                 0 kB
Zswapped:              0 kB
Dirty:              1234 kB
Writeback:             0 kB
AnonPages:      80123456 kB
Mapped:           234567 kB
Shmem:             45678 kB
KReclaimable:    3456789 kB
Slab:            4567890 kB
SReclaimable:    3456789 kB
SUnreclaim:      1111101 kB
KernelStack:       45678 kB
PageTables:       345678 kB
SecPageTables:     12345 kB
NFS_Unstable:          0 kB
Bounce:                0 kB
WritebackTmp:          0 kB
CommitLimit:   140309884 kB
Committed_AS:  198765432 kB
VmallocTotal:   34359738367 kB
VmallocUsed:      456789 kB
VmallocChunk:          0 kB
Percpu:            98304 kB
HardwareCorrupted:     0 kB
AnonHugePages:  12345678 kB
ShmemHugePages:        0 kB
ShmemPmdMapped:        0 kB
FileHugePages:         0 kB
FilePmdMapped:         0 kB
Unaccepted:            0 kB
HugePages_Total:       0
HugePages_Free:        0
HugePages_Rsvd:        0
HugePages_Surp:        0
Hugepagesize:       2048 kB
Hugetlb:               0 kB
DirectMap4k:     1234567 kB
DirectMap2M:    45678901 kB
DirectMap1G:   222298112 kB
`)

	b.Reset()
	for k, name := range []string{"nr_free_pages", "nr_zone_inactive_anon", "nr_zone_active_anon",
		"nr_zone_inactive_file", "nr_zone_active_file", "nr_mlock", "nr_bounce", "numa_hit",
		"numa_miss", "pgpgin", "pgpgout"} {
		fmt.Fprintf(&b, "%s %d\n", name, 1000003*(k+1))
	}
	b.WriteString("pswpin 4321\npswpout 8765\n")
	for k, name := range []string{"pgalloc_dma", "pgalloc_normal", "pgfree", "pgactivate",
		"pgfault", "pgmajfault", "thp_fault_alloc", "balloon_inflate", "swap_ra"} {
		fmt.Fprintf(&b, "%s %d\n", name, 2000003*(k+1))
	}
	w.file("/proc/vmstat", b.String())

	w.file("/proc/pressure/cpu", "some avg10=1.50 avg60=1.20 avg300=1.00 total=123456789\n"+
		"full avg10=0.00 avg60=0.00 avg300=0.00 total=0\n")
	w.file("/proc/pressure/memory", "some avg10=0.00 avg60=0.01 avg300=0.00 total=2345678\n"+
		"full avg10=0.00 avg60=0.00 avg300=0.00 total=1234567\n")
	w.file("/proc/pressure/io", "some avg10=0.10 avg60=0.12 avg300=0.08 total=34567890\n"+
		"full avg10=0.05 avg60=0.06 avg300=0.04 total=23456789\n")
	w.file("/sys/kernel/mm/ksm/pages_sharing", "123456\n")
	w.file("/sys/kernel/mm/ksm/pages_shared", "23456\n")
	w.file("/proc/mounts", "/dev/mapper/pve-root / ext4 rw,relatime,errors=remount-ro 0 0\n"+
		"proc /proc proc rw,nosuid,nodev,noexec,relatime 0 0\n"+
		"/dev/fuse /etc/pve fuse rw,nosuid,nodev,relatime,user_id=0,group_id=0,default_permissions,allow_other 0 0\n")
	w.file("/proc/self/mountinfo", Mountinfo)
}

// writeCPU writes /proc/cpuinfo, cpufreq and DMI.
func (g *gen) writeCPU() {
	w, n, sockets := g.w, g.cfg.CPUs, g.cfg.Sockets
	coresPerSocket := max(n/sockets/2, 1)
	flags := "fpu vme de pse tsc msr pae mce cx8 apic sep mtrr pge mca cmov pat pse36 clflush dts acpi " +
		"mmx fxsr sse sse2 ss ht tm pbe syscall nx pdpe1gb rdtscp lm constant_tsc art arch_perfmon pebs " +
		"bts rep_good nopl xtopology nonstop_tsc cpuid aperfmperf pni pclmulqdq dtes64 monitor ds_cpl vmx " +
		"smx est tm2 ssse3 sdbg fma cx16 xtpr pdcm pcid dca sse4_1 sse4_2 x2apic movbe popcnt " +
		"tsc_deadline_timer aes xsave avx f16c rdrand lahf_lm abm 3dnowprefetch cpuid_fault epb cat_l3 " +
		"invpcid_single intel_ppin ssbd mba ibrs ibpb stibp ibrs_enhanced tpr_shadow flexpriority ept " +
		"vpid ept_ad fsgsbase tsc_adjust bmi1 avx2 smep bmi2 erms invpcid cqm rdt_a avx512f avx512dq " +
		"rdseed adx smap avx512ifma clflushopt clwb intel_pt avx512cd sha_ni avx512bw avx512vl xsaveopt " +
		"xsavec xgetbv1 xsaves cqm_llc cqm_occup_llc cqm_mbm_total cqm_mbm_local split_lock_detect wbnoinvd " +
		"dtherm ida arat pln pts hwp hwp_act_window hwp_epp hwp_pkg_req vnmi avx512vbmi umip pku ospke " +
		"avx512_vbmi2 gfni vaes vpclmulqdq avx512_vnni avx512_bitalg tme avx512_vpopcntdq la57 rdpid " +
		"fsrm md_clear pconfig flush_l1d arch_capabilities"
	var b strings.Builder
	for c := range n {
		socket := (c / coresPerSocket) % sockets
		core := c % coresPerSocket
		fmt.Fprintf(&b, "processor\t: %d\nvendor_id\t: GenuineIntel\ncpu family\t: 6\nmodel\t\t: 106\n", c)
		b.WriteString("model name\t: Intel(R) Xeon(R) Gold 6338 CPU @ 2.00GHz\nstepping\t: 6\n")
		b.WriteString("microcode\t: 0xd0003d1\n")
		fmt.Fprintf(&b, "cpu MHz\t\t: %d.%03d\n", 2000+c%7*100, c)
		b.WriteString("cache size\t: 49152 KB\n")
		fmt.Fprintf(&b, "physical id\t: %d\nsiblings\t: %d\ncore id\t\t: %d\ncpu cores\t: %d\n",
			socket, n/sockets, core, coresPerSocket)
		fmt.Fprintf(&b, "apicid\t\t: %d\ninitial apicid\t: %d\n", c*2, c*2)
		b.WriteString("fpu\t\t: yes\nfpu_exception\t: yes\ncpuid level\t: 27\nwp\t\t: yes\n")
		b.WriteString("flags\t\t: " + flags + "\n")
		b.WriteString("vmx flags\t: vnmi preemption_timer posted_intr invvpid ept_x_only ept_ad ept_1gb\n")
		b.WriteString("bugs\t\t: spectre_v1 spectre_v2 spec_store_bypass swapgs mmio_stale_data eibrs_pbrsb gds bhi\n")
		b.WriteString("bogomips\t: 4000.00\nclflush size\t: 64\ncache_alignment\t: 64\n")
		b.WriteString("address sizes\t: 46 bits physical, 57 bits virtual\npower management:\n\n")
	}
	w.file("/proc/cpuinfo", b.String())

	w.file("/sys/devices/system/cpu/cpu0/cpufreq/base_frequency", "2000000\n")
	w.file("/sys/devices/system/cpu/cpu0/cpufreq/cpuinfo_max_freq", "3200000\n")
	w.file("/sys/devices/system/cpu/online", fmt.Sprintf("0-%d\n", n-1))

	w.file("/sys/devices/virtual/dmi/id/sys_vendor", "Example Vendor\n")
	w.file("/sys/devices/virtual/dmi/id/product_name", "Example Server X100\n")
	w.file("/sys/devices/virtual/dmi/id/product_serial", "EXAMPLE0001\n")
	w.link("/sys/class/dmi/id", "../../devices/virtual/dmi/id")
}

// writeBlock writes /sys/block, the device directories and /proc/diskstats.
func (g *gen) writeBlock() {
	w := g.w
	var stats strings.Builder
	row := func(major, minor int, name string, k uint64) {
		fmt.Fprintf(&stats, "%4d %7d %s %d %d %d %d %d %d %d %d %d %d %d %d %d %d %d %d %d\n",
			major, minor, name,
			1000*k+11, 10*k, 80000*k+88, 300*k+3, // reads, merged, sectors, ms
			2000*k+22, 20*k, 160000*k+176, 600*k+6, // writes, merged, sectors, ms
			0, 900*k+9, 950*k+9, 5*k, 0, 4000*k, 7*k, 100*k, 50*k)
	}
	blockLink := func(name, devdir string) {
		w.link("/sys/block/"+name, "../"+strings.TrimPrefix(devdir, "/sys/"))
		w.link(devdir+"/subsystem", strings.Repeat("../", strings.Count(devdir, "/")-1)+"class/block")
		w.link("/sys/class/block/"+name, "../../"+strings.TrimPrefix(devdir, "/sys/"))
	}

	// SCSI disks with partitions.
	scsi := []struct {
		name, model, ioerr string
		target             int
		bytes              uint64
	}{
		{"sda", "EXAMPLE SSD 480G   ", "0x0", 0, 480 * gib},
		{"sdb", "EXAMPLE HDD 4T", "0x1f", 1, 4 * tib},
	}
	for k, d := range scsi {
		host := fmt.Sprintf("/sys/devices/pci0000:00/0000:00:17.0/ata1/host0/target0:0:%d/0:0:%d:0", d.target, d.target)
		w.file(host+"/model", d.model+"\n")
		w.file(host+"/vendor", "ATA     \n")
		w.file(host+"/ioerr_cnt", d.ioerr+"\n")
		w.file(host+"/iodone_cnt", "0x12345\n")
		dev := host + "/block/" + d.name
		w.file(dev+"/size", fmt.Sprintf("%d\n", d.bytes/512))
		w.file(dev+"/removable", "0\n")
		w.link(dev+"/device", "../../../0:0:"+fmt.Sprint(d.target)+":0")
		blockLink(d.name, dev)
		row(8, 16*k, d.name, uint64(k+1))
		for p := 1; p <= 3; p++ {
			part := fmt.Sprintf("%s%d", d.name, p)
			w.file(dev+"/"+part+"/size", fmt.Sprintf("%d\n", d.bytes/512/4))
			w.file(dev+"/"+part+"/partition", fmt.Sprintf("%d\n", p))
			row(8, 16*k+p, part, uint64(k+1))
		}
	}

	// An NVMe disk: the model is in the controller directory.
	ctrl := "/sys/devices/pci0000:00/0000:00:1d.0/0000:3b:00.0/nvme/nvme0"
	w.file(ctrl+"/model", "EXAMPLE NVME 1.6T                       \n")
	w.file(ctrl+"/serial", "NVME0001\n")
	w.file(ctrl+"/nvme0n1/size", fmt.Sprintf("%d\n", 1600*gib/512))
	w.link(ctrl+"/nvme0n1/device", "../../nvme0")
	w.file(ctrl+"/nvme0n1/nvme0n1p1/size", fmt.Sprintf("%d\n", 1600*gib/512))
	blockLink("nvme0n1", ctrl+"/nvme0n1")
	row(259, 0, "nvme0n1", 7)
	row(259, 1, "nvme0n1p1", 7)

	// A CD-ROM drive has a device too, but it is removable: no host disk.
	sr := "/sys/devices/pci0000:00/0000:00:17.0/ata2/host1/target1:0:0/1:0:0:0"
	w.file(sr+"/model", "EXAMPLE DVD-ROM\n")
	w.file(sr+"/ioerr_cnt", "0x0\n")
	w.file(sr+"/block/sr0/size", "0\n")
	w.file(sr+"/block/sr0/removable", "1\n")
	w.link(sr+"/block/sr0/device", "../../../1:0:0:0")
	blockLink("sr0", sr+"/block/sr0")
	row(11, 0, "sr0", 0)

	// A USB stick: removable, no host disk.
	usb := "/sys/devices/pci0000:00/0000:00:14.0/usb1/1-1/1-1:1.0/host2/target2:0:0/2:0:0:0"
	w.file(usb+"/model", "EXAMPLE USB STICK\n")
	w.file(usb+"/block/sdc/size", fmt.Sprintf("%d\n", 32*gib/512))
	w.file(usb+"/block/sdc/removable", "1\n")
	w.link(usb+"/block/sdc/device", "../../../2:0:0:0")
	blockLink("sdc", usb+"/block/sdc")
	row(8, 32, "sdc", 4)

	// Virtual devices without a device link.
	for k := range 8 {
		name := fmt.Sprintf("loop%d", k)
		dev := "/sys/devices/virtual/block/" + name
		w.file(dev+"/size", "0\n")
		blockLink(name, dev)
		row(7, k, name, 0)
	}
	w.file("/sys/devices/virtual/block/zram0/size", "16777216\n")
	blockLink("zram0", "/sys/devices/virtual/block/zram0")
	row(251, 0, "zram0", 2)
	for k, d := range g.dms {
		dev := "/sys/devices/virtual/block/" + d.dev
		w.file(dev+"/size", fmt.Sprintf("%d\n", d.sectors))
		w.file(dev+"/dm/name", d.name+"\n")
		w.file(dev+"/dm/uuid", fmt.Sprintf("LVM-EXAMPLE%04d\n", k))
		w.file(dev+"/dm/suspended", "0\n")
		blockLink(d.dev, dev)
		row(252, k, d.dev, uint64(k+3))
	}
	w.file("/proc/diskstats", stats.String())
}

// writeNet writes /sys/class/net and /proc/net/dev.
func (g *gen) writeNet() {
	w := g.w
	var dev strings.Builder
	dev.WriteString("Inter-|   Receive                                                |  Transmit\n")
	dev.WriteString(" face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed\n")
	pci := 0
	for k, ifc := range g.ifs {
		var dir string
		devtype := ""
		switch ifc.kind {
		case "physical":
			fn := fmt.Sprintf("0000:01:00.%d", pci)
			pci++
			parent := "/sys/devices/pci0000:00/0000:00:1c.0/" + fn
			w.file(parent+"/vendor", "0x8086\n")
			dir = parent + "/net/" + ifc.name
			w.link(dir+"/device", "../../../"+fn)
		case "bond", "bridge", "vlan":
			devtype = ifc.kind
			dir = "/sys/devices/virtual/net/" + ifc.name
		default:
			dir = "/sys/devices/virtual/net/" + ifc.name
		}
		if ifc.kind == "bridge" || (ifc.kind == "fw" && strings.HasPrefix(ifc.name, "fwbr")) {
			devtype = "bridge"
			w.file(dir+"/bridge/stp_state", "0\n")
		}
		uevent := ""
		if devtype != "" {
			uevent = "DEVTYPE=" + devtype + "\n"
		}
		uevent += fmt.Sprintf("INTERFACE=%s\nIFINDEX=%d\n", ifc.name, k+1)
		w.file(dir+"/uevent", uevent)
		w.file(dir+"/operstate", ifc.operstate+"\n")
		w.file(dir+"/carrier", fmt.Sprintf("%d\n", ifc.carrier))
		w.file(dir+"/mtu", "1500\n")
		w.file(dir+"/address", fmt.Sprintf("02:00:00:00:%02x:%02x\n", k/256%256, k%256))
		if ifc.speed != 0 {
			w.file(dir+"/speed", fmt.Sprintf("%d\n", ifc.speed))
		}
		w.link(dir+"/subsystem", strings.Repeat("../", strings.Count(dir, "/")-1)+"class/net")
		w.link("/sys/class/net/"+ifc.name, "../../"+strings.TrimPrefix(dir, "/sys/"))
		n := uint64(k + 1)
		fmt.Fprintf(&dev, "%6s: %d %d %d %d 0 0 0 %d %d %d %d %d 0 0 0 0\n", ifc.name,
			1000000*n+1, 1000*n+2, n, 2*n, 10*n,
			3000000*n+3, 3000*n+4, 3*n, 4*n)
	}
	w.file("/proc/net/dev", dev.String())
}

// writePVE writes /etc/pve, pvecfg.pm and the dir storage paths.
func (g *gen) writePVE() {
	w, node := g.w, g.cfg.Node
	w.file("/etc/pve/.version", `{"starttime": 1700000100, "clinfo": 5, "vmlist": 12, "kvstore": {}}`+"\n")
	w.file("/etc/pve/.members", fmt.Sprintf(`{"nodename": "%s", "version": 5}`+"\n", node))
	w.file("/etc/pve/datacenter.cfg", "keyboard: en-us\n")
	w.link("/etc/pve/local", "nodes/"+node)
	w.link("/etc/pve/qemu-server", "nodes/"+node+"/qemu-server")
	w.link("/etc/pve/lxc", "nodes/"+node+"/lxc")
	w.mkdir("/etc/pve/nodes/" + node + "/lxc")
	// A VM of another node: the reader must not read it.
	w.file("/etc/pve/nodes/pve02/qemu-server/9999.conf", "name: other-node\nmemory: 1024\n")

	w.file("/etc/pve/storage.cfg", `dir: local
	path /var/lib/vz
	content iso,vztmpl,backup

lvmthin: local-lvm
	thinpool data
	vgname pve
	content rootdir,images

lvm: vmdata
	vgname vmdata
	content images
	shared 0

lvmthin: fast
	thinpool fastpool
	vgname nvme-vg
	content images
	nodes pve01,pve02

lvmthin: spare
	thinpool data
	vgname spare
	content images

lvmthin: remote-thin
	thinpool data
	vgname pve2
	content images
	nodes pve02,pve03

lvmthin: broken
	vgname pve
	content images

# The backup disk is mounted by fstab.
dir: backup
	path /mnt/backup
	content backup
	is_mountpoint yes

dir: archive
	path /mnt/archive/data
	content backup
	is_mountpoint /mnt/archive

dir: usb
	path /mnt/usb
	content backup

dir: old
	path /var/lib/old
	content images
	disable

nfs: shared-nfs
	export /export/pve
	path /mnt/pve/shared-nfs
	server 192.0.2.10
	content images,iso
`)
	w.mkdir("/var/lib/vz/images")
	w.mkdir("/var/lib/old")
	w.mkdir("/mnt/backup/dump")
	w.mkdir("/mnt/archive/data")

	w.file("/usr/share/perl5/PVE/pvecfg.pm", `package PVE::pvecfg;

use strict;
use warnings;

sub package {
    return 'pve-manager';
}

sub version {
    return '8.4.1';
}

sub release {
    return '8.4';
}

sub repoid {
    return '2a5fa54a8503f96d';
}

# this is returned by the API /version call
sub version_text {
    return '8.4.1/2a5fa54a8503f96d';
}

1;
`)
}

// writeVMs writes the VM configurations, the pid files, the processes and
// the cgroups.
func (g *gen) writeVMs() {
	w := g.w
	confDir := "/etc/pve/nodes/" + g.cfg.Node + "/qemu-server/"
	w.mkdir(confDir)
	w.mkdir("/run/qemu-server")
	w.file("/sys/fs/cgroup/qemu.slice/cgroup.procs", "")
	for _, v := range g.vms {
		w.file(fmt.Sprintf("%s%d.conf", confDir, v.id), g.vmConfig(v))
		switch {
		case v.running:
			w.file(fmt.Sprintf("/run/qemu-server/%d.pid", v.id), fmt.Sprintf("%d\n", v.pid))
			w.file(fmt.Sprintf("/run/qemu-server/%d.vnc", v.id), "")
			g.writeProcess(v)
			g.writeCgroup(v)
		case v.stale:
			w.file(fmt.Sprintf("/run/qemu-server/%d.pid", v.id), fmt.Sprintf("%d\n", v.pid))
			g.writeOtherProcess(v.pid)
		}
	}
}

func (g *gen) vmConfig(v vm) string {
	var b strings.Builder
	id := v.id
	switch v.variant {
	case 0:
		fmt.Fprintf(&b, "#Web server %d\n#\n#Owner%%3A team-a\n", id)
		b.WriteString("agent: 1\nboot: order=scsi0;ide2;net0\ncores: 4\ncpu: x86-64-v2-AES\n")
		b.WriteString("ide2: none,media=cdrom\nmemory: 4096\nmeta: creation-qemu=8.1.5,ctime=1700000000\n")
		fmt.Fprintf(&b, "name: web%d\n", id)
		fmt.Fprintf(&b, "net0: virtio=BC:24:11:00:%02X:00,bridge=vmbr0,firewall=1\n", id%256)
		b.WriteString("numa: 0\nonboot: 1\nostype: l26\nparent: daily\n")
		fmt.Fprintf(&b, "scsi0: local-lvm:vm-%d-disk-0,iothread=1,size=32G\n", id)
		b.WriteString("scsihw: virtio-scsi-single\nsmbios1: uuid=00000000-0000-4000-8000-000000000001\n")
		b.WriteString("sockets: 1\nvmgenid: 00000000-0000-4000-8000-000000000002\n")
		fmt.Fprintf(&b, "\n[pre-upgrade]\nboot: order=scsi0\ncores: 2\nmemory: 2048\nname: web%d\n", id)
		fmt.Fprintf(&b, "scsi0: local-lvm:vm-%d-disk-0,size=32G\nsnaptime: %d\n", id, 1690000000+id)
		fmt.Fprintf(&b, "\n[daily]\ncores: 4\nmemory: 4096\nparent: pre-upgrade\nsnaptime: %d\nvmstate: local-lvm:vm-%d-state-daily\n",
			1695000000+id, id)
	case 1:
		b.WriteString("bios: ovmf\nboot: order=scsi0;net0\ncores: 2\n")
		fmt.Fprintf(&b, "efidisk0: local-lvm:vm-%d-disk-9,efitype=4m,size=4M\n", id)
		b.WriteString("machine: pc-q35-8.1\nmemory: current=8192\n")
		fmt.Fprintf(&b, "net0: virtio=BC:24:11:01:%02X:00,bridge=vmbr0,firewall=1\n", id%256)
		fmt.Fprintf(&b, "net1: e1000=BC:24:11:01:%02X:01,bridge=vmbr1,tag=100\n", id%256)
		b.WriteString("ostype: win11\n")
		fmt.Fprintf(&b, "sata0: local:%d/vm-%d-disk-2.qcow2,size=1536M\n", id, id)
		fmt.Fprintf(&b, "scsi0: local-lvm:vm-%d-disk-0,discard=on,size=64G\n", id)
		b.WriteString("scsi1: /dev/disk/by-id/ata-EXAMPLE_SSD_SN0001,size=500G\n")
		b.WriteString("scsihw: virtio-scsi-pci\nsockets: 2\n")
		fmt.Fprintf(&b, "tpmstate0: local-lvm:vm-%d-disk-8,size=4M,version=v2.0\n", id)
		fmt.Fprintf(&b, "unused0: local-lvm:vm-%d-disk-7\nvcpus: 3\n", id)
		fmt.Fprintf(&b, "virtio1: vmdata:vm-%d-disk-1,size=100G\n", id)
		fmt.Fprintf(&b, "\n[PENDING]\nmemory: 16384\nname: pending%d\nsnaptime: 1600000000\n", id)
		b.WriteString("\n[special:cloudinit]\nipconfig0: ip=192.0.2.10/24,gw=192.0.2.1\nsnaptime: 1600000000\n")
	case 2:
		b.WriteString("boot: order=scsi0\ncores: 2\n")
		fmt.Fprintf(&b, "name: db%d\n", id)
		fmt.Fprintf(&b, "net0: virtio=BC:24:11:02:%02X:00,bridge=vmbr0,tag=100\n", id%256)
		b.WriteString("ostype: l26\nparent: manual\n")
		fmt.Fprintf(&b, "scsi0: local-lvm:base-9000-disk-0/vm-%d-disk-0,size=16G\n", id)
		fmt.Fprintf(&b, "scsi1: fast:vm-%d-disk-1,cache=none,size=1T\n", id)
		b.WriteString("scsihw: virtio-scsi-single\n")
		fmt.Fprintf(&b, "\n[manual]\ncores: 2\nname: db%d\nscsi0: local-lvm:base-9000-disk-0/vm-%d-disk-0,size=16G\n", id, id)
	}
	return b.String()
}

// writeProcess writes /proc/<pid> of the QEMU process of a running VM.
func (g *gen) writeProcess(v vm) {
	w := g.w
	comms := []string{"kvm", "call_rcu"}
	for c := range v.vcpus {
		comms = append(comms, fmt.Sprintf("CPU %d/KVM", c))
	}
	comms = append(comms, fmt.Sprintf("vhost-%d", v.pid), "worker", "vnc_worker")
	start := 1000 + v.i*100
	stat := func(tid int, comm string) string {
		return fmt.Sprintf("%d (%s) S 1 %d %d 0 -1 4325696 123456 0 12 0 %d %d 0 0 20 0 %d 0 %d "+
			"8589934592 1048576 18446744073709551615 1 1 0 0 0 0 268444224 4096 17451 0 0 0 17 %d 0 0 0 0 0 0 0 0 0 0 0 0 0\n",
			tid, comm, v.pid, v.pid, 1000*v.i+tid%100, 500*v.i+tid%50, len(comms), start, tid%g.cfg.CPUs)
	}
	dir := fmt.Sprintf("/proc/%d", v.pid)
	w.file(dir+"/stat", stat(v.pid, "kvm"))
	w.file(dir+"/comm", "kvm\n")
	w.file(dir+"/cgroup", fmt.Sprintf("0::/qemu.slice/%d.scope\n", v.id))
	w.file(dir+"/cmdline", fmt.Sprintf("/usr/bin/kvm\x00-id\x00%d\x00-name\x00vm%d,debug-threads=on\x00", v.id, v.id))
	for k, comm := range comms {
		tid := v.pid + k
		td := fmt.Sprintf("%s/task/%d", dir, tid)
		w.file(td+"/comm", comm+"\n")
		w.file(td+"/stat", stat(tid, comm))
		run := uint64(1000000007*(k+1) + v.i)
		delay := uint64(0)
		if strings.HasPrefix(comm, "CPU ") {
			delay = uint64(1000000 * (k + 1) * (v.i + 1))
		} else {
			delay = uint64(777 * (k + 1))
		}
		w.file(td+"/schedstat", fmt.Sprintf("%d %d %d\n", run, delay, 1000*(k+1)))
	}
}

// writeOtherProcess writes /proc/<pid> of a process that is not QEMU: the
// PID of a stale pid file was used again.
func (g *gen) writeOtherProcess(pid int) {
	dir := fmt.Sprintf("/proc/%d", pid)
	g.w.file(dir+"/stat", fmt.Sprintf("%d (sshd) S 1 %d %d 0 -1 4194560 1234 0 0 0 12 34 0 0 20 0 1 0 5000 "+
		"16777216 2048 18446744073709551615 1 1 0 0 0 0 0 4096 81920 0 0 0 17 3 0 0 0 0 0 0 0 0 0 0 0 0 0\n", pid, pid, pid))
	g.w.file(dir+"/comm", "sshd\n")
	g.w.file(dir+"/cgroup", "0::/system.slice/ssh.service\n")
}

// writeCgroup writes the cgroup of a running VM.
func (g *gen) writeCgroup(v vm) {
	w := g.w
	dir := fmt.Sprintf("/sys/fs/cgroup/qemu.slice/%d.scope/", v.id)
	n := uint64(v.i + 1)
	w.file(dir+"cpu.stat", fmt.Sprintf("usage_usec %d\nuser_usec %d\nsystem_usec %d\n"+
		"core_sched.force_idle_usec 0\nnr_periods %d\nnr_throttled %d\nthrottled_usec %d\nnr_bursts 0\nburst_usec 0\n",
		123456789*n, 100000000*n, 23456789*n, 1000*n, 10*n, 54321*n))
	w.file(dir+"memory.current", fmt.Sprintf("%d\n", 2*gib*n+12345))
	w.file(dir+"memory.swap.current", fmt.Sprintf("%d\n", 4096*n))
	w.file(dir+"memory.max", "max\n")
	w.file(dir+"cgroup.procs", fmt.Sprintf("%d\n", v.pid))
	w.file(dir+"cpu.pressure", fmt.Sprintf("some avg10=0.00 avg60=0.00 avg300=0.00 total=%d\n"+
		"full avg10=0.00 avg60=0.00 avg300=0.00 total=%d\n", 1111*n, 111*n))
	w.file(dir+"memory.pressure", fmt.Sprintf("some avg10=0.00 avg60=0.00 avg300=0.00 total=%d\n"+
		"full avg10=0.00 avg60=0.00 avg300=0.00 total=%d\n", 2222*n, 222*n))
	w.file(dir+"io.pressure", fmt.Sprintf("some avg10=0.00 avg60=0.00 avg300=0.00 total=%d\n"+
		"full avg10=0.00 avg60=0.00 avg300=0.00 total=%d\n", 3333*n, 333*n))
}
