// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package devmapper

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestPrivilegedThinPool makes a real thin pool on a loop device and
// compares Control.ThinPool with parseLines of the "dmsetup table" and "dmsetup
// status" output. It needs root, losetup, dmsetup and the LVM tools, and the
// kernel needs the thin-pool target; else the test is skipped. The CI runs
// it with sudo. It removes all that it makes, also when it fails.
func TestPrivilegedThinPool(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	for _, tool := range []string{"losetup", "dmsetup", "pvcreate", "vgcreate", "lvcreate", "vgremove", "pvremove"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("needs %s: %v", tool, err)
		}
	}
	if !hasThinPoolTarget(t) {
		t.Skip("the kernel has no thin-pool target (module dm-thin-pool)")
	}

	// A sparse file on a loop device is the physical volume.
	img := filepath.Join(t.TempDir(), "pv.img")
	f, err := os.Create(img)
	if err != nil {
		t.Fatal(err)
	}
	err = f.Truncate(256 << 20)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		t.Fatal(err)
	}
	loop := strings.TrimSpace(mustRun(t, "losetup", "--find", "--show", img))
	t.Cleanup(func() { cleanupRun(t, "losetup", "--detach", loop) })

	// The LVM commands see only the loop device, do not use or change the
	// devices file of the host, do not start dmeventd monitoring and do
	// not need thin_check.
	config := fmt.Sprintf(`--config=devices { use_devicesfile = 0 global_filter = [ "a|^%s$|", "r|.*|" ] } `+
		`activation { monitoring = 0 } global { thin_check_executable = "" }`, loop)

	// A "-" in the VG name tests the doubled "-" of Name.
	vg := fmt.Sprintf("hve-test-%d-%d", os.Getpid(), time.Now().UnixNano()%1_000_000)
	mustRun(t, "pvcreate", config, "--yes", loop)
	t.Cleanup(func() { cleanupRun(t, "pvremove", config, "--yes", "--force", loop) })
	mustRun(t, "vgcreate", config, vg, loop)
	t.Cleanup(func() { cleanupRun(t, "vgremove", config, "--yes", "--force", vg) })
	mustRun(t, "lvcreate", config, "--yes", "--type", "thin-pool", "--size", "100m",
		"--poolmetadatasize", "4m", "--chunksize", "64k", "--name", "pool", vg)
	mustRun(t, "lvcreate", config, "--yes", "--type", "thin", "--virtualsize", "64m",
		"--thinpool", "pool", "--name", "thin", vg)

	// Write 4 MiB (64 blocks of 64 KiB) to the thin volume. The flush of
	// Sync makes the pool commit its metadata.
	writeDevice(t, "/dev/mapper/"+Name(vg, "thin"), 4<<20)

	// "dmsetup status" commits the metadata again; nothing writes after it.
	pool := Name(vg, "pool") + "-tpool"
	table := strings.TrimSuffix(mustRun(t, "dmsetup", "table", pool), "\n")
	status := strings.TrimSuffix(mustRun(t, "dmsetup", "status", pool), "\n")
	t.Logf("dmsetup table %s: %q", pool, table)
	t.Logf("dmsetup status %s: %q", pool, status)
	want := parseLines(table, status)

	c, err := Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	})
	got, err := c.ThinPool(pool)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("ThinPool(%q) = %+v, parseLines of dmsetup = %+v", pool, got, want)
	}
	// 100 MiB of 64 KiB blocks, 4 MiB written.
	if got.Mode != "rw" || got.DataBlockSectors != 128 || got.DataTotal != 1600 || got.DataUsed < 64 ||
		got.DataUsed > got.DataTotal || got.MetaUsed == 0 || got.MetaUsed > got.MetaTotal {
		t.Errorf("ThinPool(%q) = %+v, want mode rw, 128 sectors, 1600 data blocks, 64 or more used, metadata used", pool, got)
	}

	missing := Name(vg, "missing") + "-tpool"
	if _, err := c.ThinPool(missing); !errors.Is(err, ErrNoDevice) {
		t.Errorf("ThinPool(%q) error = %v, want %v", missing, err, ErrNoDevice)
	}
	// The data device of the pool is a linear target: mode fail, no error.
	tdata := Name(vg, "pool_tdata")
	if got, err := c.ThinPool(tdata); err != nil || got != (ThinPool{Mode: "fail"}) {
		t.Errorf("ThinPool(%q) = %+v, %v, want mode fail and no error", tdata, got, err)
	}
}

// hasThinPoolTarget reports whether the kernel has the thin-pool target. It
// loads the module if it is necessary, as lvcreate does.
func hasThinPoolTarget(t *testing.T) bool {
	has := func() bool {
		out, err := run(t.Context(), "dmsetup", "targets")
		return err == nil && strings.Contains(out, "thin-pool")
	}
	if has() {
		return true
	}
	if _, err := exec.LookPath("modprobe"); err == nil {
		if _, err := run(t.Context(), "modprobe", "dm-thin-pool"); err != nil {
			t.Log(err)
		}
	}
	return has()
}

// writeDevice writes n bytes to the start of a block device and syncs it.
func writeDevice(t *testing.T, path string, n int) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Write(bytes.Repeat([]byte{0xa5}, n))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		t.Fatal(err)
	}
}

// mustRun runs a command and returns its standard output. It ends the test
// if the command fails.
func mustRun(t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := run(t.Context(), name, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// cleanupRun runs a command in a t.Cleanup function, where t.Context is
// already canceled.
func cleanupRun(t *testing.T, name string, args ...string) {
	t.Helper()
	if _, err := run(context.Background(), name, args...); err != nil {
		t.Error(err)
	}
}

// run runs a command with a time limit and returns its standard output.
func run(ctx context.Context, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LVM_SUPPRESS_FD_WARNINGS=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}
