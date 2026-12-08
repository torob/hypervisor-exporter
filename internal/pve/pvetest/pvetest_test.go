// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package pvetest

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/torob/hypervisor-exporter/internal/devmapper"
)

// tree returns each file, directory and symlink under dir with its content
// or target. It does not follow symlinks.
func tree(t *testing.T, dir string) map[string]string {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	m := map[string]string{}
	err = fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			target, err := root.Readlink(rel)
			if err != nil {
				return err
			}
			if filepath.IsAbs(target) {
				t.Errorf("absolute symlink %s -> %s", rel, target)
			}
			m[rel] = "-> " + target
		case d.IsDir():
			m[rel] = "dir"
		default:
			data, err := root.ReadFile(rel)
			if err != nil {
				return err
			}
			m[rel] = string(data)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestDeterministic(t *testing.T) {
	cfg := Config{VMs: 12, CPUs: 8}
	a, b := t.TempDir(), t.TempDir()
	if _, err := Write(a, cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := Write(b, cfg); err != nil {
		t.Fatal(err)
	}
	ta, tb := tree(t, a), tree(t, b)
	if len(ta) != len(tb) {
		t.Fatalf("%d and %d entries", len(ta), len(tb))
	}
	for k, v := range ta {
		if tb[k] != v {
			t.Errorf("%s differs", k)
		}
	}
	// Write again into the same directory: no error.
	if _, err := Write(a, cfg); err != nil {
		t.Fatalf("second write: %v", err)
	}
}

func TestLayout(t *testing.T) {
	root, err := Write(t.TempDir(), Config{VMs: 10})
	if err != nil {
		t.Fatal(err)
	}
	if root.Config.CPUs != 64 || root.Config.Node != "pve01" || root.Config.FirstVMID != 100 {
		t.Errorf("defaults: %+v", root.Config)
	}
	mustExist := []string{
		"/sys/block/sda/device/model",       // through two symlinks
		"/sys/block/nvme0n1/device/model",   // the NVMe controller
		"/sys/block/dm-0/dm/name",           // a device-mapper device
		"/sys/class/net/eno1/device/vendor", // a physical interface
		"/sys/class/net/vmbr0/uevent",
		"/sys/class/dmi/id/product_serial",
		"/etc/pve/qemu-server/100.conf", // through the node symlink
		"/etc/pve/.version",
		"/run/qemu-server/100.pid",
		"/proc/2000/task/2002/comm",
		"/sys/fs/cgroup/qemu.slice/100.scope/cpu.stat",
		"/run/qemu-server/109.pid", // stale pid file
		"/proc/2450/stat",          // its PID belongs to another process
		"/proc/self/mountinfo",
		"/usr/share/perl5/PVE/pvecfg.pm",
		"/var/lib/vz",
		"/sys/block/sr0/removable", // removable devices
		"/sys/block/sdc/removable",
	}
	for _, p := range mustExist {
		if _, err := os.Stat(root.Path(p)); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
	mustNotExist := []string{
		"/run/qemu-server/102.pid",            // stopped
		"/sys/fs/cgroup/qemu.slice/109.scope", // the VM of the stale pid file
		"/sys/block/loop0/device",             // virtual device
		"/sys/block/nvme0n1/removable",        // a missing removable file
		"/sys/class/net/vmbr0/speed",          // bridges have no speed
		"/mnt/usb",                            // a missing dir storage
	}
	for _, p := range mustNotExist {
		if _, err := os.Lstat(root.Path(p)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s exists", p)
		}
	}
	// sysfs has loops: subsystem points back up to /sys/class/block.
	target, err := filepath.EvalSymlinks(root.Path("/sys/block/sda/subsystem"))
	if err != nil || target != root.Path("/sys/class/block") {
		t.Errorf("subsystem of sda: %s %v", target, err)
	}
	for pid, want := range map[string]string{"2000": "0::/qemu.slice/100.scope\n", "2450": "0::/system.slice/ssh.service\n"} {
		if data, err := os.ReadFile(root.Path("/proc/" + pid + "/cgroup")); err != nil || string(data) != want {
			t.Errorf("cgroup of %s: %q %v, want %q", pid, data, err, want)
		}
	}
	comm, err := os.ReadFile(root.Path("/proc/2000/task/2002/comm"))
	if err != nil || string(comm) != "CPU 0/KVM\n" {
		t.Errorf("vCPU thread comm: %q %v", comm, err)
	}
	if data, err := os.ReadFile(root.Path("/proc/net/dev")); err != nil || !strings.Contains(string(data), "tap100i0:") ||
		!strings.Contains(string(data), "fwbr100i0:") || !strings.Contains(string(data), "veth200i0:") ||
		strings.Contains(string(data), "tap102i0:") {
		t.Errorf("/proc/net/dev: %v\n%s", err, data)
	}
}

func TestDM(t *testing.T) {
	root, err := Write(t.TempDir(), Config{VMs: 1})
	if err != nil {
		t.Fatal(err)
	}
	dm := root.DM()
	if p, err := dm.ThinPool("pve-data-tpool"); err != nil || p.Mode != "rw" {
		t.Errorf("pve-data-tpool: %+v %v", p, err)
	}
	if _, err := dm.ThinPool("spare-data-tpool"); !errors.Is(err, devmapper.ErrNoDevice) {
		t.Errorf("missing pool: %v", err)
	}
	dm.Err = errors.New("boom")
	if _, err := dm.ThinPool("pve-data-tpool"); err == nil || errors.Is(err, devmapper.ErrNoDevice) {
		t.Errorf("error: %v", err)
	}
	if dm.Calls != 3 {
		t.Errorf("%d calls", dm.Calls)
	}
}
