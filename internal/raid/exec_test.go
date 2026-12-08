// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package raid

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The tests in this file do not use t.Parallel: a fork in a parallel test
// while a script file is open for writing gives ETXTBSY.

func testReader(timeout time.Duration) *Reader {
	return New(Options{Root: "/", Timeout: timeout, Host: "pve01"})
}

func TestRunOutput(t *testing.T) {
	dir := t.TempDir()
	tool := writeScript(t, dir, "tool", `echo "home=${HOME-unset} path=$PATH args=$*"
echo noise >&2
`)
	out, err := testReader(10*time.Second).run(context.Background(), tool, "ctrl", "all")
	if err != nil {
		t.Fatal(err)
	}
	if want := "home=unset path=/usr/sbin:/usr/bin:/sbin:/bin args=ctrl all\n"; string(out) != want {
		t.Errorf("output %q, want %q", out, want)
	}
}

func TestRunErrors(t *testing.T) {
	dir := t.TempDir()
	tests := []struct {
		name string
		tool string
		want string
	}{
		{"exit code", writeScript(t, dir, "exit", "echo partial\nexit 3\n"), "exit status 3"},
		{"killed", writeScript(t, dir, "killed", "kill -9 $$\n"), "signal: killed"},
		{"missing tool", filepath.Join(dir, "missing"), "no such file or directory"},
		{"not executable", writeNoExec(t, dir), "permission denied"},
		{"output too large", writeScript(t, dir, "yes", "exec yes\n"), "output is larger than 16777216 bytes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := testReader(10*time.Second).run(context.Background(), tt.tool)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error %v, want %q", err, tt.want)
			}
			if !strings.HasPrefix(err.Error(), tt.tool+": ") {
				t.Errorf("error %q does not start with the tool path", err)
			}
		})
	}
}

func writeNoExec(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "noexec")
	must(t, os.WriteFile(path, []byte("#!/bin/sh\necho ok\n"), 0o600))
	return path
}

func TestRunCanceled(t *testing.T) {
	tool := writeScript(t, t.TempDir(), "tool", "echo ok\n")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := testReader(10*time.Second).run(ctx, tool); !errors.Is(err, context.Canceled) {
		t.Fatalf("error %v, want context.Canceled", err)
	}
}

// TestRunTimeout runs a tool that waits for its child. On the time limit,
// the reader kills the tool and its child.
func TestRunTimeout(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	tool := writeScript(t, dir, "tool", "echo $$ > "+quote(pidFile)+"\nsleep 1000 &\necho partial\nwait\n")
	r := testReader(500 * time.Millisecond)

	start := time.Now()
	_, err := r.run(context.Background(), tool)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "no end in 500ms") {
		t.Fatalf("error %v, want a timeout", err)
	}
	if elapsed < r.opt.Timeout || elapsed > r.opt.Timeout+r.waitDelay {
		t.Errorf("run took %s, want %s to %s", elapsed, r.opt.Timeout, r.opt.Timeout+r.waitDelay)
	}
	waitGroupGone(t, readPID(t, pidFile))
}

// TestRunChildKeepsStdout runs a tool that ends at once, but leaves a child
// that keeps stdout open. Wait ends after WaitDelay, and the reader kills the
// child.
func TestRunChildKeepsStdout(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	tool := writeScript(t, dir, "tool", "echo $$ > "+quote(pidFile)+"\nsleep 1000 &\necho out\nexit 0\n")
	r := testReader(5 * time.Second)

	start := time.Now()
	_, err := r.run(context.Background(), tool)
	elapsed := time.Since(start)
	if !errors.Is(err, exec.ErrWaitDelay) {
		t.Fatalf("error %v, want exec.ErrWaitDelay", err)
	}
	if elapsed > r.opt.Timeout+r.waitDelay {
		t.Errorf("run took %s, want at most %s", elapsed, r.opt.Timeout+r.waitDelay)
	}
	waitGroupGone(t, readPID(t, pidFile))
}

// TestRunStuck runs a tool whose stdout stays open after the kill: a process
// in a new session (out of reach of the group kill) keeps it, and WaitDelay is
// long. This is how a process in uninterruptible sleep looks to the reader.
// run must return, and the next run must fail until the process ends.
func TestRunStuck(t *testing.T) {
	setsid, err := exec.LookPath("setsid")
	if err != nil {
		t.Skip("setsid is not installed")
	}
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")
	must(t, syscall.Mkfifo(fifo, 0o600))
	inner := writeScript(t, dir, "inner", "echo $$ > "+quote(fifo)+"\nexec sleep 1000\n")
	tool := writeScript(t, dir, "tool", quote(setsid)+" "+quote(inner)+" &\nexec sleep 1000\n")
	r := testReader(time.Hour)
	r.waitDelay = time.Hour
	r.stopWait = 100 * time.Millisecond

	pidc := make(chan int, 1)
	go func() {
		b, _ := os.ReadFile(fifo) // Ends when the inner script closes the FIFO.
		pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
		pidc <- pid
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errc := make(chan error, 1)
	go func() {
		_, err := r.run(ctx, tool)
		errc <- err
	}()

	var pid int
	select {
	case pid = <-pidc:
	case <-time.After(10 * time.Second):
		t.Fatal("the tool did not start its child")
	}
	if pid <= 1 {
		t.Fatalf("bad pid %d", pid)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		_, _ = syscall.Wait4(pid, nil, 0, nil) // Reap it if it is a child of the test process.
	})

	cancel()
	select {
	case err := <-errc:
		if err == nil || !strings.Contains(err.Error(), "does not stop after the kill") {
			t.Fatalf("error %v, want a process that does not stop", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return after the cancel")
	}

	// The next command fails at once, before it starts.
	_, err = r.run(context.Background(), filepath.Join(dir, "missing"))
	if err == nil || !strings.Contains(err.Error(), "from an earlier read still runs") {
		t.Fatalf("error %v, want a stuck command", err)
	}

	// When the process ends, the reader runs commands again.
	must(t, syscall.Kill(pid, syscall.SIGKILL))
	r.mu.Lock()
	stuck := r.stuck
	r.mu.Unlock()
	select {
	case <-stuck:
	case <-time.After(10 * time.Second):
		t.Fatal("the stuck command did not end")
	}
	out, err := r.run(context.Background(), writeScript(t, dir, "ok", "echo ok\n"))
	if err != nil || string(out) != "ok\n" {
		t.Fatalf("run = %q, %v", out, err)
	}
}
