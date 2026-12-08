// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/x509"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/torob/hypervisor-exporter/internal/config"
	"github.com/torob/hypervisor-exporter/internal/esxi"
	"github.com/torob/hypervisor-exporter/internal/loop"
	"github.com/torob/hypervisor-exporter/internal/metric"
	"github.com/torob/hypervisor-exporter/internal/server"
)

// logoutLimit is the time limit for the logout of all hosts at shutdown.
const logoutLimit = 5 * time.Second

// runESXi runs "esxi run". See docs/commands.md.
func runESXi(ctx context.Context, o runOptions, log *slog.Logger, stdout, stderr io.Writer) int {
	cfg, errs := config.Load(o.config, config.ScopeESXi)
	if len(errs) > 0 {
		printErrors(stderr, o.config, errs)
		return exitConfig
	}
	e := cfg.ESXi

	password, err := config.ReadSecret(e.PasswordFile)
	if err != nil {
		log.Error("cannot read esxi.password_file", "error", err)
		return exitConfig
	}
	roots, err := config.ReadCAFile(e.CAFile)
	if err != nil {
		log.Error("cannot read esxi.ca_file", "error", err)
		return exitConfig
	}

	limiter := loop.NewLimiter(e.Concurrency)
	clients := make([]*esxi.Client, len(e.Hosts))
	loops := make([]*loop.Loop, len(e.Hosts))
	for i, host := range e.Hosts {
		c, err := esxi.New(esxi.Options{
			Host:         host,
			Username:     e.Username,
			Password:     password,
			RootCAs:      roots,
			Interval:     e.Interval,
			LoginBackoff: e.LoginBackoff,
			Roles:        cfg.Roles,
			Logger:       log, // The client adds the host attribute.
		})
		if err != nil {
			log.Error("bad esxi.hosts entry", "host", host, "error", err)
			return exitConfig
		}
		clients[i] = c
		loops[i] = loop.New(c, loop.Options{
			Host:      host,
			Collector: "esxi",
			Interval:  e.Interval,
			Timeout:   e.Timeout,
			Limiter:   limiter,
			Extra:     backoffSample(c, host),
			Logger:    log,
		})
	}
	results := resultsFunc(buildInfoResult(), loops)

	if o.once {
		failed := readAll(ctx, loops)
		code := onceExit(failed, writeOnce(stdout, results()))
		logoutAll(clients)
		return code
	}

	srv, ln, err := newServer(ctx, e.Listen, log, results)
	if err != nil {
		log.Error("cannot start the /metrics server", "error", err)
		logoutAll(clients)
		return exitConfig
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ctx, ln) }()
	var wg sync.WaitGroup
	for _, lp := range loops {
		wg.Go(func() { lp.Run(ctx) })
	}
	log.Info("esxi run started", "hosts", len(e.Hosts))

	code := exitOK
	select {
	case err := <-served:
		log.Error("/metrics server failed", "error", err)
		code = exitConfig
		served = nil
	case <-ctx.Done():
	}
	cancel()
	// The loops return at once; the logout runs while the server shuts down.
	wg.Wait()
	logoutAll(clients)
	if served != nil {
		if err := <-served; err != nil {
			log.Error("/metrics server failed", "error", err)
			code = exitConfig
		}
	}
	log.Info("esxi run stopped")
	return code
}

// newServer reads the files of esxi.listen, makes the /metrics server and
// opens its socket. The socket is open before the first read starts, so a
// port that is in use stops the command before any login.
func newServer(ctx context.Context, l config.Listen, log *slog.Logger, results func() []metric.Result) (*server.Server, net.Listener, error) {
	if err := expandPaths(&l.TLSCertFile, &l.TLSKeyFile); err != nil {
		return nil, nil, err
	}
	password, err := config.ReadSecret(l.PasswordFile)
	if err != nil {
		return nil, nil, fmt.Errorf("esxi.listen.password_file: %w", err)
	}
	var clientCAs *x509.CertPool
	if l.ClientCAFile != "" {
		if clientCAs, err = config.ReadCAFile(l.ClientCAFile); err != nil {
			return nil, nil, fmt.Errorf("esxi.listen.client_ca_file: %w", err)
		}
	}
	srv, err := server.New(server.Options{
		Address:   l.Address,
		CertFile:  l.TLSCertFile,
		KeyFile:   l.TLSKeyFile,
		ClientCAs: clientCAs,
		Username:  l.Username,
		Password:  password,
		Logger:    log,
	}, func(w io.Writer) error {
		return metric.Write(w, metric.WriteOptions{Meta: true}, results()...)
	})
	if err != nil {
		return nil, nil, err
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", l.Address)
	if err != nil {
		return nil, nil, err
	}
	return srv, ln, nil
}

// backoffSample returns the Extra function that writes
// hypervisor_esxi_login_backoff for the host.
func backoffSample(c *esxi.Client, host string) func() []metric.Sample {
	return func() []metric.Sample {
		v := 0.0
		if c.InBackoff() {
			v = 1
		}
		return []metric.Sample{metric.ESXiLoginBackoff.New(v, host)}
	}
}

// logoutAll logs out of all hosts, with one time limit for all.
func logoutAll(clients []*esxi.Client) {
	ctx, cancel := context.WithTimeout(context.Background(), logoutLimit)
	defer cancel()
	var wg sync.WaitGroup
	for _, c := range clients {
		wg.Go(func() { _ = c.Close(ctx) })
	}
	wg.Wait()
}
