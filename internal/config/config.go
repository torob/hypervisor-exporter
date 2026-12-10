// Copyright 2026 The hypervisor-exporter Authors
// SPDX-License-Identifier: Apache-2.0

// Package config reads and checks the configuration file.
//
// Load and Parse return the resolved configuration, with all defaults
// applied, or a list of all errors. Each error is one line, with the YAML
// line number when it is known and the full key path, for example:
//
//	line 14: esxi.timeout: must be less than esxi.interval (20s)
//
// The paths in the configuration are not expanded. Use ExpandPath,
// ReadSecret and ReadCAFile to open the files that the configuration names.
package config

import (
	"fmt"
	"os"
	"sort"
	"time"

	"github.com/torob/hypervisor-exporter/internal/sensor"
)

// DefaultPath is the configuration file that the commands read when
// --config is not given.
const DefaultPath = "/etc/hypervisor-exporter/config.yaml"

// Scope selects the sections that a command needs. Unknown keys, type errors
// and YAML syntax errors are errors in every scope. The other checks
// (required keys and values) apply only to the sections in the scope.
type Scope int

const (
	// ScopeValidate is the validate command. It checks all sections in the
	// file. The file must have an esxi section, a proxmox section, or both.
	ScopeValidate Scope = iota + 1
	// ScopeESXi is the esxi run command. The esxi section is required.
	ScopeESXi
	// ScopeProxmox is the proxmox run command. The proxmox section is
	// required.
	ScopeProxmox
)

// Config is the resolved configuration. All defaults are applied.
type Config struct {
	// SensorRoles are the sensor_roles rules as written in the file.
	SensorRoles []sensor.RuleSpec
	// Roles are the compiled SensorRoles.
	Roles *sensor.Roles
	// ESXi is the esxi section. It is nil if the scope does not check it or
	// the file does not have it.
	ESXi *ESXi
	// Proxmox is the proxmox section. It is nil if the scope does not check
	// it or the file does not have it.
	Proxmox *Proxmox
}

// ESXi is the esxi section: the settings of esxi run.
type ESXi struct {
	Listen       Listen
	Hosts        []string // The entries as written: host, host:port, IPv6 or [IPv6]:port.
	Username     string
	PasswordFile string
	CAFile       string
	Interval     time.Duration
	Timeout      time.Duration
	Concurrency  int
	LoginBackoff time.Duration
}

// Listen is the esxi.listen section: the /metrics server.
type Listen struct {
	Address string
	// TLSCertFile and TLSKeyFile are both set or both empty. Empty: the
	// server uses plain HTTP.
	TLSCertFile string
	TLSKeyFile  string
	// ClientCAFile is set only with TLSCertFile and TLSKeyFile. Empty: the
	// server does not ask for a client certificate.
	ClientCAFile string
	Username     string
	PasswordFile string
}

// Proxmox is the proxmox section: the settings of proxmox run.
type Proxmox struct {
	Node     string
	Interval time.Duration
	Push     Push
	IPMI     *IPMI    // nil: the section is not set, and the IPMI reader does not run.
	Storage  *Storage // nil: the section is not set, and the storage reader does not run.
}

// Push is the proxmox.push section.
type Push struct {
	URL          string // An https URL with no user info and no fragment.
	Username     string
	PasswordFile string
	CAFile       string
	Timeout      time.Duration
	MaxBufferAge time.Duration
}

// IPMI is the proxmox.ipmi section.
type IPMI struct {
	Interval time.Duration
	Timeout  time.Duration
}

// Storage is the proxmox.storage section.
type Storage struct {
	Interval    time.Duration
	Timeout     time.Duration
	SSACLIPath  string
	StorCLIPath string
}

// The default values and the limits from docs/configuration.md.
const (
	defaultListenAddress   = ":9272"
	defaultESXiInterval    = 60 * time.Second
	defaultESXiTimeout     = 30 * time.Second
	defaultConcurrency     = 8
	defaultLoginBackoff    = 15 * time.Minute
	defaultProxmoxInterval = 30 * time.Second
	defaultPushTimeout     = 10 * time.Second
	defaultMaxBufferAge    = 10 * time.Minute
	defaultIPMIInterval    = 60 * time.Second
	defaultIPMITimeout     = 30 * time.Second
	defaultStorageInterval = 10 * time.Minute
	defaultStorageTimeout  = 120 * time.Second
	defaultSSACLIPath      = "/usr/sbin/ssacli"
	defaultStorCLIPath     = "/opt/MegaRAID/storcli/storcli64"

	minESXiInterval    = 20 * time.Second
	minProxmoxInterval = 10 * time.Second
	minIPMIInterval    = 30 * time.Second
	minStorageInterval = time.Minute
	minLoginBackoff    = time.Minute
	maxMaxBufferAge    = time.Hour
	maxConcurrency     = 64
)

// Load reads the configuration file at path and resolves it for scope. The
// default of proxmox.node comes from os.Hostname. See Parse.
//
// The file must be a regular file of at most 1 MiB. The error texts do not
// contain the path: the caller shows it, for example "<path>: <error>". An
// error of the open keeps its cause, so errors.Is(err, fs.ErrNotExist) works.
func Load(path string, scope Scope) (*Config, []error) {
	data, err := readFile(path, maxConfigSize)
	if err != nil {
		return nil, []error{fmt.Errorf("cannot read the file: %w", err)}
	}
	return Parse(data, scope, nil)
}

// Parse reads the YAML configuration in data and resolves it for scope.
// hostname gives the default of proxmox.node (the text before the first
// dot); nil means os.Hostname. Parse does not read the files that the
// configuration names, and it does not expand ${CREDENTIALS_DIRECTORY}.
//
// If there is a problem, Parse returns a nil *Config and all errors, sorted
// by line. Otherwise it returns the resolved configuration and no errors.
func Parse(data []byte, scope Scope, hostname func() (string, error)) (*Config, []error) {
	if hostname == nil {
		hostname = os.Hostname
	}
	root, err := parseYAML(data)
	if err != nil {
		return nil, []error{err}
	}
	d := &decoder{hostname: hostname}
	cfg := d.config(root, scope)
	if len(d.errs) == 0 {
		return cfg, nil
	}
	sort.SliceStable(d.errs, func(i, j int) bool { return d.errs[i].line < d.errs[j].line })
	errs := make([]error, len(d.errs))
	for i, e := range d.errs {
		errs[i] = e
	}
	return nil, errs
}
