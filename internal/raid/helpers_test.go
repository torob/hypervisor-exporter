// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package raid

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// prSetChildSubreaper is PR_SET_CHILD_SUBREAPER of prctl(2).
const prSetChildSubreaper = 36

// subreaper is true if the test process is a child subreaper. Then an orphan
// of a tool script becomes a child of the test process, and a test can wait
// for the end of a killed process group.
var subreaper bool

func TestMain(m *testing.M) {
	_, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, prSetChildSubreaper, 1, 0)
	subreaper = errno == 0
	os.Exit(m.Run())
}

// fakeDev is a PCI device in a fake /sys.
type fakeDev struct {
	addr   string
	class  string // Empty: no class file.
	driver string // Empty: no driver link.
	vendor string // subsystem_vendor. Empty: no file.
}

// fakePCI makes a fake /sys with the PCI devices under a new root, with real
// symlinks as in Linux, and returns the root.
func fakePCI(t *testing.T, devs ...fakeDev) string {
	t.Helper()
	root := t.TempDir()
	sys := filepath.Join(root, "sys")
	must(t, os.MkdirAll(filepath.Join(sys, "bus/pci/devices"), 0o750))
	for _, d := range devs {
		dev := filepath.Join(sys, "devices/pci0000:00", d.addr)
		must(t, os.MkdirAll(dev, 0o750))
		must(t, os.Symlink("../../../devices/pci0000:00/"+d.addr, filepath.Join(sys, "bus/pci/devices", d.addr)))
		if d.class != "" {
			must(t, os.WriteFile(filepath.Join(dev, "class"), []byte(d.class+"\n"), 0o600))
		}
		if d.vendor != "" {
			must(t, os.WriteFile(filepath.Join(dev, "subsystem_vendor"), []byte(d.vendor+"\n"), 0o600))
		}
		if d.driver != "" {
			must(t, os.MkdirAll(filepath.Join(sys, "bus/pci/drivers", d.driver), 0o750))
			must(t, os.Symlink("../../../bus/pci/drivers/"+d.driver, filepath.Join(dev, "driver")))
		}
	}
	return root
}

// writeScript writes an executable /bin/sh script and returns its path.
func writeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	must(t, os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755)) //nolint:gosec // G306: a tool script must be executable.
	return path
}

// quote quotes s for /bin/sh.
func quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// readPID reads a PID that a script wrote to file.
func readPID(t *testing.T, file string) int {
	t.Helper()
	b, err := os.ReadFile(file)
	must(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 1 {
		t.Fatalf("pid file %s: %q", file, b)
	}
	return pid
}

// waitGroupGone waits until no process of the process group pgid is left.
// It reaps the orphans of the group, which are children of the test process
// (see subreaper).
func waitGroupGone(t *testing.T, pgid int) {
	t.Helper()
	if !subreaper {
		t.Skip("prctl(PR_SET_CHILD_SUBREAPER) is not allowed")
	}
	done := make(chan error, 1)
	go func() {
		for {
			var ws syscall.WaitStatus
			_, err := syscall.Wait4(-pgid, &ws, 0, nil)
			switch {
			case errors.Is(err, syscall.EINTR):
			case errors.Is(err, syscall.ECHILD):
				done <- nil
				return
			case err != nil:
				done <- err
				return
			}
		}
	}()
	select {
	case err := <-done:
		must(t, err)
	case <-time.After(10 * time.Second):
		t.Fatalf("process group %d is still alive", pgid)
	}
	if err := syscall.Kill(-pgid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("kill(-%d, 0) = %v, want ESRCH", pgid, err)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
