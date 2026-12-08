// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/torob/hypervisor-exporter/internal/pve/pvetest"
)

// The proxmox section of the chroot tests. --once does not read the push
// files, so they do not exist in the chroot.
const chrootProxmox = `proxmox:
  node: pve01
  push:
    url: https://monitoring.example.com:8427/api/v1/import/prometheus
    password_file: /etc/hypervisor-exporter/push-password
    ca_file: /etc/hypervisor-exporter/push-ca.pem
`

// TestChroot runs the release build of the binary with "proxmox run --once"
// in a chroot that holds a generated fake Proxmox root. The binary reads the
// real paths (/proc, /sys, /etc/pve); the chroot makes them the fake files.
func TestChroot(t *testing.T) {
	code, out, errOut := runChroot(t, chrootProxmox, nil)
	if code != exitOK {
		t.Fatalf("exit code %d, stderr:\n%s", code, errOut)
	}
	for _, want := range []string{
		`hypervisor_collector_success{host="pve01",collector="host"} 1`,
		`hypervisor_host_info{host="pve01",platform="proxmox"`,
		`hypervisor_host_cpu_threads{host="pve01"} 8`,
		`hypervisor_vm_info{host="pve01"`,
		`hypervisor_vm_cpu_used_seconds_total{host="pve01"`,
		`hypervisor_storage_health{host="pve01"`,
		"# TYPE hypervisor_vm_running gauge",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output has no %q", want)
		}
	}
	if strings.Contains(out, "hypervisor_push_") {
		t.Error("--once output has push series")
	}
	if strings.Count(errOut, "cannot open the device mapper") != 1 {
		t.Error("want exactly one warning for the device mapper")
	}
	if t.Failed() {
		t.Logf("stdout:\n%s\nstderr:\n%s", out, errOut)
	}
}

// TestChrootAllReaders adds the ipmi and storage readers. The chroot has no
// /dev/ipmi0, so the ipmi read fails and --once exits with code 2. The PCI
// tree has no RAID controller, so the storage read works and runs no tool.
func TestChrootAllReaders(t *testing.T) {
	emptyPCI := func(root string) {
		if err := os.MkdirAll(filepath.Join(root, "sys", "bus", "pci", "devices"), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	code, out, errOut := runChroot(t, chrootProxmox+"  ipmi: {}\n  storage: {}\n", emptyPCI)
	if code != exitReadFailed {
		t.Fatalf("exit code %d, want %d, stderr:\n%s", code, exitReadFailed, errOut)
	}
	for _, want := range []string{
		`hypervisor_collector_success{host="pve01",collector="host"} 1`,
		`hypervisor_collector_success{host="pve01",collector="ipmi"} 0`,
		`hypervisor_collector_success{host="pve01",collector="storage"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output has no %q", want)
		}
	}
	if t.Failed() {
		t.Logf("stdout:\n%s\nstderr:\n%s", out, errOut)
	}
}

var (
	buildOnce sync.Once
	buildDir  string
	buildErr  error
)

// releaseBinary builds the binary one time for all tests: static, no cgo,
// as the release.
func releaseBinary(t *testing.T) string {
	t.Helper()
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go tool in PATH")
	}
	buildOnce.Do(func() {
		if buildDir, buildErr = os.MkdirTemp("", "hypervisor-exporter-test-"); buildErr != nil {
			return
		}
		bin := filepath.Join(buildDir, "hypervisor-exporter")
		build := exec.CommandContext(context.Background(), goTool, "build", "-trimpath", "-o", bin, ".")
		build.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := build.CombinedOutput(); err != nil {
			buildErr = errors.New(err.Error() + "\n" + string(out))
		}
	})
	if buildErr != nil {
		t.Fatalf("go build: %v", buildErr)
	}
	return filepath.Join(buildDir, "hypervisor-exporter")
}

func TestMain(m *testing.M) {
	code := m.Run()
	if buildDir != "" {
		_ = os.RemoveAll(buildDir)
	}
	os.Exit(code)
}

// runChroot writes a fake Proxmox root with the configuration, calls prepare
// (if not nil) to change the root, and runs "proxmox run --once" in a chroot
// in a new user namespace. It skips the test when user namespaces are not
// allowed.
func runChroot(t *testing.T, configYAML string, prepare func(root string)) (int, string, string) {
	t.Helper()
	if testing.Short() {
		t.Skip("builds the binary; skipped with -short")
	}
	root := t.TempDir()
	if _, err := pvetest.Write(root, pvetest.Config{Node: "pve01", CPUs: 8, VMs: 3}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(releaseBinary(t))
	if err != nil {
		t.Fatal(err)
	}
	// The binary in the fake root must be executable.
	if err := os.WriteFile(filepath.Join(root, "hypervisor-exporter"), data, 0o700); err != nil { //nolint:gosec // An executable in t.TempDir.
		t.Fatal(err)
	}
	confDir := filepath.Join(root, "etc", "hypervisor-exporter")
	if err := os.MkdirAll(confDir, 0o750); err != nil {
		t.Fatal(err)
	}
	writeFile(t, confDir, "config.yaml", configYAML)
	if prepare != nil {
		prepare(root)
	}

	var stdout, stderr bytes.Buffer
	cmd := &exec.Cmd{
		Path:   "/hypervisor-exporter",
		Args:   []string{"hypervisor-exporter", "proxmox", "run", "--once"},
		Dir:    "/",
		Env:    []string{},
		Stdout: &stdout,
		Stderr: &stderr,
		SysProcAttr: &syscall.SysProcAttr{
			Cloneflags:  syscall.CLONE_NEWUSER,
			UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
			GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
			Chroot:      root,
		},
	}
	err = cmd.Run()
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return exitOK, stdout.String(), stderr.String()
	case errors.As(err, &exitErr):
		return exitErr.ExitCode(), stdout.String(), stderr.String()
	case errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EINVAL):
		t.Skipf("user namespaces are not allowed here: %v", err)
	default:
		t.Fatalf("start: %v", err)
	}
	return 0, "", ""
}
