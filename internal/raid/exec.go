// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package raid

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

const (
	// maxOutput is the largest stdout of a tool command. More is an error.
	maxOutput = 16 << 20
	// toolEnv is the full environment of a tool command.
	toolEnv = "PATH=/usr/sbin:/usr/bin:/sbin:/bin"
)

var errOutputLimit = errors.New("output limit")

// run runs one tool command and returns its stdout. The command runs in its
// own process group, without a shell, with only PATH in its environment and
// with stderr discarded. On the time limit, the whole group is killed. After
// the command ends, the rest of the group is killed too, for example a child
// that kept stdout open.
func (r *Reader) run(ctx context.Context, path string, args ...string) ([]byte, error) {
	desc := strings.Join(append([]string{path}, args...), " ")
	if err := r.checkStuck(); err != nil {
		return nil, fmt.Errorf("%s: %w", desc, err)
	}
	cctx, cancel := context.WithTimeout(ctx, r.opt.Timeout)
	defer cancel()

	cmd := exec.CommandContext(cctx, path, args...) //nolint:gosec // G204: the tool path comes from the configuration.
	cmd.Env = []string{toolEnv}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return killGroup(cmd.Process.Pid) }
	cmd.WaitDelay = r.waitDelay
	out := &limitWriter{max: maxOutput}
	cmd.Stdout = out // Stderr stays nil: os/exec connects it to /dev/null.

	start := time.Now()
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("%s: %w", desc, err)
	}
	pgid := cmd.Process.Pid // Setpgid: the group ID is the PID of the tool.
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	var err error
	select {
	case err = <-done:
	case <-cctx.Done():
		// Cancel kills the group now. Wait ends soon, unless a process cannot
		// die, for example in uninterruptible sleep in a driver.
		select {
		case err = <-done:
		case <-time.After(r.stopWait):
			r.setStuck(done, pgid)
			r.log.Warn("storage tool does not stop after the kill", "command", desc)
			return nil, fmt.Errorf("%s: the process does not stop after the kill", desc)
		}
	}
	_ = killGroup(pgid)
	r.log.Debug("storage tool", "command", desc, "duration", time.Since(start), "bytes", out.buf.Len(), "error", err)

	switch {
	case out.over:
		return nil, fmt.Errorf("%s: output is larger than %d bytes", desc, maxOutput)
	case err == nil:
		return out.buf.Bytes(), nil
	case ctx.Err() != nil:
		return nil, fmt.Errorf("%s: %w", desc, ctx.Err())
	case errors.Is(cctx.Err(), context.DeadlineExceeded):
		return nil, fmt.Errorf("%s: no end in %s: %w", desc, r.opt.Timeout, context.DeadlineExceeded)
	}
	return nil, fmt.Errorf("%s: %w", desc, err)
}

// checkStuck returns an error while a command from an earlier read still runs.
func (r *Reader) checkStuck() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stuck == nil {
		return nil
	}
	select {
	case <-r.stuck:
		r.stuck = nil
		return nil
	default:
		return errors.New("a storage tool command from an earlier read still runs")
	}
}

// setStuck keeps the record of a command that did not stop after the kill.
// When Wait ends, the rest of its process group is killed.
func (r *Reader) setStuck(done <-chan error, pgid int) {
	stopped := make(chan struct{})
	r.mu.Lock()
	r.stuck = stopped
	r.mu.Unlock()
	go func() {
		err := <-done
		_ = killGroup(pgid)
		r.log.Debug("stuck storage tool ended", "pgid", pgid, "error", err)
		close(stopped)
	}()
}

// killGroup sends SIGKILL to the process group pgid.
func killGroup(pgid int) error {
	err := syscall.Kill(-pgid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}

// limitWriter keeps up to max bytes. A write past the limit fails, so the
// tool gets a broken pipe and stops.
type limitWriter struct {
	buf  bytes.Buffer
	max  int
	over bool
}

func (w *limitWriter) Write(p []byte) (int, error) {
	if w.buf.Len()+len(p) > w.max {
		w.over = true
		return 0, errOutputLimit
	}
	return w.buf.Write(p)
}
