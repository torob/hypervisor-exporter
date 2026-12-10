// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package pve

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
)

func TestParseNumbers(t *testing.T) {
	for _, tc := range []struct {
		in   string
		u    uint64
		uok  bool
		i    int64
		iok  bool
		h    uint64
		hok  bool
		name string
	}{
		{in: "0", u: 0, uok: true, i: 0, iok: true, h: 0, hok: true},
		{in: "123", u: 123, uok: true, i: 123, iok: true, h: 0x123, hok: true},
		{in: "-1", iok: true, i: -1},
		{in: "0x1f", h: 31, hok: true},
		{in: "0X1F", h: 31, hok: true},
		{in: "1f", h: 31, hok: true},
		{in: "18446744073709551615", u: 1<<64 - 1, uok: true},
		{in: "18446744073709551616"},
		{in: ""},
		{in: "-"},
		{in: "0x"},
		{in: "1 2"},
		{in: "12a", h: 0x12a, hok: true},
		{in: "12g"},
	} {
		u, uok := parseUint([]byte(tc.in))
		i, iok := parseInt([]byte(tc.in))
		h, hok := parseHex([]byte(tc.in))
		if u != tc.u || uok != tc.uok || i != tc.i || iok != tc.iok || h != tc.h || hok != tc.hok {
			t.Errorf("%q: uint %d %v, int %d %v, hex %d %v", tc.in, u, uok, i, iok, h, hok)
		}
	}
}

func TestFields(t *testing.T) {
	f, rest := nextField([]byte(" \tab  cd"))
	if string(f) != "ab" || string(rest) != "  cd" {
		t.Errorf("nextField: %q %q", f, rest)
	}
	if got := string(skipFields([]byte("a b c d"), 2)); got != " c d" {
		t.Errorf("skipFields: %q", got)
	}
	var v [4]uint64
	if n := parseUints([]byte(" 1 2 x 4"), v[:]); n != 2 || v[0] != 1 || v[1] != 2 {
		t.Errorf("parseUints: %d %v", n, v)
	}
}

// TestShortReads checks that a long file is read to EOF when each read
// returns less data than asked, and that a single-record read does one read.
func TestShortReads(t *testing.T) {
	data := strings.Repeat("0123456789abcdef", 20000) // larger than the buffer
	for name, r := range map[string]io.Reader{
		"one byte": iotest.OneByteReader(strings.NewReader(data)),
		"half":     iotest.HalfReader(strings.NewReader(data)),
		"data+EOF": iotest.DataErrReader(strings.NewReader(data)),
	} {
		var f files
		got, err := f.fill(r, true)
		if err != nil || string(got) != data {
			t.Errorf("%s: %d bytes, %v; want %d bytes", name, len(got), err, len(data))
		}
	}
	var f files
	got, err := f.fill(iotest.OneByteReader(strings.NewReader("12345\n")), false)
	if err != nil || string(got) != "1" {
		t.Errorf("single record: %q %v", got, err)
	}
	// A single-record read that fills the buffer goes on.
	f = files{buf: make([]byte, 4)}
	got, err = f.fill(strings.NewReader("123456789"), false)
	if err != nil || string(got) != "123456789" {
		t.Errorf("full buffer: %q %v", got, err)
	}
	if _, err := f.fill(iotest.ErrReader(errors.New("boom")), true); err == nil {
		t.Error("no error from a failing reader")
	}
}

// TestShortReadsDiskstats parses a diskstats file that comes in short reads.
func TestShortReadsDiskstats(t *testing.T) {
	var b strings.Builder
	for i := range 3000 {
		b.WriteString("   8       0 sd")
		b.WriteString(string(rune('a' + i%26)))
		b.WriteString(strings.Repeat("x", i/26))
		b.WriteString(" 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17\n")
	}
	var f files
	data, err := f.fill(iotest.HalfReader(strings.NewReader(b.String())), true)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]diskStat{}
	parseDiskstats(data, m)
	if len(m) != 3000 {
		t.Fatalf("%d rows, want 3000", len(m))
	}
	want := diskStat{reads: 1, readSectors: 3, readMs: 4, writes: 5, writeSectors: 7, writeMs: 8}
	if m["sda"] != want {
		t.Errorf("sda: %+v", m["sda"])
	}
}

func TestReadFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "f")
	if err := os.WriteFile(path, []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var f files
	for _, whole := range []bool{true, false} {
		got, err := f.read(path, whole)
		if err != nil || string(got) != "hello\n" {
			t.Errorf("whole=%v: %q %v", whole, got, err)
		}
	}
	if _, err := f.read(filepath.Join(dir, "none"), true); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing file: %v", err)
	}
	if _, err := f.read(dir, true); err == nil {
		t.Error("read of a directory: no error")
	}
	names, err := f.dirNames(dir, nil)
	if err != nil || !reflect.DeepEqual(names, []string{"f"}) {
		t.Errorf("dirNames: %v %v", names, err)
	}
	if _, err := f.dirNames(path, nil); err == nil {
		t.Error("dirNames of a file: no error")
	}
}

func TestParseStat(t *testing.T) {
	for _, tc := range []struct {
		in    string
		used  uint64
		btime uint64
		ok    bool
	}{
		{"cpu  10 20 30 1000 50 60 70 80 90 0\ncpu0 1 1 1 1 1 1 1 1 1 1\nintr 1 2 3\nbtime 1700000000\n", 10 + 20 + 30 + 60 + 70 + 80, 1700000000, true},
		{"cpu  10 20 30 1000 50 60 70\nbtime 5\n", 10 + 20 + 30 + 60 + 70, 5, true}, // old kernel: no steal
		{"cpu  10 20 30\nbtime 5\n", 0, 0, false},
		{"cpu  1 2 3 4 5 6 7 8\n", 0, 0, false},
		{"btime 5\n", 0, 0, false},
		{"cpu  1 2 3 4 5 6 7 8\nbtime x\n", 0, 0, false},
		{"", 0, 0, false},
	} {
		s, err := parseStat([]byte(tc.in))
		if (err == nil) != tc.ok || (tc.ok && (s.used != tc.used || s.btime != tc.btime)) {
			t.Errorf("%q: %+v %v", tc.in, s, err)
		}
	}
}

func TestParseMeminfo(t *testing.T) {
	in := "MemTotal:       1000 kB\nMemFree:  100 kB\nMemAvailable: 400 kB\nBuffers: 1 kB\n" +
		"SwapTotal: 50 kB\nSwapFree: 20 kB\nHugePages_Total: 0\n"
	m, err := parseMeminfo([]byte(in))
	want := memInfo{total: 1000 << 10, free: 100 << 10, available: 400 << 10, swapTotal: 50 << 10, swapFree: 20 << 10}
	if err != nil || m != want {
		t.Errorf("got %+v %v, want %+v", m, err, want)
	}
	if _, err := parseMeminfo([]byte("MemTotal: 1 kB\n")); err == nil {
		t.Error("missing lines: no error")
	}
}

func TestMemoryTypes(t *testing.T) {
	for _, tc := range []struct {
		m           memInfo
		used, cache float64
	}{
		{memInfo{total: 1000, free: 100, available: 400}, 600, 300},
		// MemAvailable below MemFree (large reserves): no negative cache.
		{memInfo{total: 1000, free: 500, available: 450}, 500, 0},
		// Odd kernel data: no negative used.
		{memInfo{total: 100, free: 200, available: 300}, 0, 100},
	} {
		used, cache := memoryTypes(tc.m)
		if used != tc.used || cache != tc.cache {
			t.Errorf("%+v: used %v cache %v, want %v %v", tc.m, used, cache, tc.used, tc.cache)
		}
	}
}

func TestParseVmstat(t *testing.T) {
	in, out, ok := parseVmstat([]byte("nr_free_pages 1\npswpin 7\npgpgin 3\npswpout 9\n"))
	if !ok || in != 7 || out != 9 {
		t.Errorf("got %d %d %v", in, out, ok)
	}
	if _, _, ok := parseVmstat([]byte("pswpin 7\n")); ok {
		t.Error("no pswpout: ok")
	}
}

func TestParsePressure(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want pressure
	}{
		{"some avg10=0.00 avg60=0.00 avg300=0.00 total=123\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=45\n",
			pressure{some: 123, full: 45, hasSome: true, hasFull: true}},
		{"some avg10=0.00 avg60=0.00 avg300=0.00 total=123\n", pressure{some: 123, hasSome: true}},
		{"some avg10=0.00 total=x\n", pressure{}},
		{"", pressure{}},
	} {
		if got := parsePressure([]byte(tc.in)); got != tc.want {
			t.Errorf("%q: %+v", tc.in, got)
		}
	}
}

func TestParseCPUInfo(t *testing.T) {
	in := "processor\t: 0\nmodel name\t: Example CPU @ 2.00GHz\ncpu MHz\t\t: 2100.500\nphysical id\t: 0\ncore id\t\t: 0\n\n" +
		"processor\t: 1\nmodel name\t: Example CPU @ 2.00GHz\ncpu MHz\t\t: 3000.000\nphysical id\t: 0\ncore id\t\t: 0\n\n" +
		"processor\t: 2\nmodel name\t: Example CPU @ 2.00GHz\nphysical id\t: 1\ncore id\t\t: 0\n\n" +
		"processor\t: 3\nmodel name\t: Example CPU @ 2.00GHz\nphysical id\t: 1\ncore id\t\t: 1\n\n"
	s, mhz := parseCPUInfo([]byte(in))
	if s.threads != 4 || s.sockets != 2 || s.cores != 3 || s.cpuModel != "Example CPU @ 2.00GHz" || mhz != 2100.5 {
		t.Errorf("got %+v %v", s, mhz)
	}
	// No physical id (some virtual machines): one socket, one core per thread.
	s, _ = parseCPUInfo([]byte("processor\t: 0\n\nprocessor\t: 1\n"))
	if s.threads != 2 || s.sockets != 1 || s.cores != 2 {
		t.Errorf("no topology: %+v", s)
	}
}

func TestParseVersion(t *testing.T) {
	for in, want := range map[string]string{
		"sub version { return '8.2.4'; }": "8.2.4",
		"sub version_text {\n    return '9.0/abc';\n}\nsub version {\n    return \"9.0.3\";\n}\n": "9.0.3",
		"sub version {\n    return '8.4.1';\n}\n":                                                 "8.4.1",
		"sub release { return '8.2'; }":                                                           "",
		"sub version { return 8; }":                                                               "",
		"sub version { return '8.2":                                                               "",
		"":                                                                                        "",
	} {
		if got := parseVersion([]byte(in)); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

func TestParseNetDevLine(t *testing.T) {
	name, st, ok := parseNetDevLine([]byte("  eno1: 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16"))
	want := netStat{rxBytes: 1, rxPackets: 2, rxErrs: 3, rxDrop: 4, txBytes: 9, txPackets: 10, txErrs: 11, txDrop: 12}
	if !ok || string(name) != "eno1" || st != want {
		t.Errorf("got %q %+v %v", name, st, ok)
	}
	// A long name has no space after the colon.
	if name, _, ok := parseNetDevLine([]byte("vmbr0v100:1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16")); !ok || string(name) != "vmbr0v100" {
		t.Errorf("long name: %q %v", name, ok)
	}
	for _, in := range []string{"Inter-|   Receive", " face |bytes    packets", "eth0: 1 2 3"} {
		if _, _, ok := parseNetDevLine([]byte(in)); ok {
			t.Errorf("%q: ok", in)
		}
	}
}

func TestSkip(t *testing.T) {
	for name, want := range map[string]bool{
		"lo": true, "tap100i0": true, "fwbr100i0": true, "fwpr100p0": true, "fwln100i0": true,
		"veth200i0": true, "eno1": false, "vmbr0": false, "bond0.100": false, "lo1": false, "vethx": true,
		"myveth0": false,
	} {
		if got := skipInterface([]byte(name)); got != want {
			t.Errorf("skipInterface(%s) = %v", name, got)
		}
	}
	for name, want := range map[string]bool{
		"sda": true, "nvme0n1": true, "sr0": true, "md0": true,
		"loop0": false, "zram0": false, "dm-0": false, "ram0": false,
	} {
		if got := hostDisk(name); got != want {
			t.Errorf("hostDisk(%s) = %v", name, got)
		}
	}
}

func TestInterfaceSysfs(t *testing.T) {
	dir := t.TempDir()
	write := func(ifc, file, data string) {
		t.Helper()
		p := filepath.Join(dir, ifc, file)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("bond0", "uevent", "DEVTYPE=bond\nINTERFACE=bond0\n")
	write("vmbr0", "uevent", "DEVTYPE=bridge\nINTERFACE=vmbr0\n")
	write("vlan5", "uevent", "DEVTYPE=vlan\nINTERFACE=vlan5\n")
	write("wlan0", "uevent", "DEVTYPE=wlan\nINTERFACE=wlan0\n")
	write("wlan0", "device/vendor", "0x8086\n")
	write("eno1", "uevent", "INTERFACE=eno1\n")
	write("eno1", "device/vendor", "0x8086\n")
	write("dummy0", "uevent", "INTERFACE=dummy0\n")
	r := New(Options{})
	for ifc, want := range map[string]string{
		"bond0": "bond", "vmbr0": "bridge", "vlan5": "vlan", "wlan0": "physical",
		"eno1": "physical", "dummy0": "other", "none": "other",
	} {
		if got := r.ifaceKind(filepath.Join(dir, ifc) + "/"); got != want {
			t.Errorf("kind of %s: %s, want %s", ifc, got, want)
		}
	}

	for _, tc := range []struct {
		operstate, carrier string
		want               bool
	}{
		{"up\n", "", true},
		{"down\n", "1\n", false},
		{"unknown\n", "1\n", true},
		{"unknown\n", "0\n", false},
		{"unknown\n", "", false}, // no carrier file
		{"dormant\n", "1\n", false},
		{"", "", false}, // no operstate file
	} {
		ifc := "x" + strings.TrimSpace(tc.operstate) + strings.TrimSpace(tc.carrier)
		if tc.operstate != "" {
			write(ifc, "operstate", tc.operstate)
		}
		if tc.carrier != "" {
			write(ifc, "carrier", tc.carrier)
		}
		if got := r.ifaceUp(filepath.Join(dir, ifc) + "/"); got != tc.want {
			t.Errorf("operstate %q carrier %q: %v", tc.operstate, tc.carrier, got)
		}
	}
}

func TestVMConfig(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want vmConfig
	}{
		{
			name: "defaults",
			in:   "ostype: l26\n",
			want: vmConfig{ostype: "l26", memMiB: 512},
		},
		{
			name: "cores and sockets",
			in:   "#comment: x\ncores: 4\nsockets: 2\nmemory: 2048\nname: web01\n",
			want: vmConfig{name: "web01", cores: 4, sockets: 2, memMiB: 2048},
		},
		{
			name: "vcpus and current memory",
			in:   "cores: 4\nsockets: 2\nvcpus: 3\nmemory: current=8192\n",
			want: vmConfig{cores: 4, sockets: 2, vcpus: 3, memMiB: 8192},
		},
		{
			name: "bad memory keeps the default",
			in:   "memory: max=4096\n",
			want: vmConfig{memMiB: 512},
		},
		{
			name: "snapshots",
			in: "name: a\n\n[snap1]\nname: b\nmemory: 99\nsnaptime: 300\n\n[snap2]\nsnaptime: 200\n" +
				"\n[snap3]\nparent: snap2\n\n[PENDING]\nsnaptime: 100\n\n[special:cloudinit]\nsnaptime: 50\n",
			want: vmConfig{name: "a", memMiB: 512, snapshots: 3, oldest: 200, hasOldest: true},
		},
		{
			name: "snapshot without snaptime",
			in:   "[s]\nparent: x\n",
			want: vmConfig{memMiB: 512, snapshots: 1},
		},
		{
			name: "onboot 1",
			in:   "name: a\nonboot: 1\n",
			want: vmConfig{name: "a", memMiB: 512, onboot: true},
		},
		{
			name: "onboot 0",
			in:   "name: a\nonboot: 0\n",
			want: vmConfig{name: "a", memMiB: 512},
		},
		{
			name: "no onboot",
			in:   "name: a\n",
			want: vmConfig{name: "a", memMiB: 512},
		},
		{
			name: "onboot only in a snapshot",
			in:   "name: a\n\n[s]\nonboot: 1\n\n[PENDING]\nonboot: 1\n",
			want: vmConfig{name: "a", memMiB: 512, snapshots: 1},
		},
		{
			name: "template",
			in:   "name: base\nonboot: 1\ntemplate: 1\n",
			want: vmConfig{name: "base", memMiB: 512, onboot: true, template: true},
		},
		{
			name: "disks and networks",
			in: "scsi0: local-lvm:vm-100-disk-0,iothread=1,size=32G\n" +
				"virtio1: file=vmdata:vm-100-disk-1,size=100\n" +
				"sata2: local:100/vm-100-disk-2.qcow2,size=1.5T\n" +
				"ide2: none,media=cdrom\n" +
				"ide0: local:iso/debian.iso,media=cdrom,size=600M\n" +
				"scsi3: /dev/disk/by-path/pci-0000:00:1f.2-ata-1,size=1T\n" +
				"scsi4: none\n" +
				"scsihw: virtio-scsi-pci\n" +
				"efidisk0: local-lvm:vm-100-disk-9,size=4M\n" +
				"unused0: local-lvm:vm-100-disk-7\n" +
				"net0: virtio=BC:24:11:00:00:01,bridge=vmbr0\nnet10: e1000=BC:24:11:00:00:02,bridge=vmbr1\nnetx: y\n",
			want: vmConfig{memMiB: 512,
				disks: []vmDisk{
					{key: "scsi0", storage: "local-lvm", volume: "vm-100-disk-0", size: 32 << 30, hasSize: true},
					{key: "virtio1", storage: "vmdata", volume: "vm-100-disk-1", size: 100, hasSize: true},
					{key: "sata2", storage: "local", volume: "100/vm-100-disk-2.qcow2", size: 1.5 * (1 << 40), hasSize: true},
				},
				nets: []string{"net0", "net10"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var c vmConfig
			c.parse([]byte(tc.in))
			if len(c.disks) == 0 {
				c.disks = nil
			}
			if len(c.nets) == 0 {
				c.nets = nil
			}
			if !reflect.DeepEqual(c, tc.want) {
				t.Errorf("got  %+v\nwant %+v", c, tc.want)
			}
		})
	}
	// The parser reuses the slices and resets all fields.
	var c vmConfig
	c.parse([]byte("name: a\nonboot: 1\ntemplate: 1\nscsi0: s:v,size=1K\nnet0: x\n[s]\nsnaptime: 5\n"))
	c.parse([]byte("cores: 2\n"))
	if c.name != "" || len(c.disks) != 0 || len(c.nets) != 0 || c.snapshots != 0 || c.hasOldest || c.cpuCount() != 2 ||
		c.onboot || c.template {
		t.Errorf("not reset: %+v", c)
	}
}

func TestCPUCount(t *testing.T) {
	for _, tc := range []struct {
		c    vmConfig
		want uint64
	}{
		{vmConfig{}, 1},
		{vmConfig{cores: 4}, 4},
		{vmConfig{sockets: 2}, 2},
		{vmConfig{cores: 4, sockets: 2}, 8},
		{vmConfig{cores: 4, sockets: 2, vcpus: 5}, 5},
	} {
		if got := tc.c.cpuCount(); got != tc.want {
			t.Errorf("%+v: %d, want %d", tc.c, got, tc.want)
		}
	}
}

func TestParseSize(t *testing.T) {
	for in, want := range map[string]float64{
		"1024": 1024, "4K": 4 << 10, "512M": 512 << 20, "32G": 32 << 30, "2T": 2 << 40, "1.5G": 1.5 * (1 << 30),
	} {
		if got, ok := parseSize(in); !ok || got != want {
			t.Errorf("%s: %v %v, want %v", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "G", "-1G", "1P", "x", "1e3", "+1", "1.", ".5", "1.5.5", "99999999999999999999G"} {
		if got, ok := parseSize(in); ok {
			t.Errorf("%q: %v, want an error", in, got)
		}
	}
}

func TestParseStartTime(t *testing.T) {
	// The command name can have spaces and ")".
	line := "2000 (CPU 0/KVM) x) S 1 2000 2000 0 -1 4325696 1 0 0 0 10 20 0 0 20 0 9 0 123456 8589934592 1 2 3\n"
	if v, ok := parseStartTime([]byte(line)); !ok || v != 123456 {
		t.Errorf("got %d %v", v, ok)
	}
	for _, in := range []string{"", "2000 (kvm S 1", "2000 (kvm) S 1 2 3"} {
		if _, ok := parseStartTime([]byte(in)); ok {
			t.Errorf("%q: ok", in)
		}
	}
}

func TestIsVCPUThread(t *testing.T) {
	for comm, want := range map[string]bool{
		"CPU 0/KVM": true, "CPU 15/KVM": true, "CPU /KVM": false, "CPU 0/TCG": false,
		"kvm": false, "CPU x/KVM": false, "IO CPU 0/KVM": false,
	} {
		if got := isVCPUThread([]byte(comm)); got != want {
			t.Errorf("%q: %v", comm, got)
		}
	}
}

func TestVMIDFromName(t *testing.T) {
	for name, want := range map[string]uint64{
		"100.conf": 100, "999999999.conf": 999999999, "1.conf": 1,
		"100.conf.tmp": 0, "abc.conf": 0, "0.conf": 0, "0100.conf": 0, "1000000000.conf": 0, ".conf": 0, "100": 0,
	} {
		got, ok := vmIDFromName(name)
		if got != want || ok != (want > 0) {
			t.Errorf("%s: %d %v", name, got, ok)
		}
	}
}

func TestParseStorageConfig(t *testing.T) {
	in := `# comment
dir: local
	path /var/lib/vz
	content iso,vztmpl,backup

lvmthin: local-lvm
	thinpool data
	vgname pve
	content rootdir,images

lvm: vmdata
	vgname vmdata
	disable

lvmthin: other
	thinpool data
	vgname pve2
	nodes pve02, pve03

lvmthin: mine
	thinpool data
	vgname pve3
	nodes pve02,pve01

lvmthin: nopool
	vgname pve

dir: nopath
	content images

dir: off
	path /x
	disable

dir: mnt
	path /mnt/a
	is_mountpoint YES

dir: mnt2
	path /mnt/b/data
	is_mountpoint /mnt/b

dir: mnt3
	path /mnt/c
	is_mountpoint no

nfs: n
	path /mnt/pve/n
	server 192.0.2.10

zfspool: z
	pool rpool

dir: after-blank
	path /a

	path /b
`
	got := parseStorageConfig([]byte(in), "pve01", nil)
	want := []storage{
		{id: "local", typ: "dir", path: "/var/lib/vz", export: true},
		{id: "local-lvm", typ: "lvmthin", vg: "pve", pool: "data", export: true},
		{id: "vmdata", typ: "lvm", vg: "vmdata"},
		{id: "other", typ: "lvmthin", vg: "pve2", pool: "data"},
		{id: "mine", typ: "lvmthin", vg: "pve3", pool: "data", export: true},
		{id: "nopool", typ: "lvmthin", vg: "pve"},
		{id: "nopath", typ: "dir"},
		{id: "off", typ: "dir", path: "/x"},
		{id: "mnt", typ: "dir", path: "/mnt/a", mount: "/mnt/a", export: true},
		{id: "mnt2", typ: "dir", path: "/mnt/b/data", mount: "/mnt/b", export: true},
		{id: "mnt3", typ: "dir", path: "/mnt/c", export: true},
		{id: "after-blank", typ: "dir", path: "/a", export: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got\n%+v\nwant\n%+v", got, want)
	}
	if got := parseStorageConfig(nil, "pve01", nil); len(got) != 0 {
		t.Errorf("empty file: %+v", got)
	}
}

// TestParseStorageConfigDisable: disable is a boolean, as in Proxmox VE.
func TestParseStorageConfigDisable(t *testing.T) {
	for _, tc := range []struct {
		lines    string
		disabled bool
	}{
		{"", false},
		{"\tdisable\n", true},
		{"\tdisable  \n", true},
		{"\tdisable 1\n", true},
		{"\tdisable yes\n", true},
		{"\tdisable On\n", true},
		{"\tdisable TRUE\n", true},
		{"\tdisable 0\n", false},
		{"\tdisable no\n", false},
		{"\tdisable off\n", false},
		{"\tdisable False\n", false},
		{"\tdisable maybe\n", false},             // not a boolean: ignored
		{"\tdisable maybe\n\tdisable 1\n", true}, // the first valid value
		{"\tdisable off\n\tdisable 1\n", false},  // the first value
		{"\tdisable\n\tdisable 0\n", true},
	} {
		got := parseStorageConfig([]byte("dir: d\n\tpath /d\n"+tc.lines), "pve01", nil)
		if len(got) != 1 || got[0].export == tc.disabled {
			t.Errorf("%q: %+v, want disabled %v", tc.lines, got, tc.disabled)
		}
	}
}

// TestParseStorageConfigDuplicate: a later section with the same ID
// replaces the earlier section, also with another type.
func TestParseStorageConfigDuplicate(t *testing.T) {
	in := `dir: twice
	path /a

dir: other
	path /o

dir: twice
	path /b

dir: typ
	path /t

lvmthin: typ
	thinpool data
	vgname pve

dir: gone
	path /g

nfs: gone
	path /mnt/pve/gone
`
	got := parseStorageConfig([]byte(in), "pve01", nil)
	want := []storage{
		{id: "other", typ: "dir", path: "/o", export: true},
		{id: "twice", typ: "dir", path: "/b", export: true},
		{id: "typ", typ: "lvmthin", vg: "pve", pool: "data", export: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got\n%+v\nwant\n%+v", got, want)
	}
	// The caller's storages before out are kept.
	pre := []storage{{id: "twice", typ: "dir", path: "/x"}}
	if got := parseStorageConfig([]byte(in), "pve01", pre); len(got) != 4 || got[0] != pre[0] {
		t.Errorf("with a prefix: %+v", got)
	}
}

// TestParseStorageConfigHandEdited follows the SectionConfig parser of
// Proxmox VE for a file that was edited by hand.
func TestParseStorageConfigHandEdited(t *testing.T) {
	in := "dir: a\n" +
		"\tpath /a\n" +
		"  \t \n" + // only spaces: the section continues
		"\tis_mountpoint yes\n" +
		"    # an indented comment\n" +
		"path /x\n" + // not indented: ignored
		"dir: b\n" + // a header in a section: ignored
		"\tpath /b\n" + // the first value of path is used
		"\n" +
		"nfs: n\n" +
		"\tpath /mnt/pve/n\n" +
		"lvmthin: hidden\n" + // in the nfs section: ignored
		"\tthinpool data\n" +
		"\tvgname pve\n" +
		"\n" +
		"dir:c\n" +
		"\tpath /c\n" +
		"\n" +
		"dir: d extra\n" + // not a header
		"\tpath /d\n" +
		"\n" +
		" dir: e\n" + // not at column 0: not a header
		"\tpath /e\n" +
		"\n" +
		"lvmthin: f\r\n" +
		"\tthinpool data\n" +
		"\tvgname vg\n" +
		"\tnodes pve01\n" +
		"\tnodes pve02\n"
	got := parseStorageConfig([]byte(in), "pve01", nil)
	want := []storage{
		{id: "a", typ: "dir", path: "/a", mount: "/a", export: true},
		{id: "c", typ: "dir", path: "/c", export: true},
		{id: "f", typ: "lvmthin", vg: "vg", pool: "data", export: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got\n%+v\nwant\n%+v", got, want)
	}
}

func TestSectionHeader(t *testing.T) {
	for _, tc := range []struct{ in, typ, id string }{
		{"dir: local", "dir", "local"},
		{"dir:local", "dir", "local"},
		{"dir:\t local \t", "dir", "local"},
		{"lvmthin: local-lvm\r", "lvmthin", "local-lvm"},
		{"a:b: c", "a:b", "c"},
		{"a:b:c", "a:b", "c"},
		{"dir:", "", ""},
		{"dir: ", "", ""},
		{":x", "", ""},
		{": x", "", ""},
		{"dir local", "", ""},
		{"dir : local", "", ""},
		{"dir: a b", "", ""},
		{" dir: a", "", ""},
		{"\tdir: a", "", ""},
		{"", "", ""},
	} {
		typ, id, ok := sectionHeader([]byte(tc.in))
		if string(typ) != tc.typ || string(id) != tc.id || ok != (tc.typ != "") {
			t.Errorf("%q: %q %q %v, want %q %q", tc.in, typ, id, ok, tc.typ, tc.id)
		}
	}
}

func TestInVMScope(t *testing.T) {
	for _, tc := range []struct {
		cgroup string
		want   bool
	}{
		{"0::/qemu.slice/100.scope\n", true},
		{"0::/qemu.slice/100.scope/vcpu0\n", true},
		{"0::/qemu.slice/1100.scope\n", false},
		{"0::/qemu.slice/10.scope\n", false},
		{"0::/system.slice/ssh.service\n", false},
		{"", false},
	} {
		if got := inVMScope([]byte(tc.cgroup), "100"); got != tc.want {
			t.Errorf("%q: %v", tc.cgroup, got)
		}
	}
}

func TestMountPath(t *testing.T) {
	for _, tc := range []struct{ value, want string }{
		{"", ""}, {"0", ""}, {"no", ""}, {"Off", ""}, {"false", ""},
		{"1", "/p"}, {"yes", "/p"}, {"ON", "/p"}, {"true", "/p"},
		{"/mnt/x", "/mnt/x"},
	} {
		if got := mountPath(tc.value, "/p"); got != tc.want {
			t.Errorf("%q: %q, want %q", tc.value, got, tc.want)
		}
	}
}

func TestHasNode(t *testing.T) {
	for _, tc := range []struct {
		nodes string
		want  bool
	}{
		{"pve01", true}, {"pve02,pve01", true}, {"pve02, pve01 ", true},
		{"pve02", false}, {"", false}, {"pve011", false}, {",", false},
	} {
		if got := hasNode(tc.nodes, "pve01"); got != tc.want {
			t.Errorf("%q: %v", tc.nodes, got)
		}
	}
	if hasNode("pve01", "") {
		t.Error("empty host name matches")
	}
}

func TestThinHealth(t *testing.T) {
	for mode, want := range map[string]string{
		"rw": "rw", "ro": "ro", "out_of_data_space": "out_of_data_space", "fail": "fail", "Fail": "fail",
		"": "fail", "needs_check": "fail",
	} {
		v, state := thinHealth(mode)
		if state != want || (state == "rw") != (v == 0) || (state != "rw" && v != 2) {
			t.Errorf("%q: %d %q", mode, v, state)
		}
	}
}
