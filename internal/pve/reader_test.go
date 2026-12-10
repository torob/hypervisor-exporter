// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package pve

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/torob/hypervisor-exporter/internal/devmapper"
	"github.com/torob/hypervisor-exporter/internal/metric"
	"github.com/torob/hypervisor-exporter/internal/pve/pvetest"
)

var update = flag.Bool("update", false, "write the golden files")

// newRoot writes a fake root with n VMs.
func newRoot(t testing.TB, vms int) *pvetest.Root {
	t.Helper()
	root, err := pvetest.Write(t.TempDir(), pvetest.Config{VMs: vms})
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// fakeStatfs is a statfs with fixed numbers: 1 TiB, 400 GiB used. A path
// that does not exist gives the error of stat.
func fakeStatfs(path string, st *syscall.Statfs_t) error {
	if _, err := os.Stat(path); err != nil {
		return err
	}
	*st = syscall.Statfs_t{Bsize: 4096, Blocks: (1 << 40) / 4096, Bfree: (1<<40 - 400<<30) / 4096}
	return nil
}

// newReader returns a reader of root with the fake thin pools and the fake
// statfs, and a buffer with its log.
func newReader(root *pvetest.Root, dm devmapper.Source) (*Reader, *bytes.Buffer) {
	var logs bytes.Buffer
	r := New(Options{
		Root:     root.Dir,
		Node:     "pve01",
		Hostname: "pve01",
		DM:       dm,
		Logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{
			Level: slog.LevelWarn,
			ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
				if a.Key == slog.TimeKey {
					return slog.Attr{}
				}
				return a
			},
		})),
	})
	r.statfs = fakeStatfs
	return r, &logs
}

// format writes samples in the text format, sorted by metric name, without
// HELP and TYPE lines.
func format(samples []metric.Sample) string {
	res, errs := metric.NewResult(append([]metric.Sample(nil), samples...))
	var b strings.Builder
	for _, err := range errs {
		fmt.Fprintf(&b, "# error: %v\n", err)
	}
	for _, s := range res {
		b.WriteString(s.Desc.Name)
		sep := "{"
		for i, v := range s.Labels {
			if v == "" {
				continue
			}
			fmt.Fprintf(&b, "%s%s=%q", sep, s.Desc.Labels[i], v)
			sep = ","
		}
		if sep == "," {
			b.WriteString("}")
		}
		b.WriteString(" " + strconv.FormatFloat(s.Value, 'g', -1, 64) + "\n")
	}
	return b.String()
}

// read reads r once and fails the test on an error.
func read(t testing.TB, r *Reader) string {
	t.Helper()
	s, err := r.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return format(s)
}

// lines returns the lines of out that start with prefix.
func lines(out, prefix string) []string {
	var l []string
	for line := range strings.Lines(out) {
		if strings.HasPrefix(line, prefix) {
			l = append(l, strings.TrimSuffix(line, "\n"))
		}
	}
	return l
}

func TestGolden(t *testing.T) {
	root := newRoot(t, 3)
	r, logs := newReader(root, root.DM())
	got := read(t, r)
	golden := filepath.Join("testdata", "golden.prom")
	if *update {
		if err := os.WriteFile(golden, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("output differs from %s (run with -update to see the change):\n%s", golden, diff(string(want), got))
	}
	if logs.Len() > 0 {
		t.Errorf("unexpected log:\n%s", logs)
	}
	// A second read gives the same output: the buffers are reused safely.
	if again := read(t, r); again != got {
		t.Errorf("second read differs:\n%s", diff(got, again))
	}
}

// diff returns the lines that are only in a or only in b.
func diff(a, b string) string {
	in := func(s string) map[string]bool {
		m := map[string]bool{}
		for l := range strings.Lines(s) {
			m[l] = true
		}
		return m
	}
	ma, mb := in(a), in(b)
	var out strings.Builder
	for l := range strings.Lines(a) {
		if !mb[l] {
			out.WriteString("- " + l)
		}
	}
	for l := range strings.Lines(b) {
		if !ma[l] {
			out.WriteString("+ " + l)
		}
	}
	return out.String()
}

func TestNotMounted(t *testing.T) {
	root := newRoot(t, 1)
	if err := os.Remove(root.Path("/etc/pve/.version")); err != nil {
		t.Fatal(err)
	}
	r, _ := newReader(root, root.DM())
	_, err := r.Read(context.Background())
	if err == nil || !strings.Contains(err.Error(), "/etc/pve is not mounted") {
		t.Fatalf("got error %v, want /etc/pve is not mounted", err)
	}
}

func TestRequiredFiles(t *testing.T) {
	for _, tc := range []struct {
		file, data string
	}{
		{"/proc/stat", ""},
		{"/proc/stat", "cpu  1 2 3\nbtime 1\n"},
		{"/proc/stat", "cpu  1 2 3 4 5 6 7 8\n"},
		{"/proc/meminfo", ""},
		{"/proc/meminfo", "MemTotal: 1 kB\nMemFree: 1 kB\n"},
		{"/proc/meminfo", "MemTotal: x kB\nMemFree: 1 kB\nMemAvailable: 1 kB\nSwapTotal: 0 kB\nSwapFree: 0 kB\n"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			root := newRoot(t, 1)
			r, _ := newReader(root, root.DM())
			if err := os.WriteFile(root.Path(tc.file), []byte(tc.data), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Read(context.Background()); err == nil {
				t.Fatalf("%s %q: no error", tc.file, tc.data)
			}
			if err := os.Remove(root.Path(tc.file)); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Read(context.Background()); err == nil {
				t.Fatalf("%s missing: no error", tc.file)
			}
		})
	}
}

// TestOptionalFiles removes each optional file: the read works and only the
// series of that file go away.
func TestOptionalFiles(t *testing.T) {
	for _, tc := range []struct {
		remove string
		gone   []string // series prefixes that go away
	}{
		{"/proc/vmstat", []string{"hypervisor_host_memory_swap_in_bytes_total", "hypervisor_host_memory_swap_out_bytes_total"}},
		{"/proc/pressure", []string{"hypervisor_host_pressure_stall_seconds_total"}},
		{"/sys/kernel/mm/ksm", []string{"hypervisor_host_memory_sharing_saved_bytes"}},
		{"/proc/diskstats", []string{"hypervisor_host_disk_reads_completed_total", "hypervisor_vm_disk_reads_completed_total"}},
		{"/proc/net/dev", []string{"hypervisor_host_network_up", "hypervisor_vm_network_receive_bytes_total"}},
		{"/usr/share/perl5/PVE/pvecfg.pm", nil},
		{"/sys/class/dmi", nil},
		{"/sys/devices/system/cpu/cpu0/cpufreq", nil},
		{"/sys/fs/cgroup", []string{"hypervisor_vm_cpu_used_seconds_total", "hypervisor_vm_memory_used_bytes",
			"hypervisor_vm_pressure_stall_seconds_total", "hypervisor_vm_cpu_limited_seconds_total"}},
		{"/etc/pve/storage.cfg", []string{"hypervisor_storage_"}},
		{"/etc/pve/nodes/pve01/qemu-server", []string{"hypervisor_vm_"}},
		{"/run/qemu-server", []string{"hypervisor_vm_boot_time_seconds", "hypervisor_vm_cpu_ready_seconds_total"}},
		{"/sys/block", []string{"hypervisor_host_disk_"}},
		{"/proc/cpuinfo", []string{"hypervisor_host_cpu_count", "hypervisor_host_cpu_cores"}},
	} {
		t.Run(tc.remove, func(t *testing.T) {
			root := newRoot(t, 3)
			r, _ := newReader(root, root.DM())
			before := read(t, r)
			if err := os.RemoveAll(root.Path(tc.remove)); err != nil {
				t.Fatal(err)
			}
			r, _ = newReader(root, root.DM())
			after := read(t, r)
			for _, p := range tc.gone {
				if len(lines(before, p)) == 0 {
					t.Errorf("before: no %s series", p)
				}
				if l := lines(after, p); len(l) > 0 {
					t.Errorf("after: %d %s series, want none", len(l), p)
				}
			}
			if len(lines(after, "hypervisor_host_info")) != 1 || len(lines(after, "hypervisor_host_cpu_used_seconds_total")) != 1 {
				t.Errorf("after: no host series:\n%s", after)
			}
		})
	}
}

// TestStaticRetry: the reader reads each start value (cpuinfo, the
// frequency, each DMI file) again at each read until it was read once.
func TestStaticRetry(t *testing.T) {
	root := newRoot(t, 1)
	const (
		cpuinfo = "/proc/cpuinfo"
		cpufreq = "/sys/devices/system/cpu/cpu0/cpufreq"
		vendor  = "/sys/devices/virtual/dmi/id/sys_vendor"
		serial  = "/sys/devices/virtual/dmi/id/product_serial"
	)
	move := func(from, to string) {
		t.Helper()
		if err := os.Rename(root.Path(from), root.Path(to)); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{cpuinfo, cpufreq, serial} {
		move(p, p+".bak")
	}
	r, _ := newReader(root, root.DM())
	const info = `hypervisor_host_info{host="pve01",platform="proxmox",version="8.4.1",vendor="Example Vendor",model="Example Server X100"`
	const cpuModel = `cpu_model="Intel(R) Xeon(R) Gold 6338 CPU @ 2.00GHz"`
	for _, step := range []struct {
		name    string
		change  func()
		info    string // the host_info line after info
		threads []string
		freq    []string
	}{
		{"all missing", func() {}, "} 1", nil, nil},
		{"serial back, vendor changed", func() {
			move(serial+".bak", serial)
			if err := os.WriteFile(root.Path(vendor), []byte("Other Vendor\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, `,serial="EXAMPLE0001"} 1`, nil, nil},
		{"cpufreq back", func() { move(cpufreq+".bak", cpufreq) }, `,serial="EXAMPLE0001"} 1`,
			nil, []string{`hypervisor_host_cpu_frequency_hertz{host="pve01"} 2e+09`}},
		{"cpuinfo back", func() { move(cpuinfo+".bak", cpuinfo) }, `,serial="EXAMPLE0001",` + cpuModel + `} 1`,
			[]string{`hypervisor_host_cpu_threads{host="pve01"} 64`}, []string{`hypervisor_host_cpu_frequency_hertz{host="pve01"} 2e+09`}},
		{"all read once", func() {
			for _, p := range []string{cpuinfo, cpufreq, "/sys/devices/virtual/dmi"} {
				if err := os.RemoveAll(root.Path(p)); err != nil {
					t.Fatal(err)
				}
			}
		}, `,serial="EXAMPLE0001",` + cpuModel + `} 1`,
			[]string{`hypervisor_host_cpu_threads{host="pve01"} 64`}, []string{`hypervisor_host_cpu_frequency_hertz{host="pve01"} 2e+09`}},
	} {
		step.change()
		out := read(t, r)
		if l := lines(out, "hypervisor_host_info"); len(l) != 1 || l[0] != info+step.info {
			t.Errorf("%s: info %v, want %s", step.name, l, info+step.info)
		}
		if l := lines(out, "hypervisor_host_cpu_threads"); !slices.Equal(l, step.threads) {
			t.Errorf("%s: threads %v, want %v", step.name, l, step.threads)
		}
		if l := lines(out, "hypervisor_host_cpu_frequency_hertz"); !slices.Equal(l, step.freq) {
			t.Errorf("%s: frequency %v, want %v", step.name, l, step.freq)
		}
	}
}

// TestFrequencyFallback: base_frequency, then cpuinfo_max_freq, then "cpu
// MHz" of the first processor.
func TestFrequencyFallback(t *testing.T) {
	root := newRoot(t, 1)
	if err := os.WriteFile(root.Path("/proc/cpuinfo"), []byte("processor\t: 0\ncpu MHz\t\t: 2345.5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cpufreq := "/sys/devices/system/cpu/cpu0/cpufreq"
	for _, tc := range []struct{ remove, want string }{
		{"", "2e+09"},
		{cpufreq + "/base_frequency", "3.2e+09"},
		{cpufreq, "2.3455e+09"},
	} {
		if tc.remove != "" {
			if err := os.RemoveAll(root.Path(tc.remove)); err != nil {
				t.Fatal(err)
			}
		}
		r, _ := newReader(root, root.DM())
		want := `hypervisor_host_cpu_frequency_hertz{host="pve01"} ` + tc.want
		if l := lines(read(t, r), "hypervisor_host_cpu_frequency_hertz"); len(l) != 1 || l[0] != want {
			t.Errorf("without %q: %v, want %s", tc.remove, l, want)
		}
	}
}

func TestVMState(t *testing.T) {
	root := newRoot(t, 3)
	// VM 102 is stopped. A stale pid file (no process) keeps it stopped.
	if err := os.WriteFile(root.Path("/run/qemu-server/102.pid"), []byte("99999\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A bad pid file: VM 101 is not running.
	if err := os.WriteFile(root.Path("/run/qemu-server/101.pid"), []byte("abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r, _ := newReader(root, root.DM())
	out := read(t, r)
	want := []string{
		`hypervisor_vm_running{host="pve01",vm="web100",vm_id="100"} 1`,
		`hypervisor_vm_running{host="pve01",vm="VM 101",vm_id="101"} 0`,
		`hypervisor_vm_running{host="pve01",vm="db102",vm_id="102"} 0`,
	}
	if got := lines(out, "hypervisor_vm_running"); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, p := range []string{"hypervisor_vm_boot_time_seconds", "hypervisor_vm_cpu_ready_seconds_total",
		"hypervisor_vm_cpu_used_seconds_total"} {
		if l := lines(out, p); len(l) != 1 || !strings.Contains(l[0], `vm_id="100"`) {
			t.Errorf("%s: %v, want only VM 100", p, l)
		}
	}
	// A stopped VM has capacity from size= and no I/O series.
	if l := lines(out, `hypervisor_vm_disk_capacity_bytes{host="pve01",vm="VM 101"`); len(l) != 3 {
		t.Errorf("VM 101 disks: %v", l)
	}
	if l := lines(out, `hypervisor_vm_disk_reads_completed_total{host="pve01",vm="VM 101"`); len(l) != 0 {
		t.Errorf("VM 101 disk I/O: %v", l)
	}
}

// TestVMProcess: a VM runs only if the process of its pid file is in the
// cgroup of the VM. VM 102 of the fake root is stopped.
func TestVMProcess(t *testing.T) {
	stat := func(comm string) string {
		return "99999 (" + comm + ") S 1 99999 99999 0 -1 4325696 0 0 0 0 10 5 0 0 20 0 4 0 12345 0 0\n"
	}
	for _, tc := range []struct {
		name    string
		pidFile string            // "": no pid file
		files   map[string]string // more files in the root
		running bool
	}{
		{"no pid file", "", nil, false},
		{"bad pid file", "abc\n", nil, false},
		{"pid 0", "0\n", nil, false},
		{"no process", "99999\n", nil, false},
		{"PID used again", "99999\n", map[string]string{
			"/proc/99999/stat": stat("sshd"), "/proc/99999/cgroup": "0::/system.slice/ssh.service\n"}, false},
		{"PID of another VM", "2000\n", nil, false}, // the QEMU process of VM 100
		{"VMID with more digits", "99999\n", map[string]string{
			"/proc/99999/stat": stat("kvm"), "/proc/99999/cgroup": "0::/qemu.slice/1102.scope\n"}, false},
		{"no cgroup file", "99999\n", map[string]string{"/proc/99999/stat": stat("kvm")}, false},
		{"no stat file", "99999\n", map[string]string{"/proc/99999/cgroup": "0::/qemu.slice/102.scope\n"}, false},
		{"QEMU of the VM", "99999\n", map[string]string{
			"/proc/99999/stat": stat("kvm"), "/proc/99999/cgroup": "0::/qemu.slice/102.scope\n"}, true},
		{"cgroup v1", "99999\n", map[string]string{
			"/proc/99999/stat":   stat("kvm"),
			"/proc/99999/cgroup": "12:pids:/qemu.slice/102.scope\n1:name=systemd:/qemu.slice/102.scope\n0::/qemu.slice/102.scope\n"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newRoot(t, 3)
			files := map[string]string{}
			maps.Copy(files, tc.files)
			if tc.pidFile != "" {
				files["/run/qemu-server/102.pid"] = tc.pidFile
			}
			for name, data := range files {
				if err := os.MkdirAll(filepath.Dir(root.Path(name)), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(root.Path(name), []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			r, _ := newReader(root, root.DM())
			out := read(t, r)
			want := []string{`hypervisor_vm_running{host="pve01",vm="db102",vm_id="102"} ` + map[bool]string{false: "0", true: "1"}[tc.running]}
			if got := lines(out, `hypervisor_vm_running{host="pve01",vm="db102"`); !slices.Equal(got, want) {
				t.Errorf("got %v, want %v", got, want)
			}
			var boot []string
			if tc.running {
				boot = []string{`hypervisor_vm_boot_time_seconds{host="pve01",vm="db102",vm_id="102"} 1.70000012345e+09`}
			}
			if got := lines(out, `hypervisor_vm_boot_time_seconds{host="pve01",vm="db102"`); !slices.Equal(got, boot) {
				t.Errorf("boot time: %v, want %v", got, boot)
			}
		})
	}
	// A stale pid file of the fake root: the PID belongs to sshd now.
	root := newRoot(t, 10)
	r, _ := newReader(root, root.DM())
	if l := lines(read(t, r), `hypervisor_vm_running{host="pve01",vm="web109"`); len(l) != 1 || !strings.HasSuffix(l[0], " 0") {
		t.Errorf("VM 109 with a stale pid file: %v", l)
	}
}

func TestDevmapperErrors(t *testing.T) {
	root := newRoot(t, 3)
	dm := root.DM()
	r, logs := newReader(root, dm)
	out := read(t, r)
	if l := lines(out, `hypervisor_storage_health{host="pve01",storage="spare"`); len(l) != 1 ||
		!strings.HasSuffix(l[0], `state="missing"} 2`) {
		t.Errorf("missing pool: %v", l)
	}

	dm.Err = errors.New("open /dev/mapper/control: permission denied")
	out = read(t, r)
	if l := lines(out, "hypervisor_storage_"); strings.Contains(strings.Join(l, "\n"), "lvmthin") {
		t.Errorf("lvmthin series after an ioctl error:\n%s", strings.Join(l, "\n"))
	}
	if l := lines(out, `hypervisor_storage_health{host="pve01",storage="local",`); len(l) != 1 {
		t.Errorf("dir storage lost after an ioctl error: %v", l)
	}
	if n := strings.Count(logs.String(), "level=WARN"); n != 1 {
		t.Errorf("%d warnings, want 1:\n%s", n, logs)
	}
	read(t, r) // the same error: no new warning
	if n := strings.Count(logs.String(), "level=WARN"); n != 1 {
		t.Errorf("%d warnings after the same error, want 1:\n%s", n, logs)
	}
	dm.Err = errors.New("ioctl DM_TABLE_STATUS: input/output error")
	read(t, r)
	if n := strings.Count(logs.String(), "level=WARN"); n != 2 {
		t.Errorf("%d warnings after a new error, want 2:\n%s", n, logs)
	}
	dm.Err = nil
	if out := read(t, r); len(lines(out, `hypervisor_storage_health{host="pve01",storage="local-lvm"`)) != 1 {
		t.Errorf("no lvmthin series after the error went away")
	}
	dm.Err = errors.New("ioctl DM_TABLE_STATUS: input/output error")
	read(t, r) // the error came back: log it again
	if n := strings.Count(logs.String(), "level=WARN"); n != 3 {
		t.Errorf("%d warnings after the error came back, want 3:\n%s", n, logs)
	}

	// No source: no lvmthin storages, no warning.
	r, logs = newReader(root, nil)
	out = read(t, r)
	if strings.Contains(out, `storage_type="lvmthin"`) || logs.Len() > 0 {
		t.Errorf("nil source: lvmthin series or a log:\n%s\n%s", out, logs)
	}
}

func TestThinPoolModes(t *testing.T) {
	for _, tc := range []struct {
		mode  string
		want  string
		value string
		data  bool
	}{
		{"rw", "rw", "0", true},
		{"ro", "ro", "2", true},
		{"out_of_data_space", "out_of_data_space", "2", true},
		{"fail", "fail", "2", false},
		{"Fail", "fail", "2", false},
		{"Error", "fail", "2", false},
		{"", "fail", "2", false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			root := newRoot(t, 0)
			dm := &pvetest.DM{Pools: map[string]devmapper.ThinPool{
				"pve-data-tpool": {DataBlockSectors: 128, DataTotal: 1000, DataUsed: 250, MetaTotal: 100, MetaUsed: 10, Mode: tc.mode},
			}}
			r, _ := newReader(root, dm)
			out := read(t, r)
			sel := `{host="pve01",storage="local-lvm",storage_type="lvmthin"`
			want := fmt.Sprintf(`hypervisor_storage_health%s,state=%q} %s`, sel, tc.want, tc.value)
			if l := lines(out, "hypervisor_storage_health"+sel); len(l) != 1 || l[0] != want {
				t.Errorf("health: %v, want %s", l, want)
			}
			var data []string
			if tc.data {
				data = []string{
					"hypervisor_storage_capacity_bytes" + sel + "} 6.5536e+07",
					"hypervisor_storage_metadata_capacity_bytes" + sel + "} 409600",
					"hypervisor_storage_metadata_used_bytes" + sel + "} 40960",
					"hypervisor_storage_used_bytes" + sel + "} 1.6384e+07",
				}
			}
			var got []string
			for line := range strings.Lines(out) {
				if strings.Contains(line, sel+"}") {
					got = append(got, strings.TrimSuffix(line, "\n"))
				}
			}
			if strings.Join(got, "\n") != strings.Join(data, "\n") {
				t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(data, "\n"))
			}
		})
	}
}

// TestThinPoolFail: the device-mapper source gives Mode "fail" without an
// error for a device that is not a good thin pool. Only that storage changes:
// it has only the health series.
func TestThinPoolFail(t *testing.T) {
	root := newRoot(t, 0)
	dm := &pvetest.DM{Pools: maps.Clone(root.Pools)}
	dm.Pools["nvme--vg-fastpool-tpool"] = devmapper.ThinPool{Mode: "fail"}
	r, logs := newReader(root, dm)
	out := read(t, r)
	if l := lines(out, `hypervisor_storage_health{host="pve01",storage="fast"`); len(l) != 1 ||
		l[0] != `hypervisor_storage_health{host="pve01",storage="fast",storage_type="lvmthin",state="fail"} 2` {
		t.Errorf("fast: %v", l)
	}
	if strings.Contains(out, `storage="fast",storage_type="lvmthin"}`) {
		t.Errorf("fast has data series:\n%s", out)
	}
	if l := lines(out, `hypervisor_storage_used_bytes{host="pve01",storage="local-lvm"`); len(l) != 1 {
		t.Errorf("local-lvm: %v", l)
	}
	if logs.Len() > 0 {
		t.Errorf("unexpected log:\n%s", logs)
	}
}

func TestDirStorage(t *testing.T) {
	const archive = "60 28 8:17 / /mnt/archive rw,relatime shared:95 - ext4 /dev/sdb1 rw\n"
	withoutBackup := strings.Replace(pvetest.Mountinfo,
		"52 28 252:1 /srv/backup /mnt/backup rw,relatime shared:1 - ext4 /dev/mapper/pve-root rw,errors=remount-ro\n", "", 1)
	if withoutBackup == pvetest.Mountinfo {
		t.Fatal("no /mnt/backup line in pvetest.Mountinfo")
	}
	// relink makes /mnt/archive a symlink to target, with the directory
	// data under target.
	relink := func(target, dir string) func(t *testing.T, root *pvetest.Root) {
		return func(t *testing.T, root *pvetest.Root) {
			if err := os.MkdirAll(filepath.Join(dir, "data"), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(root.Path("/mnt/archive")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, root.Path("/mnt/archive")); err != nil {
				t.Fatal(err)
			}
		}
	}
	outside := t.TempDir()
	for _, tc := range []struct {
		name      string
		mountinfo string // "": no file
		setup     func(t *testing.T, root *pvetest.Root)
		backup    string // the states of the storages backup and archive
		archive   string
	}{
		// /mnt/backup is a bind mount of a directory of the root file
		// system: it has the device of its parent, and it is mounted.
		{"bind mount", pvetest.Mountinfo, nil, "ok", "not_mounted"},
		{"archive mounted", pvetest.Mountinfo + archive, nil, "ok", "ok"},
		{"not in the mount table", withoutBackup, nil, "not_mounted", "not_mounted"},
		{"no mount table", "", nil, "not_mounted", "not_mounted"},
		{"symlink and escaped space", pvetest.Mountinfo + "61 28 8:17 / /srv/arch\\040ive rw - ext4 /dev/sdb1 rw\n",
			func(t *testing.T, root *pvetest.Root) {
				relink("../srv/arch ive", root.Path("/srv/arch ive"))(t, root)
			}, "ok", "ok"},
		{"symlink out of the root", pvetest.Mountinfo + archive,
			func(t *testing.T, root *pvetest.Root) { relink(outside, outside)(t, root) }, "ok", "not_mounted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newRoot(t, 1)
			if err := os.Remove(root.Path("/proc/self/mountinfo")); err != nil {
				t.Fatal(err)
			}
			if tc.mountinfo != "" {
				if err := os.WriteFile(root.Path("/proc/self/mountinfo"), []byte(tc.mountinfo), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.setup != nil {
				tc.setup(t, root)
			}
			r, _ := newReader(root, nil)
			out := read(t, r)
			value := map[string]string{"ok": "0", "not_mounted": "2"}
			want := []string{
				`hypervisor_storage_health{host="pve01",storage="archive",storage_type="dir",state="` + tc.archive + `"} ` + value[tc.archive],
				`hypervisor_storage_health{host="pve01",storage="backup",storage_type="dir",state="` + tc.backup + `"} ` + value[tc.backup],
				`hypervisor_storage_health{host="pve01",storage="local",storage_type="dir",state="ok"} 0`,
				`hypervisor_storage_health{host="pve01",storage="usb",storage_type="dir",state="missing"} 2`,
			}
			if got := lines(out, "hypervisor_storage_health"); strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			n := 1 + strings.Count(tc.backup+tc.archive, "ok")
			if l := lines(out, "hypervisor_storage_capacity_bytes"); len(l) != n {
				t.Errorf("capacity series: %v, want %d", l, n)
			}
		})
	}
}

// TestMountinfoReads checks that a read reads the mount table one time, and
// only when a storage has is_mountpoint.
func TestMountinfoReads(t *testing.T) {
	root := newRoot(t, 1)
	// A directory instead of the file: each read of it fails and logs.
	if err := os.Remove(root.Path("/proc/self/mountinfo")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(root.Path("/proc/self/mountinfo"), 0o750); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	r := New(Options{Root: root.Dir, Node: "pve01", Hostname: "pve01",
		Logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	r.statfs = fakeStatfs
	const msg = "cannot read the mount table"
	read(t, r) // backup and archive have is_mountpoint
	read(t, r)
	if n := strings.Count(logs.String(), msg); n != 2 {
		t.Errorf("%d reads of the mount table in 2 reads, want 2:\n%s", n, logs.String())
	}
	cfg := "dir: local\n\tpath /var/lib/vz\n\ndir: backup\n\tpath /mnt/backup\n\tis_mountpoint no\n"
	if err := os.WriteFile(root.Path("/etc/pve/storage.cfg"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	read(t, r)
	if n := strings.Count(logs.String(), msg); n != 2 {
		t.Errorf("mount table read without is_mountpoint:\n%s", logs.String())
	}
}

// TestProbeDir uses the real statfs, symlinks and mount table.
func TestProbeDir(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{"a/b", "c"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{"link": "a", "a/b/up": "../../.."} {
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r := New(Options{Root: dir})
	p := r.probeDir("/a", "/link")
	var st syscall.Statfs_t
	if err := syscall.Statfs(filepath.Join(dir, "a"), &st); err != nil {
		t.Fatal(err)
	}
	if p.state != "ok" || p.capacity != float64(st.Blocks)*float64(st.Bsize) || p.used > p.capacity || p.mount != "/a" {
		t.Errorf("probe of /a: %+v", p)
	}
	for _, tc := range []struct {
		path, mount   string
		state, result string
	}{
		{"/none", "/a", "missing", ""},
		{"/file/x", "", "missing", ""},
		{"/a", "", "ok", ""},
		{"/a", "/none", "ok", ""},
		{"/a", "/c/../a/b", "ok", "/a/b"},
		{"/a", "/a/b/up", "ok", ""}, // the parent of the root
		{"/a", "/", "ok", "/"},
	} {
		if p := r.probeDir(tc.path, tc.mount); p.state != tc.state || p.mount != tc.result {
			t.Errorf("probe %s %s: %+v, want %s %q", tc.path, tc.mount, p, tc.state, tc.result)
		}
	}
	// The real root: "/" and "/proc" are in the mount table of this process.
	host := New(Options{Root: "/"})
	if p := host.probeDir("/proc", "/proc"); p.state != "ok" || p.mount != "/proc" || !host.isMounted(p.mount) {
		t.Errorf("/proc: %+v", p)
	}
	if !host.isMounted("/") || host.isMounted(filepath.Join(dir, "a")) || host.isMounted("") {
		t.Errorf("isMounted of / or of a temp dir is wrong")
	}
}

func TestUnescapeOctal(t *testing.T) {
	for in, want := range map[string]string{
		"/mnt/a":           "/mnt/a",
		`/mnt/my\040disk`:  "/mnt/my disk",
		`/a\011b\012c\134`: "/a\tb\nc\\",
		`/a\04`:            `/a\04`,
		`/a\400`:           `/a\400`,
		`/a\08x`:           `/a\08x`,
		`\`:                `\`,
	} {
		if got := string(unescapeOctal([]byte(in))); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// hangStatfs returns a statfs that blocks on the paths hang until release
// is closed. It sends to started when it blocks.
func hangStatfs(started chan<- struct{}, release <-chan struct{}, hang ...string) func(string, *syscall.Statfs_t) error {
	return func(path string, st *syscall.Statfs_t) error {
		if slices.Contains(hang, path) {
			started <- struct{}{}
			<-release
		}
		return fakeStatfs(path, st)
	}
}

// waitUnstuck waits until no dir probe is stuck. The cleanup goroutine
// deletes the entry after the probe returns.
func waitUnstuck(r *Reader) {
	for {
		r.stuckMu.Lock()
		n := len(r.stuck)
		r.stuckMu.Unlock()
		if n == 0 {
			return
		}
		runtime.Gosched()
	}
}

// hungStorages writes a storage.cfg with the thin pool local-lvm and n dir
// storages h0, h1, ... with the paths /mnt/pve/h0, ... (in the root). It
// returns the real paths.
func hungStorages(t *testing.T, root *pvetest.Root, n int, more string) []string {
	t.Helper()
	cfg := "lvmthin: local-lvm\n\tthinpool data\n\tvgname pve\n\n" + more
	var paths []string
	for i := range n {
		p := fmt.Sprintf("/mnt/pve/h%d", i)
		cfg += fmt.Sprintf("dir: h%d\n\tpath %s\n\n", i, p)
		if err := os.MkdirAll(root.Path(p), 0o750); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, root.Path(p))
	}
	if err := os.WriteFile(root.Path("/etc/pve/storage.cfg"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return paths
}

// TestProbeNotResponding: all dir probes of a read have one shared time
// limit. A probe that does not return in time gives the state
// not_responding, and the read works.
func TestProbeNotResponding(t *testing.T) {
	root := newRoot(t, 3)
	r, logs := newReader(root, root.DM())
	// The storage same has the path of h0: they share one probe.
	hung := hungStorages(t, root, 3, "dir: same\n\tpath /mnt/pve/h0\n\n")
	timeout := make(chan time.Time, 1) // a value ends the wait for the probes
	afterCalls := 0
	r.after = func(d time.Duration) <-chan time.Time {
		afterCalls++
		if d != 5*time.Second {
			t.Errorf("probe timeout %v", d)
		}
		return timeout
	}
	started, release := make(chan struct{}, 10), make(chan struct{})
	r.statfs = hangStatfs(started, release, hung...)
	outc := make(chan string, 1)
	go func() {
		s, err := r.Read(context.Background())
		if err != nil {
			t.Error(err)
		}
		outc <- format(s)
	}()
	for range hung {
		<-started // all probes run at the same time
	}
	timeout <- time.Time{}
	out := <-outc
	if afterCalls != 1 {
		t.Errorf("%d time limits in one read, want 1", afterCalls)
	}
	want := func(id, state, value string) string {
		return `hypervisor_storage_health{host="pve01",storage="` + id + `",storage_type="dir",state="` + state + `"} ` + value
	}
	check := func(name, out string, more ...string) {
		t.Helper()
		var w []string
		for i := range hung {
			w = append(w, want(fmt.Sprintf("h%d", i), "not_responding", "2"))
		}
		if got := lines(out, `hypervisor_storage_health{host="pve01",storage="h`); !slices.Equal(got, w) {
			t.Errorf("%s: got\n%s\nwant\n%s", name, strings.Join(got, "\n"), strings.Join(w, "\n"))
		}
		for _, m := range more {
			if !slices.Contains(lines(out, "hypervisor_storage_health"), m) {
				t.Errorf("%s: no %s", name, m)
			}
		}
		if len(lines(out, `hypervisor_storage_used_bytes{host="pve01",storage="h`)) != 0 ||
			len(lines(out, `hypervisor_storage_used_bytes{host="pve01",storage="local-lvm"`)) != 1 ||
			len(lines(out, "hypervisor_vm_info")) != 3 {
			t.Errorf("%s: wrong series:\n%s", name, out)
		}
	}
	check("first read", out, want("same", "not_responding", "2"))

	// The next read finds the probes stuck: it starts no new probe of them,
	// and it does not wait for them. A new dir storage works.
	hungStorages(t, root, 3, "dir: local\n\tpath /var/lib/vz\n\n")
	check("second read", read(t, r), want("local", "ok", "0"))
	select {
	case <-started:
		t.Error("a second probe of a stuck path")
	default:
	}
	if n := strings.Count(logs.String(), "a dir storage does not respond"); n != len(hung) {
		t.Errorf("%d warnings, want %d:\n%s", n, len(hung), logs)
	}
	close(release)
	waitUnstuck(r)
	out = read(t, r)
	for i := range hung {
		if l := lines(out, want(fmt.Sprintf("h%d", i), "ok", "0")); len(l) != 1 {
			t.Errorf("h%d not back after the probe returned", i)
		}
	}
}

// TestDuplicateStorageID: a later section with the same ID replaces the
// earlier section: one series for each storage.
func TestDuplicateStorageID(t *testing.T) {
	root := newRoot(t, 1)
	cfg := "dir: local\n\tpath /var/lib/vz\n\ndir: local\n\tpath /mnt/usb\n"
	if err := os.WriteFile(root.Path("/etc/pve/storage.cfg"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	r, _ := newReader(root, root.DM())
	out := read(t, r)
	want := []string{`hypervisor_storage_health{host="pve01",storage="local",storage_type="dir",state="missing"} 2`}
	if got := lines(out, "hypervisor_storage_"); !slices.Equal(got, want) || strings.Contains(out, "# error") {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// TestProbeReadTimeout: many hung dir storages, and a read timeout a little
// longer than the probe time limit: the read works, because the probes run
// at the same time. One after the other, they would take 8 limits.
func TestProbeReadTimeout(t *testing.T) {
	root := newRoot(t, 1)
	r, _ := newReader(root, root.DM())
	hung := hungStorages(t, root, 8, "")
	const limit = 200 * time.Millisecond
	r.after = func(time.Duration) <-chan time.Time { return time.After(limit) }
	release := make(chan struct{})
	defer close(release)
	r.statfs = hangStatfs(make(chan struct{}, len(hung)), release, hung...)
	ctx, cancel := context.WithTimeout(context.Background(), limit+800*time.Millisecond)
	defer cancel()
	s, err := r.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if l := lines(format(s), `hypervisor_storage_health{host="pve01",storage="h`); len(l) != len(hung) ||
		strings.Count(strings.Join(l, "\n"), `state="not_responding"`) != len(hung) {
		t.Errorf("health series:\n%s", strings.Join(l, "\n"))
	}
}

// TestProbeContextEnd: the read stops waiting for a dir probe when its
// context ends. The next read does not wait for the stuck path.
func TestProbeContextEnd(t *testing.T) {
	root := newRoot(t, 0)
	r, logs := newReader(root, nil)
	started, release := make(chan struct{}, 10), make(chan struct{})
	r.statfs = hangStatfs(started, release, root.Path("/var/lib/vz"))
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, err := r.Read(ctx)
		errc <- err
	}()
	<-started
	cancel()
	if err := <-errc; !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
	if !strings.Contains(logs.String(), "a dir storage does not respond") {
		t.Errorf("no warning: %s", logs)
	}
	out := read(t, r)
	if l := lines(out, `hypervisor_storage_health{host="pve01",storage="local"`); len(l) != 1 ||
		!strings.Contains(l[0], `state="not_responding"`) {
		t.Errorf("stuck storage: %v", l)
	}
	if l := lines(out, `hypervisor_storage_health{host="pve01",storage="usb"`); len(l) != 1 {
		t.Errorf("other storage lost: %v", l)
	}
	close(release)
	waitUnstuck(r)
	out = read(t, r)
	if l := lines(out, `hypervisor_storage_health{host="pve01",storage="local"`); len(l) != 1 || !strings.Contains(l[0], `state="ok"`) {
		t.Errorf("storage not back after the probe returned: %v", l)
	}
}

func TestContextDone(t *testing.T) {
	root := newRoot(t, 3)
	r, _ := newReader(root, root.DM())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.Read(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
}

func TestNodesFilter(t *testing.T) {
	root := newRoot(t, 0)
	for _, tc := range []struct {
		hostname string
		want     []string
	}{
		{"pve01", []string{"fast", "local-lvm", "spare"}},
		{"pve02", []string{"fast", "local-lvm", "remote-thin", "spare"}},
		{"pve09", []string{"local-lvm", "spare"}},
	} {
		dm := root.DM()
		dm.Pools["pve2-data-tpool"] = devmapper.ThinPool{DataBlockSectors: 128, DataTotal: 1, Mode: "rw"}
		r := New(Options{Root: root.Dir, Node: "node-label", Hostname: tc.hostname, DM: dm})
		r.statfs = fakeStatfs
		out := read(t, r)
		var got []string
		for _, l := range lines(out, "hypervisor_storage_health") {
			if strings.Contains(l, "lvmthin") {
				if !strings.Contains(l, `host="node-label"`) {
					t.Errorf("host label: %s", l)
				}
				i := strings.Index(l, `storage="`) + len(`storage="`)
				got = append(got, l[i:i+strings.IndexByte(l[i:], '"')])
			}
		}
		if strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Errorf("hostname %s: got %v, want %v", tc.hostname, got, tc.want)
		}
	}
}

func TestVMOrderAndFallback(t *testing.T) {
	root := newRoot(t, 3)
	dir := root.Path("/etc/pve/nodes/pve01/qemu-server")
	for _, f := range []struct{ name, data string }{
		{"1000.conf", "name: big\n"},
		{"99.conf", "name: small\n"},
		{"100.conf.tmp.1234", "name: temp\n"},
		{"lock", ""},
	} {
		if err := os.WriteFile(filepath.Join(dir, f.name), []byte(f.data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The dm device of the lvm disk of running VM 101 disappears: its
	// capacity comes from size=, and it has no I/O series.
	devs, err := filepath.Glob(root.Path("/sys/block/dm-*"))
	if err != nil {
		t.Fatal(err)
	}
	removed := false
	for _, d := range devs {
		if name, _ := os.ReadFile(filepath.Join(d, "dm", "name")); string(name) == "vmdata-vm--101--disk--1\n" {
			removed = os.Remove(d) == nil
		}
	}
	if !removed {
		t.Fatal("no dm device vmdata-vm--101--disk--1")
	}
	r, _ := newReader(root, root.DM())
	out := read(t, r)
	var ids []string
	for _, l := range lines(out, "hypervisor_vm_info") {
		i := strings.Index(l, `vm_id="`) + len(`vm_id="`)
		ids = append(ids, l[i:i+strings.IndexByte(l[i:], '"')])
	}
	if strings.Join(ids, ",") != "99,100,101,102,1000" {
		t.Errorf("VM order: %v", ids)
	}
	want := `hypervisor_vm_disk_capacity_bytes{host="pve01",vm="VM 101",vm_id="101",disk="virtio1",storage="vmdata"} 1.073741824e+11`
	if l := lines(out, `hypervisor_vm_disk_capacity_bytes{host="pve01",vm="VM 101",vm_id="101",disk="virtio1"`); len(l) != 1 || l[0] != want {
		t.Errorf("fallback capacity: %v", l)
	}
	if l := lines(out, `hypervisor_vm_disk_reads_completed_total{host="pve01",vm="VM 101",vm_id="101",disk="virtio1"`); len(l) != 0 {
		t.Errorf("I/O without a dm device: %v", l)
	}
}

// TestVMAutostart checks hypervisor_vm_autostart_enabled: VM 100 has
// "onboot: 1", the other VMs have no onboot. A template has no series.
func TestVMAutostart(t *testing.T) {
	root := newRoot(t, 3)
	conf := root.Path("/etc/pve/nodes/pve01/qemu-server/103.conf")
	if err := os.WriteFile(conf, []byte("name: base\nonboot: 1\nostype: l26\ntemplate: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r, _ := newReader(root, root.DM())
	out := read(t, r)
	want := []string{
		`hypervisor_vm_autostart_enabled{host="pve01",vm="web100",vm_id="100"} 1`,
		`hypervisor_vm_autostart_enabled{host="pve01",vm="VM 101",vm_id="101"} 0`,
		`hypervisor_vm_autostart_enabled{host="pve01",vm="db102",vm_id="102"} 0`,
	}
	if got := lines(out, "hypervisor_vm_autostart_enabled"); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// The template has the other VM series.
	if l := lines(out, `hypervisor_vm_info{host="pve01",vm="base",vm_id="103"`); len(l) != 1 {
		t.Errorf("template vm_info: %v", l)
	}
}
