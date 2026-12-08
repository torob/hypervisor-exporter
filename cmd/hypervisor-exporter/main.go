// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

// Command hypervisor-exporter collects metrics from VMware ESXi hosts and
// Proxmox VE hosts. See docs/commands.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/torob/hypervisor-exporter/internal/buildinfo"
	"github.com/torob/hypervisor-exporter/internal/config"
)

// Exit codes. See docs/commands.md.
const (
	exitOK         = 0
	exitConfig     = 1 // A configuration error at start, or a usage error.
	exitReadFailed = 2 // --once only: one or more reads failed.
)

const usage = `Usage:
  hypervisor-exporter esxi run     [--config FILE] [--once] [--log-level LEVEL] [--log-format FORMAT]
  hypervisor-exporter proxmox run  [--config FILE] [--once] [--log-level LEVEL] [--log-format FORMAT]
  hypervisor-exporter validate     [--config FILE]
  hypervisor-exporter version
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	// After the first signal, the default action comes back: a second
	// signal stops the process at once.
	context.AfterFunc(ctx, stop)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run runs the command in args and returns the exit code.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return exitConfig
	}
	switch args[0] {
	case "esxi", "proxmox":
		if len(args) < 2 || args[1] != "run" {
			fmt.Fprintf(stderr, "unknown command %q\n%s", strings.Join(args[:min(2, len(args))], " "), usage)
			return exitConfig
		}
		opts, err := parseRunFlags(args[0]+" run", args[2:], stderr)
		if err != nil {
			return flagExit(err)
		}
		logger, err := newLogger(stderr, opts.logLevel, opts.logFormat)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return exitConfig
		}
		if args[0] == "esxi" {
			return runESXi(ctx, opts, logger, stdout, stderr)
		}
		return runProxmox(ctx, opts, logger, stdout, stderr)
	case "validate":
		fs := newFlagSet("validate", stderr)
		config := fs.String("config", config.DefaultPath, "the configuration file")
		if err := parseFlags(fs, args[1:]); err != nil {
			return flagExit(err)
		}
		return runValidate(*config, stderr)
	case "version":
		fs := newFlagSet("version", stderr)
		if err := parseFlags(fs, args[1:]); err != nil {
			return flagExit(err)
		}
		info := buildinfo.Get()
		fmt.Fprintf(stdout, "hypervisor-exporter %s\n  revision: %s\n  date:     %s\n  go:       %s\n",
			info.Version, orUnknown(info.Revision), orUnknown(info.Date), info.GoVersion)
		return exitOK
	case "-h", "--help", "help":
		fmt.Fprint(stdout, usage)
		return exitOK
	}
	fmt.Fprintf(stderr, "unknown command %q\n%s", args[0], usage)
	return exitConfig
}

// runOptions are the flags of "esxi run" and "proxmox run".
type runOptions struct {
	config    string
	once      bool
	logLevel  string
	logFormat string
}

func parseRunFlags(name string, args []string, stderr io.Writer) (runOptions, error) {
	var o runOptions
	fs := newFlagSet(name, stderr)
	fs.StringVar(&o.config, "config", config.DefaultPath, "the configuration file")
	fs.BoolVar(&o.once, "once", false, "read one time, write the metrics to stdout and stop")
	fs.StringVar(&o.logLevel, "log-level", "info", "debug, info, warn or error")
	fs.StringVar(&o.logFormat, "log-format", "logfmt", "logfmt or json")
	return o, parseFlags(fs, args)
}

func newFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

// parseFlags parses the flags and refuses positional arguments. It returns
// errHelp for -h or --help.
func parseFlags(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return errHelp
		}
		return err
	}
	if fs.NArg() > 0 {
		err := fmt.Errorf("%s: unexpected argument %q", fs.Name(), fs.Arg(0))
		fmt.Fprintln(fs.Output(), err)
		return err
	}
	return nil
}

var errHelp = errors.New("help requested")

// flagExit returns the exit code for an error of parseFlags.
func flagExit(err error) int {
	if errors.Is(err, errHelp) {
		return exitOK
	}
	return exitConfig
}

func newLogger(w io.Writer, level, format string) (*slog.Logger, error) {
	var l slog.Level
	switch level {
	case "debug":
		l = slog.LevelDebug
	case "info":
		l = slog.LevelInfo
	case "warn":
		l = slog.LevelWarn
	case "error":
		l = slog.LevelError
	default:
		return nil, fmt.Errorf("--log-level: %q is not one of debug, info, warn, error", level)
	}
	opts := &slog.HandlerOptions{Level: l}
	switch format {
	case "logfmt":
		return slog.New(slog.NewTextHandler(w, opts)), nil
	case "json":
		return slog.New(slog.NewJSONHandler(w, opts)), nil
	}
	return nil, fmt.Errorf("--log-format: %q is not one of logfmt, json", format)
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}
