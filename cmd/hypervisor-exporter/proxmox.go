// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/torob/hypervisor-exporter/internal/buildinfo"
	"github.com/torob/hypervisor-exporter/internal/config"
	"github.com/torob/hypervisor-exporter/internal/devmapper"
	"github.com/torob/hypervisor-exporter/internal/ipmi"
	"github.com/torob/hypervisor-exporter/internal/loop"
	"github.com/torob/hypervisor-exporter/internal/push"
	"github.com/torob/hypervisor-exporter/internal/pve"
	"github.com/torob/hypervisor-exporter/internal/raid"
)

// rootDir is the file system root of the Proxmox readers. Tests do not
// change it: the end-to-end test runs the binary in a chroot.
const rootDir = "/"

// runProxmox runs "proxmox run". See docs/commands.md.
func runProxmox(ctx context.Context, o runOptions, log *slog.Logger, stdout, stderr io.Writer) int {
	cfg, errs := config.Load(o.config, config.ScopeProxmox)
	if len(errs) > 0 {
		printErrors(stderr, o.config, errs)
		return exitConfig
	}
	p := cfg.Proxmox

	var pusher *push.Pusher
	if !o.once {
		var err error
		if pusher, err = newPusher(p, log); err != nil {
			log.Error("cannot start the push", "error", err)
			return exitConfig
		}
	}

	// The device mapper and the IPMI device stay open until the process
	// ends: a read that did not return can still use them, and the kernel
	// closes them at exit.
	dm := openDeviceMapper(log)

	hostname, err := shortHostname()
	if err != nil {
		log.Error("cannot read the host name", "error", err)
		return exitConfig
	}

	// After each host read, the command pushes the last result of every
	// reader. The send never blocks the loop.
	pushNow := make(chan struct{}, 1)
	var onHostRead func()
	if pusher != nil {
		onHostRead = func() {
			select {
			case pushNow <- struct{}{}:
			default:
			}
		}
	}

	loops := []*loop.Loop{loop.New(
		pve.New(pve.Options{
			Root:     rootDir,
			Node:     p.Node,
			Hostname: hostname,
			DM:       dm,
			Logger:   log,
		}),
		loop.Options{
			Host:      p.Node,
			Collector: "host",
			Interval:  p.Interval,
			Timeout:   p.Interval,
			OnRead:    onHostRead,
			Logger:    log,
		},
	)}
	if p.IPMI != nil {
		ir := ipmi.New(ipmi.Options{Host: p.Node, Roles: cfg.Roles, Logger: log})
		loops = append(loops, loop.New(ir, loop.Options{
			Host:      p.Node,
			Collector: "ipmi",
			Interval:  p.IPMI.Interval,
			Timeout:   p.IPMI.Timeout,
			Logger:    log,
		}))
	}
	if p.Storage != nil {
		// The storage reader has a time limit for each tool command, and
		// no limit for the whole read.
		loops = append(loops, loop.New(
			raid.New(raid.Options{
				Root:        rootDir,
				SSACLIPath:  p.Storage.SSACLIPath,
				StorCLIPath: p.Storage.StorCLIPath,
				Timeout:     p.Storage.Timeout,
				Host:        p.Node,
				Logger:      log,
			}),
			loop.Options{
				Host:      p.Node,
				Collector: "storage",
				Interval:  p.Storage.Interval,
				Logger:    log,
			},
		))
	}
	results := resultsFunc(buildInfoResult(), loops)

	if o.once {
		failed := readAll(ctx, loops)
		return onceExit(failed, writeOnce(stdout, results()))
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	for _, l := range loops {
		wg.Go(func() { l.Run(runCtx) })
	}
	log.Info("proxmox run started", "node", p.Node, "readers", len(loops))
	// A push follows each host read. If no host read ends for 1.5
	// intervals (for example, the reader hangs on /etc/pve), the fallback
	// timer pushes the last results, so the other readers and the
	// collector series still arrive.
	fallback := time.NewTimer(p.Interval * 3 / 2)
	defer fallback.Stop()
	for runCtx.Err() == nil {
		select {
		case <-pushNow:
		case <-fallback.C:
		case <-runCtx.Done():
			continue
		}
		_ = pusher.Push(runCtx, results()...)
		fallback.Reset(p.Interval * 3 / 2)
	}

	// SIGTERM: no new read; one try to send the kept data.
	cancel()
	wg.Wait()
	fctx, fcancel := context.WithTimeout(context.Background(), p.Push.Timeout)
	_ = pusher.Flush(fctx)
	fcancel()
	log.Info("proxmox run stopped")
	return exitOK
}

// newPusher reads the push files and makes the pusher.
func newPusher(p *config.Proxmox, log *slog.Logger) (*push.Pusher, error) {
	password, err := config.ReadSecret(p.Push.PasswordFile)
	if err != nil {
		return nil, fmt.Errorf("proxmox.push.password_file: %w", err)
	}
	roots, err := config.ReadCAFile(p.Push.CAFile)
	if err != nil {
		return nil, fmt.Errorf("proxmox.push.ca_file: %w", err)
	}
	return push.New(push.Options{
		URL:          p.Push.URL,
		Username:     p.Push.Username,
		Password:     password,
		RootCAs:      roots,
		Timeout:      p.Push.Timeout,
		MaxBufferAge: p.Push.MaxBufferAge,
		Host:         p.Node,
		UserAgent:    "hypervisor-exporter/" + buildinfo.Get().Version,
		Logger:       log,
	})
}

// openDeviceMapper opens /dev/mapper/control. If that fails, the host reader
// gets no source and writes no lvmthin storages.
func openDeviceMapper(log *slog.Logger) devmapper.Source {
	c, err := devmapper.Open()
	if err != nil {
		log.Warn("cannot open the device mapper; the lvmthin storages are skipped", "error", err)
		return nil
	}
	return c
}

// shortHostname returns the host name up to the first dot.
func shortHostname() (string, error) {
	h, err := os.Hostname()
	if err != nil {
		return "", err
	}
	h, _, _ = strings.Cut(h, ".")
	return h, nil
}
